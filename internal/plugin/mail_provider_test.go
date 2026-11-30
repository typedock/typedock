package plugin

import (
	"errors"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/mail"
)

func TestMailCapabilityProviderHook(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)
	mailSvc := mail.NewService(mgr.Site, cfg.AppKey)
	mgr.BindMailProvider(mailSvc)

	// Initially disabled: no mail driver and no mail capability provider
	if mailSvc.IsConfigured() {
		t.Fatal("expected mailSvc.IsConfigured() == false initially")
	}
	if _, _, ok := mailSvc.ActiveProvider(); ok {
		t.Fatal("expected no active mail provider initially")
	}

	// Write a drop-in JS mail provider plugin using ctx.registerCapability("mail", ...) & btoa/ctx.base64Encode
	writeJSPlugin(t, cfg.PluginsDir, "mail-mock", `{
		"slug": "mail-mock",
		"name": "Mock Mail API",
		"version": "1.0.0",
		"entry": "plugin.js",
		"provides": ["mail"],
		"permissions": ["http"]
	}`, `
		function init(ctx) {
			ctx.registerCapability("mail", function(payload) {
				if (payload.subject === "FORCE_FAIL") {
					return { ok: false, error: "quota exceeded" };
				}
				var mapped = (payload.to || []).map(function(addr) { return { email: addr }; });
				var auth = ctx.base64Encode("key:secret");
				if (auth !== btoa("key:secret")) {
					return { ok: false, error: "base64 mismatch" };
				}
				ctx.setOption("last_payload", JSON.stringify({
					action: payload.action,
					from_email: payload.from_email,
					from_name: payload.from_name,
					to: mapped,
					reply_to: payload.reply_to,
					subject: payload.subject,
					body: payload.body,
					auth: auth
				}));
				return { ok: true };
			});
		}
	`)

	// Write a second mail provider to verify provides:["mail"] collision enforcement
	writeJSPlugin(t, cfg.PluginsDir, "mail-second", `{
		"slug": "mail-second",
		"name": "Second Mail API",
		"version": "1.0.0",
		"entry": "plugin.js",
		"provides": ["mail"]
	}`, `function init(ctx) { ctx.registerCapability("mail", function(){ return { ok: true }; }); }`)

	if err := mgr.Enable("mail-mock"); err != nil {
		t.Fatalf("Enable mail-mock: %v", err)
	}

	// Collision check: enabling a second mail provider must fail with ErrProvidesConflict
	if err := mgr.Enable("mail-second"); !errors.Is(err, ErrProvidesConflict) {
		t.Fatalf("expected ErrProvidesConflict when enabling second mail provider, got: %v", err)
	}

	// Mail service now reports configured even though SMTP/sendmail driver is still "disabled"
	if !mailSvc.IsConfigured() {
		t.Fatal("expected mailSvc.IsConfigured() == true with active mail provider plugin")
	}
	slug, name, ok := mailSvc.ActiveProvider()
	if !ok || slug != "mail-mock" || name != "Mock Mail API" {
		t.Fatalf("unexpected ActiveProvider: slug=%q name=%q ok=%v", slug, name, ok)
	}

	// Configure default From/Notify in Mail Settings (driver stays disabled)
	if err := mailSvc.SaveSettings(mail.Settings{
		Driver:      mail.DriverDisabled,
		FromEmail:   "noreply@example.com",
		FromName:    "TypeDock Site",
		NotifyEmail: "owner@example.com",
	}, "", false); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	// Send via mailSvc -> routes transparently through JS plugin
	if err := mailSvc.Send(mail.Message{
		ReplyTo: "visitor@example.com",
		Subject: "Hello from Form",
		Body:    "Message body",
	}); err != nil {
		t.Fatalf("mailSvc.Send via plugin failed: %v", err)
	}

	recorded := mgr.Site.GetString("plugin.mail-mock.last_payload", "")
	for _, want := range []string{
		`"action":"send"`,
		`"from_email":"noreply@example.com"`,
		`"from_name":"TypeDock Site"`,
		`"email":"owner@example.com"`,
		`"reply_to":"visitor@example.com"`,
		`"subject":"Hello from Form"`,
		`"auth":"a2V5OnNlY3JldA=="`,
	} {
		if !strings.Contains(recorded, want) {
			t.Errorf("recorded payload missing %s; got: %s", want, recorded)
		}
	}

	// Failure propagation from plugin { ok: false, error: ... }
	if err := mailSvc.Send(mail.Message{
		To:      []string{"owner@example.com"},
		Subject: "FORCE_FAIL",
		Body:    "test",
	}); err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("expected quota exceeded error, got: %v", err)
	}

	// Disabling the mail plugin cleanly falls back to disabled state
	if err := mgr.Disable("mail-mock"); err != nil {
		t.Fatalf("Disable mail-mock: %v", err)
	}
	if _, _, ok := mailSvc.ActiveProvider(); ok {
		t.Fatal("expected no active mail provider after Disable")
	}
	if mailSvc.IsConfigured() {
		t.Fatal("expected mailSvc.IsConfigured() == false after Disable")
	}
}
