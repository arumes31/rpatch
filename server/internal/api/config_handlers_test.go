package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arumes31/rpatch/server/internal/db"
)

func TestConfigImport(t *testing.T) {
	oldImport, oldExport, oldGet := importConfig, exportConfig, getNotifications
	t.Cleanup(func() { importConfig, exportConfig, getNotifications = oldImport, oldExport, oldGet })
	getNotifications = func() (db.Notifications, bool, error) {
		return db.Notifications{SlackURL: "https://hooks.example.com/secret", SMTPPass: "pw"}, true, nil
	}
	var got *db.Config
	importConfig = func(c db.Config) (int, error) { got = &c; return 1, nil }
	sch := `{"name":"Default","kind":"hosts","window_start":"22:00","window_end":"23:00","timezone":"UTC","enabled":true},
		{"name":"Ring 2","kind":"hosts","window_start":"23:00","window_end":"23:30","timezone":"UTC","after":"Default"},
		{"name":"Boxes","kind":"containers","window_start":"01:00","window_end":"02:00","timezone":"UTC"}`
	// A version 1 file of an older server has cleanup instead of keep_images.
	rest := `"containers":{"stop_timeout":300,"cleanup":false},"daily_check":{"enabled":true,"time":"12:00"},"notifications":{"enabled":true,"slack_url":"https://evil.example.com/x"}`
	body := func(version, schedules, hosts string) string {
		return `{"version":` + version + `,"schedules":[` + schedules + `],"hosts":[` + hosts + `],` + rest + `}`
	}
	do := func(b string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		HandleConfigImport(rr, httptest.NewRequest(http.MethodPost, "/api/v1/config/import", strings.NewReader(b)))
		return rr
	}
	host := `{"id":"n1","schedule":"Ring 2","slot":10,"container_mode":"schedule","container_schedule":"Boxes"}`
	if rr := do(body("1", sch, host)); rr.Code != http.StatusOK || got == nil {
		t.Fatalf("valid import: %d %s", rr.Code, rr.Body)
	}
	if got.Containers.KeepImages != 5 || got.Containers.Cleanup != nil {
		t.Fatalf("legacy cleanup=false must become keep 5: %+v", got.Containers)
	}
	if got.Notifications.SlackURL != "https://hooks.example.com/secret" || got.Notifications.SMTPPass != "" || !got.Notifications.Enabled {
		t.Fatalf("SMTP pass must be cleared when host/user changed: %+v", got.Notifications)
	}
	// Preserve SMTPPass when host and user match stored settings.
	getNotifications = func() (db.Notifications, bool, error) {
		return db.Notifications{SlackURL: "https://hooks.example.com/secret", SMTPHost: "mail.example.test", SMTPUser: "u", SMTPPass: "pw"}, true, nil
	}
	keepSMTP := strings.Replace(body("1", sch, `{"id":"n1","display_name":"   ","schedule":"Default","container_mode":"after_host"}`),
		`"slack_url":"https://evil.example.com/x"`,
		`"smtp_host":"mail.example.test","smtp_user":"u","mail_from":"a@example.test","mail_to":"b@example.test"`, 1)
	if rr := do(keepSMTP); rr.Code != http.StatusOK || got.Notifications.SMTPPass != "pw" || got.Hosts[0].DisplayName != "" {
		t.Fatalf("matching smtp/whitespace display name: %d %+v %+v", rr.Code, got.Notifications, got.Hosts)
	}
	for name, b := range map[string]string{
		"version":        body("2", sch, ""),
		"bad time":       body("1", `{"name":"X","kind":"hosts","window_start":"25:00","window_end":"23:00","timezone":"UTC"}`, ""),
		"bad timezone":   body("1", `{"name":"X","kind":"hosts","window_start":"22:00","window_end":"23:00","timezone":"Mars/Base"}`, ""),
		"bad kind":       body("1", `{"name":"X","kind":"vms","window_start":"22:00","window_end":"23:00","timezone":"UTC"}`, ""),
		"cycle":          body("1", `{"name":"A","kind":"hosts","window_start":"22:00","window_end":"23:00","timezone":"UTC","after":"B"},{"name":"B","kind":"hosts","window_start":"22:00","window_end":"23:00","timezone":"UTC","after":"A"}`, ""),
		"unknown sched":  body("1", sch, `{"id":"n1","schedule":"Nope","container_mode":"after_host"}`),
		"bad mode":       body("1", sch, `{"id":"n1","schedule":"Default","container_mode":"sometimes"}`),
		"container ring": body("1", sch+`,{"name":"C2","kind":"containers","window_start":"01:00","window_end":"02:00","timezone":"UTC","after":"Boxes"}`, ""),
		"duplicate host": body("1", sch, `{"id":"n1","schedule":"Default","container_mode":"off"},{"id":"n1","schedule":"Default","container_mode":"off"}`),
		"not json":       `{`,
		"trailing value": body("1", sch, "") + ` {}`,
		"trailing junk":  body("1", sch, "") + " ]",
		"keep images":    strings.Replace(body("1", sch, ""), `"cleanup":false`, `"keep_images":9`, 1),
		"too large":      `{"version":1,"schedules":[` + strings.Repeat(" ", maxImport) + `]}`,
	} {
		got = nil
		if rr := do(b); rr.Code != http.StatusBadRequest || got != nil {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body)
		}
	}
	importConfig = func(db.Config) (int, error) { return 0, db.ErrDuplicateName }
	if rr := do(body("1", sch, "")); rr.Code != http.StatusConflict {
		t.Errorf("name clash: %d", rr.Code)
	}

	exportConfig = func() (db.Config, error) { return db.Config{Version: 1}, nil }
	rr := httptest.NewRecorder()
	HandleConfigExport(rr, httptest.NewRequest(http.MethodGet, "/api/v1/config/export", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"version":1`) || !strings.Contains(rr.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("export: %d %s", rr.Code, rr.Body)
	}
	exportConfig = func() (db.Config, error) { return db.Config{}, errors.New("down") }
	rr = httptest.NewRecorder()
	HandleConfigExport(rr, httptest.NewRequest(http.MethodGet, "/api/v1/config/export", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("export error: %d", rr.Code)
	}
}
