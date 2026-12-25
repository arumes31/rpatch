// Package webhooks sends rpatch notifications to Slack, Discord, Teams and
// by mail. The targets are configured on the Notifications page and stored
// in the database; nothing is sent until they are enabled there.
package webhooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
)

// WebhookPayload is one notification.
type WebhookPayload struct {
	Event   string
	Message string
}

// deliverySem caps concurrent background deliveries during fleet-wide outages.
var deliverySem = make(chan struct{}, 8)

// loadSettings is a seam for tests.
var loadSettings = db.GetNotifications

// NotifyWebhooks sends payload to every configured target, in the
// background. It does nothing while notifications are off.
var NotifyWebhooks = func(payload WebhookPayload) {
	set, _, err := loadSettings()
	if err != nil {
		log.Printf("Notification not sent: cannot read the settings: %v", err)
		return
	}
	if !set.Enabled {
		return
	}
	for _, d := range senders(set, payload) {
		go func() {
			deliverySem <- struct{}{}
			defer func() { <-deliverySem }()
			if err := d.send(context.Background()); err != nil {
				log.Printf("Notification delivery failed: %v", err)
			}
		}()
	}
}

// delivery sends one notification to one target.
type delivery struct {
	target string
	send   func(context.Context) error
}

// slackEscape keeps agent text from forming links or mentions such as <!channel>.
var slackEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// senders returns one delivery per configured target that takes this event.
func senders(set db.Notifications, p WebhookPayload) []delivery {
	text := "[rpatch] " + p.Message
	var out []delivery
	if set.SlackURL != "" {
		out = append(out, delivery{"Slack", func(ctx context.Context) error {
			return postJSON(ctx, "Slack", set.SlackURL, map[string]string{"text": slackEscape.Replace(text)})
		}})
	}
	if set.DiscordURL != "" {
		// Discord rejects content over 2000 characters.
		out = append(out, delivery{"Discord", func(ctx context.Context) error {
			return postJSON(ctx, "Discord", set.DiscordURL, map[string]any{"content": truncate(text, 1900), "allowed_mentions": map[string][]string{"parse": {}}})
		}})
	}
	if set.TeamsURL != "" {
		out = append(out, delivery{"Teams", func(ctx context.Context) error {
			return postJSON(ctx, "Teams", set.TeamsURL, map[string]string{
				"@type": "MessageCard", "@context": "http://schema.org/extensions",
				"themeColor": "0F766E", "summary": "rpatch: " + p.Event, "text": text,
			})
		}})
	}
	if subject, ok := mailSubjects[p.Event]; ok && set.SMTPHost != "" && set.MailFrom != "" && set.MailTo != "" {
		out = append(out, delivery{"Mail", func(ctx context.Context) error { return sendNotificationMail(ctx, set, subject, p.Message) }})
	}
	return out
}

// TestResult is the outcome of a test notification to one target.
type TestResult struct {
	Target string `json:"target"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"` // never contains a webhook URL
}

// testTimeout bounds how long SendTest waits for the targets.
var testTimeout = 30 * time.Second

// SendTest sends a test notification to every target configured in set,
// also while notifications are off, and returns the result per target.
// A target that does not answer within testTimeout is reported as such.
func SendTest(ctx context.Context, set db.Notifications) []TestResult {
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	list := senders(set, WebhookPayload{Event: "test", Message: "Test notification: this target receives rpatch notifications."})
	out := make([]TestResult, len(list))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, d := range list {
		out[i] = TestResult{Target: d.target, Error: "no answer within " + testTimeout.String()}
		wg.Go(func() {
			err := d.send(ctx)
			mu.Lock()
			defer mu.Unlock()
			out[i] = TestResult{Target: d.target, OK: err == nil}
			if err != nil {
				out[i].Error = err.Error()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]TestResult{}, out...)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// postJSON posts body to a webhook; name labels errors without the URL,
// which holds the webhook's secret.
func postJSON(ctx context.Context, name, targetURL string, body any) error {
	if err := ValidateURL(targetURL); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%s webhook: invalid request", name)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := webhookClient.Do(req) // #nosec G704 -- the transport checks every resolved IP, dials it directly and follows no redirects.
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // without the URL
		}
		return fmt.Errorf("%s webhook: %w", name, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s webhook answered HTTP %d", name, resp.StatusCode)
	}
	return nil
}

// ValidateURL accepts https webhook URLs that do not name a local or
// private address (the dialer checks the resolved addresses again). The URL
// path is the webhook's secret, so plain http is refused.
func ValidateURL(u string) error {
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "https" || p.Host == "" {
		return fmt.Errorf("webhook URL must be https")
	}
	host := p.Hostname()
	if host == "" {
		return fmt.Errorf("webhook URL must be https")
	}
	norm := strings.TrimSuffix(strings.ToLower(host), ".")
	if norm == "localhost" || strings.HasSuffix(norm, ".localhost") {
		return errNonPublicWebhook
	}
	if addr, err := netip.ParseAddr(host); err == nil && !publicWebhookIP(addr.WithZone("").AsSlice()) {
		return errNonPublicWebhook
	}
	return nil
}

// FromEnv reads the notification variables rpatch used before the settings
// moved to the database (SLACK_WEBHOOK_URL, SMTP_HOST, ...). ok is false
// when none is set.
func FromEnv() (n db.Notifications, ok bool) {
	n = db.Notifications{
		Enabled:  true,
		SlackURL: os.Getenv("SLACK_WEBHOOK_URL"), DiscordURL: os.Getenv("DISCORD_WEBHOOK_URL"), TeamsURL: os.Getenv("TEAMS_WEBHOOK_URL"),
		SMTPHost: os.Getenv("SMTP_HOST"), SMTPPort: os.Getenv("SMTP_PORT"), SMTPUser: os.Getenv("SMTP_USER"), SMTPPass: os.Getenv("SMTP_PASS"),
		MailFrom: os.Getenv("MAIL_FROM"), MailTo: os.Getenv("MAIL_TO"),
	}
	return n, n.SlackURL != "" || n.DiscordURL != "" || n.TeamsURL != "" || n.SMTPHost != ""
}
