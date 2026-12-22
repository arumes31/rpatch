package api

import (
	"compress/gzip"
	"net"
	"net/http"
	"os"
	"strconv"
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
		w.Header().Set("Cache-Control", "no-store") // admin data must not land in shared or browser caches
		if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
			if os.Getenv("ADMIN_TOKEN") == "" {
				http.Error(w, "Unauthorized - Server Configuration Error", http.StatusUnauthorized)
				return
			}
			// Reserve a failure slot atomically so concurrent wrong-token
			// bursts cannot exceed the limit; a valid token refunds it.
			ip := clientIP(r)
			if !badTokenLimiter.allow(ip) {
				tooManyRequests(w)
				return
			}
			if !validAdminToken(strings.TrimPrefix(authHeader, "Bearer ")) {
				recordAudit(r, "api", "sign-in failed", "", "")
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			badTokenLimiter.refund(ip)
			// Scripts are limited per client IP; the UI (session cookie) is not.
			apiLimiter.Middleware(audit("api", next))(w, r)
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
		audit("ui", next)(w, r)
	}
}

// contentSecurityPolicy restricts where pages may load from and send data to.
// Scripts load only from files served by rpatch (no inline scripts or
// event handler attributes); inline style attributes are still allowed.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'"

// SecurityHeaders adds browser hardening headers to every response.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if proxy.Scheme(r) == "https" {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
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

// badTokenLimiter counts rejected Bearer tokens per client IP.
var badTokenLimiter = NewRateLimiter(10, time.Minute)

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
		// A flood from more addresses than this within one window: start over
		// rather than grow; such an attacker gains little from fresh counters.
		if len(rl.clients) > 100000 {
			clear(rl.clients)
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

// refund gives back one reserved slot within the active window.
func (rl *RateLimiter) refund(ip string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if w, ok := rl.clients[ip]; ok && time.Since(w.start) < rl.window && w.count > 0 {
		w.count--
	}
}

func tooManyRequests(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	http.Error(w, "Too many requests", http.StatusTooManyRequests)
}

// Middleware rejects requests above the limit with 429.
func (rl *RateLimiter) Middleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !rl.allow(clientIP(r)) {
			tooManyRequests(w)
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
		if last := proxy.LastForwarded(r.Header.Values("X-Forwarded-For")); last != "" {
			return last
		}
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

var gzipPool = sync.Pool{
	New: func() any { return gzip.NewWriter(nil) },
}

// Gzip compresses responses for clients that accept gzip. The WebSocket
// upgrade, agent downloads, and already-compressed assets pass through.
func Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/ws" || strings.HasPrefix(p, "/download/") || strings.HasSuffix(p, ".png") || strings.HasSuffix(p, ".woff2") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodHead || !acceptsGzip(r.Header.Get("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		defer func() {
			if gw.gz != nil {
				_ = gw.gz.Close()
				gzipPool.Put(gw.gz)
			}
		}()
		next.ServeHTTP(gw, r)
	})
}

// acceptsGzip reports whether an Accept-Encoding header lists gzip with a
// quality above 0 ("gzip;q=0" refuses it).
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		q, ok := strings.CutPrefix(strings.ToLower(strings.ReplaceAll(params, " ", "")), "q=")
		if !ok {
			return true
		}
		f, err := strconv.ParseFloat(q, 64)
		return err == nil && f > 0
	}
	return false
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
	ct := h.Get("Content-Type")
	// No body (204, 304), byte range (206), or already-compressed media.
	if h.Get("Content-Encoding") == "" && code != http.StatusNoContent && code != http.StatusNotModified && code != http.StatusPartialContent &&
		!strings.HasPrefix(ct, "image/") && !strings.HasPrefix(ct, "font/") {
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		// Other bytes than the identity response: a strong ETag would claim
		// they are the same. If-None-Match compares weakly, so 304s still work.
		if e := h.Get("ETag"); strings.HasPrefix(e, `"`) {
			h.Set("ETag", "W/"+e)
		}
		gz, _ := gzipPool.Get().(*gzip.Writer)
		gz.Reset(g.ResponseWriter)
		g.gz = gz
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
