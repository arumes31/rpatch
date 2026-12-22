package api

import (
	"context"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/arumes31/rpatch/server/internal/db"
)

// Test seams.
var (
	addAudit  = db.AddAudit
	listAudit = db.ListAudit
)

// auditActions names the state-changing admin routes in the audit log. The
// request body is never recorded: it can hold the SMTP password or webhook
// URLs.
var auditActions = map[string]string{
	"POST /api/v1/nodes/{id}/action":                   "node action",
	"PUT /api/v1/nodes/{id}/policy":                    "node policy changed",
	"DELETE /api/v1/nodes/{id}":                        "host deleted",
	"PUT /api/v1/nodes/{id}/containers/{name}":         "container exclusion changed",
	"POST /api/v1/nodes/{id}/containers/{name}/update": "container update started",
	"POST /api/v1/nodes/revoke":                        "enrollment revoked",
	"POST /api/v1/setup/token":                         "install token created",
	"PUT /api/v1/notifications":                        "notification settings changed",
	"POST /api/v1/notifications/test":                  "test notification sent",
	"POST /api/v1/schedules":                           "schedule created",
	"PUT /api/v1/schedules/{id}":                       "schedule changed",
	"DELETE /api/v1/schedules/{id}":                    "schedule deleted",
	"PUT /api/v1/schedules/{id}/order":                 "patch order changed",
	"PUT /api/v1/containers/settings":                  "container options changed",
	"PUT /api/v1/daily-check":                          "daily check changed",
	"POST /api/v1/window/run":                          "window run requested",
	"DELETE /api/v1/window/queue/{n}":                  "queued window cancelled",
	"POST /api/v1/window/pause":                        "window pause changed",
	"POST /api/v1/agents/update":                       "agent update started",
	"POST /api/v1/config/import":                       "configuration imported",
}

type auditKey struct{}

// setAuditDetail adds a short detail to the request's audit entry. Only
// values the handler validated against a fixed list may be passed.
func setAuditDetail(r *http.Request, detail string) {
	if p, ok := r.Context().Value(auditKey{}).(*string); ok {
		*p = detail
	}
}

// statusRecorder remembers the status code a handler answered with.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// audit records a state-changing request after next answered it, with the
// response status. GET and HEAD are not recorded.
func audit(actor string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next(w, r)
			return
		}
		detail := new(string)
		rec := &statusRecorder{ResponseWriter: w}
		next(rec, r.WithContext(context.WithValue(r.Context(), auditKey{}, detail)))
		pattern := r.Pattern
		if pattern == "" {
			pattern = r.URL.Path
		}
		if !strings.Contains(pattern, " ") {
			pattern = r.Method + " " + pattern
		}
		action := auditActions[pattern]
		if action == "" {
			action = pattern
		}
		target := r.PathValue("id")
		if target == "" {
			target = r.PathValue("n")
		}
		if target == "" && pattern == "POST /api/v1/window/run" {
			target = r.URL.Query().Get("schedule")
		}
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		d := strconv.Itoa(status)
		if *detail != "" {
			d = *detail + ", " + d
		}
		recordAudit(r, actor, action, target, d)
	}
}

// recordAudit writes an entry; a failure is logged and never fails the request.
func recordAudit(r *http.Request, actor, action, target, detail string) {
	if err := addAudit(db.AuditEntry{Actor: actor, IP: clientIP(r), Action: action, Target: target, Detail: detail}); err != nil {
		log.Printf("Writing the audit log failed: %v", err)
	}
}

// HandleAudit lists audit entries, newest first: ?limit= (1-500, default
// 100) and ?before=<id> for the next page.
func HandleAudit(w http.ResponseWriter, r *http.Request) {
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 || limit > 500 {
		limit = 100
	}
	before, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	if err != nil || before < 0 {
		before = 0
	}
	entries, err := listAudit(limit, before)
	if err != nil {
		log.Printf("Listing the audit log failed: %v", err)
		http.Error(w, "Failed to list the audit log", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}
