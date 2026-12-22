package webhooks

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
	"unicode"

	"github.com/arumes31/rpatch/server/internal/db"
)

// mailSubjects are the events that are also mailed. The server upgrades
// with STARTTLS; a login is only sent over TLS (net/smtp).
var mailSubjects = map[string]string{
	"window_summary": "rpatch: patch window summary",
	"window_paused":  "rpatch: patch window stopped",
	"window_missed":  "rpatch: patch window missed",
	"window_blocked": "rpatch: patch window blocked by its predecessor",
	// Host conditions (and their resolution).
	"host_offline":        "rpatch: host offline",
	"disk_full":           "rpatch: disk full",
	"reboot_pending":      "rpatch: reboot pending",
	"security_pending":    "rpatch: security updates pending",
	"enrollment_expiring": "rpatch: enrollment expiring",
	"agent_outdated":      "rpatch: agent outdated",
	"clock_skew":          "rpatch: host clock off",
	"test":                "rpatch: test notification",
}

// mailTimeout bounds the whole SMTP exchange, so an unresponsive server
// cannot pile up goroutines.
var mailTimeout = 2 * time.Minute

var sendMail = sendMailTimeout

// ValidateMailSettings validates SMTP host, sender, and recipient addresses
// with the same rules enforced when sending mail.
func ValidateMailSettings(host, from, to string) error {
	if host != "" && (strings.ContainsAny(host, " \t\r\n/[]") || (strings.Contains(host, ":") && net.ParseIP(host) == nil)) {
		return errors.New("SMTP host must be a host name or address")
	}
	if strings.ContainsAny(from+to, "\r\n") {
		return errors.New("mail addresses must not contain line breaks")
	}
	if from != "" {
		sender, err := mail.ParseAddress(from)
		if err != nil {
			return errors.New("sender is not a valid mail address")
		}
		// shortcut: quoted local parts ("a b"@x) would need re-quoting in the envelope; rejected instead.
		if strings.ContainsAny(sender.Address, " \"\\") {
			return errors.New("quoted local parts are not supported in addresses")
		}
	}
	if to != "" {
		rcpts, err := mail.ParseAddressList(to)
		if err != nil {
			return errors.New("recipients must be mail addresses separated by commas")
		}
		for _, r := range rcpts {
			if strings.ContainsAny(r.Address, " \"\\") {
				return errors.New("quoted local parts are not supported in addresses")
			}
		}
	}
	return nil
}

// sendNotificationMail mails message to the configured recipients.
func sendNotificationMail(ctx context.Context, set db.Notifications, subject, message string) error {
	if err := ValidateMailSettings(set.SMTPHost, set.MailFrom, set.MailTo); err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	// The envelope takes the bare addresses; display names stay in the headers.
	sender, ferr := mail.ParseAddress(set.MailFrom)
	rcpts, terr := mail.ParseAddressList(set.MailTo) // keeps commas inside quoted names
	if ferr != nil || terr != nil {
		return errors.New("mail: invalid sender or recipient address")
	}
	envelope := []string{sender.Address}
	header := make([]string, 0, len(rcpts))
	for _, r := range rcpts {
		envelope = append(envelope, r.Address)
		header = append(header, r.String())
	}
	var auth smtp.Auth
	if set.SMTPUser != "" {
		auth = smtp.PlainAuth("", set.SMTPUser, set.SMTPPass, set.SMTPHost)
	}
	addr := net.JoinHostPort(set.SMTPHost, cmp.Or(set.SMTPPort, "587"))
	if err := sendMail(ctx, addr, auth, envelope[0], envelope[1:], buildMail(sender.String(), strings.Join(header, ",\r\n "), subject, message)); err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	return nil
}

// buildMail returns the message. The body holds host names reported by
// agents: only printable text is kept, it never reaches the headers, and
// quoted-printable encoding keeps every line under SMTP's length limit.
func buildMail(from, to, subject, message string) []byte {
	text := strings.Map(func(r rune) rune {
		if r == '\n' || unicode.IsPrint(r) {
			return r
		}
		return -1
	}, message)
	text = strings.ReplaceAll(text, ". ", ".\n")
	var body bytes.Buffer
	qp := quotedprintable.NewWriter(&body)
	_, _ = qp.Write([]byte(strings.ReplaceAll(text, "\n", "\r\n") + "\r\n"))
	_ = qp.Close()
	// One recipient per folded line (joined in sendNotificationMail) keeps header lines under 998 bytes.
	head := "From: " + from + "\r\nTo: " + to + "\r\nSubject: " + subject +
		"\r\nDate: " + time.Now().Format(time.RFC1123Z) +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n"
	return append([]byte(head), body.Bytes()...)
}

// sendMailTimeout is smtp.SendMail with a deadline for the whole exchange,
// context cancellation, and implicit TLS on port 465 (SMTPS).
func sendMailTimeout(ctx context.Context, addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	var conn net.Conn
	if port == "465" {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config:    &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr) // #nosec G704 -- addr is the mail server the admin configured.
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr) // #nosec G704 -- addr is the mail server the admin configured.
	}
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	deadline := time.Now().Add(mailTimeout)
	if cd, ok := ctx.Deadline(); ok && cd.Before(deadline) {
		deadline = cd
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if _, isTLS := c.TLSConnectionState(); !isTLS {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
				return err
			}
		}
	}
	if _, isTLS := c.TLSConnectionState(); !isTLS {
		// PlainAuth allows plaintext to localhost; never send credentials without TLS.
		if auth != nil {
			return errors.New("SMTP server offers no STARTTLS; not sending credentials")
		}
		// Alerts name hosts and failed packages: plaintext only to a relay on this machine.
		if ip := net.ParseIP(host); !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			return errors.New("SMTP server offers no STARTTLS; not sending mail in plaintext")
		}
	}
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(from); err != nil { // #nosec G707 -- admin setting, validated in sendNotificationMail; net/smtp rejects CR/LF.
		return err
	}
	for _, rcpt := range to {
		if err := c.Rcpt(strings.TrimSpace(rcpt)); err != nil { // #nosec G707 -- admin setting, validated in sendNotificationMail; net/smtp rejects CR/LF.
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
