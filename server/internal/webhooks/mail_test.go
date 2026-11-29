package webhooks

import (
	"net/smtp"
	"strings"
	"testing"
)

func TestNotifyMail(t *testing.T) {
	old := sendMail
	t.Cleanup(func() { sendMail = old })
	var gotAddr, gotMsg string
	var gotTo []string
	calls := 0
	sendMail = func(addr string, _ smtp.Auth, _ string, to []string, msg []byte) error {
		calls++
		gotAddr, gotTo, gotMsg = addr, to, string(msg)
		return nil
	}
	t.Setenv("SMTP_HOST", "mail.example.test")
	t.Setenv("MAIL_FROM", "rpatch@example.test")
	t.Setenv("MAIL_TO", "ops@example.test")

	notifyMail(WebhookPayload{Event: "job_failed", Message: "not mailed"})
	if calls != 0 {
		t.Fatal("job_failed must not be mailed")
	}
	notifyMail(WebhookPayload{Event: "window_summary", Message: "Patch window done: 1 ok. Skipped: evil\r\nBcc: x@y."})
	if calls != 1 || gotAddr != "mail.example.test:587" || len(gotTo) != 1 {
		t.Fatalf("send: %d %s %v", calls, gotAddr, gotTo)
	}
	head, body, _ := strings.Cut(gotMsg, "\r\n\r\n")
	if !strings.Contains(head, "Subject: rpatch: patch window summary") || strings.Contains(head, "Bcc") {
		t.Fatalf("headers: %q", head)
	}
	if !strings.Contains(body, "1 ok.\r\nSkipped") {
		t.Fatalf("body: %q", body)
	}

	t.Setenv("MAIL_TO", "")
	notifyMail(WebhookPayload{Event: "window_summary", Message: "x"})
	if calls != 1 {
		t.Fatal("mailed without MAIL_TO")
	}
}
