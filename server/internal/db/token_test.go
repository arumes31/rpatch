package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestInvalidDatabaseConfiguration(t *testing.T) {
	previous := DB
	t.Cleanup(func() { DB = previous })
	if err := Init("postgres://invalid:%zz"); err == nil {
		t.Fatal("invalid DSN accepted")
	}
	if err := runMigrations("postgres://invalid:%zz"); err == nil {
		t.Fatal("invalid migration DSN accepted")
	}
}

func tokenDatabase(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	connection, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	previous := DB
	DB = connection
	t.Cleanup(func() {
		DB = previous
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		_ = connection.Close()
	})
	return mock
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func expectNodeLock(mock sqlmock.Sqlmock, mac string) {
	mock.ExpectBegin()
	mock.ExpectExec("SELECT pg_advisory_xact_lock").WithArgs("rpatch-node:" + mac).WillReturnResult(sqlmock.NewResult(0, 0))
}

func TestEnrollNode(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	nonceExpires := time.Now().Add(time.Minute)
	t.Run("claims node", func(t *testing.T) {
		mock := tokenDatabase(t)
		expectNodeLock(mock, "node")
		mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM node_enrollments`).WithArgs("node").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		mock.ExpectExec("DELETE FROM registration_nonces").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("INSERT INTO registration_nonces").WithArgs(digest("nonce"), nonceExpires).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO node_enrollments").WithArgs("node", expires, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO nodes").WithArgs("node").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO refresh_tokens").WithArgs("node", digest("token"), expires).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		if err := EnrollNode("node", "nonce", nonceExpires, "token", time.Now(), expires); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("already enrolled keeps nonce", func(t *testing.T) {
		mock := tokenDatabase(t)
		expectNodeLock(mock, "node")
		mock.ExpectQuery("SELECT EXISTS").WithArgs("node").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
		mock.ExpectRollback()
		if err := EnrollNode("node", "nonce", nonceExpires, "token", time.Now(), expires); !errors.Is(err, ErrAlreadyEnrolled) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("nonce reused", func(t *testing.T) {
		mock := tokenDatabase(t)
		expectNodeLock(mock, "node")
		mock.ExpectQuery("SELECT EXISTS").WithArgs("node").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		mock.ExpectExec("DELETE FROM registration_nonces").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("INSERT INTO registration_nonces").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectRollback()
		if err := EnrollNode("node", "nonce", nonceExpires, "token", time.Now(), expires); !errors.Is(err, ErrNonceUsed) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("storage failure rolls back", func(t *testing.T) {
		mock := tokenDatabase(t)
		expectNodeLock(mock, "node")
		mock.ExpectQuery("SELECT EXISTS").WithArgs("node").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		mock.ExpectExec("DELETE FROM registration_nonces").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("INSERT INTO registration_nonces").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO node_enrollments").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO nodes").WithArgs("node").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO refresh_tokens").WillReturnError(sql.ErrConnDone)
		mock.ExpectRollback()
		if err := EnrollNode("node", "nonce", nonceExpires, "token", time.Now(), expires); !errors.Is(err, sql.ErrConnDone) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("lock failure", func(t *testing.T) {
		mock := tokenDatabase(t)
		mock.ExpectBegin()
		mock.ExpectExec("SELECT pg_advisory_xact_lock").WillReturnError(sql.ErrConnDone)
		mock.ExpectRollback()
		if err := EnrollNode("node", "nonce", nonceExpires, "token", time.Now(), expires); !errors.Is(err, sql.ErrConnDone) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestFailsClosedWithoutDatabase(t *testing.T) {
	previous := DB
	DB = nil
	t.Cleanup(func() { DB = previous })
	expires := time.Now().Add(time.Hour)
	if err := EnrollNode("node", "nonce", expires, "token", time.Now(), expires); !errors.Is(err, errNoDB) {
		t.Fatalf("EnrollNode: %v", err)
	}
	if err := RevokeEnrollment("node"); !errors.Is(err, errNoDB) {
		t.Fatalf("RevokeEnrollment: %v", err)
	}
	if ok, err := RotateRefreshToken("node", "old", "new", expires); ok || !errors.Is(err, errNoDB) {
		t.Fatalf("RotateRefreshToken: %v %v", ok, err)
	}
	if ok, err := IsEnrolled("node", time.Now()); ok || !errors.Is(err, errNoDB) {
		t.Fatalf("IsEnrolled: %v %v", ok, err)
	}
}

func TestRotateRefreshToken(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	purge := func(mock sqlmock.Sqlmock) {
		expectNodeLock(mock, "node")
		mock.ExpectExec(`DELETE FROM refresh_tokens WHERE mac_address = \$1\s+AND \(expires_at`).WithArgs("node").WillReturnResult(sqlmock.NewResult(0, 0))
	}
	redeem := `UPDATE refresh_tokens SET rotated_at`
	retry := `DELETE FROM refresh_tokens s USING refresh_tokens o`
	t.Run("rotates and extends enrollment", func(t *testing.T) {
		mock := tokenDatabase(t)
		purge(mock)
		mock.ExpectExec(redeem).WithArgs("node", digest("old"), digest("new")).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO refresh_tokens").WithArgs("node", digest("new"), expires).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("INSERT INTO node_enrollments").WithArgs("node", expires).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		if ok, err := RotateRefreshToken("node", "old", "new", expires); err != nil || !ok {
			t.Fatalf("RotateRefreshToken = %v, %v", ok, err)
		}
	})
	t.Run("retry within grace replaces successor", func(t *testing.T) {
		mock := tokenDatabase(t)
		purge(mock)
		mock.ExpectExec(redeem).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(retry).WithArgs("node", digest("old")).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE refresh_tokens SET replaced_by`).WithArgs("node", digest("old"), digest("new")).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO refresh_tokens").WithArgs("node", digest("new"), expires).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("INSERT INTO node_enrollments").WithArgs("node", expires).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		if ok, err := RotateRefreshToken("node", "old", "new", expires); err != nil || !ok {
			t.Fatalf("RotateRefreshToken = %v, %v", ok, err)
		}
	})
	t.Run("reuse revokes node", func(t *testing.T) {
		mock := tokenDatabase(t)
		purge(mock)
		mock.ExpectExec(redeem).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(retry).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`DELETE FROM refresh_tokens WHERE mac_address = \$1$`).WithArgs("node").WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectExec("UPDATE node_enrollments SET tokens_valid_after").WithArgs("node").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		if ok, err := RotateRefreshToken("node", "old", "new", expires); err != nil || ok {
			t.Fatalf("RotateRefreshToken = %v, %v", ok, err)
		}
	})
	t.Run("storage failure rolls back", func(t *testing.T) {
		mock := tokenDatabase(t)
		purge(mock)
		mock.ExpectExec(redeem).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO refresh_tokens").WillReturnError(sql.ErrConnDone)
		mock.ExpectRollback()
		if ok, err := RotateRefreshToken("node", "old", "new", expires); !errors.Is(err, sql.ErrConnDone) || ok {
			t.Fatalf("RotateRefreshToken = %v, %v", ok, err)
		}
	})
}

func TestRevokeEnrollment(t *testing.T) {
	mock := tokenDatabase(t)
	expectNodeLock(mock, "node")
	mock.ExpectExec("DELETE FROM refresh_tokens").WithArgs("node").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM node_enrollments").WithArgs("node").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if err := RevokeEnrollment("node"); err != nil {
		t.Fatal(err)
	}
}

func TestConsumeNonce(t *testing.T) {
	mock := tokenDatabase(t)
	expires := time.Now().Add(time.Minute)
	for _, rows := range []int64{1, 0} {
		mock.ExpectExec("DELETE FROM registration_nonces").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("INSERT INTO registration_nonces").WithArgs(digest("db-nonce"), expires).WillReturnResult(sqlmock.NewResult(0, rows))
		ok, err := consumeNonce(DB, "db-nonce", expires)
		if err != nil || ok != (rows == 1) {
			t.Fatalf("consumeNonce = %v, %v; rows %d", ok, err, rows)
		}
	}
}

func TestIsEnrolled(t *testing.T) {
	t.Run("database", func(t *testing.T) {
		mock := tokenDatabase(t)
		iat := time.Now()
		for _, want := range []bool{true, false} {
			mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM node_enrollments`).WithArgs("node", iat).
				WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(want))
			got, err := IsEnrolled("node", iat)
			if err != nil || got != want {
				t.Fatalf("IsEnrolled = %v, %v; want %v", got, err, want)
			}
		}
		mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM node_enrollments`).WithArgs("node", iat).
			WillReturnError(errors.New("unavailable"))
		if _, err := IsEnrolled("node", iat); err == nil {
			t.Fatal("lookup error was swallowed")
		}
	})
}
