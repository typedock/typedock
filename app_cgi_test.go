package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestSkipStartupInitSkipsMigrateAndEnsureDirs(t *testing.T) {
	wd, _ := filepath.Abs(".")
	root := t.TempDir()
	for _, sub := range []string{"themes", "plugins"} {
		if err := os.Symlink(filepath.Join(wd, sub), filepath.Join(root, sub)); err != nil {
			t.Fatal(err)
		}
	}
	dataDir := filepath.Join(root, "ext-storage")

	cfg := core.DefaultConfig(root)
	cfg.DataDir = dataDir
	cfg.DBSQLitePath = filepath.Join(dataDir, "cms.db")
	cfg.AppKey = core.GenerateKey()
	cfg.SessionSecret = core.GenerateKey()
	cfg.SkipStartupInit = true
	if err := core.WriteConfig(filepath.Join(root, "config.json"), cfg); err != nil {
		t.Fatal(err)
	}

	// Pre-create parent dir and empty SQLite file so db.Open succeeds without EnsureDirs,
	// while migrations table is absent.
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}

	// Booting with SkipStartupInit=true on an unmigrated DB must NOT auto-migrate,
	// so querying site_options returns an error when serving /.
	appUnmigrated, err := newReloadableAppWithOptions(root, "", nil, true)
	if err != nil {
		_ = database.Close()
		t.Fatalf("newReloadableAppWithOptions on unmigrated DB: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "backups")); !os.IsNotExist(err) {
		appUnmigrated.Close()
		_ = database.Close()
		t.Fatalf("expected EnsureDirs to be skipped when SkipStartupInit=true")
	}
	appUnmigrated.Close()

	// Now explicitly run Migrate + SeedInitial (like `-cli migrate` / `-cli seed`)
	if _, err := database.Migrate(); err != nil {
		_ = database.Close()
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "CGI Fast Boot Site",
		ActiveTheme:   "default",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "strong-password-123",
	}); err != nil {
		_ = database.Close()
		t.Fatalf("SeedInitial: %v", err)
	}
	_ = database.Close()

	app, err := newReloadableAppWithOptions(root, "", nil, true)
	if err != nil {
		t.Fatalf("newReloadableAppWithOptions after migrate: %v", err)
	}
	defer app.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on /, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "CGI Fast Boot Site") {
		t.Fatalf("expected site title in body, got: %s", rec.Body.String()[:min(len(rec.Body.String()), 300)])
	}
}

func TestCGISubprocessEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping CGI binary build & subprocess test in -short mode")
	}

	wd, _ := filepath.Abs(".")
	siteDir := t.TempDir()
	for _, sub := range []string{"themes", "plugins"} {
		if err := os.Symlink(filepath.Join(wd, sub), filepath.Join(siteDir, sub)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(wd, "public", "admin"), filepath.Join(siteDir, "admin")); err != nil {
		t.Fatal(err)
	}

	cgiBin := filepath.Join(siteDir, "app.cgi")
	buildCmd := exec.Command("go", "build", "-o", cgiBin, ".")
	buildCmd.Dir = wd
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	// Pre-initialize DB via CLI migrate + seed, then enable skip_startup_init in config.json
	cfg := core.DefaultConfig(siteDir)
	cfg.AppKey = core.GenerateKey()
	cfg.SessionSecret = core.GenerateKey()
	cfg.SkipStartupInit = true
	if err := core.WriteConfig(filepath.Join(siteDir, "config.json"), cfg); err != nil {
		t.Fatal(err)
	}

	seedCmd := exec.Command(cgiBin, "-root", siteDir, "-cli", "seed", "-email", "cgi@example.com", "-password", "cgi-password-123")
	if out, err := seedCmd.CombinedOutput(); err != nil {
		t.Fatalf("cli seed failed: %v\n%s", err, string(out))
	}

	runCGI := func(reqURI string) string {
		cmd := exec.Command(cgiBin)
		cmd.Env = []string{
			"GATEWAY_INTERFACE=CGI/1.1",
			"SERVER_PROTOCOL=HTTP/1.1",
			"REQUEST_METHOD=GET",
			"REQUEST_URI=" + reqURI,
			"SCRIPT_NAME=/blog/app.cgi",
			"SCRIPT_FILENAME=" + cgiBin,
			"DOCUMENT_ROOT=" + filepath.Dir(siteDir),
			"HTTP_HOST=example.com",
			"HTTPS=on",
			"REMOTE_ADDR=203.0.113.10",
			"REMOTE_PORT=54321",
		}
		// Match DOCUMENT_ROOT so filepath diff yields /blog
		docRoot := t.TempDir()
		blogDir := filepath.Join(docRoot, "blog")
		if err := os.Symlink(siteDir, blogDir); err == nil {
			cmd.Env[6] = "SCRIPT_FILENAME=" + filepath.Join(blogDir, "app.cgi")
			cmd.Env[7] = "DOCUMENT_ROOT=" + docRoot
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("CGI execution for %s failed: %v\nstderr:\n%s\nstdout:\n%s", reqURI, err, stderr.String(), stdout.String())
		}
		return stdout.String()
	}

	healthOut := runCGI("/blog/healthz")
	if !strings.Contains(healthOut, "Status: 200 OK") {
		t.Fatalf("expected CGI Status: 200 OK, got:\n%s", healthOut)
	}
	if !strings.Contains(healthOut, "Strict-Transport-Security:") {
		t.Fatalf("expected HSTS header when HTTPS=on in CGI, got:\n%s", healthOut)
	}
	if !strings.Contains(healthOut, `{"status":"ok"}`) || strings.Contains(healthOut, `"version"`) {
		t.Fatalf("expected minimal healthz JSON without version disclosure, got:\n%s", healthOut)
	}

	homeOut := runCGI("/blog/")
	if !strings.Contains(homeOut, "Status: 200 OK") || !strings.Contains(homeOut, "Welcome to TypeDock") {
		t.Fatalf("expected seeded home page over CGI, got:\n%s", homeOut)
	}
}
