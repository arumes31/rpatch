package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/arumes31/rpatch/server/internal/auth"
)

func TestMain(m *testing.M) {
	auth.SetTestSecrets()
	os.Exit(m.Run())
}

func TestHandleSetupUnauthorized(t *testing.T) {
	t.Setenv("ADMIN_TOKEN", "testtoken")

	tests := []struct {
		name       string
		authHeader string
		wantCode   int
	}{
		{"No Auth Header", "", http.StatusUnauthorized},
		{"Wrong Token", "Bearer wrongtoken", http.StatusUnauthorized},
		{"Malformed Header", "WrongPrefix testtoken", http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", "/api/v1/setup", nil)
			if tt.authHeader != "" {
				req.Header.Set("Authorization", tt.authHeader)
			}

			rr := httptest.NewRecorder()
			handler := AuthMiddleware(HandleSetup)
			handler.ServeHTTP(rr, req)

			if rr.Code != tt.wantCode {
				t.Errorf("expected status %v, got %v", tt.wantCode, rr.Code)
			}
		})
	}
}

func TestAuthMiddlewareNoAdminTokenSet(t *testing.T) {
	t.Setenv("ADMIN_TOKEN", "")

	req, _ := http.NewRequest("GET", "/api/v1/setup", nil)
	req.Header.Set("Authorization", "Bearer anything")

	rr := httptest.NewRecorder()
	handler := AuthMiddleware(HandleSetup)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("expected status %v when ADMIN_TOKEN is not set, got %v", http.StatusUnauthorized, rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "Server Configuration Error") {
		t.Errorf("expected error message to mention configuration error, got %s", rr.Body.String())
	}
}

func TestEscapeBash(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"no single quotes", "hello", "hello"},
		{"single quote", "it's", "it'\\''s"},
		{"multiple quotes", "it's a test's", "it'\\''s a test'\\''s"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := escapeBash(tt.input)
			if result != tt.expected {
				t.Errorf("escapeBash(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestIsValidGroupName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		valid bool
	}{
		{"simple", "production", true},
		{"with dots", "web.prod.01", true},
		{"with dashes", "web-prod-01", true},
		{"with underscores", "web_prod_01", true},
		{"with space", "prod web", false},
		{"with semicolon", "prod; echo", false},
		{"with quote", "prod' injection", false},
		{"with backtick", "prod` injection", false},
		{"with dollar", "prod$ injection", false},
		{"empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isValidGroupName(tt.input)
			if result != tt.valid {
				t.Errorf("isValidGroupName(%q) = %v, want %v", tt.input, result, tt.valid)
			}
		})
	}
}
