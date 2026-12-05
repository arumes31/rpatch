package api

import (
	"compress/gzip"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/arumes31/rpatch/server/internal/proxy"
)

// AuthMiddleware protects admin endpoints. It accepts a Bearer token matching
// ADMIN_TOKEN (scripts) or an admin session cookie (browser UI). Cookie
// requests that change state must come from the same origin.
func AuthMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
			if os.Getenv("ADMIN_TOKEN") == "" {
				http.Error(w, "Unauthorized - Server Configuration Error", http.StatusUnauthorized)
				return
			}
			if !validAdminToken(strings.TrimPrefix(authHeader, "Bearer ")) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			// Scripts are limited per client IP; the UI (session cookie) is not.
			apiLimiter.Middleware(next)(w, r)
			return
		}
		if !hasAdminSession(r) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	}
}

// contentSecurityPolicy restricts where pages may load from and send data to.
// Inline scripts are still allowed because the embedded pages use inline
// event handlers; dynamic content must therefore never be inserted as HTML.
const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'"

// SecurityHeaders adds browser hardening headers to every response.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// RateLimiter is a fixed-window per-client-IP request limiter.
type RateLimiter struct {
	limit  int
	window time.Duration

	mu      sync.Mutex
	clients map[string]*rateWindow
}

type rateWindow struct {
	start time.Time
	count int
}

// apiLimiter limits requests authenticated by the admin Bearer token.
var apiLimiter = NewRateLimiter(120, time.Minute)

// NewRateLimiter allows limit requests per client IP within each window.
func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	return &RateLimiter{limit: limit, window: window, clients: make(map[string]*rateWindow)}
}

func (rl *RateLimiter) allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	// Drop expired windows so the map cannot grow without bound.
	if len(rl.clients) > 10000 {
		for k, v := range rl.clients {
			if now.Sub(v.start) >= rl.window {
				delete(rl.clients, k)
			}
		}
	}
	w, ok := rl.clients[ip]
	if !ok || now.Sub(w.start) >= rl.window {
		rl.clients[ip] = &rateWindow{start: now, count: 1}
		return true
	}
	if w.count >= rl.limit {
		return false
	}
	w.count++
	return true
}

// Middleware rejects requests above the limit with 429.
func (rl *RateLimiter) Middleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !rl.allow(clientIP(r)) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "Too many requests", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	}
}

// clientIP keys rate limits per client. Behind TRUSTED_PROXY every request
// arrives from the proxy, so the last X-Forwarded-For entry, which the proxy
// appended itself, is used there; earlier entries are client-supplied.
func clientIP(r *http.Request) string {
	if proxy.IsTrusted(r.RemoteAddr) {
		xff := r.Header.Get("X-Forwarded-For")
		if last := strings.TrimSpace(xff[strings.LastIndex(xff, ",")+1:]); last != "" {
			return last
		}
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// Gzip compresses responses for clients that accept gzip. The WebSocket
// upgrade and the agent downloads are passed through unchanged, as are
// responses that already have a Content-Encoding.
func Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" || strings.HasPrefix(r.URL.Path, "/download/") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodHead || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		defer func() {
			if gw.gz != nil {
				_ = gw.gz.Close()
			}
		}()
		next.ServeHTTP(gw, r)
	})
}

type gzipWriter struct {
	http.ResponseWriter
	gz      *gzip.Writer
	started bool
}

func (g *gzipWriter) WriteHeader(code int) {
	if g.started {
		return
	}
	g.started = true
	h := g.Header()
	// No body (204, 304) or a byte range of the uncompressed content (206).
	if h.Get("Content-Encoding") == "" && code != http.StatusNoContent && code != http.StatusNotModified && code != http.StatusPartialContent {
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		g.gz = gzip.NewWriter(g.ResponseWriter)
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipWriter) Write(b []byte) (int, error) {
	if !g.started {
		if g.Header().Get("Content-Type") == "" {
			g.Header().Set("Content-Type", http.DetectContentType(b)) // sniff the plain bytes, not the gzip stream
		}
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		return g.gz.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

// Flush sends what was compressed so far.
func (g *gzipWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (g *gzipWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }
