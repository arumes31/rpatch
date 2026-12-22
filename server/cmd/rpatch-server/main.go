package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the runtime image has no zoneinfo; the window uses Europe/Vienna

	"github.com/arumes31/rpatch/server/internal/api"
	"github.com/arumes31/rpatch/server/internal/auth"
	"github.com/arumes31/rpatch/server/internal/cmdsign"
	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/fleet"
	"github.com/arumes31/rpatch/server/internal/patching"
	"github.com/arumes31/rpatch/server/internal/webhooks"
	"github.com/arumes31/rpatch/server/internal/websocket"
	"github.com/arumes31/rpatch/server/static"
)

// Version is the release (commit) this server and its agent binaries were
// built from: -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	patching.AgentVersion = Version
	log.Println("Starting rpatch Server (Control Plane)...")
	auth.InitSecrets()
	if err := cmdsign.Init(); err != nil {
		log.Fatalf("Invalid command signing key: %v", err)
	}
	if cmdsign.Enabled() {
		log.Println("Agent commands will be signed (COMMAND_SIGNING_KEY).")
	} else {
		log.Println("WARNING: COMMAND_SIGNING_KEY is not set; agent commands are sent unsigned.")
	}

	dbURL := os.Getenv("DB_URL")
	if dbURL == "" {
		log.Fatal("DB_URL is not set; rpatch needs its PostgreSQL database")
	}
	log.Printf("Connecting to DB...")
	if err := db.Init(dbURL); err != nil {
		log.Fatalf("DB Init failed: %v", err)
	}
	importNotifications()
	schedCtx, stopScheduler := context.WithCancel(context.Background())
	patching.Default.Start(schedCtx)
	log.Println("Patch scheduler started.")

	mux := newMux()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	if os.Getenv("BASE_URL") == "" {
		log.Println("WARNING: BASE_URL is not set; setup URLs are derived from the request Host header. Set BASE_URL in production.")
	}

	// WebSocket connections are hijacked, which clears these deadlines; the
	// WebSocket handler manages its own read deadline.
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           api.SecurityHeaders(api.Gzip(mux)),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	// Agents require a TLS-authenticated controller. Terminate TLS here or in
	// a reverse proxy in front of the server.
	certFile, keyFile := os.Getenv("TLS_CERT_FILE"), os.Getenv("TLS_KEY_FILE")
	if (certFile == "") != (keyFile == "") {
		log.Fatal("TLS_CERT_FILE and TLS_KEY_FILE must be set together")
	}
	if certFile != "" {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	go func() {
		log.Printf("Server listening on port %q (TLS: %t)", port, certFile != "") // #nosec G706 -- %q escapes control characters.
		var err error
		if certFile != "" {
			err = srv.ListenAndServeTLS(certFile, keyFile)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server failed: %v", err)
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down server gracefully...")
	// Stop accepting new HTTP requests and upgrades first so draining sees a fixed set.
	httpCtx, httpCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := srv.Shutdown(httpCtx); err != nil {
		log.Printf("Server forced to shutdown: %v", err)
	}
	httpCancel()

	stopScheduler()
	fleet.Registry.CloseAll()

	drainCtx, drainCancel := context.WithTimeout(context.Background(), 10*time.Second)
	select {
	case <-patching.Default.Done():
	case <-drainCtx.Done():
	}
	websocket.WaitHandlers(drainCtx)
	drainCancel()
	_ = db.DB.Close()
	log.Println("Server stopped")
}

// importNotifications stores the notification targets of the environment
// (SLACK_WEBHOOK_URL, SMTP_HOST, ...) once, for installations from before
// the Notifications page. Without them notifications stay off.
func importNotifications() {
	_, saved, err := db.GetNotifications()
	if err != nil {
		log.Printf("Reading notification settings failed: %v", err)
		return
	}
	n, found := webhooks.FromEnv()
	if saved || !found {
		return
	}
	if err := db.SaveNotifications(n); err != nil {
		log.Printf("Importing notification settings from the environment failed: %v", err)
		return
	}
	log.Println("Notification settings imported from the environment; change them on the Notifications page.")
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	if db.DB != nil {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := db.DB.PingContext(ctx); err != nil {
			http.Error(w, "Database unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func servePage(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := static.FS.ReadFile(name)
		if err != nil {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
	}
}

// assetHandler serves the embedded assets with an ETag (a hash of the
// content, computed once) and Cache-Control: no-cache, so browsers revalidate
// and get 304 Not Modified until a new build changes the file.
func assetHandler() http.Handler {
	// Not in Go's built-in table; minimal images have no /etc/mime.types.
	_ = mime.AddExtensionType(".woff2", "font/woff2")
	etags := map[string]string{}
	_ = fs.WalkDir(static.FS, "assets", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := static.FS.ReadFile(name)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		etags["/"+name] = `"` + hex.EncodeToString(sum[:16]) + `"`
		return nil
	})
	files := http.FileServer(http.FS(static.FS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/favicon.png" {
			path = "/assets/img/logo.png"
		}
		tag, ok := etags[path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", tag) // http.ServeContent answers If-None-Match with 304
		w.Header().Set("Cache-Control", "no-cache")
		if path != r.URL.Path {
			r = r.Clone(r.Context())
			r.URL.Path = path
		}
		files.ServeHTTP(w, r)
	})
}

// newMux registers every route; admin routes are wrapped in their auth checks.
func newMux() *http.ServeMux {
	mux := http.NewServeMux()

	// Health check
	mux.HandleFunc("GET /health", handleHealth)

	// Pages reference /assets/... and /favicon.png at the root.
	assets := assetHandler()
	mux.Handle("GET /assets/", assets)
	mux.Handle("GET /favicon.png", assets)

	// Dashboard UI
	mux.HandleFunc("GET /{$}", api.RequireAdminPage(servePage("index.html")))
	mux.HandleFunc("GET /login", servePage("login.html"))
	mux.HandleFunc("GET /download/{file}", api.HandleAgentDownload)
	mux.HandleFunc("GET /setup", api.RequireAdminPage(api.ServeSetupUI))

	// API v1
	mux.HandleFunc("GET /api/v1/nodes", api.AuthMiddleware(api.HandleNodes))
	mux.HandleFunc("GET /api/v1/stats", api.AuthMiddleware(api.HandleStats))
	mux.HandleFunc("GET /api/v1/overview", api.AuthMiddleware(api.HandleOverview))
	mux.HandleFunc("GET /api/v1/setup", api.HandleSetupRoute)
	mux.HandleFunc("POST /api/v1/setup/token", api.AuthMiddleware(api.HandleSetupToken))
	mux.HandleFunc("POST /api/v1/nodes/revoke", api.AuthMiddleware(api.HandleRevokeEnrollment))
	mux.HandleFunc("POST /api/v1/nodes/{id}/action", api.AuthMiddleware(api.HandleNodeAction))
	mux.HandleFunc("PUT /api/v1/nodes/{id}/policy", api.AuthMiddleware(api.HandleNodePolicy))
	mux.HandleFunc("DELETE /api/v1/nodes/{id}", api.AuthMiddleware(api.HandleDeleteNode))
	mux.HandleFunc("PUT /api/v1/nodes/{id}/containers/{name}", api.AuthMiddleware(api.HandleContainerExclusion))
	mux.HandleFunc("POST /api/v1/nodes/{id}/containers/{name}/update", api.AuthMiddleware(api.HandleContainerUpdate))
	mux.HandleFunc("GET /api/v1/jobs", api.AuthMiddleware(api.HandleJobs))
	mux.HandleFunc("GET /api/v1/jobs/{id}", api.AuthMiddleware(api.HandleJob))
	mux.HandleFunc("GET /api/v1/notifications", api.AuthMiddleware(api.HandleNotifications))
	mux.HandleFunc("PUT /api/v1/notifications", api.AuthMiddleware(api.HandleNotifications))
	mux.HandleFunc("POST /api/v1/notifications/test", api.AuthMiddleware(api.HandleNotificationTest))
	mux.HandleFunc("GET /api/v1/schedules", api.AuthMiddleware(api.HandleSchedules))
	mux.HandleFunc("POST /api/v1/schedules", api.AuthMiddleware(api.HandleSchedules))
	mux.HandleFunc("PUT /api/v1/schedules/{id}", api.AuthMiddleware(api.HandleSchedule))
	mux.HandleFunc("DELETE /api/v1/schedules/{id}", api.AuthMiddleware(api.HandleSchedule))
	mux.HandleFunc("PUT /api/v1/schedules/{id}/order", api.AuthMiddleware(api.HandleScheduleOrder))
	mux.HandleFunc("GET /api/v1/containers/settings", api.AuthMiddleware(api.HandleContainerSettings))
	mux.HandleFunc("PUT /api/v1/containers/settings", api.AuthMiddleware(api.HandleContainerSettings))
	mux.HandleFunc("GET /api/v1/window", api.AuthMiddleware(api.HandleWindowStatus))
	mux.HandleFunc("POST /api/v1/window/run", api.AuthMiddleware(api.HandleWindowRun))
	mux.HandleFunc("DELETE /api/v1/window/queue/{n}", api.AuthMiddleware(api.HandleWindowCancel))
	mux.HandleFunc("POST /api/v1/window/pause", api.AuthMiddleware(api.HandleWindowPause))
	mux.HandleFunc("GET /api/v1/daily-check", api.AuthMiddleware(api.HandleDailyCheck))
	mux.HandleFunc("PUT /api/v1/daily-check", api.AuthMiddleware(api.HandleDailyCheck))
	mux.HandleFunc("GET /api/v1/audit", api.AuthMiddleware(api.HandleAudit))
	mux.HandleFunc("GET /api/v1/config/export", api.AuthMiddleware(api.HandleConfigExport))
	mux.HandleFunc("POST /api/v1/config/import", api.AuthMiddleware(api.HandleConfigImport))
	mux.HandleFunc("GET /api/v1/agents/update", api.AuthMiddleware(api.HandleAgentUpdate))
	mux.HandleFunc("POST /api/v1/agents/update", api.AuthMiddleware(api.HandleAgentUpdate))

	// Agent Auth (rate limited per client IP; separate budgets so fleet
	// reconnect refreshes behind NAT never starve new enrollments).
	authLoginLimiter := api.NewRateLimiter(30, time.Minute)
	authRefreshLimiter := api.NewRateLimiter(300, time.Minute)
	mux.HandleFunc("POST /api/v1/auth/login", authLoginLimiter.Middleware(api.HandleAgentLogin))
	mux.HandleFunc("POST /api/v1/auth/refresh", authRefreshLimiter.Middleware(api.HandleAgentRefresh))

	// Admin UI session
	adminLimiter := api.NewRateLimiter(5, time.Minute)
	mux.HandleFunc("POST /api/v1/admin/login", adminLimiter.Middleware(api.HandleAdminLogin))
	mux.HandleFunc("POST /api/v1/admin/logout", api.HandleAdminLogout)

	// WebSocket
	mux.HandleFunc("/ws", websocket.HandleWebSocket)
	return mux
}
