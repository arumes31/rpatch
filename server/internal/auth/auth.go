package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var (
	registrationSecret []byte
	jwtSecret          []byte
)

const (
	AccessTokenDuration  = time.Hour * 1
	RefreshTokenDuration = time.Hour * 24 * 7

	// TokenAudience is the "aud" claim carried by every agent token.
	TokenAudience = "rpatch-agent"
	// TokenTypeAccess and TokenTypeRefresh are the values of the "typ" claim.
	// Validators enforce them so a refresh token cannot be used as an access
	// token (and vice versa).
	TokenTypeAccess  = "access"
	TokenTypeRefresh = "refresh"
)

type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// InitSecrets loads secrets from environment variables. In production, the
// server main function calls this and panics if either variable is empty.
// During testing, SetTestSecrets can be used instead.
func InitSecrets() {
	registrationSecret = []byte(os.Getenv("REGISTRATION_SECRET"))
	jwtSecret = []byte(os.Getenv("JWT_SECRET"))
	if len(registrationSecret) == 0 || len(jwtSecret) == 0 {
		panic("REGISTRATION_SECRET and JWT_SECRET must be set")
	}
}

// SetTestSecrets sets dummy secrets for unit tests.
func SetTestSecrets() {
	registrationSecret = []byte("test-registration-secret")
	jwtSecret = []byte("test-jwt-secret-that-is-long-enough")
}

func init() {
	// Auto-initialize from env vars if set; otherwise defer to explicit
	// InitSecrets (production) or SetTestSecrets (tests).
	if os.Getenv("REGISTRATION_SECRET") != "" && os.Getenv("JWT_SECRET") != "" {
		registrationSecret = []byte(os.Getenv("REGISTRATION_SECRET"))
		jwtSecret = []byte(os.Getenv("JWT_SECRET"))
	}
}

// GenerateRegistrationSignature signs the registration material. The nonce is
// generated server-side per setup script and can only be redeemed once (see
// db.ConsumeRegistrationNonce), so a leaked script cannot be replayed to mint
// tokens for arbitrary node IDs.
func GenerateRegistrationSignature(group, timestamp, nonce string) string {
	h := hmac.New(sha256.New, registrationSecret)
	_, _ = fmt.Fprintf(h, "%s:%s:%s", group, timestamp, nonce) // hash.Hash.Write never returns an error.
	return hex.EncodeToString(h.Sum(nil))
}

// SetupTokenTTL is how long an install command from the Add host page works.
const SetupTokenTTL = time.Hour

// NewSetupToken returns a one-time install token "<unix expiry>.<nonce>.<sig>"
// for group. Its nonce becomes the enrollment nonce, so a token enrolls
// exactly one agent and the host never needs the admin token.
func NewSetupToken(group string, now time.Time) string {
	exp := strconv.FormatInt(now.Add(SetupTokenTTL).Unix(), 10)
	nonce := NewRegistrationNonce()
	return exp + "." + nonce + "." + setupSignature(group, exp, nonce)
}

func setupSignature(group, exp, nonce string) string {
	h := hmac.New(sha256.New, registrationSecret)
	_, _ = fmt.Fprintf(h, "setup|%s|%s|%s", group, exp, nonce) // hash.Hash.Write never returns an error.
	return hex.EncodeToString(h.Sum(nil))
}

// ValidateSetupToken returns the token's nonce when it is unexpired and was
// issued for group.
func ValidateSetupToken(group, token string, now time.Time) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[1] == "" {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	sigOK := hmac.Equal([]byte(parts[2]), []byte(setupSignature(group, parts[0], parts[1])))
	if err != nil || !sigOK || now.Unix() > exp {
		return "", false
	}
	return parts[1], true
}

// NewRegistrationNonce returns a random single-use registration nonce.
func NewRegistrationNonce() string {
	return randomHex(16)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error.
	return hex.EncodeToString(b)
}

func signAgentToken(macAddr, tokenType string, lifetime time.Duration) (string, error) {
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": macAddr,
		"aud": TokenAudience,
		"typ": tokenType,
		"jti": randomHex(16),
		"iat": now.Unix(),
		"exp": now.Add(lifetime).Unix(),
	})
	return token.SignedString(jwtSecret)
}

func GenerateAgentJWT(macAddr string) (string, error) {
	return signAgentToken(macAddr, TokenTypeAccess, AccessTokenDuration)
}

func GenerateTokenPair(macAddr string) (*TokenPair, error) {
	accessToken, err := GenerateAgentJWT(macAddr)
	if err != nil {
		return nil, err
	}

	refreshStr, err := signAgentToken(macAddr, TokenTypeRefresh, RefreshTokenDuration)
	if err != nil {
		return nil, err
	}

	return &TokenPair{
		AccessToken:  accessToken,
		RefreshToken: refreshStr,
	}, nil
}

func ValidateToken(tokenStr string) (*jwt.MapClaims, error) {
	token, err := jwt.Parse(tokenStr, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return jwtSecret, nil
	})

	if err != nil {
		return nil, err
	}

	if claims, ok := token.Claims.(jwt.MapClaims); ok && token.Valid {
		return &claims, nil
	}

	return nil, errors.New("invalid token")
}

// ValidateAccessToken validates an agent access token: signature, expiry,
// audience and token type.
func ValidateAccessToken(tokenStr string) (*jwt.MapClaims, error) {
	claims, err := ValidateToken(tokenStr)
	if err != nil {
		return nil, err
	}
	if (*claims)["typ"] != TokenTypeAccess || !hasAudience(*claims) {
		return nil, errors.New("not an access token")
	}
	return claims, nil
}

// ValidateRefreshToken validates an agent refresh token. Tokens issued before
// the typ/aud claims were introduced carry neither claim; they are still
// accepted here because refresh tokens are additionally checked against the
// hashed copy stored in the database, which only ever holds refresh tokens.
func ValidateRefreshToken(tokenStr string) (*jwt.MapClaims, error) {
	claims, err := ValidateToken(tokenStr)
	if err != nil {
		return nil, err
	}
	typ, hasType := (*claims)["typ"]
	if hasType && (typ != TokenTypeRefresh || !hasAudience(*claims)) {
		return nil, errors.New("not a refresh token")
	}
	return claims, nil
}

func hasAudience(claims jwt.MapClaims) bool {
	aud, err := claims.GetAudience()
	if err != nil {
		return false
	}
	for _, a := range aud {
		if a == TokenAudience {
			return true
		}
	}
	return false
}

func ValidateRegistration(group, timestamp, nonce, signature string) bool {
	// Always perform both checks to avoid timing leaks
	t, err := time.Parse(time.RFC3339, timestamp)
	timestampValid := err == nil && time.Since(t) <= 10*time.Minute && time.Until(t) <= 5*time.Minute

	expected := GenerateRegistrationSignature(group, timestamp, nonce)
	signatureValid := hmac.Equal([]byte(signature), []byte(expected))

	return timestampValid && signatureValid && nonce != ""
}

const (
	// AdminAudience and TokenTypeAdmin mark browser sessions of the admin UI.
	// The explicit typ makes ValidateRefreshToken reject them (it only accepts
	// tokens without typ for legacy refresh tokens).
	AdminAudience        = "rpatch-admin"
	TokenTypeAdmin       = "admin"
	AdminSessionDuration = 12 * time.Hour
)

// NewAdminSession returns a signed admin session token.
func NewAdminSession() (string, error) {
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "admin",
		"aud": AdminAudience,
		"typ": TokenTypeAdmin,
		"jti": randomHex(16),
		"iat": now.Unix(),
		"exp": now.Add(AdminSessionDuration).Unix(),
	})
	return token.SignedString(jwtSecret)
}

// ValidAdminSession reports whether tokenStr is an unexpired admin session.
func ValidAdminSession(tokenStr string) bool {
	claims, err := ValidateToken(tokenStr)
	if err != nil || (*claims)["typ"] != TokenTypeAdmin {
		return false
	}
	aud, err := claims.GetAudience()
	return err == nil && len(aud) == 1 && aud[0] == AdminAudience
}
