package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"time"

	"github.com/arumes31/rpatch/server/internal/auth"
	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/fleet"
)

// maxAuthBodyBytes caps login/refresh request bodies.
const maxAuthBodyBytes = 64 << 10

// validNodeID matches agent node IDs (UUIDs) and MAC addresses within the
// 50 characters that nodes.mac_address stores. The first character is
// alphanumeric so "." and ".." cannot become URL path segments.
var validNodeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,49}$`)

type LoginRequest struct {
	MAC       string `json:"mac"`
	Group     string `json:"group"`
	Timestamp string `json:"timestamp"`
	Nonce     string `json:"nonce"`
	Signature string `json:"signature"`
}

// RevokeRequest names the node by "id"; "mac" is the older name of the field.
type RevokeRequest struct {
	ID  string `json:"id"`
	MAC string `json:"mac"`
}

type RefreshRequest struct {
	MAC          string `json:"mac"`
	RefreshToken string `json:"refresh_token"`
}

func HandleAgentLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req LoginRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validNodeID.MatchString(req.MAC) {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Also rejects timestamps more than 5 minutes off, against replays.
	if !auth.ValidateRegistration(req.Group, req.Timestamp, req.Nonce, req.Signature) {
		http.Error(w, "Invalid registration signature", http.StatusUnauthorized)
		return
	}
	t, _ := time.Parse(time.RFC3339, req.Timestamp) // valid: checked above

	issuedAt := time.Now() // before signing: no new token may be older
	pair, err := auth.GenerateTokenPair(req.MAC)
	if err != nil {
		http.Error(w, "Failed to generate tokens", http.StatusInternalServerError)
		return
	}

	// Claim the node ID, redeem the nonce and store the refresh token as one
	// step. A node ID that is already enrolled is never handed out again, even
	// while its refresh token is being rotated; otherwise a registration grant
	// could take over an existing node. A reinstalled node must wait for the
	// old enrollment to expire or have it revoked by an operator.
	expiresAt := time.Now().Add(auth.RefreshTokenDuration)
	// The used nonce is kept past the install token lifetime: an install token
	// can fetch fresh grants with the same nonce until it expires.
	switch err := db.EnrollNode(req.MAC, req.Nonce, t.Add(auth.SetupTokenTTL+10*time.Minute), pair.RefreshToken, issuedAt, expiresAt); {
	case errors.Is(err, db.ErrAlreadyEnrolled):
		http.Error(w, "Node is already enrolled", http.StatusConflict)
		return
	case errors.Is(err, db.ErrNonceUsed):
		http.Error(w, "Registration signature already used", http.StatusUnauthorized)
		return
	case err != nil:
		log.Printf("Failed to enroll node: %v", err)
		http.Error(w, "Failed to record enrollment", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, pair) // #nosec G117 -- Authenticated login/refresh must return the token pair to its client.
}

func HandleAgentRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req RefreshRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Validate JWT signature, type and subject first
	claims, err := auth.ValidateRefreshToken(req.RefreshToken)
	if err != nil || claims == nil || (*claims)["sub"] != req.MAC {
		http.Error(w, "Invalid refresh token payload", http.StatusUnauthorized)
		return
	}

	// A token from before the current enrollment (revoked, then enrolled again) is
	// refused without treating it as theft: that would revoke the new enrollment.
	iat, err := claims.GetIssuedAt()
	if err != nil || iat == nil {
		http.Error(w, "Invalid refresh token payload", http.StatusUnauthorized)
		return
	}
	enrolled, err := db.IsEnrolled(req.MAC, iat.Time)
	if err != nil {
		log.Printf("Enrollment lookup failed: %v", err)
		http.Error(w, "Failed to rotate refresh token", http.StatusInternalServerError)
		return
	}
	if !enrolled {
		http.Error(w, "Invalid or expired refresh token", http.StatusUnauthorized)
		return
	}

	pair, err := auth.GenerateTokenPair(req.MAC)
	if err != nil {
		http.Error(w, "Failed to generate new tokens", http.StatusInternalServerError)
		return
	}

	// Token rotation: the old token is redeemed once, plus retries within a
	// 2-minute grace period (see RotateRefreshToken). A correctly signed,
	// unexpired refresh token that is no longer valid is treated as theft and
	// every refresh token of the node is revoked, including replacements
	// issued by concurrent requests.
	expiresAt := time.Now().Add(auth.RefreshTokenDuration)
	rotated, err := db.RotateRefreshToken(req.MAC, req.RefreshToken, pair.RefreshToken, expiresAt)
	if err != nil {
		log.Printf("Failed to rotate refresh token: %v", err)
		http.Error(w, "Failed to rotate refresh token", http.StatusInternalServerError)
		return
	}
	if !rotated {
		// Theft: drop a connection the thief may hold (the database already refuses its access tokens).
		fleet.Registry.Disconnect(req.MAC)
		http.Error(w, "Invalid or expired refresh token", http.StatusUnauthorized)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, pair) // #nosec G117 -- Authenticated login/refresh must return the token pair to its client.
}

// HandleRevokeEnrollment lets an operator release a node's enrollment and
// revoke its refresh tokens so a reinstalled node can enroll again.
func HandleRevokeEnrollment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req RevokeRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if req.ID != "" {
		req.MAC = req.ID
	}
	if !validNodeID.MatchString(req.MAC) {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	setAuditDetail(r, req.MAC)

	if err := db.RevokeEnrollment(req.MAC); err != nil {
		log.Printf("Failed to revoke enrollment: %v", err)
		http.Error(w, "Failed to revoke enrollment", http.StatusInternalServerError)
		return
	}
	// The access token of a connected node is still valid; drop its live
	// session too. Reconnects are refused because the enrollment is gone.
	fleet.Registry.Disconnect(req.MAC)
	w.WriteHeader(http.StatusNoContent)
}
