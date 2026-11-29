package webhooks

import (
	"cmp"
	"log"
	"net"
	"net/smtp"
	"os"
	"strings"
	"time"
	"unicode"
)

// Window summaries and stops are also mailed when SMTP_HOST, MAIL_FROM and
// MAIL_TO are set (SMTP_PORT defaults to 587; SMTP_USER/SMTP_PASS log in,
// which net/smtp only allows over TLS). The server upgrades with STARTTLS.
var mailSubjects = map[string]string{
	"window_summary": "rpatch: patch window summary",
	"window_paused":  "rpatch: patch window stopped",
}

var sendMail = smtp.SendMail

func notifyMail(p WebhookPayload) {
	host, from, to := os.Getenv("SMTP_HOST"), os.Getenv("MAIL_FROM"), os.Getenv("MAIL_TO")
	subject, ok := mailSubjects[p.Event]
	if host == "" || from == "" || to == "" || !ok {
		return
	}
	// The body holds host names reported by agents: only printable text is
	// kept, it never reaches the headers, and SendMail dot-stuffs it.
	body := strings.Map(func(r rune) rune {
		if r == '\n' || unicode.IsPrint(r) {
			return r
		}
		return -1
	}, p.Message)
	body = strings.ReplaceAll(body, ". ", ".\n")
	msg := "From: " + from + "\r\nTo: " + to + "\r\nSubject: " + subject +
		"\r\nDate: " + time.Now().Format(time.RFC1123Z) +
		"\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + strings.ReplaceAll(body, "\n", "\r\n") + "\r\n"
	var auth smtp.Auth
	if user := os.Getenv("SMTP_USER"); user != "" {
		auth = smtp.PlainAuth("", user, os.Getenv("SMTP_PASS"), host)
	}
	addr := net.JoinHostPort(host, cmp.Or(os.Getenv("SMTP_PORT"), "587"))
	if err := sendMail(addr, auth, from, strings.Split(to, ","), []byte(msg)); err != nil {
		log.Printf("Mail delivery failed: %v", err)
	}
}
