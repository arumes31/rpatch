package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arumes31/rpatch/server/internal/api"
	"github.com/arumes31/rpatch/server/internal/auth"
)

// TestRoutes checks that pages and assets are served and that every admin
// route rejects unauthenticated requests.
func TestRoutes(t *testing.T) {
	auth.SetTestSecrets()
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	mux := newMux()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/health", http.StatusOK},
		{"GET", "/login", http.StatusOK},
		{"GET", "/assets/css/app.css", http.StatusOK},
		{"GET", "/favicon.png", http.StatusOK},
		{"GET", "/", http.StatusFound},
		{"GET", "/setup", http.StatusFound},
		{"GET", "/nope", http.StatusNotFound},
		{"GET", "/download/agent.manifest", http.StatusNotFound},
		{"GET", "/api/v1/nodes", http.StatusUnauthorized},
		{"GET", "/api/v1/stats", http.StatusUnauthorized},
		{"GET", "/api/v1/overview", http.StatusUnauthorized},
		{"GET", "/api/v1/setup", http.StatusUnauthorized},
		{"POST", "/api/v1/setup/token", http.StatusUnauthorized},
		{"POST", "/api/v1/nodes/revoke", http.StatusUnauthorized},
		{"POST", "/api/v1/nodes/n1/action", http.StatusUnauthorized},
		{"PUT", "/api/v1/nodes/n1/policy", http.StatusUnauthorized},
		{"DELETE", "/api/v1/nodes/n1", http.StatusUnauthorized},
		{"PUT", "/api/v1/nodes/n1/containers/web", http.StatusUnauthorized},
		{"POST", "/api/v1/nodes/n1/containers/web/update", http.StatusUnauthorized},
		{"GET", "/api/v1/jobs", http.StatusUnauthorized},
		{"GET", "/api/v1/jobs/j1", http.StatusUnauthorized},
		{"GET", "/api/v1/notifications", http.StatusUnauthorized},
		{"PUT", "/api/v1/notifications", http.StatusUnauthorized},
		{"POST", "/api/v1/notifications/test", http.StatusUnauthorized},
		{"GET", "/api/v1/schedules", http.StatusUnauthorized},
		{"POST", "/api/v1/schedules", http.StatusUnauthorized},
		{"PUT", "/api/v1/schedules/1", http.StatusUnauthorized},
		{"DELETE", "/api/v1/schedules/2", http.StatusUnauthorized},
		{"PUT", "/api/v1/schedules/1/order", http.StatusUnauthorized},
		{"GET", "/api/v1/containers/settings", http.StatusUnauthorized},
		{"PUT", "/api/v1/containers/settings", http.StatusUnauthorized},
		{"GET", "/api/v1/window", http.StatusUnauthorized},
		{"POST", "/api/v1/window/run", http.StatusUnauthorized},
		{"DELETE", "/api/v1/window/queue/0", http.StatusUnauthorized},
		{"POST", "/api/v1/window/pause", http.StatusUnauthorized},
		{"GET", "/api/v1/daily-check", http.StatusUnauthorized},
		{"PUT", "/api/v1/daily-check", http.StatusUnauthorized},
		{"GET", "/api/v1/audit", http.StatusUnauthorized},
		{"GET", "/api/v1/config/export", http.StatusUnauthorized},
		{"POST", "/api/v1/config/import", http.StatusUnauthorized},
		{"GET", "/api/v1/agents/update", http.StatusUnauthorized},
		{"POST", "/api/v1/agents/update", http.StatusUnauthorized},
		{"GET", "/ws", http.StatusUnauthorized},
		{"POST", "/api/v1/nodes", http.StatusMethodNotAllowed},
		{"GET", "/assets/", http.StatusNotFound},
		{"GET", "/assets/js/", http.StatusNotFound},
	} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, nil))
		if rr.Code != tc.want {
			t.Errorf("%s %s: got %d want %d", tc.method, tc.path, rr.Code, tc.want)
		}
	}
}

// Assets carry a content ETag and revalidate; a matching If-None-Match gets 304.
func TestAssetETag(t *testing.T) {
	mux := newMux()
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/assets/css/app.css", nil))
	tag := rr.Header().Get("ETag")
	if rr.Code != http.StatusOK || len(tag) != 34 || rr.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("first request: %d ETag=%q Cache-Control=%q", rr.Code, tag, rr.Header().Get("Cache-Control"))
	}
	req := httptest.NewRequest("GET", "/assets/css/app.css", nil)
	req.Header.Set("If-None-Match", tag)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotModified {
		t.Fatalf("revalidation: %d", rr.Code)
	}
	// A gzip response carries the weak form, which revalidates too.
	req = httptest.NewRequest("GET", "/assets/css/app.css", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rr = httptest.NewRecorder()
	api.Gzip(mux).ServeHTTP(rr, req)
	if weak := rr.Header().Get("ETag"); weak != "W/"+tag {
		t.Fatalf("gzip ETag %q", weak)
	}
	req = httptest.NewRequest("GET", "/assets/css/app.css", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("If-None-Match", "W/"+tag)
	rr = httptest.NewRecorder()
	api.Gzip(mux).ServeHTTP(rr, req)
	if rr.Code != http.StatusNotModified {
		t.Fatalf("weak revalidation: %d", rr.Code)
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/favicon.png", nil))
	if other := rr.Header().Get("ETag"); other == "" || other == tag {
		t.Fatalf("favicon ETag %q (css %q)", other, tag)
	}
}

// Module scripts must be served as JavaScript, or browsers refuse to run them.
func TestAssetContentTypes(t *testing.T) {
	mux := newMux()
	for path, want := range map[string]string{
		"/assets/js/main.js":                     "text/javascript",
		"/assets/js/theme.js":                    "text/javascript",
		"/assets/fonts/jetbrains-mono-400.woff2": "font/woff2",
	} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if got := rr.Header().Get("Content-Type"); rr.Code != http.StatusOK || !strings.HasPrefix(got, want) {
			t.Errorf("%s: %d %q, want %q", path, rr.Code, got, want)
		}
	}
}
