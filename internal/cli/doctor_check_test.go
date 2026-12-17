package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/cli"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupDoctorCheckEnv(t *testing.T) (*core.Config, *db.DB, *auth.Service) {
	t.Helper()
	rootDir := t.TempDir()
	dataDir := filepath.Join(rootDir, "data")
	themesDir := filepath.Join(rootDir, "themes")
	pluginsDir := filepath.Join(rootDir, "plugins")

	// Create valid "default" theme with required layouts.
	defLayouts := filepath.Join(themesDir, "default", "layouts")
	if err := os.MkdirAll(defLayouts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(themesDir, "default", "theme.json"), []byte(`{"name":"Default","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tpl := range []string{"base.html", "archive.html", "single.html", "page.html"} {
		if err := os.WriteFile(filepath.Join(defLayouts, tpl), []byte("<html></html>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &core.Config{
		RootDir:        rootDir,
		PublicDir:      filepath.Join(rootDir, "public"),
		DataDir:        dataDir,
		ThemesDir:      themesDir,
		PluginsDir:     pluginsDir,
		DBDriver:       "sqlite",
		DBSQLitePath:   filepath.Join(dataDir, "doctor.db"),
		AppKey:         "0123456789abcdef0123456789abcdef",
		SessionSecret:  "fedcba9876543210fedcba9876543210",
		UploadMaxBytes: 10 << 20,
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	authSvc := auth.NewService(database, cfg.SessionSecret)
	return cfg, database, authSvc
}

func TestDoctorHealthyAndExpiringAPIKeyWarning(t *testing.T) {
	cfg, database, authSvc := setupDoctorCheckEnv(t)

	// 1. Clean instance should exit 0 (ok).
	var out, errBuf bytes.Buffer
	err := cli.RunDoctor([]string{"-json"}, cfg, database, authSvc, &out, &errBuf)
	if err != nil {
		t.Fatalf("healthy doctor expected exit 0, got code=%d err=%v; out=%s", cli.ExitCode(err), err, out.String())
	}
	var rep cli.CheckReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Status != cli.StatusOK || rep.Summary.Error != 0 || rep.Summary.Warn != 0 {
		t.Fatalf("expected clean report, got %+v", rep)
	}

	// 2. Add an API key expiring in 3 days -> doctor should return exit code 2 (warn).
	svcUser, err := authSvc.CreateServiceAccount("agent-svc")
	if err != nil {
		t.Fatal(err)
	}
	soon := time.Now().UTC().Add(3 * 24 * time.Hour).Format(time.RFC3339)
	if _, _, err := authSvc.CreateAPIKey(svcUser.ID, "expiring-bot", []string{"posts:read"}, soon); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	err = cli.RunDoctor([]string{"-json"}, cfg, database, authSvc, &out, &errBuf)
	if code := cli.ExitCode(err); code != 2 {
		t.Fatalf("doctor with expiring key expected exit 2, got %d (err=%v); out=%s", code, err, out.String())
	}
	if !strings.Contains(out.String(), "apikeys.expiring_soon.") {
		t.Fatalf("expected expiring key warning in report:\n%s", out.String())
	}
}

func TestCheckContentSEOAltAndBrokenLinks(t *testing.T) {
	cfg, database, _ := setupDoctorCheckEnv(t)
	postSvc := content.NewPostService(database)

	// Publish a page with missing description, missing image alt, and a broken internal link.
	tiptapBody := `{
  "type": "doc",
  "content": [
    {
      "type": "paragraph",
      "content": [
        { "type": "text", "text": "See ", "marks": [] },
        { "type": "text", "text": "missing page", "marks": [{ "type": "link", "attrs": { "href": "/does-not-exist" } }] }
      ]
    },
    {
      "type": "image",
      "attrs": { "src": "/uploads/photo.jpg", "alt": "" }
    }
  ]
}`
	if _, err := postSvc.Create(content.PostInput{
		PostType: "page",
		Title:    "About Us",
		Slug:     "about",
		Status:   "published",
		Body:     tiptapBody,
	}); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	err := cli.RunCheck([]string{"-json"}, cfg, database, &out, &errBuf)
	if code := cli.ExitCode(err); code != 2 {
		t.Fatalf("check expected exit 2 (warnings), got %d (err=%v); out=%s", code, err, out.String())
	}
	body := out.String()
	for _, want := range []string{"seo.missing_description.", "accessibility.missing_alt.", "links.broken."} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %q in check output:\n%s", want, body)
		}
	}
}

func TestThemeAndPluginValidate(t *testing.T) {
	cfg, _, _ := setupDoctorCheckEnv(t)

	// Valid theme passes with exit 0.
	var out, errBuf bytes.Buffer
	if err := cli.RunTheme([]string{"validate", "default", "-json"}, cfg, &out, &errBuf); err != nil {
		t.Fatalf("valid theme expected exit 0, got %d (%v); out=%s", cli.ExitCode(err), err, out.String())
	}

	// Broken theme (missing layouts/base.html and bad setting type) fails with exit 1.
	badTheme := filepath.Join(cfg.ThemesDir, "broken")
	if err := os.MkdirAll(badTheme, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badTheme, "theme.json"), []byte(`{
		"name": "Broken",
		"version": "1.0.0",
		"settings": { "bad": { "label": "Bad", "fields": { "x": { "type": "invalid_type", "label": "X" } } } }
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err := cli.RunTheme([]string{"validate", "broken", "-json"}, cfg, &out, &errBuf)
	if code := cli.ExitCode(err); code != 1 {
		t.Fatalf("broken theme expected exit 1, got %d; out=%s", code, out.String())
	}

	// Valid plugin passes with exit 0; plugin missing entry JS fails with exit 1.
	goodPlugin := filepath.Join(cfg.PluginsDir, "hello-bot")
	if err := os.MkdirAll(goodPlugin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goodPlugin, "plugin.json"), []byte(`{"slug":"hello-bot","name":"Hello","version":"1.0.0","entry":"plugin.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goodPlugin, "plugin.js"), []byte(`// ok`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := cli.RunPlugin([]string{"validate", "hello-bot", "-json"}, cfg, &out, &errBuf); err != nil {
		t.Fatalf("valid plugin expected exit 0, got %d (%v); out=%s", cli.ExitCode(err), err, out.String())
	}

	badPlugin := filepath.Join(cfg.PluginsDir, "missing-entry")
	if err := os.MkdirAll(badPlugin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badPlugin, "plugin.json"), []byte(`{"slug":"missing-entry","name":"Broken","version":"1.0.0","entry":"missing.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = cli.RunPlugin([]string{"validate", "missing-entry", "-json"}, cfg, &out, &errBuf)
	if code := cli.ExitCode(err); code != 1 {
		t.Fatalf("broken plugin expected exit 1, got %d; out=%s", code, out.String())
	}
}
