package db

import (
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/jackc/pgx/v5/stdlib"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var DB *sql.DB

// Init initializes the database connection and runs migrations.
func Init(dbURL string) error {
	var err error
	DB, err = sql.Open("pgx", dbURL)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	DB.SetMaxOpenConns(10)
	DB.SetMaxIdleConns(5)
	DB.SetConnMaxLifetime(30 * time.Minute)

	if err := DB.Ping(); err != nil {
		return fmt.Errorf("failed to ping database: %w", err)
	}

	log.Println("Database connection established. Running migrations...")
	if err := runMigrations(dbURL); err != nil {
		return fmt.Errorf("migration failed: %w", err)
	}

	log.Println("Migrations completed successfully.")
	return nil
}

func runMigrations(dbURL string) error {
	sourceDriver, err := iofs.New(migrationsFS, "migrations")
	if err != nil {
		return err
	}

	// Use pgx driver for migrations
	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	driver, err := pgx.WithInstance(db, &pgx.Config{})
	if err != nil {
		return err
	}

	m, err := migrate.NewWithInstance("iofs", sourceDriver, "pgx", driver)
	if err != nil {
		return err
	}
	defer func() { _, _ = m.Close() }()

	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return err
	}

	return nil
}

// MarkNodeOffline sets a node's status to offline without touching the
// details reported by its last heartbeat.
func MarkNodeOffline(mac string) error {
	if DB == nil {
		return errors.New("database not initialized")
	}
	_, err := DB.Exec("UPDATE nodes SET status = 'offline' WHERE mac_address = $1", mac)
	return err
}

func hashToken(token string) string {
	h := sha256.New()
	h.Write([]byte(token))
	return hex.EncodeToString(h.Sum(nil))
}

var (
	// ErrAlreadyEnrolled is returned when a node identity is still claimed by
	// an earlier enrollment.
	ErrAlreadyEnrolled = errors.New("node is already enrolled")
	// ErrNonceUsed is returned when a registration nonce was already redeemed.
	ErrNonceUsed = errors.New("registration nonce already used")
)

// execer is satisfied by both *sql.DB and *sql.Tx.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// lockNode serializes enrollment, rotation and revocation for one node for
// the rest of tx. The advisory lock does not depend on any row existing, so
// it also orders requests that race to create the first rows of a node.
func lockNode(tx *sql.Tx, mac string) error {
	_, err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "rpatch-node:"+mac)
	return err
}

// withNodeLock runs fn in a transaction holding the node's advisory lock.
func withNodeLock(mac string, fn func(tx *sql.Tx) error) (err error) {
	tx, err := DB.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = lockNode(tx, mac); err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

var (
	memEnrollmentsMu sync.Mutex
	memEnrollments   = map[string]time.Time{}
)

// EnrollNode claims mac for a new enrollment, redeems the registration nonce
// and stores the node's first refresh token as one atomic step. The claim is
// a stable ownership record that outlives refresh token rotation: it is only
// released when it expires or an operator revokes it. Without a database the
// claims are tracked in memory.
func EnrollNode(mac, nonce string, nonceExpiresAt time.Time, refreshToken string, expiresAt time.Time) error {
	if DB == nil {
		memEnrollmentsMu.Lock()
		defer memEnrollmentsMu.Unlock()
		now := time.Now()
		for k, exp := range memEnrollments {
			if !now.Before(exp) {
				delete(memEnrollments, k)
			}
		}
		if _, ok := memEnrollments[mac]; ok {
			return ErrAlreadyEnrolled
		}
		fresh, err := ConsumeRegistrationNonce(nonce, nonceExpiresAt)
		if err != nil {
			return err
		}
		if !fresh {
			return ErrNonceUsed
		}
		memEnrollments[mac] = expiresAt
		return nil
	}
	return withNodeLock(mac, func(tx *sql.Tx) error {
		var enrolled bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM node_enrollments WHERE mac_address = $1 AND expires_at > CURRENT_TIMESTAMP)", mac).Scan(&enrolled); err != nil {
			return err
		}
		if enrolled {
			return ErrAlreadyEnrolled
		}
		fresh, err := consumeNonce(tx, nonce, nonceExpiresAt)
		if err != nil {
			return err
		}
		if !fresh {
			return ErrNonceUsed
		}
		if _, err := tx.Exec(`INSERT INTO node_enrollments (mac_address, enrolled_at, expires_at) VALUES ($1, CURRENT_TIMESTAMP, $2)
			ON CONFLICT (mac_address) DO UPDATE SET enrolled_at = EXCLUDED.enrolled_at, expires_at = EXCLUDED.expires_at`, mac, expiresAt); err != nil {
			return err
		}
		// refresh_tokens references nodes; the first heartbeat fills in the
		// placeholder hostname and the node details.
		if _, err := tx.Exec(`INSERT INTO nodes (hostname, mac_address, status) VALUES ($1, $1, 'enrolled')
			ON CONFLICT (mac_address) DO NOTHING`, mac); err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO refresh_tokens (mac_address, token_hash, expires_at) VALUES ($1, $2, $3)", mac, hashToken(refreshToken), expiresAt)
		return err
	})
}

// RotateRefreshToken redeems oldToken and stores newToken in its place. It
// reports false if oldToken was not stored: a correctly signed token that is
// no longer stored has already been rotated, so every refresh token of the
// node is revoked. Rotation and revocation hold the node lock, so a
// replacement issued by a concurrent request cannot survive the revocation.
func RotateRefreshToken(mac, oldToken, newToken string, expiresAt time.Time) (bool, error) {
	if DB == nil {
		return false, errors.New("database not initialized")
	}
	var rotated bool
	err := withNodeLock(mac, func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM refresh_tokens WHERE mac_address = $1 AND token_hash = $2 AND expires_at > CURRENT_TIMESTAMP", mac, hashToken(oldToken))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			_, err := tx.Exec("DELETE FROM refresh_tokens WHERE mac_address = $1", mac)
			return err
		}
		if _, err := tx.Exec("INSERT INTO refresh_tokens (mac_address, token_hash, expires_at) VALUES ($1, $2, $3)", mac, hashToken(newToken), expiresAt); err != nil {
			return err
		}
		// Keep the enrollment claimed for as long as the node holds a token.
		if _, err := tx.Exec(`INSERT INTO node_enrollments (mac_address, expires_at) VALUES ($1, $2)
			ON CONFLICT (mac_address) DO UPDATE SET expires_at = GREATEST(node_enrollments.expires_at, EXCLUDED.expires_at)`, mac, expiresAt); err != nil {
			return err
		}
		rotated = true
		return nil
	})
	return rotated, err
}

// RevokeEnrollment releases a node's enrollment claim and revokes all of its
// refresh tokens, allowing the node to enroll again with a new grant.
func RevokeEnrollment(mac string) error {
	if DB == nil {
		memEnrollmentsMu.Lock()
		defer memEnrollmentsMu.Unlock()
		delete(memEnrollments, mac)
		return nil
	}
	return withNodeLock(mac, func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM refresh_tokens WHERE mac_address = $1", mac); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM node_enrollments WHERE mac_address = $1", mac)
		return err
	})
}

// IsEnrolled reports whether mac holds a current, unexpired enrollment claim.
// Revocation deletes the claim, so this is the check that makes a revoked
// node's still-unexpired access token useless.
func IsEnrolled(mac string) (bool, error) {
	if DB == nil {
		memEnrollmentsMu.Lock()
		defer memEnrollmentsMu.Unlock()
		exp, ok := memEnrollments[mac]
		return ok && time.Now().Before(exp), nil
	}
	var enrolled bool
	err := DB.QueryRow("SELECT EXISTS(SELECT 1 FROM node_enrollments WHERE mac_address = $1 AND expires_at > CURRENT_TIMESTAMP)", mac).Scan(&enrolled)
	return enrolled, err
}

var (
	memNoncesMu sync.Mutex
	memNonces   = map[string]time.Time{}
)

// ConsumeRegistrationNonce marks a registration nonce as used. It returns
// false if the nonce was already redeemed. Without a database the nonces are
// tracked in memory.
func ConsumeRegistrationNonce(nonce string, expiresAt time.Time) (bool, error) {
	if DB == nil {
		hash := hashToken(nonce)
		memNoncesMu.Lock()
		defer memNoncesMu.Unlock()
		now := time.Now()
		for k, exp := range memNonces {
			if exp.Before(now) {
				delete(memNonces, k)
			}
		}
		if _, used := memNonces[hash]; used {
			return false, nil
		}
		memNonces[hash] = expiresAt
		return true, nil
	}
	return consumeNonce(DB, nonce, expiresAt)
}

func consumeNonce(ex execer, nonce string, expiresAt time.Time) (bool, error) {
	if _, err := ex.Exec("DELETE FROM registration_nonces WHERE expires_at < CURRENT_TIMESTAMP"); err != nil {
		return false, err
	}
	res, err := ex.Exec("INSERT INTO registration_nonces (nonce_hash, expires_at) VALUES ($1, $2) ON CONFLICT (nonce_hash) DO NOTHING", hashToken(nonce), expiresAt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
