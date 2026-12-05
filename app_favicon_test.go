package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestFaviconDefaultAndManagementE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")

	// Ensure on-disk favicon.svg stays in sync with embedded fallback.
	diskFav, err := os.ReadFile(filepath.Join(wd, "public", "admin", "assets", "img", "favicon.svg"))
	if err != nil {
		t.Fatalf("read public favicon.svg: %v", err)
	}
	if strings.TrimSpace(string(diskFav)) != strings.TrimSpace(core.DefaultFaviconSVG) {
		t.Fatalf("public/admin/assets/img/favicon.svg differs from core.DefaultFaviconSVG")
	}

	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.PublicDir = filepath.Join(tmp, "public") // intentionally empty to verify embedded fallback too
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	cfg.AppBasePath = "/sub"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		AdminEmail:    "admin@example.com",
		AdminPassword: "supersecret123",
		AdminName:     "Admin",
		SiteName:      "Favicon Test Site",
		WithDemo:      false,
	}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	base := srv.URL + "/sub"

	// 1. Default favicon on public homepage HTML
	resp, err := client.Get(base + "/")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: err=%v status=%d", err, resp.StatusCode)
	}
	homeHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if want := `<link rel="icon" href="/sub/admin/assets/img/favicon.svg">`; !strings.Contains(string(homeHTML), want) {
		t.Errorf("expected default favicon link %q in home HTML", want)
	}

	// 2. /favicon.ico, /favicon.svg, and /admin/assets/img/favicon.svg return embedded TypeDock SVG
	for _, p := range []string{"/favicon.ico", "/favicon.svg", "/admin/assets/img/favicon.svg"} {
		r, err := client.Get(base + p)
		if err != nil || r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: err=%v status=%d", p, err, r.StatusCode)
		}
		ct := r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if !strings.Contains(ct, "image/svg+xml") {
			t.Errorf("GET %s Content-Type = %q, want image/svg+xml", p, ct)
		}
		if !strings.Contains(string(body), "#1be0bb") {
			t.Errorf("GET %s body does not look like TypeDock favicon SVG", p)
		}
	}

	// 3. Login page (admin base.html) also includes the TypeDock favicon
	resp, err = client.Get(base + "/admin/login")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET login: err=%v status=%d", err, resp.StatusCode)
	}
	loginBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(loginBody), `/sub/admin/assets/img/favicon.svg`) {
		t.Errorf("expected TypeDock favicon link in admin login HTML")
	}
	csrf := extractCSRF(t, string(loginBody))

	resp, err = client.PostForm(base+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: err=%v status=%d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 4. General settings page renders favicon picker UI
	resp, err = client.Get(base + "/admin/settings/general")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings/general: err=%v status=%d", err, resp.StatusCode)
	}
	settingsBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(settingsBody), `id="favicon-field"`) || !strings.Contains(string(settingsBody), `favicon-picker.js`) {
		t.Fatalf("expected favicon picker UI and script in settings_general.html")
	}
	csrf = extractCSRF(t, string(settingsBody))

	// 5. Upload a custom .ico file via admin media upload API
	icoBytes := make([]byte, 32)
	icoBytes[0], icoBytes[1] = 0x00, 0x00
	icoBytes[2], icoBytes[3] = 0x01, 0x00
	icoBytes[4], icoBytes[5] = 0x01, 0x00
	icoBytes[6], icoBytes[7] = 16, 16
	icoBytes[24] = 0x42 // marker byte to assert exact file served

	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("_csrf_token", csrf)
	fw, _ := mw.CreateFormFile("file", "brand.ico")
	_, _ = fw.Write(icoBytes)
	_ = mw.Close()

	upReq, _ := http.NewRequest(http.MethodPost, base+"/admin/api/media/upload", &mp)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err = client.Do(upReq)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("upload ico failed: err=%v status=%d", err, resp.StatusCode)
	}
	var upResp struct {
		OK    bool `json:"ok"`
		Media struct {
			ID       string `json:"id"`
			Path     string `json:"path"`
			URL      string `json:"url"`
			MimeType string `json:"mime_type"`
		} `json:"media"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&upResp); err != nil {
		t.Fatalf("decode upload resp: %v", err)
	}
	resp.Body.Close()
	if !upResp.OK || upResp.Media.ID == "" || upResp.Media.MimeType != "image/x-icon" {
		t.Fatalf("unexpected upload resp: %+v", upResp)
	}

	// 6. Save custom favicon in general settings
	resp, err = client.PostForm(base+"/admin/settings/general", url.Values{
		"_csrf_token":         {csrf},
		"site_name":           {"Favicon Test Site"},
		"site_description":    {"Desc"},
		"site_language":       {"en"},
		"admin_locale":        {"auto"},
		"site_timezone":       {"UTC"},
		"home_mode":           {"archive"},
		"home_page_id":        {""},
		"posts_archive_slug":  {"posts"},
		"posts_archive_label": {"Posts"},
		"post_permalink_mode": {"archive"},
		"posts_per_page":      {"10"},
		"favicon_media_id":    {upResp.Media.ID},
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST settings/general: err=%v status=%d", err, resp.StatusCode)
	}
	settingsAfter, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(settingsAfter), `value="`+upResp.Media.ID+`"`) {
		t.Errorf("expected saved favicon_media_id %q in settings form", upResp.Media.ID)
	}
	csrf = extractCSRF(t, string(settingsAfter))

	// 7. Public homepage now points to uploaded favicon, and /favicon.ico serves its exact bytes
	resp, err = client.Get(base + "/")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / after custom favicon: err=%v status=%d", err, resp.StatusCode)
	}
	homeHTML, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	wantLink := `<link rel="icon" href="/sub/uploads/` + upResp.Media.Path + `">`
	if !strings.Contains(string(homeHTML), wantLink) {
		t.Errorf("expected custom favicon link %q in home HTML", wantLink)
	}

	resp, err = client.Get(base + "/favicon.ico")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /favicon.ico after custom: err=%v status=%d", err, resp.StatusCode)
	}
	gotICO, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(gotICO, icoBytes) {
		t.Errorf("/favicon.ico did not serve the custom uploaded ICO bytes")
	}

	// 8. Reset favicon back to default (empty favicon_media_id)
	resp, err = client.PostForm(base+"/admin/settings/general", url.Values{
		"_csrf_token":         {csrf},
		"site_name":           {"Favicon Test Site"},
		"site_description":    {"Desc"},
		"site_language":       {"en"},
		"admin_locale":        {"auto"},
		"site_timezone":       {"UTC"},
		"home_mode":           {"archive"},
		"home_page_id":        {""},
		"posts_archive_slug":  {"posts"},
		"posts_archive_label": {"Posts"},
		"post_permalink_mode": {"archive"},
		"posts_per_page":      {"10"},
		"favicon_media_id":    {""},
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST settings/general reset: err=%v status=%d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = client.Get(base + "/")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / after reset: err=%v status=%d", err, resp.StatusCode)
	}
	homeHTML, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if want := `<link rel="icon" href="/sub/admin/assets/img/favicon.svg">`; !strings.Contains(string(homeHTML), want) {
		t.Errorf("expected homepage to revert to default favicon %q", want)
	}

	resp, err = client.Get(base + "/favicon.ico")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /favicon.ico after reset: err=%v status=%d", err, resp.StatusCode)
	}
	resetBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(resetBody), "#1be0bb") {
		t.Errorf("expected /favicon.ico to revert to TypeDock default SVG")
	}
}
