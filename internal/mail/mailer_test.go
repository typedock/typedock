package mail

import (
	"path/filepath"
	"strings"
	"testing"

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
