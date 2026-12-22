package webhooks

import (
	"bufio"
	"context"
	"net"
	"net/smtp"
	"strings"
	"testing"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
)

func TestNotifyMail(t *testing.T) {
	old := sendMail
	t.Cleanup(func() { sendMail = old })
	var gotAddr, gotMsg string
	var gotTo []string
	calls := 0
	sendMail = func(_ context.Context, addr string, _ smtp.Auth, _ string, to []string, msg []byte) error {
		calls++
		gotAddr, gotTo, gotMsg = addr, to, string(msg)
		return nil
	}
	set := db.Notifications{SMTPHost: "mail.example.test", MailFrom: "rpatch@example.test", MailTo: `"Doe, Jane" <ops@example.test>`}
	notifyMail := func(p WebhookPayload) {
		for _, d := range senders(set, p) {
			_ = d.send(context.Background())
		}
	}

	notifyMail(WebhookPayload{Event: "job_failed", Message: "not mailed"})
	if calls != 0 {
		t.Fatal("job_failed must not be mailed")
	}
	notifyMail(WebhookPayload{Event: "window_summary", Message: "Patch window done: 1 ok. Skipped: evil\r\nBcc: x@y."})
	if calls != 1 || gotAddr != "mail.example.test:587" || len(gotTo) != 1 || gotTo[0] != "ops@example.test" {
		t.Fatalf("send: %d %s %v", calls, gotAddr, gotTo)
	}
	head, body, _ := strings.Cut(gotMsg, "\r\n\r\n")
	if !strings.Contains(head, "Subject: rpatch: patch window summary") || strings.Contains(head, "Bcc") {
		t.Fatalf("headers: %q", head)
	}
	if !strings.Contains(head, "Content-Transfer-Encoding: quoted-printable") || !strings.Contains(body, "1 ok.\r\nSkipped") {
		t.Fatalf("body: %q", body)
	}
	long := buildMail("a@b", "c@d", "s", "Skipped: "+strings.Repeat("host-with-a-long-name, ", 100))
	for _, line := range strings.Split(string(long), "\r\n") {
		if len(line) > 78 {
			t.Fatalf("line of %d bytes", len(line))
		}
	}

	set.MailTo = "a@example.test, b@example.test"
	notifyMail(WebhookPayload{Event: "window_summary", Message: "x"})
	if calls != 2 || strings.Join(gotTo, " ") != "a@example.test b@example.test" || !strings.Contains(gotMsg, "To: <a@example.test>,\r\n <b@example.test>\r\n") {
		t.Fatalf("two recipients: %v %q", gotTo, gotMsg)
	}
	for _, bad := range []string{`"a b"@example.test`, "ops@example.test\r\nRCPT TO:<x@y>", ""} {
		set.MailTo = bad
		notifyMail(WebhookPayload{Event: "window_summary", Message: "x"})
		if calls != 2 {
			t.Fatalf("mailed to %q", bad)
		}
	}
}

func TestSendMailTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() { // accepts and never greets
		c, err := ln.Accept()
		if err == nil {
			defer func() { _ = c.Close() }()
			time.Sleep(2 * time.Second)
		}
	}()
	old := mailTimeout
	t.Cleanup(func() { mailTimeout = old })
	mailTimeout = 100 * time.Millisecond
	start := time.Now()
	if err := sendMailTimeout(context.Background(), ln.Addr().String(), nil, "a@b", []string{"c@d"}, []byte("x")); err == nil {
		t.Fatal("silent server accepted")
	}
	if time.Since(start) > time.Second {
		t.Fatal("no deadline on the SMTP exchange")
	}
}

// fakeSMTP answers one plain SMTP session and returns the received DATA.
func fakeSMTP(t *testing.T) (string, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		r := bufio.NewReader(c)
		say := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
		say("220 fake")
		var data strings.Builder
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if inData {
				if line == ".\r\n" {
					inData = false
					got <- data.String()
					say("250 queued")
					continue
				}
				data.WriteString(line)
				continue
			}
			switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
			case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
				say("250 fake")
			case cmd == "DATA":
				inData = true
				say("354 go")
			case cmd == "QUIT":
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}()
	return ln.Addr().String(), got
}

func TestSendMailDelivers(t *testing.T) {
	ctx := context.Background()
	addr, got := fakeSMTP(t)
	msg := buildMail("rpatch@example.test", "ops@example.test", "rpatch: patch window summary", "Patch window done: 2 ok.")
	if err := sendMailTimeout(ctx, addr, nil, "rpatch@example.test", []string{"ops@example.test"}, msg); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-got:
		if !strings.Contains(data, "Subject: rpatch: patch window summary") || !strings.Contains(data, "2 ok.") {
			t.Fatalf("data: %q", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no message received")
	}
	// PlainAuth would allow plaintext to localhost; credentials need TLS anyway.
	addr2, _ := fakeSMTP(t)
	if err := sendMailTimeout(ctx, addr2, smtp.PlainAuth("", "u", "p", "127.0.0.1"), "a@b", []string{"c@d"}, msg); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("credentials sent without TLS: %v", err)
	}
	if err := sendMailTimeout(ctx, "no-port", nil, "a", []string{"b"}, msg); err == nil {
		t.Fatal("invalid address accepted")
	}
}

func TestSendNotificationMailFoldedCommaDisplay(t *testing.T) {
	old := sendMail
	t.Cleanup(func() { sendMail = old })
	var gotMsg string
	sendMail = func(_ context.Context, _ string, _ smtp.Auth, _ string, _ []string, msg []byte) error {
		gotMsg = string(msg)
		return nil
	}
	set := db.Notifications{
		SMTPHost: "mail.example.test",
		MailFrom: "rpatch@example.test",
		MailTo:   `"Ops >," <ops@example.test>, "Sec" <sec@example.test>`,
	}
	if err := sendNotificationMail(context.Background(), set, "subj", "body"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotMsg, "To: \"Ops >,\" <ops@example.test>,\r\n \"Sec\" <sec@example.test>\r\n") {
		t.Fatalf("unexpected folded To header: %q", gotMsg)
	}
}

func TestSendMailPort465ImplicitTLS(t *testing.T) {
	// Calling a plain TCP listener via port 465 would fail TLS handshake; verify ValidateMailSettings rejects bad hosts too.
	if err := ValidateMailSettings("mail.example.test:465", "a@b", "c@d"); err == nil {
		t.Fatal("host with port accepted")
	}
	if err := ValidateMailSettings("mail.example.test", "bad", "c@d"); err == nil || !strings.Contains(err.Error(), "sender") {
		t.Fatalf("expected lowercase sender error, got %v", err)
	}
	if err := ValidateMailSettings("mail.example.test", "a@b", "bad"); err == nil || !strings.Contains(err.Error(), "recipients") {
		t.Fatalf("expected lowercase recipients error, got %v", err)
	}
}
