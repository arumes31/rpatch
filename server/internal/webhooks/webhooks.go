// Package webhooks sends rpatch notifications to Slack, Discord, Teams and
// by mail. The targets are configured on the Notifications page and stored
// in the database; nothing is sent until they are enabled there.
package webhooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/arumes31/rpatch/server/internal/db"
)

// WebhookPayload is one notification.
type WebhookPayload struct {
	Event   string `json:"event"`
	Message string `json:"message"`
	JobID   string `json:"job_id,omitempty"`
	NodeMac string `json:"node_mac,omitempty"`
}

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
	for _, send := range senders(set, payload) {
		go func() {
			if err := send(); err != nil {
				log.Printf("Notification delivery failed: %v", err)
			}
		}()
	}
}

// senders returns one delivery per configured target that takes this event.
func senders(set db.Notifications, p WebhookPayload) []func() error {
	text := "[rpatch] " + p.Message
	var out []func() error
	if set.SlackURL != "" {
		out = append(out, func() error { return postJSON("Slack", set.SlackURL, map[string]string{"text": text}) })
	}
	if set.DiscordURL != "" {
		// Discord rejects content over 2000 characters.
		out = append(out, func() error {
			return postJSON("Discord", set.DiscordURL, map[string]string{"content": truncate(text, 1900)})
		})
	}
	if set.TeamsURL != "" {
		out = append(out, func() error {
			return postJSON("Teams", set.TeamsURL, map[string]string{
				"@type": "MessageCard", "@context": "http://schema.org/extensions",
				"themeColor": "0F766E", "summary": "rpatch: " + p.Event, "text": text,
			})
		})
	}
	if subject, ok := mailSubjects[p.Event]; ok && set.SMTPHost != "" && set.MailFrom != "" && set.MailTo != "" {
		out = append(out, func() error { return sendNotificationMail(set, subject, p.Message) })
	}
	return out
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
func postJSON(name, targetURL string, body any) error {
	if err := ValidateURL(targetURL); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := webhookClient.Post(targetURL, "application/json", bytes.NewReader(data)) // #nosec G704 -- the transport checks every resolved IP, dials it directly and follows no redirects.
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // without the URL
		}
		return fmt.Errorf("%s webhook: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("%s webhook answered HTTP %d", name, resp.StatusCode)
	}
	return nil
}

// ValidateURL accepts http(s) webhook URLs that do not name a local or
// private address (the dialer checks the resolved addresses again).
func ValidateURL(u string) error {
	p, err := url.Parse(u)
	if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
		return fmt.Errorf("webhook URL must be http(s)")
	}
	host := p.Hostname()
	ip := net.ParseIP(host)
	if strings.EqualFold(host, "localhost") || (ip != nil && !publicWebhookIP(ip)) {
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
