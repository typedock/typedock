package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestInstallerExternalStorageAndHotReload(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()

	// Simulate shared hosting directory layout: <tmp>/example.com/public_html/blog
	webRoot := filepath.Join(tmp, "example.com", "public_html", "blog")
	if err := os.MkdirAll(webRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"themes", "plugins"} {
		if err := os.Symlink(filepath.Join(wd, sub), filepath.Join(webRoot, sub)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(wd, "public", "admin"), filepath.Join(webRoot, "admin")); err != nil {
		t.Fatal(err)
	}

	// 1. Verify SuggestExternalDataDir proposes path outside public_html
	suggested, writable := core.SuggestExternalDataDir(webRoot)
	wantSuggested := filepath.Join(tmp, "example.com", "blog-storage")
	if suggested != wantSuggested || !writable {
		t.Fatalf("SuggestExternalDataDir = (%q, %v), want (%q, true)", suggested, writable, wantSuggested)
	}
	if core.IsUnderPublicHTML(suggested) {
		t.Fatalf("suggested external dir %q should be outside public_html", suggested)
	}

	app, err := newReloadableApp(webRoot, "", nil)
	if err != nil {
		t.Fatalf("newReloadableApp: %v", err)
	}
	defer app.Close()

	ts := httptest.NewServer(app)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	noRedirect := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 2. Uninstalled GET / must redirect to /admin/install
	resp, err := noRedirect.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/admin/install" {
		t.Fatalf("expected 302 -> /admin/install, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 3. GET /admin/install shows suggested external storage path
	resp, err = client.Get(ts.URL + "/admin/install")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/install: %v %d", err, resp.StatusCode)
	}
	installHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(installHTML), wantSuggested) {
		t.Fatalf("install page missing suggested external storage path %q", wantSuggested)
	}
	csrf := extractCSRF(t, string(installHTML))

	// 4. POST /admin/install/test-db validates external storage outside webroot
	resp, err = client.PostForm(ts.URL+"/admin/install/test-db", url.Values{
		"_csrf_token":       {csrf},
		"storage_mode":      {"external"},
		"external_data_dir": {wantSuggested},
		"db_driver":         {"sqlite"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/install/test-db: %v %d", err, resp.StatusCode)
	}
	var testRes struct {
		OK             bool   `json:"ok"`
		OutsideWebroot bool   `json:"outside_webroot"`
		ResolvedDir    string `json:"resolved_data_dir"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&testRes); err != nil {
		t.Fatalf("decode test-db: %v", err)
	}
	resp.Body.Close()
	if !testRes.OK || !testRes.OutsideWebroot || testRes.ResolvedDir != wantSuggested {
		t.Fatalf("unexpected test-db response: %+v", testRes)
	}

	// 5. Submit install with external storage -> writes split config.json + hot-reloads + auto-logins
	resp, err = client.PostForm(ts.URL+"/admin/install", url.Values{
		"_csrf_token":            {csrf},
		"storage_mode":           {"external"},
		"external_data_dir":      {wantSuggested},
		"db_driver":              {"sqlite"},
		"site_name":              {"Secure External Storage Site"},
		"site_description":       {"DB lives outside public_html"},
		"theme":                  {"kinari"},
		"admin_name":             {"Admin User"},
		"admin_email":            {"admin@example.com"},
		"admin_password":         {"StrongPass123!"},
		"admin_password_confirm": {"StrongPass123!"},
		"with_demo":              {"1"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/install: %v %d", err, resp.StatusCode)
	}
	dashBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(dashBody), "Dashboard") {
		t.Fatalf("expected auto-login redirect to Dashboard after hot-reload, got:\n%s", string(dashBody)[:min(len(dashBody), 500)])
	}

	// 6. Verify split config.json (pointer only in webRoot, full config in external storage) and external cms.db + .secrets.json exist
	pointerBytes, err := os.ReadFile(filepath.Join(webRoot, "config.json"))
	if err != nil {
		t.Fatalf("expected pointer config.json to be written: %v", err)
	}
	pointerStr := string(pointerBytes)
	if !strings.Contains(pointerStr, wantSuggested) {
		t.Fatalf("expected pointer config.json to reference %s, got:\n%s", wantSuggested, pointerStr)
	}
	for _, forbidden := range []string{"session_secret", "app_key", "db_pass", "db_token"} {
		if strings.Contains(pointerStr, forbidden) {
			t.Fatalf("pointer config.json under webRoot must not contain secret field %q:\n%s", forbidden, pointerStr)
		}
	}
	if _, err := os.Stat(filepath.Join(wantSuggested, "config.json")); err != nil {
		t.Fatalf("expected private config.json at %s: %v", wantSuggested, err)
	}
	if _, err := os.Stat(filepath.Join(wantSuggested, "cms.db")); err != nil {
		t.Fatalf("expected external cms.db at %s: %v", wantSuggested, err)
	}
	if _, err := os.Stat(filepath.Join(wantSuggested, ".secrets.json")); err != nil {
		t.Fatalf("expected external .secrets.json at %s: %v", wantSuggested, err)
	}

	// 7. Public homepage now renders installed site directly from hot-reloaded external DB
	resp, err = client.Get(ts.URL + "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET / after install: %v %d", err, resp.StatusCode)
	}
	homeBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(homeBody), "Secure External Storage Site") {
		t.Fatalf("homepage did not render from hot-reloaded external DB")
	}

	// 8. POST /admin/install/test-db must be locked down (403) after installation
	resp, err = client.PostForm(ts.URL+"/admin/install/test-db", url.Values{
		"_csrf_token":  {csrf},
		"storage_mode": {"local"},
		"db_driver":    {"sqlite"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on test-db after install, got %d", resp.StatusCode)
	}
}

func TestInstallerBrowserLanguageDetection(t *testing.T) {
	wd, _ := filepath.Abs(".")
	dataDir := t.TempDir()

	app, err := newReloadableApp(wd, dataDir, nil)
	if err != nil {
		t.Fatalf("newReloadableApp: %v", err)
	}
	defer app.Close()

	ts := httptest.NewServer(app)
	defer ts.Close()

	// Default (English / no Accept-Language) renders English wizard
	reqEn, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin/install", nil)
	reqEn.Header.Set("Accept-Language", "en-US,en;q=0.9")
	respEn, err := http.DefaultClient.Do(reqEn)
	if err != nil {
		t.Fatal(err)
	}
	bodyEn, _ := io.ReadAll(respEn.Body)
	respEn.Body.Close()
	if !strings.Contains(string(bodyEn), "TypeDock Setup Wizard") {
		t.Fatalf("expected English installer wizard, got:\n%s", string(bodyEn)[:min(len(bodyEn), 400)])
	}

	// Unsupported browser language falls back to English
	reqFr, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin/install", nil)
	reqFr.Header.Set("Accept-Language", "fr-FR,fr;q=0.9")
	respFr, err := http.DefaultClient.Do(reqFr)
	if err != nil {
		t.Fatal(err)
	}
	bodyFr, _ := io.ReadAll(respFr.Body)
	respFr.Body.Close()
	if !strings.Contains(string(bodyFr), "TypeDock Setup Wizard") {
		t.Fatalf("expected English fallback for unsupported Accept-Language")
	}

	// Japanese browser renders Japanese wizard
	reqJa, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin/install", nil)
	reqJa.Header.Set("Accept-Language", "ja-JP,ja;q=0.9,en;q=0.8")
	respJa, err := http.DefaultClient.Do(reqJa)
	if err != nil {
		t.Fatal(err)
	}
	bodyJa, _ := io.ReadAll(respJa.Body)
	respJa.Body.Close()
	if !strings.Contains(string(bodyJa), "TypeDock セットアップウィザード") {
		t.Fatalf("expected Japanese installer wizard for ja-JP browser")
	}

	// Query parameter ?lang=en overrides Japanese Accept-Language
	reqOverride, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin/install?lang=en", nil)
	reqOverride.Header.Set("Accept-Language", "ja-JP,ja;q=0.9")
	respOv, err := http.DefaultClient.Do(reqOverride)
	if err != nil {
		t.Fatal(err)
	}
	bodyOv, _ := io.ReadAll(respOv.Body)
	respOv.Body.Close()
	if !strings.Contains(string(bodyOv), "TypeDock Setup Wizard") {
		t.Fatalf("expected ?lang=en to override Accept-Language")
	}
}
