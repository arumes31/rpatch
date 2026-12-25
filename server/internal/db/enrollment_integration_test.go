//go:build integration

package db

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// The TestMigrations prefix keeps this in the CI integration run.
func TestMigrationsEnrollmentLifecycle(t *testing.T) {
	useMigrated(t)

	// Agents identify with a UUID and have no nodes row before enrolling.
	const mac = "5f0c2a9e-4b7d-4e61-9a43-0d8e6f1b2c3d"
	expires := time.Now().Add(time.Hour)
	nonceExpires := time.Now().Add(10 * time.Minute)
	countTokens := func() int {
		t.Helper()
		var n int
		if err := DB.QueryRow(`SELECT count(*) FROM refresh_tokens WHERE mac_address = $1`, mac).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Concurrent enrollments with distinct fresh grants: exactly one claims
	// the node.
	const workers = 8
	var wg sync.WaitGroup
	enrolled := make(chan string, workers)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token := fmt.Sprintf("token-%d", i)
			switch err := EnrollNode(mac, fmt.Sprintf("race-nonce-%d", i), nonceExpires, token, time.Now(), expires); {
			case err == nil:
				enrolled <- token
			case !errors.Is(err, ErrAlreadyEnrolled):
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(enrolled)
	var winners []string
	for token := range enrolled {
		winners = append(winners, token)
	}
	if len(winners) != 1 {
		t.Fatalf("%d concurrent enrollments succeeded, want 1", len(winners))
	}
	if n := countTokens(); n != 1 {
		t.Fatalf("%d refresh tokens after enrollment, want 1", n)
	}
	// The first heartbeat replaces the placeholder.
	if _, err := UpdateHeartbeat(mac, "host-1", "linux", "6.1", "6.1.0", "boot", "v1", false, nil, nil); err != nil {
		t.Fatal(err)
	}
	var hostname string
	if err := DB.QueryRow(`SELECT hostname FROM nodes WHERE mac_address = $1`, mac).Scan(&hostname); err != nil || hostname != "host-1" {
		t.Fatalf("node after heartbeat: hostname=%q err=%v", hostname, err)
	}
	// Normalize the winner's token for the rest of the test.
	if _, err := DB.Exec(`UPDATE refresh_tokens SET token_hash = $2 WHERE mac_address = $1`, mac, hashToken("token-1")); err != nil {
		t.Fatal(err)
	}
	if err := EnrollNode(mac, "nonce-2", nonceExpires, "intruder", time.Now(), expires); !errors.Is(err, ErrAlreadyEnrolled) {
		t.Fatalf("second enrollment: %v", err)
	}

	// Ownership survives while the node holds no refresh token at all.
	if _, err := DB.Exec(`DELETE FROM refresh_tokens WHERE mac_address = $1`, mac); err != nil {
		t.Fatal(err)
	}
	if err := EnrollNode(mac, "nonce-3", nonceExpires, "intruder", time.Now(), expires); !errors.Is(err, ErrAlreadyEnrolled) {
		t.Fatalf("enrollment without stored tokens: %v", err)
	}
	if _, err := DB.Exec(`INSERT INTO refresh_tokens (mac_address, token_hash, expires_at) VALUES ($1, $2, $3)`, mac, hashToken("token-1"), expires); err != nil {
		t.Fatal(err)
	}

	// Concurrent redemptions of one token within the grace period (an agent
	// retrying after a lost response): each gets a pair that replaces the
	// previous successor, so exactly one unredeemed token is left.
	results := make(chan bool, workers)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := RotateRefreshToken(mac, "token-1", fmt.Sprintf("replacement-%d", i), expires)
			if err != nil {
				t.Error(err)
			}
			results <- ok
		}()
	}
	wg.Wait()
	close(results)
	rotated := 0
	for ok := range results {
		if ok {
			rotated++
		}
	}
	if rotated != workers {
		t.Fatalf("%d of %d retries within the grace period succeeded", rotated, workers)
	}
	var live int
	if err := DB.QueryRow(`SELECT count(*) FROM refresh_tokens WHERE mac_address = $1 AND rotated_at IS NULL`, mac).Scan(&live); err != nil || live != 1 {
		t.Fatalf("%d unredeemed tokens after retries, want 1 (%v)", live, err)
	}

	// Reuse after the grace period is theft: every token of the node is revoked.
	if _, err := DB.Exec(`UPDATE refresh_tokens SET rotated_at = CURRENT_TIMESTAMP - interval '3 minutes' WHERE mac_address = $1 AND rotated_at IS NOT NULL`, mac); err != nil {
		t.Fatal(err)
	}
	issued := time.Now().Truncate(time.Second) // an access token's iat before the reuse
	if ok, err := RotateRefreshToken(mac, "token-1", "late", expires); err != nil || ok {
		t.Fatalf("reuse after the grace period = %v, %v", ok, err)
	}
	if n := countTokens(); n != 0 {
		t.Fatalf("%d refresh tokens survived reuse revocation", n)
	}
	if ok, err := IsEnrolled(mac, issued); err != nil || ok {
		t.Fatalf("access token issued before the reuse still accepted: %v %v", ok, err)
	}
	if err := EnrollNode(mac, "nonce-4", nonceExpires, "intruder", time.Now(), expires); !errors.Is(err, ErrAlreadyEnrolled) {
		t.Fatalf("enrollment after reuse revocation: %v", err)
	}

	if err := RevokeEnrollment(mac); err != nil {
		t.Fatal(err)
	}
	reissued := time.Now()
	if err := EnrollNode(mac, "nonce-5", nonceExpires, "token-2", reissued, expires); err != nil {
		t.Fatalf("re-enrollment after operator revocation: %v", err)
	}
	// Tokens from before the revocation stay useless, the new ones work.
	if ok, err := IsEnrolled(mac, reissued.Truncate(time.Second).Add(-time.Second)); err != nil || ok {
		t.Fatalf("token of the revoked enrollment accepted after re-enrollment: %v %v", ok, err)
	}
	if ok, err := IsEnrolled(mac, reissued.Truncate(time.Second)); err != nil || !ok {
		t.Fatalf("token of the new enrollment refused: %v %v", ok, err)
	}
	if ok, err := RotateRefreshToken(mac, "token-2", "token-3", expires); err != nil || !ok {
		t.Fatalf("rotation after re-enrollment = %v, %v", ok, err)
	}
	// The redeemed token-2 is kept for the grace period.
	if n := countTokens(); n != 2 {
		t.Fatalf("%d refresh tokens after rotation, want 2", n)
	}
	// A lost response: the agent retries with token-2 and gets a fresh pair.
	if ok, err := RotateRefreshToken(mac, "token-2", "token-4", expires); err != nil || !ok {
		t.Fatalf("retry within the grace period = %v, %v", ok, err)
	}
	if ok, err := RotateRefreshToken(mac, "token-3", "token-5", expires); err != nil || ok {
		t.Fatalf("replaced successor still valid = %v, %v", ok, err)
	}
}
