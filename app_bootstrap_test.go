package main

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveHTTPAddr(t *testing.T) {
	t.Setenv("TYPEDOCK_HTTP_ADDR", "127.0.0.1:9000")
	t.Setenv("PORT", "3000")

	if got := resolveHTTPAddr(":8080", true); got != ":8080" {
		t.Fatalf("explicit flag should win, got %q", got)
	}
	if got := resolveHTTPAddr(":8080", false); got != "127.0.0.1:9000" {
		t.Fatalf("TYPEDOCK_HTTP_ADDR should win over PORT, got %q", got)
	}

	t.Setenv("TYPEDOCK_HTTP_ADDR", "")
	if got := resolveHTTPAddr(":8080", false); got != ":3000" {
		t.Fatalf("PORT should produce :3000, got %q", got)
	}

	t.Setenv("PORT", "")
	if got := resolveHTTPAddr(":8080", false); got != ":8080" {
		t.Fatalf("default flag value should be used, got %q", got)
	}
}

func TestHeadlessEnvBootstrapEndToEnd(t *testing.T) {
	wd, _ := filepath.Abs(".")
	dataDir := t.TempDir()

	t.Setenv("TYPEDOCK_ADMIN_EMAIL", "ops@example.com")
	t.Setenv("TYPEDOCK_ADMIN_PASSWORD", "super-secure-pass-123")
	t.Setenv("TYPEDOCK_ADMIN_NAME", "Ops Admin")
	t.Setenv("TYPEDOCK_SITE_NAME", "Docker Zero-Touch Site")
	t.Setenv("TYPEDOCK_SITE_LANGUAGE", "en")
	t.Setenv("TYPEDOCK_THEME", "default")
	t.Setenv("TYPEDOCK_SEED_DEMO", "true")

	app, err := newReloadableApp(wd, dataDir, nil)
	if err != nil {
		t.Fatalf("newReloadableApp: %v", err)
	}
	defer app.Close()

	ts := httptest.NewServer(app)
	defer ts.Close()

	// 1. Public home renders immediately without hitting the web installer
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on /, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "Docker Zero-Touch Site") || !strings.Contains(string(body), "Welcome to TypeDock") {
		t.Fatalf("home page missing expected bootstrapped content:\n%s", string(body)[:min(len(body), 500)])
	}

	// 2. Admin login works immediately with env-configured credentials
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	loginPageResp, err := client.Get(ts.URL + "/admin/login")
	if err != nil {
		t.Fatalf("GET /admin/login: %v", err)
	}
	loginHTML, _ := io.ReadAll(loginPageResp.Body)
	loginPageResp.Body.Close()
	csrf := extractCSRF(t, string(loginHTML))

	loginResp, err := client.PostForm(ts.URL+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"ops@example.com"},
		"password":    {"super-secure-pass-123"},
	})
	if err != nil {
		t.Fatalf("POST /admin/login: %v", err)
	}
	dashHTML, _ := io.ReadAll(loginResp.Body)
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK || !strings.Contains(loginResp.Request.URL.Path, "/admin") || strings.Contains(loginResp.Request.URL.Path, "/admin/login") {
		t.Fatalf("expected redirect to admin dashboard after login, ended at %s (status %d)\n%s",
			loginResp.Request.URL.Path, loginResp.StatusCode, string(dashHTML)[:min(len(dashHTML), 300)])
	}

	// 3. Idempotent restart: changing env vars on an already-bootstrapped DB must be a no-op
	t.Setenv("TYPEDOCK_SITE_NAME", "Should Not Overwrite")
	t.Setenv("TYPEDOCK_ADMIN_PASSWORD", "short") // would fail validation if bootstrap ran again
	app2, err := newReloadableApp(wd, dataDir, nil)
	if err != nil {
		t.Fatalf("second startup should be idempotent, got error: %v", err)
	}
	defer app2.Close()

	ts2 := httptest.NewServer(app2)
	defer ts2.Close()
	resp2, err := http.Get(ts2.URL + "/")
	if err != nil {
		t.Fatalf("GET / after restart: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if !strings.Contains(string(body2), "Docker Zero-Touch Site") {
		t.Fatalf("site name should remain original after restart")
	}
}

func TestHeadlessEnvBootstrapValidation(t *testing.T) {
	wd, _ := filepath.Abs(".")

	t.Run("rejects short password", func(t *testing.T) {
		t.Setenv("TYPEDOCK_ADMIN_EMAIL", "ops@example.com")
		t.Setenv("TYPEDOCK_ADMIN_PASSWORD", "short")
		if _, err := newReloadableApp(wd, t.TempDir(), nil); err == nil {
			t.Fatal("expected error for short TYPEDOCK_ADMIN_PASSWORD")
		}
	})

	t.Run("rejects partial credentials", func(t *testing.T) {
		t.Setenv("TYPEDOCK_ADMIN_EMAIL", "ops@example.com")
		t.Setenv("TYPEDOCK_ADMIN_PASSWORD", "")
		if _, err := newReloadableApp(wd, t.TempDir(), nil); err == nil {
			t.Fatal("expected error when only TYPEDOCK_ADMIN_EMAIL is set")
		}
	})
}
