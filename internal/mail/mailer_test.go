package mail

import (
	"bufio"
	"context"
	"net"
	"net/smtp"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestMailSettingsPersistenceAndSend(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "mail.db")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	siteSvc := content.NewSiteService(database)
	svc := NewService(siteSvc, "test-app-key-1234567890")

	if svc.IsConfigured() {
		t.Fatal("expected mail service initially unconfigured")
	}

	err = svc.SaveSettings(Settings{
		Driver:         DriverSMTP,
		FromEmail:      "noreply@example.com",
		FromName:       "TypeDock サイト",
		NotifyEmail:    "admin@example.com",
		SMTPHost:       "smtp.example.com",
		SMTPPort:       587,
		SMTPEncryption: EncStartTLS,
		SMTPUsername:   "noreply@example.com",
	}, "super-smtp-secret", false)
	if err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	if !svc.IsConfigured() {
		t.Fatal("expected mail service configured after SaveSettings")
	}

	// Verify password is encrypted at rest in site_options
	rawEnc := siteSvc.GetString("mail.smtp_password_enc", "")
	if rawEnc == "" || strings.Contains(rawEnc, "super-smtp-secret") {
		t.Fatalf("expected encrypted SMTP password at rest, got %q", rawEnc)
	}

	loaded := svc.LoadSettings()
	if !loaded.HasPassword || loaded.SMTPPassword != "super-smtp-secret" {
		t.Fatalf("expected decrypted SMTP password, got has=%v val=%q", loaded.HasPassword, loaded.SMTPPassword)
	}

	// Verify Send uses default NotifyEmail and builds UTF-8 MIME payload
	var gotSettings Settings
	var gotMsg Message
	svc.SendFunc = func(st Settings, m Message) error {
		gotSettings = st
		gotMsg = m
		return nil
	}
	if err := svc.Send(Message{
		ReplyTo: "visitor@example.org",
		Subject: "お問い合わせ通知",
		Body:    "こんにちは、テストメッセージです。",
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(gotMsg.To) != 1 || gotMsg.To[0] != "admin@example.com" {
		t.Fatalf("expected default notify recipient, got %#v", gotMsg.To)
	}
	if gotSettings.SMTPHost != "smtp.example.com" {
		t.Fatalf("unexpected settings passed to SendFunc: %+v", gotSettings)
	}

	raw := string(BuildMIMEMessage(loaded.FromName, loaded.FromEmail, gotMsg))
	if !strings.Contains(raw, "Reply-To: visitor@example.org") ||
		!strings.Contains(raw, "Content-Type: text/plain; charset=UTF-8") ||
		!strings.Contains(raw, "=?UTF-8?b?") {
		t.Fatalf("unexpected MIME output:\n%s", raw)
	}
}

func TestMailerSecurityGuards(t *testing.T) {
	// 1. Sendmail path allowlist blocks arbitrary executable paths
	if _, err := ResolveSendmailPath("/bin/sh"); err == nil {
		t.Fatal("expected /bin/sh to be rejected by ResolveSendmailPath")
	}
	if p, err := ResolveSendmailPath("/usr/sbin/sendmail"); err != nil || p != "/usr/sbin/sendmail" {
		t.Fatalf("expected /usr/sbin/sendmail allowed, got %q err=%v", p, err)
	}
	t.Setenv("SENDMAIL_PATH", "/opt/custom/sendmail")
	if p, err := ResolveSendmailPath("/bin/sh"); err != nil || p != "/opt/custom/sendmail" {
		t.Fatalf("expected SENDMAIL_PATH env override, got %q err=%v", p, err)
	}
	t.Setenv("SENDMAIL_PATH", "")

	// 2. Email leading dash rejected (prevents sendmail -f flag injection)
	if IsValidEmail("-X@example.com") {
		t.Fatal("expected leading-dash email to be rejected")
	}

	// 3. loginAuth refuses plaintext unless explicitly allowed
	auth := &loginAuth{username: "u", password: "p", allowPlaintext: false}
	if _, _, err := auth.Start(&smtp.ServerInfo{TLS: false}); err == nil {
		t.Fatal("expected loginAuth to refuse plaintext connection")
	}
	if _, _, err := auth.Start(&smtp.ServerInfo{TLS: true}); err != nil {
		t.Fatalf("expected loginAuth over TLS to succeed: %v", err)
	}

	// 4. SMTP SSRF guard blocks metadata IP but allows loopback relay
	if _, err := resolveSafeSMTPDialIP(context.Background(), "169.254.169.254"); err == nil {
		t.Fatal("expected metadata IP 169.254.169.254 to be blocked")
	}
	if ip, err := resolveSafeSMTPDialIP(context.Background(), "127.0.0.1"); err != nil || ip != "127.0.0.1" {
		t.Fatalf("expected loopback SMTP relay allowed, got %q err=%v", ip, err)
	}

	// 5. STARTTLS mode refuses silent plaintext downgrade when server lacks STARTTLS
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("220 mock.local ESMTP\r\n"))
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(strings.ToUpper(line), "EHLO") {
				_, _ = conn.Write([]byte("250-mock.local\r\n250 AUTH PLAIN LOGIN\r\n"))
			} else if strings.HasPrefix(strings.ToUpper(line), "QUIT") {
				_, _ = conn.Write([]byte("221 Bye\r\n"))
				return
			} else {
				_, _ = conn.Write([]byte("250 OK\r\n"))
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = sendSMTPContext(ctx, Settings{
		Driver:         DriverSMTP,
		FromEmail:      "noreply@example.com",
		SMTPHost:       host,
		SMTPPort:       port,
		SMTPEncryption: EncStartTLS,
		SMTPUsername:   "user",
		SMTPPassword:   "secret",
	}, []string{"to@example.com"}, []byte("Subject: hi\r\n\r\nhi"))
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("expected STARTTLS downgrade refusal, got err=%v", err)
	}
}
