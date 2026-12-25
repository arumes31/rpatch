package db

import (
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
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
	if DB == nil {
		return errNoDB
	}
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

// EnrollNode claims mac for a new enrollment, redeems the registration nonce
// and stores the node's first refresh token as one atomic step. The claim is
// a stable ownership record that outlives refresh token rotation: it is only
// released when it expires or an operator revokes it. issuedAt is the time just
// before the node's new tokens were signed: IsEnrolled refuses all older ones.
func EnrollNode(mac, nonce string, nonceExpiresAt time.Time, refreshToken string, issuedAt, expiresAt time.Time) error {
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
		// The iat claim has whole seconds and must be later than the cutoff.
		cutoff := issuedAt.Truncate(time.Second).Add(-time.Millisecond)
		if _, err := tx.Exec(`INSERT INTO node_enrollments (mac_address, enrolled_at, expires_at, tokens_valid_after) VALUES ($1, CURRENT_TIMESTAMP, $2, $3)
			ON CONFLICT (mac_address) DO UPDATE SET enrolled_at = EXCLUDED.enrolled_at, expires_at = EXCLUDED.expires_at, tokens_valid_after = EXCLUDED.tokens_valid_after`, mac, expiresAt, cutoff); err != nil {
			return err
		}
		// refresh_tokens references nodes; the first heartbeat fills in the
		// placeholder hostname and the node details.
		if _, err := tx.Exec(`INSERT INTO nodes (hostname, mac_address) VALUES ($1, $1)
			ON CONFLICT (mac_address) DO NOTHING`, mac); err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO refresh_tokens (mac_address, token_hash, expires_at) VALUES ($1, $2, $3)", mac, hashToken(refreshToken), expiresAt)
		return err
	})
}

// RotateRefreshToken redeems oldToken and stores newToken in its place. A
// redeemed token stays redeemable for 2 minutes, while its successor is
// unused: an agent that lost the response, or could not save the new pair,
// retries with the old token and gets a fresh pair that replaces the
// successor. Otherwise it reports false: a correctly signed token that is no
// longer valid has already been rotated, so every refresh token of the node
// is revoked. Rotation and revocation hold the node lock, so a replacement
// issued by a concurrent request cannot survive the revocation.
func RotateRefreshToken(mac, oldToken, newToken string, expiresAt time.Time) (bool, error) {
	affected := func(res sql.Result, err error) (int64, error) {
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	oldHash, newHash := hashToken(oldToken), hashToken(newToken)
	var rotated bool
	err := withNodeLock(mac, func(tx *sql.Tx) error {
		// Expired tokens and redeemed tokens past the grace period are useless.
		// clock_timestamp(): CURRENT_TIMESTAMP is the transaction start, before the lock wait.
		if _, err := tx.Exec(`DELETE FROM refresh_tokens WHERE mac_address = $1
			AND (expires_at <= clock_timestamp() OR rotated_at <= clock_timestamp() - interval '2 minutes')`, mac); err != nil {
			return err
		}
		n, err := affected(tx.Exec(`UPDATE refresh_tokens SET rotated_at = clock_timestamp(), replaced_by = $3
			WHERE mac_address = $1 AND token_hash = $2 AND rotated_at IS NULL`, mac, oldHash, newHash))
		if err != nil {
			return err
		}
		if n == 0 {
			// A retry within the grace period replaces the unused successor.
			n, err = affected(tx.Exec(`DELETE FROM refresh_tokens s USING refresh_tokens o
				WHERE o.mac_address = $1 AND o.token_hash = $2 AND o.rotated_at IS NOT NULL
				AND s.mac_address = $1 AND s.token_hash = o.replaced_by AND s.rotated_at IS NULL`, mac, oldHash))
			if err != nil {
				return err
			}
			if n == 0 {
				if _, err := tx.Exec("DELETE FROM refresh_tokens WHERE mac_address = $1", mac); err != nil {
					return err
				}
				// The thief may also hold an access token: IsEnrolled refuses those issued until now.
				_, err := tx.Exec("UPDATE node_enrollments SET tokens_valid_after = clock_timestamp() WHERE mac_address = $1", mac)
				return err
			}
			if _, err := tx.Exec("UPDATE refresh_tokens SET replaced_by = $3 WHERE mac_address = $1 AND token_hash = $2", mac, oldHash, newHash); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("INSERT INTO refresh_tokens (mac_address, token_hash, expires_at) VALUES ($1, $2, $3)", mac, newHash, expiresAt); err != nil {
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
	return withNodeLock(mac, func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM refresh_tokens WHERE mac_address = $1", mac); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM node_enrollments WHERE mac_address = $1", mac)
		return err
	})
}

// IsEnrolled reports whether mac holds a current, unexpired enrollment claim
// and a token issued at issuedAt is still valid for it. Revocation deletes the
// claim and refresh token theft sets tokens_valid_after, so this is the check
// that makes a revoked node's still-unexpired access token useless.
func IsEnrolled(mac string, issuedAt time.Time) (bool, error) {
	if DB == nil {
		return false, errNoDB
	}
	var enrolled bool
	err := DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM node_enrollments WHERE mac_address = $1 AND expires_at > CURRENT_TIMESTAMP
		AND (tokens_valid_after IS NULL OR tokens_valid_after < $2))`, mac, issuedAt).Scan(&enrolled)
	return enrolled, err
}

// consumeNonce marks a registration nonce as used. It returns false if the
// nonce was already redeemed.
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
