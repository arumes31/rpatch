package webhooks

import (
	"bytes"
	"cmp"
	"crypto/tls"
	"errors"
	"log"
	"mime/quotedprintable"
	"net"
	"net/mail"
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

// mailTimeout bounds the whole SMTP exchange, so an unresponsive server
// cannot pile up goroutines.
var mailTimeout = 2 * time.Minute

var sendMail = sendMailTimeout

func notifyMail(p WebhookPayload) {
	host, from, to := os.Getenv("SMTP_HOST"), os.Getenv("MAIL_FROM"), os.Getenv("MAIL_TO")
	subject, ok := mailSubjects[p.Event]
	if host == "" || from == "" || to == "" || !ok {
		return
	}
	// The envelope takes the bare addresses; display names stay in the headers.
	var envelope []string
	for _, a := range append([]string{from}, strings.Split(to, ",")...) {
		parsed, err := mail.ParseAddress(strings.TrimSpace(a))
		if err != nil || strings.ContainsAny(a, "\r\n") {
			log.Printf("Mail not sent: invalid address in MAIL_FROM/MAIL_TO")
			return
		}
		envelope = append(envelope, parsed.Address)
	}
	var auth smtp.Auth
	if user := os.Getenv("SMTP_USER"); user != "" {
		auth = smtp.PlainAuth("", user, os.Getenv("SMTP_PASS"), host)
	}
	addr := net.JoinHostPort(host, cmp.Or(os.Getenv("SMTP_PORT"), "587"))
	if err := sendMail(addr, auth, envelope[0], envelope[1:], buildMail(from, to, subject, p.Message)); err != nil {
		log.Printf("Mail delivery failed: %v", err)
	}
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
	// One recipient per folded line keeps each header line under 998 bytes.
	head := "From: " + from + "\r\nTo: " + strings.Join(strings.Split(to, ","), ",\r\n ") + "\r\nSubject: " + subject +
		"\r\nDate: " + time.Now().Format(time.RFC1123Z) +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n"
	return append([]byte(head), body.Bytes()...)
}

// sendMailTimeout is smtp.SendMail with a deadline for the whole exchange.
func sendMailTimeout(addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("tcp", addr, 30*time.Second) // #nosec G704 -- addr is SMTP_HOST/SMTP_PORT from the operator env.
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(mailTimeout)); err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if auth != nil {
		// PlainAuth allows plaintext to localhost; never send credentials without TLS.
		if _, isTLS := c.TLSConnectionState(); !isTLS {
			return errors.New("SMTP server offers no STARTTLS; not sending credentials")
		}
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(from); err != nil { // #nosec G707 -- operator env, validated in notifyMail; net/smtp rejects CR/LF.
		return err
	}
	for _, rcpt := range to {
		if err := c.Rcpt(strings.TrimSpace(rcpt)); err != nil { // #nosec G707 -- operator env, validated in notifyMail; net/smtp rejects CR/LF.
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
