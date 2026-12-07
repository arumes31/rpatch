package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arumes31/rpatch/server/internal/auth"
	"github.com/arumes31/rpatch/server/internal/db"
)

func captureAudit(t *testing.T) *[]db.AuditEntry {
	t.Helper()
	var got []db.AuditEntry
	old := addAudit
	t.Cleanup(func() { addAudit = old })
	addAudit = func(e db.AuditEntry) error { got = append(got, e); return errors.New("database down") }
	return &got
}

func TestAuditRecordsAdminRequests(t *testing.T) {
	auth.SetTestSecrets()
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	got := captureAudit(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/nodes/{id}/action", AuthMiddleware(func(w http.ResponseWriter, r *http.Request) {
		setAuditDetail(r, "reboot")
		w.WriteHeader(http.StatusConflict)
	}))
	mux.HandleFunc("GET /api/v1/nodes", AuthMiddleware(okHandler))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/n1/action", strings.NewReader(`{"action":"reboot"}`))
	req.Header.Set("Authorization", "Bearer secret-admin")
	req.RemoteAddr = "192.0.2.7:1234"
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("a failing audit write must not change the answer: %d", rr.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	req.Header.Set("Authorization", "Bearer secret-admin")
	mux.ServeHTTP(httptest.NewRecorder(), req)

	want := db.AuditEntry{Actor: "api", IP: "192.0.2.7", Action: "node action", Target: "n1", Detail: "reboot, 409"}
	if len(*got) != 1 || (*got)[0] != want {
		t.Fatalf("audit %+v, want only %+v", *got, want)
	}

	// Sign-in failures are recorded without the token.
	*got = nil
	req = httptest.NewRequest(http.MethodPost, "http://rpatch.test/api/v1/admin/login", strings.NewReader(`{"token":"guess"}`))
	req.Header.Set("Origin", "http://rpatch.test")
	HandleAdminLogin(httptest.NewRecorder(), req)
	loginCookie(t)
	if len(*got) != 2 || (*got)[0].Action != "sign-in failed" || (*got)[1].Action != "sign-in" || strings.Contains(fmtEntries(*got), "guess") {
		t.Fatalf("sign-in audit %+v", *got)
	}
}

func fmtEntries(e []db.AuditEntry) string {
	b, _ := json.Marshal(e)
	return string(b)
}

func TestHandleAudit(t *testing.T) {
	old := listAudit
	t.Cleanup(func() { listAudit = old })
	var gotLimit int
	var gotBefore int64
	listAudit = func(limit int, before int64) ([]db.AuditEntry, error) {
		gotLimit, gotBefore = limit, before
		return []db.AuditEntry{{ID: 5, Action: "sign-in"}}, nil
	}
	rr := httptest.NewRecorder()
	HandleAudit(rr, httptest.NewRequest(http.MethodGet, "/api/v1/audit?limit=9999&before=42", nil))
	if rr.Code != http.StatusOK || gotLimit != 100 || gotBefore != 42 || !strings.Contains(rr.Body.String(), "sign-in") {
		t.Fatalf("%d limit=%d before=%d %s", rr.Code, gotLimit, gotBefore, rr.Body)
	}
	listAudit = func(int, int64) ([]db.AuditEntry, error) { return nil, errors.New("down") }
	rr = httptest.NewRecorder()
	HandleAudit(rr, httptest.NewRequest(http.MethodGet, "/api/v1/audit", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("error: %d", rr.Code)
	}
}
