package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/backup"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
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
		"theme":                  {"default"},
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

func TestInstallWizardBackupChunkedUploadAndRestore(t *testing.T) {
	wd, _ := filepath.Abs(".")

	// 1. Create a portable backup ZIP from a populated source instance
	srcTmp := t.TempDir()
	srcCfg, err := core.LoadConfig(srcTmp, filepath.Join(srcTmp, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	if err := srcCfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	srcDB, err := db.Open(srcCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcDB.Close() }()
	if _, err := srcDB.Migrate(); err != nil {
		t.Fatal(err)
	}
	srcSite := content.NewSiteService(srcDB)
	_ = srcSite.Set("site.name", "Restored Wizard Journal", "general")
	_ = srcSite.Set("theme.active", "default", "theme")
	if err := srcDB.AddTranslationGroup("tg-w1", "post"); err != nil {
		t.Fatal(err)
	}
	now := core.NowUTC()
	if _, err := srcDB.Exec(`INSERT INTO posts (id, title, slug, post_type, status, body, translation_group_id, published_at, created_at, updated_at) VALUES ('post-w1', 'Recovered Post Title', 'recovered-post', 'post', 'published', '<p>Back online!</p>', 'tg-w1', ?, ?, ?)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcCfg.UploadsDir(), "2026"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcCfg.UploadsDir(), "2026", "banner.txt"), []byte("restored-upload"), 0o644); err != nil {
		t.Fatal(err)
	}

	created, err := backup.Create(context.Background(), srcCfg, srcDB, backup.CreateOptions{
		Components: []backup.Component{backup.ComponentContent, backup.ComponentSettings, backup.ComponentUploads},
		Note:       "disaster recovery test",
	})
	if err != nil {
		t.Fatalf("backup.Create: %v", err)
	}
	zipBytes, err := os.ReadFile(created.Path)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Boot a fresh uninstalled destination instance
	dstTmp := t.TempDir()
	webRoot := filepath.Join(dstTmp, "site")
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
	dataDir := filepath.Join(dstTmp, "storage")
	app, err := newReloadableApp(webRoot, dataDir, nil)
	if err != nil {
		t.Fatalf("newReloadableApp: %v", err)
	}
	defer app.Close()

	ts := httptest.NewServer(app)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Fetch /admin/install to obtain CSRF cookie + token
	resp, err := client.Get(ts.URL + "/admin/install")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/install: %v %d", err, resp.StatusCode)
	}
	pageBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	csrf := extractCSRF(t, string(pageBody))

	// 3. Upload ZIP in 2 chunks to /admin/install/backup-upload
	mid := len(zipBytes) / 2
	chunks := [][]byte{zipBytes[:mid], zipBytes[mid:]}
	uploadID := "deadbeef12345678"
	var stagedFile string
	for i, chunk := range chunks {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("upload_id", uploadID)
		_ = mw.WriteField("chunk_index", strconv.Itoa(i))
		_ = mw.WriteField("total_chunks", strconv.Itoa(len(chunks)))
		fw, err := mw.CreateFormFile("chunk", "backup.zip")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(chunk); err != nil {
			t.Fatal(err)
		}
		_ = mw.Close()

		req, err := http.NewRequest(http.MethodPost, ts.URL+"/admin/install/backup-upload", &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Accept", "application/json")
		upResp, err := client.Do(req)
		if err != nil {
			t.Fatalf("upload chunk %d: %v", i, err)
		}
		upBody, _ := io.ReadAll(upResp.Body)
		_ = upResp.Body.Close()
		if upResp.StatusCode != 200 {
			t.Fatalf("upload chunk %d status=%d body=%s", i, upResp.StatusCode, string(upBody))
		}
		var parsed struct {
			OK         bool   `json:"ok"`
			Done       bool   `json:"done"`
			StagedFile string `json:"staged_file"`
		}
		if err := json.Unmarshal(upBody, &parsed); err != nil || !parsed.OK {
			t.Fatalf("chunk %d JSON parse failed: %v body=%s", i, err, string(upBody))
		}
		if i == len(chunks)-1 {
			if !parsed.Done || parsed.StagedFile == "" {
				t.Fatalf("expected final chunk done=true with staged_file, got %+v", parsed)
			}
			stagedFile = parsed.StagedFile
		}
	}

	// 4. Submit install wizard in restore mode (without users -> create fresh admin)
	form := url.Values{
		"_csrf_token":            {csrf},
		"install_mode":           {"restore"},
		"backup_file":            {stagedFile},
		"restore_components":     {"content", "settings", "uploads"},
		"storage_mode":           {"local"},
		"db_driver":              {"sqlite"},
		"admin_name":             {"Recovery Admin"},
		"admin_email":            {"recovery@example.com"},
		"admin_password":         {"RecoveryPass123!"},
		"admin_password_confirm": {"RecoveryPass123!"},
	}
	resResp, err := client.PostForm(ts.URL+"/admin/install", form)
	if err != nil {
		t.Fatalf("POST /admin/install restore: %v", err)
	}
	_ = resResp.Body.Close()
	if resResp.StatusCode != http.StatusFound || resResp.Header.Get("Location") != "/admin/dashboard" {
		t.Fatalf("expected 302 -> /admin/dashboard, got %d %q", resResp.StatusCode, resResp.Header.Get("Location"))
	}

	// 5. Verify restored site renders on public homepage and upload file is present
	homeResp, err := client.Get(ts.URL + "/")
	if err != nil || homeResp.StatusCode != 200 {
		t.Fatalf("GET / after restore: %v %d", err, homeResp.StatusCode)
	}
	homeBody, _ := io.ReadAll(homeResp.Body)
	_ = homeResp.Body.Close()
	if !strings.Contains(string(homeBody), "Restored Wizard Journal") || !strings.Contains(string(homeBody), "Recovered Post Title") {
		t.Fatalf("homepage missing restored content: %s", string(homeBody)[:min(len(homeBody), 500)])
	}
	if b, err := os.ReadFile(filepath.Join(webRoot, "uploads", "2026", "banner.txt")); err != nil || string(b) != "restored-upload" {
		t.Fatalf("restored upload file mismatch: %q err=%v", string(b), err)
	}

	// 6. Verify backup-inspect and backup-upload are locked down (403) after installation
	lockResp, err := client.PostForm(ts.URL+"/admin/install/backup-inspect", url.Values{
		"_csrf_token": {csrf},
		"filename":    {"anything.zip"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = lockResp.Body.Close()
	if lockResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on backup-inspect after install, got %d", lockResp.StatusCode)
	}
}

func TestInstallWizardGetDoesNotRestoreAndFailureRemainsRetryable(t *testing.T) {
	wd, _ := filepath.Abs(".")

	// Create a portable backup archive containing an upload file and a post
	srcTmp := t.TempDir()
	srcCfg, err := core.LoadConfig(srcTmp, filepath.Join(srcTmp, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	if err := srcCfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	srcDB, err := db.Open(srcCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcDB.Close() }()
	if _, err := srcDB.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := srcDB.AddTranslationGroup("tg-retry", "post"); err != nil {
		t.Fatal(err)
	}
	now := core.NowUTC()
	if _, err := srcDB.Exec(`INSERT INTO posts (id, title, slug, post_type, status, body, translation_group_id, published_at, created_at, updated_at) VALUES ('p-retry', 'Retry OK', 'retry-ok', 'post', 'published', '<p>ok</p>', 'tg-retry', ?, ?, ?)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcCfg.UploadsDir(), "2026"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcCfg.UploadsDir(), "2026", "conflict.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	created, err := backup.Create(context.Background(), srcCfg, srcDB, backup.CreateOptions{
		Components: []backup.Component{backup.ComponentContent, backup.ComponentUploads},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Boot fresh destination instance and place backup ZIP into storage/backups/
	dstTmp := t.TempDir()
	webRoot := filepath.Join(dstTmp, "site")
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
	dataDir := filepath.Join(dstTmp, "storage")
	app, err := newReloadableApp(webRoot, dataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	ts := httptest.NewServer(app)
	defer ts.Close()

	serverZip := filepath.Join(dataDir, "backups", "manual-recovery.zip")
	rawZip, err := os.ReadFile(created.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(serverZip, rawZip, 0o600); err != nil {
		t.Fatal(err)
	}

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. GET /admin/install?install_mode=restore&backup_file=... MUST only render wizard (never execute restore)
	getResp, err := client.Get(ts.URL + "/admin/install?install_mode=restore&backup_file=manual-recovery.zip&admin_email=x@example.com&admin_password=StrongPass123!")
	if err != nil {
		t.Fatal(err)
	}
	getBody, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || !strings.Contains(string(getBody), "install-form") {
		t.Fatalf("expected GET /admin/install?install_mode=restore to render form 200, got %d", getResp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(webRoot, "uploads", "2026", "conflict.txt")); !os.IsNotExist(err) {
		t.Fatal("GET /admin/install?install_mode=restore must not extract files or mutate state")
	}
	csrf := extractCSRF(t, string(getBody))

	// 2. Introduce a filesystem conflict blocking uploads/2026/conflict.txt (a directory where a file belongs)
	conflictPath := filepath.Join(webRoot, "uploads", "2026", "conflict.txt")
	if err := os.MkdirAll(conflictPath, 0o755); err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"_csrf_token":            {csrf},
		"install_mode":           {"restore"},
		"backup_file":            {"manual-recovery.zip"},
		"restore_components":     {"content", "uploads"},
		"storage_mode":           {"local"},
		"db_driver":              {"sqlite"},
		"admin_name":             {"Retry Admin"},
		"admin_email":            {"retry@example.com"},
		"admin_password":         {"RetryPass123!"},
		"admin_password_confirm": {"RetryPass123!"},
	}
	failResp, err := client.PostForm(ts.URL+"/admin/install", form)
	if err != nil {
		t.Fatal(err)
	}
	failBody, _ := io.ReadAll(failResp.Body)
	_ = failResp.Body.Close()
	if failResp.StatusCode != http.StatusOK || !strings.Contains(string(failBody), "Backup restore failed") {
		t.Fatalf("expected restore error page on filesystem conflict, got status=%d", failResp.StatusCode)
	}

	// 3. Wizard MUST remain open (200 OK, NOT 302 -> /admin/login) so user can retry!
	retryGet, err := client.Get(ts.URL + "/admin/install")
	if err != nil {
		t.Fatal(err)
	}
	_ = retryGet.Body.Close()
	if retryGet.StatusCode != http.StatusOK {
		t.Fatalf("expected /admin/install to remain open (200) after failed restore, got %d %q", retryGet.StatusCode, retryGet.Header.Get("Location"))
	}

	// 4. Remove filesystem conflict and retry POST -> must succeed cleanly!
	if err := os.RemoveAll(conflictPath); err != nil {
		t.Fatal(err)
	}
	okResp, err := client.PostForm(ts.URL+"/admin/install", form)
	if err != nil {
		t.Fatal(err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusFound || okResp.Header.Get("Location") != "/admin/dashboard" {
		t.Fatalf("expected retry restore 302 -> /admin/dashboard, got %d %q", okResp.StatusCode, okResp.Header.Get("Location"))
	}
}
