package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arumes31/rpatch/server/internal/auth"
	"github.com/arumes31/rpatch/server/internal/db"
)

func okHandler(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

func loginCookie(t *testing.T) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://rpatch.test/api/v1/admin/login", strings.NewReader(`{"token":"secret-admin"}`))
	req.Header.Set("Origin", "http://rpatch.test")
	rr := httptest.NewRecorder()
	HandleAdminLogin(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("login: got %d", rr.Code)
	}
	for _, c := range rr.Result().Cookies() {
		if c.Name == SessionCookie {
			if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
				t.Fatalf("cookie flags: %+v", c)
			}
			return c
		}
	}
	t.Fatal("no session cookie")
	return nil
}

func TestAdminLogin(t *testing.T) {
	auth.SetTestSecrets()
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	loginCookie(t)

	for name, tc := range map[string]struct{ body, origin string }{
		"wrong token":  {`{"token":"nope"}`, "http://rpatch.test"},
		"cross origin": {`{"token":"secret-admin"}`, "http://evil.test"},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://rpatch.test/api/v1/admin/login", strings.NewReader(tc.body))
		req.Header.Set("Origin", tc.origin)
		rr := httptest.NewRecorder()
		HandleAdminLogin(rr, req)
		if rr.Code == http.StatusNoContent || len(rr.Result().Cookies()) != 0 {
			t.Errorf("%s: got %d", name, rr.Code)
		}
	}

	t.Setenv("ADMIN_TOKEN", "")
	req := httptest.NewRequest(http.MethodPost, "http://rpatch.test/api/v1/admin/login", strings.NewReader(`{"token":""}`))
	rr := httptest.NewRecorder()
	HandleAdminLogin(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("empty ADMIN_TOKEN must never log in, got %d", rr.Code)
	}
}

func TestAuthMiddlewareSession(t *testing.T) {
	auth.SetTestSecrets()
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	cookie := loginCookie(t)
	agentToken, _ := auth.GenerateAgentJWT("aa:bb")

	cases := []struct {
		name   string
		method string
		cookie *http.Cookie
		origin string
		want   int
	}{
		{"session GET", http.MethodGet, cookie, "", http.StatusOK},
		{"session POST same origin", http.MethodPost, cookie, "http://rpatch.test", http.StatusOK},
		{"session POST cross origin", http.MethodPost, cookie, "http://evil.test", http.StatusForbidden},
		{"no session", http.MethodGet, nil, "", http.StatusUnauthorized},
		{"agent token as cookie", http.MethodGet, &http.Cookie{Name: SessionCookie, Value: agentToken}, "", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, "http://rpatch.test/api/v1/nodes", nil)
		if tc.cookie != nil {
			req.AddCookie(tc.cookie)
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rr := httptest.NewRecorder()
		AuthMiddleware(okHandler)(rr, req)
		if rr.Code != tc.want {
			t.Errorf("%s: got %d want %d", tc.name, rr.Code, tc.want)
		}
	}
}

func TestAdminSessionEnds(t *testing.T) {
	auth.SetTestSecrets()
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	get := func(c *http.Cookie) int {
		req := httptest.NewRequest(http.MethodGet, "http://rpatch.test/api/v1/nodes", nil)
		req.AddCookie(c)
		rr := httptest.NewRecorder()
		AuthMiddleware(okHandler)(rr, req)
		return rr.Code
	}
	cookie := loginCookie(t)
	t.Setenv("ADMIN_TOKEN", "rotated-admin")
	if got := get(cookie); got != http.StatusUnauthorized {
		t.Errorf("session after ADMIN_TOKEN change: got %d", got)
	}
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	if got := get(cookie); got != http.StatusOK {
		t.Fatalf("session before logout: got %d", got)
	}
	req := httptest.NewRequest(http.MethodPost, "http://rpatch.test/api/v1/admin/logout", nil)
	req.Header.Set("Origin", "http://rpatch.test")
	req.AddCookie(cookie)
	HandleAdminLogout(httptest.NewRecorder(), req)
	if got := get(cookie); got != http.StatusUnauthorized {
		t.Errorf("copied cookie after logout: got %d", got)
	}
}

func TestAdminSessionIsNotAnAgentToken(t *testing.T) {
	auth.SetTestSecrets()
	s, err := auth.NewAdminSession("secret-admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := auth.ValidateAccessToken(s); err == nil {
		t.Error("admin session accepted as agent access token")
	}
	if _, err := auth.ValidateRefreshToken(s); err == nil {
		t.Error("admin session accepted as agent refresh token")
	}
}

func TestRequireAdminPage(t *testing.T) {
	auth.SetTestSecrets()
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	rr := httptest.NewRecorder()
	RequireAdminPage(okHandler)(rr, httptest.NewRequest(http.MethodGet, "http://rpatch.test/", nil))
	if rr.Code != http.StatusFound || rr.Header().Get("Location") != "/login" {
		t.Errorf("no session: got %d %q", rr.Code, rr.Header().Get("Location"))
	}
	req := httptest.NewRequest(http.MethodGet, "http://rpatch.test/", nil)
	req.AddCookie(loginCookie(t))
	rr = httptest.NewRecorder()
	RequireAdminPage(okHandler)(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("with session: got %d", rr.Code)
	}
}

func TestAdminLoginRateLimit(t *testing.T) {
	auth.SetTestSecrets()
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	t.Setenv("TRUSTED_PROXY", "10.0.0.1")
	h := NewRateLimiter(5, time.Minute).Middleware(HandleAdminLogin)
	try := func(fwd string) int {
		req := httptest.NewRequest(http.MethodPost, "http://rpatch.test/api/v1/admin/login", strings.NewReader(`{"token":"x"}`))
		req.RemoteAddr = "10.0.0.1:5555"
		req.Header.Set("X-Forwarded-For", fwd)
		req.Header.Set("Origin", "http://rpatch.test")
		rr := httptest.NewRecorder()
		h(rr, req)
		return rr.Code
	}
	for i := 0; i < 5; i++ {
		if c := try("1.1.1.1"); c != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d", i+1, c)
		}
	}
	if c := try("9.9.9.9, 1.1.1.1"); c != http.StatusTooManyRequests {
		t.Errorf("a spoofed first entry must not dodge the limit, got %d, want 429", c)
	}
	if c := try("2.2.2.2"); c != http.StatusUnauthorized {
		t.Errorf("another client behind the proxy must not be limited, got %d", c)
	}
}

func TestSessionRequiresAdminToken(t *testing.T) {
	auth.SetTestSecrets()
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	cookie := loginCookie(t)
	t.Setenv("ADMIN_TOKEN", "")
	req := httptest.NewRequest(http.MethodGet, "http://rpatch.test/api/v1/nodes", nil)
	req.AddCookie(cookie)
	rr := httptest.NewRecorder()
	AuthMiddleware(okHandler)(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("session accepted while ADMIN_TOKEN is unset: %d", rr.Code)
	}
}

func TestLogoutRequiresSameOrigin(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://rpatch.test/api/v1/admin/logout", nil)
	req.Header.Set("Origin", "http://evil.test")
	rr := httptest.NewRecorder()
	HandleAdminLogout(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Errorf("cross-origin logout: %d", rr.Code)
	}
}

func TestSameOriginAndSecurityHardening(t *testing.T) {
	auth.SetTestSecrets()
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	t.Setenv("TRUSTED_PROXY", "10.0.0.1")
	cookie := loginCookie(t)

	for _, tc := range []struct {
		name, origin, fetchSite, proto, remote string
		want                                   int
	}{
		{"scheme mismatch", "https://rpatch.test", "", "http", "10.0.0.1:1234", http.StatusForbidden},
		{"fetch-site same-site", "http://rpatch.test", "same-site", "", "192.0.2.2:1234", http.StatusForbidden},
		{"fetch-site cross-site", "", "cross-site", "", "192.0.2.2:1234", http.StatusForbidden},
		{"fetch-site same-origin", "http://rpatch.test", "same-origin", "", "192.0.2.2:1234", http.StatusOK},
		{"uppercase scheme and host", "HTTP://RPATCH.TEST", "same-origin", "", "192.0.2.2:1234", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://rpatch.test/api/v1/nodes", nil)
			req.AddCookie(cookie)
			req.RemoteAddr = tc.remote
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			if tc.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			rr := httptest.NewRecorder()
			AuthMiddleware(okHandler)(rr, req)
			if rr.Code != tc.want {
				t.Fatalf("got %d want %d", rr.Code, tc.want)
			}
		})
	}

	t.Run("RequireAdminPage sets no-store", func(t *testing.T) {
		rr := httptest.NewRecorder()
		RequireAdminPage(okHandler)(rr, httptest.NewRequest(http.MethodGet, "http://rpatch.test/", nil))
		if got := rr.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("unauth Cache-Control=%q want no-store", got)
		}
		req := httptest.NewRequest(http.MethodGet, "http://rpatch.test/", nil)
		req.AddCookie(cookie)
		rr = httptest.NewRecorder()
		RequireAdminPage(okHandler)(rr, req)
		if got := rr.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("auth Cache-Control=%q want no-store", got)
		}
	})

	t.Run("multi-header X-Forwarded-For uses rightmost", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://rpatch.test/", nil)
		req.RemoteAddr = "10.0.0.1:5555"
		req.Header.Add("X-Forwarded-For", "9.9.9.9")
		req.Header.Add("X-Forwarded-For", "1.2.3.4, 5.6.7.8")
		if got := clientIP(req); got != "5.6.7.8" {
			t.Fatalf("clientIP()=%q want 5.6.7.8", got)
		}
	})

	t.Run("sessionless logout does not revoke non-admin JWT", func(t *testing.T) {
		agentTok, err := auth.GenerateAgentJWT("node-1")
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://rpatch.test/api/v1/admin/logout", nil)
		req.Header.Set("Origin", "http://rpatch.test")
		req.AddCookie(&http.Cookie{Name: SessionCookie, Value: agentTok})
		rr := httptest.NewRecorder()
		HandleAdminLogout(rr, req)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("logout code=%d", rr.Code)
		}
		if _, err := auth.ValidateAccessToken(agentTok); err != nil {
			t.Fatalf("agent token invalidated: %v", err)
		}
	})

	t.Run("badTokenLimiter reserves, refunds, and audits failures", func(t *testing.T) {
		oldAudit := addAudit
		t.Cleanup(func() { addAudit = oldAudit })
		var actions []string
		addAudit = func(e db.AuditEntry) error {
			actions = append(actions, e.Action)
			return nil
		}
		oldLimiter := badTokenLimiter
		badTokenLimiter = NewRateLimiter(2, time.Minute)
		t.Cleanup(func() { badTokenLimiter = oldLimiter })

		call := func(tok string) int {
			req := httptest.NewRequest(http.MethodGet, "http://rpatch.test/api/v1/nodes", nil)
			req.RemoteAddr = "203.0.113.9:1234"
			req.Header.Set("Authorization", "Bearer "+tok)
			rr := httptest.NewRecorder()
			AuthMiddleware(okHandler)(rr, req)
			return rr.Code
		}
		if c := call("secret-admin"); c != http.StatusOK {
			t.Fatalf("valid token: %d", c)
		}
		if c := call("secret-admin"); c != http.StatusOK {
			t.Fatalf("second valid token refunded? got %d", c)
		}
		if c := call("bad1"); c != http.StatusUnauthorized {
			t.Fatalf("bad1: %d", c)
		}
		if c := call("bad2"); c != http.StatusUnauthorized {
			t.Fatalf("bad2: %d", c)
		}
		if c := call("secret-admin"); c != http.StatusTooManyRequests {
			t.Fatalf("after limit exhausted: %d want 429", c)
		}
		if len(actions) != 2 || actions[0] != "sign-in failed" || actions[1] != "sign-in failed" {
			t.Fatalf("audit actions=%v", actions)
		}
	})
}
