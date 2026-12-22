package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/webhooks"
)

func TestHandleNotifications(t *testing.T) {
	oldGet, oldSave := getNotifications, saveNotifications
	t.Cleanup(func() { getNotifications, saveNotifications = oldGet, oldSave })
	stored := db.Notifications{SMTPHost: "mail.example.test", SMTPUser: "u", SMTPPass: "secret", MailFrom: "a@example.test", MailTo: "b@example.test"}
	var getErr error
	getNotifications = func() (db.Notifications, bool, error) { return stored, true, getErr }
	saveNotifications = func(n db.Notifications) error { stored = n; return nil }
	do := func(method, body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		HandleNotifications(rr, httptest.NewRequest(method, "/api/v1/notifications", strings.NewReader(body)))
		return rr
	}
	if rr := do(http.MethodGet, ""); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "secret") || !strings.Contains(rr.Body.String(), `"smtp_pass_set":true`) {
		t.Fatalf("GET: %d %s", rr.Code, rr.Body.String())
	}
	mailCfg := `"smtp_host":"mail.example.test","smtp_user":"u","mail_from":"a@example.test","mail_to":"b@example.test, c@example.test"`
	// An empty password keeps the stored one; a new one replaces it.
	if rr := do(http.MethodPut, `{"enabled":true,"slack_url":" https://hooks.example.com/x ",`+mailCfg+`}`); rr.Code != http.StatusNoContent || !stored.Enabled || stored.SMTPPass != "secret" || stored.SlackURL != "https://hooks.example.com/x" {
		t.Fatalf("PUT: %d %+v", rr.Code, stored)
	}
	if rr := do(http.MethodPut, `{"smtp_pass":"new",`+mailCfg+`}`); rr.Code != http.StatusNoContent || stored.SMTPPass != "new" || stored.Enabled {
		t.Fatalf("PUT password: %d %+v", rr.Code, stored)
	}
	for _, bad := range []string{
		`{`,
		`{"slack_url":"http://127.0.0.1/hook"}`,
		`{"teams_url":"ftp://example.com"}`,
		`{"smtp_host":"mail.example.test"}`, // no sender or recipient
		`{"smtp_host":"mail.example.test","smtp_port":"0","mail_from":"a@example.test","mail_to":"b@example.test"}`,
		`{"smtp_host":"mail example","mail_from":"a@example.test","mail_to":"b@example.test"}`,
		`{"mail_from":"not an address"}`,
		`{"mail_to":"a@example.test; b@example.test"}`,
		`{"discord_url":"https://example.com/` + strings.Repeat("x", 2000) + `"}`,
		`{"events":{"disk_full":{"threshold":101}}}`,
		`{"events":{"host_offline":{"threshold":-1}}}`,
	} {
		before := stored
		if rr := do(http.MethodPut, bad); rr.Code != http.StatusBadRequest || !reflect.DeepEqual(stored, before) {
			t.Errorf("%.60s: %d", bad, rr.Code)
		}
	}
	// Changing SMTP host or user must not copy the hidden stored password.
	if rr := do(http.MethodPut, `{"smtp_host":"other.example.test","smtp_user":"u","mail_from":"a@example.test","mail_to":"b@example.test"}`); rr.Code != http.StatusNoContent || stored.SMTPPass != "" {
		t.Fatalf("host change leaked password: %d %+v", rr.Code, stored)
	}
	stored = db.Notifications{SMTPHost: "mail.example.test", SMTPUser: "u", SMTPPass: "secret", MailFrom: "a@example.test", MailTo: "b@example.test"}
	if rr := do(http.MethodPut, `{"smtp_host":"mail.example.test","smtp_user":"other","mail_from":"a@example.test","mail_to":"b@example.test"}`); rr.Code != http.StatusNoContent || stored.SMTPPass != "" {
		t.Fatalf("user change leaked password: %d %+v", rr.Code, stored)
	}
	stored = db.Notifications{SMTPHost: "mail.example.test", SMTPUser: "u", SMTPPass: "secret", MailFrom: "a@example.test", MailTo: "b@example.test"}
	// Events: missing ones take the defaults, given ones are kept.
	if rr := do(http.MethodPut, `{"events":{"disk_full":{"on":false,"threshold":80}}}`); rr.Code != http.StatusNoContent ||
		*stored.Events["disk_full"].On || stored.Events["disk_full"].Threshold != 80 || stored.Events["host_offline"].Threshold != 24 {
		t.Fatalf("PUT events: %d %+v", rr.Code, stored.Events)
	}

	oldTest := sendTest
	t.Cleanup(func() { sendTest = oldTest })
	sendTest = func(_ context.Context, n db.Notifications) []webhooks.TestResult {
		return []webhooks.TestResult{{Target: "Mail", OK: n.Events["disk_full"].Threshold == 80}} // the saved settings
	}
	rr := httptest.NewRecorder()
	HandleNotificationTest(rr, httptest.NewRequest(http.MethodPost, "/api/v1/notifications/test", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"target":"Mail","ok":true`) {
		t.Fatalf("test: %d %s", rr.Code, rr.Body)
	}

	getErr = errors.New("down")
	rr = httptest.NewRecorder()
	HandleNotificationTest(rr, httptest.NewRequest(http.MethodPost, "/api/v1/notifications/test", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("test without database: %d", rr.Code)
	}
	if rr := do(http.MethodGet, ""); rr.Code != http.StatusInternalServerError {
		t.Fatalf("GET without database: %d", rr.Code)
	}
}
