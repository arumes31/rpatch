package api

import (
	"compress/gzip"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRateLimiter(t *testing.T) {
	limiter := NewRateLimiter(2, time.Minute)
	handler := limiter.Middleware(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for i, want := range []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "192.0.2.10:5555"
		rr := httptest.NewRecorder()
		handler(rr, req)
		if rr.Code != want {
			t.Fatalf("request %d: status=%d want %d", i, rr.Code, want)
		}
	}
	// Other clients have their own budget.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	req.RemoteAddr = "192.0.2.11:5555"
	rr := httptest.NewRecorder()
	handler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("independent client limited: %d", rr.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	handler := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	csp := rr.Header().Get("Content-Security-Policy")
	for _, directive := range []string{"default-src 'self'", "connect-src 'self'", "object-src 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, directive) {
			t.Errorf("CSP %q missing %q", csp, directive)
		}
	}
	if !strings.Contains(csp, "script-src 'self';") {
		t.Errorf("CSP %q allows inline scripts", csp)
	}
	if rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing nosniff")
	}
	if rr.Header().Get("Strict-Transport-Security") != "" {
		t.Error("HSTS over plain http")
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.TLS = &tls.ConnectionState{}
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if !strings.HasPrefix(rr.Header().Get("Strict-Transport-Security"), "max-age=") {
		t.Error("missing HSTS over https")
	}
}

func TestBearerRequestsRateLimited(t *testing.T) {
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	old, oldBad := apiLimiter, badTokenLimiter
	apiLimiter, badTokenLimiter = NewRateLimiter(1, time.Minute), NewRateLimiter(2, time.Minute)
	t.Cleanup(func() { apiLimiter, badTokenLimiter = old, oldBad })
	audit := captureAudit(t)
	h := AuthMiddleware(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	do := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
		req.RemoteAddr = "192.0.2.20:1234"
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		h(rr, req)
		return rr
	}
	if rr := do("wrong"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", rr.Code)
	}
	if rr := do("secret-admin"); rr.Code != http.StatusOK {
		t.Fatalf("first request (a rejected token must not count): %d", rr.Code)
	}
	if rr := do("secret-admin"); rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("over the limit: %d %q", rr.Code, rr.Header().Get("Retry-After"))
	}
	// Second wrong token fills the limit: after it even the right token is refused.
	if rr := do("wrong"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("second bad token: %d", rr.Code)
	}
	apiLimiter = NewRateLimiter(100, time.Minute)
	for _, token := range []string{"wrong", "secret-admin"} {
		if rr := do(token); rr.Code != http.StatusTooManyRequests {
			t.Fatalf("%q after too many bad tokens: %d", token, rr.Code)
		}
	}
	if a := *audit; len(a) != 2 || a[0].Action != "sign-in failed" || a[1].Action != "sign-in failed" {
		t.Fatalf("want one audit entry per rejected token, got %+v", a)
	}
}

func TestGzip(t *testing.T) {
	body := strings.Repeat("hello rpatch ", 100)
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pre" {
			w.Header().Set("Content-Encoding", "br")
		}
		w.Header().Set("ETag", `"abc"`)
		_, _ = io.WriteString(w, body)
		w.(http.Flusher).Flush()
	}))
	get := func(path, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept-Encoding", accept)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	rr := get("/api/v1/nodes", "gzip, deflate")
	if rr.Header().Get("Content-Encoding") != "gzip" || rr.Header().Get("Vary") != "Accept-Encoding" || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("headers: %v", rr.Header())
	}
	zr, err := gzip.NewReader(rr.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(zr); string(got) != body {
		t.Fatalf("body: %q", got)
	}
	if e := rr.Header().Get("ETag"); e != `W/"abc"` {
		t.Errorf("gzip response keeps a strong ETag: %s", e)
	}
	if rr := get("/api/v1/nodes", "gzip;q=0.5"); rr.Header().Get("Content-Encoding") != "gzip" {
		t.Error("gzip;q=0.5 was not compressed")
	}
	for _, tc := range []struct{ path, accept string }{{"/api/v1/nodes", ""}, {"/ws", "gzip"}, {"/download/rpatch-agent", "gzip"}, {"/pre", "gzip"},
		{"/api/v1/nodes", "gzip;q=0"}, {"/api/v1/nodes", "deflate, gzip; q=0.0"}} {
		rr := get(tc.path, tc.accept)
		if rr.Header().Get("Content-Encoding") == "gzip" || rr.Body.String() != body || rr.Header().Get("ETag") != `"abc"` {
			t.Errorf("%s (Accept-Encoding %q) was compressed", tc.path, tc.accept)
		}
	}
}
