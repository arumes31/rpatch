package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/smtp"
	"strings"
	"testing"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
)

type deliveryTransport func(*http.Request) (*http.Response, error)

func (f deliveryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// capture records the JSON bodies posted per URL and answers with status.
func capture(t *testing.T, status int) chan map[string]string {
	t.Helper()
	previous := webhookClient
	t.Cleanup(func() { webhookClient = previous })
	got := make(chan map[string]string, 10)
	webhookClient = &http.Client{Transport: deliveryTransport(func(r *http.Request) (*http.Response, error) {
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			return nil, err
		}
		body := map[string]string{}
		for k, v := range raw {
			body[k] = fmt.Sprint(v)
		}
		body["url"], body["content-type"] = r.URL.Path, r.Header.Get("Content-Type")
		got <- body
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: http.NoBody}, nil
	})}
	return got
}

func TestProviderWebhookPayloads(t *testing.T) {
	got := capture(t, 200)
	set := db.Notifications{SlackURL: "https://hooks.example.invalid/slack", DiscordURL: "https://hooks.example.invalid/discord", TeamsURL: "https://hooks.example.invalid/teams"}
	for _, d := range senders(set, WebhookPayload{Event: "job_failed", Message: strings.Repeat("x", 3000) + " <!channel>"}) {
		if err := d.send(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	bodies := map[string]map[string]string{}
	for range 3 {
		b := <-got
		bodies[b["url"]] = b
	}
	if b := bodies["/slack"]; !strings.HasPrefix(b["text"], "[rpatch] xxx") || b["content-type"] != "application/json" {
		t.Errorf("slack: %+v", b)
	}
	if b := bodies["/slack"]; !strings.HasSuffix(b["text"], " &lt;!channel&gt;") {
		t.Error("slack: agent text can form a mention")
	}
	if b := bodies["/discord"]; b["allowed_mentions"] != "map[parse:[]]" {
		t.Errorf("discord: mentions allowed: %q", b["allowed_mentions"])
	}
	if b := bodies["/discord"]; len([]rune(b["content"])) > 2000 || !strings.HasPrefix(b["content"], "[rpatch] xxx") {
		t.Errorf("discord: %d characters", len([]rune(b["content"])))
	}
	if b := bodies["/teams"]; b["@type"] != "MessageCard" || b["summary"] != "rpatch: job_failed" || b["text"] == "" {
		t.Errorf("teams: %+v", b)
	}
}

func TestNotifyWebhooksOnlyWhenEnabled(t *testing.T) {
	got := capture(t, 200)
	oldLoad := loadSettings
	t.Cleanup(func() { loadSettings = oldLoad })
	set := db.Notifications{SlackURL: "https://hooks.example.invalid/slack"}
	loadSettings = func() (db.Notifications, bool, error) { return set, true, nil }
	NotifyWebhooks(WebhookPayload{Event: "job_failed", Message: "off"})
	set.Enabled = true
	NotifyWebhooks(WebhookPayload{Event: "job_failed", Message: "on"})
	select {
	case b := <-got:
		if b["text"] != "[rpatch] on" {
			t.Fatalf("sent while notifications are off: %+v", b)
		}
	case <-time.After(time.Second):
		t.Fatal("nothing sent while notifications are on")
	}
	loadSettings = func() (db.Notifications, bool, error) { return set, false, errors.New("down") }
	NotifyWebhooks(WebhookPayload{Event: "job_failed", Message: "unreadable settings"})
	select {
	case b := <-got:
		t.Fatalf("sent without settings: %+v", b)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestWebhookErrorsHideTheURL(t *testing.T) {
	ctx := context.Background()
	capture(t, 503)
	err := postJSON(ctx, "Slack", "https://hooks.example.invalid/secret-token", map[string]string{"text": "x"})
	if err == nil || strings.Contains(err.Error(), "secret-token") || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err = %v", err)
	}
	capture(t, 302)
	if err := postJSON(ctx, "Slack", "https://hooks.example.invalid/secret-token", map[string]string{"text": "x"}); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("302 redirect must fail delivery, got %v", err)
	}
	webhookClient = &http.Client{Transport: deliveryTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New("unreachable") })}
	if err := postJSON(ctx, "Slack", "https://hooks.example.invalid/secret-token", nil); err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("err = %v", err)
	}
	if err := postJSON(ctx, "Slack", "file:///etc/passwd", nil); err == nil {
		t.Fatal("invalid URL reached the transport")
	}
}

func TestURLValidationRejectsLocalAndUnsupportedDestinations(t *testing.T) {
	for _, u := range []string{
		"%", "ftp://example.com", "http://localhost", "https://localhost./hook",
		"https://foo.localhost/hook", "https://:443/hook", "https://[fe80::1%25eth0]/hook",
		"http://127.0.0.1:8080", "http://10.0.0.1", "http://169.254.169.254", "http://example.com/hook",
	} {
		if ValidateURL(u) == nil {
			t.Errorf("accepted %q", u)
		}
	}
	for _, u := range []string{"https://example.com", "https://example.com:8443/hook"} {
		if ValidateURL(u) != nil {
			t.Errorf("rejected %q", u)
		}
	}
}

func TestFromEnv(t *testing.T) {
	for _, k := range []string{"SLACK_WEBHOOK_URL", "DISCORD_WEBHOOK_URL", "TEAMS_WEBHOOK_URL", "SMTP_HOST"} {
		t.Setenv(k, "")
	}
	if _, ok := FromEnv(); ok {
		t.Fatal("settings without any variable")
	}
	t.Setenv("SMTP_HOST", "mail.example.test")
	if n, ok := FromEnv(); !ok || !n.Enabled || n.SMTPHost != "mail.example.test" {
		t.Fatalf("FromEnv = %+v %v", n, ok)
	}
}

func TestSendTest(t *testing.T) {
	got := capture(t, 500)
	oldMail := sendMail
	t.Cleanup(func() { sendMail = oldMail })
	block, finished := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(block); <-finished }) // before sendMail is restored
	sendMail = func(context.Context, string, smtp.Auth, string, []string, []byte) error {
		<-block
		close(finished)
		return nil
	}
	oldTimeout := testTimeout
	t.Cleanup(func() { testTimeout = oldTimeout })
	testTimeout = 200 * time.Millisecond
	set := db.Notifications{SlackURL: "https://hooks.example.invalid/slack/SECRET", SMTPHost: "mail.example.test",
		MailFrom: "rpatch@example.test", MailTo: "ops@example.test"} // off: tests are sent anyway
	res := SendTest(context.Background(), set)
	<-got
	if len(res) != 2 || res[0].Target != "Slack" || res[0].OK || !strings.Contains(res[0].Error, "HTTP 500") || strings.Contains(res[0].Error, "SECRET") {
		t.Fatalf("slack result %+v", res)
	}
	if res[1].Target != "Mail" || res[1].OK || !strings.Contains(res[1].Error, "no answer") {
		t.Fatalf("mail result %+v", res)
	}
}
