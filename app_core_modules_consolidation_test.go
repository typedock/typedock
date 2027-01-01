package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/backup"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
)

func makeLargeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 3) % 256), G: uint8((y * 5) % 256), B: 140, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makeReservedSlugPluginZip(t *testing.T, slug string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		slug + "/plugin.json": `{"slug":"` + slug + `","name":"Fake ` + slug + `","version":"1.0.0","entry":"plugin.js"}`,
		slug + "/plugin.js":   `function boot(ctx) {}`,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newAdminTestClient(t *testing.T, followRedirects bool) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Jar: jar}
	if !followRedirects {
		c.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return c
}

func loginTestAdmin(t *testing.T, client *http.Client, baseURL, email, password string) string {
	t.Helper()
	resp, err := client.Get(baseURL + "/admin/login")
	if err != nil {
		t.Fatalf("GET /admin/login: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/login status = %d", resp.StatusCode)
	}
	csrf := extractCSRF(t, string(body))

	resp2, err := client.PostForm(baseURL+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {email},
		"password":    {password},
	})
	if err != nil {
		t.Fatalf("POST /admin/login: %v", err)
	}
	dashBody, err := io.ReadAll(resp2.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp2.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/login status = %d body=%s", resp2.StatusCode, string(dashBody))
	}
	return extractCSRF(t, string(dashBody))
}

func postMultipartForm(
	t *testing.T,
	client *http.Client,
	targetURL string,
	fields map[string]string,
	fileField, fileName string,
	fileBytes []byte,
) (int, string, http.Header) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if fileField != "" {
		fw, err := mw.CreateFormFile(fileField, fileName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(fileBytes); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, targetURL, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", targetURL, err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body), resp.Header
}

func setupStandardCoreTestServer(t *testing.T, basePath string) (*httptest.Server, *core.Config, *db.DB, string) {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	cfg := core.DefaultConfig(cwd)
	cfg.DataDir = filepath.Join(tmp, "storage")
	cfg.PublicDir = filepath.Join(tmp, "public")
	cfg.DBDriver = "sqlite"
	cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "cms.db")
	cfg.AppBasePath = core.NormalizeBasePath(basePath)
	cfg.AppKey = "base64:0123456789abcdef0123456789abcdef"
	cfg.SessionSecret = "base64:fedcba9876543210fedcba9876543210"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("close db: %v", closeErr)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Standard Core Test",
		AdminName:     "Admin",
		AdminEmail:    "admin@example.com",
		AdminPassword: "password12345",
		WithDemo:      true,
	}); err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, _, _, err := buildApp(cfg, database, logger, nil, true)
	if err != nil {
		t.Fatalf("buildApp: %v", err)
	}
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, cfg, database, ts.URL + cfg.AppBasePath
}

func TestC01C02PluginsCleanupLegacySlugsAndRedirects(t *testing.T) {
	_, cfg, database, _ := setupStandardCoreTestServer(t, "/blog")

	// Seed all 4 legacy native slugs into plugins.enabled to verify silent ignore on boot & listing.
	siteSvc := content.NewSiteService(database)
	if err := siteSvc.Set("plugins.enabled", []string{"backup", "cloud-storage", "image-optimizer", "import-wordpress"}, "plugins"); err != nil {
		t.Fatal(err)
	}

	// Rebuild app with legacy plugins.enabled present in DB.
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, _, _, err := buildApp(cfg, database, logger, nil, true)
	if err != nil {
		t.Fatalf("buildApp with legacy plugins.enabled failed: %v", err)
	}
	ts2 := httptest.NewServer(handler)
	defer ts2.Close()
	base := ts2.URL + "/blog"

	// /readyz must remain 200 OK.
	readyResp, err := http.Get(ts2.URL + "/blog/readyz")
	if err != nil {
		t.Fatal(err)
	}
	if err := readyResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if readyResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /readyz = %d, want 200", readyResp.StatusCode)
	}

	client := newAdminTestClient(t, true)
	csrf := loginTestAdmin(t, client, base, "admin@example.com", "password12345")

	// C01: /admin/plugins shows drop-in JS plugins, never shows the 4 former native modules.
	resp, err := client.Get(base + "/admin/plugins")
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/plugins = %d", resp.StatusCode)
	}
	html := string(bodyBytes)
	if !strings.Contains(html, "URL Redirects") {
		t.Fatal("expected JS drop-in plugin URL Redirects on /admin/plugins")
	}
	for _, forbidden := range []string{"Cloud Storage (S3 / R2)", "Image Optimizer", "WordPress WXR Importer", "Backup &amp; Export", "Built-in Modules"} {
		if strings.Contains(html, forbidden) {
			t.Errorf("C01 failed: /admin/plugins must not display %q", forbidden)
		}
	}

	// Reserved slug protection: uploading a third-party ZIP using any of the 4 reserved slugs must fail.
	for _, slug := range plugin.ReservedNativeSlugs() {
		rawZip := makeReservedSlugPluginZip(t, slug)
		code, respBody, _ := postMultipartForm(t, client, base+"/admin/plugins/upload", map[string]string{
			"_csrf_token": csrf,
		}, "plugin_zip", slug+".zip", rawZip)
		if code != http.StatusOK || !strings.Contains(respBody, "reserved") {
			t.Fatalf("expected reserved slug %q upload rejected, got status=%d", slug, code)
		}
	}

	// C02: Legacy native URLs return 302 redirecting to the new Settings URLs (honoring /blog base path).
	noRedir := &http.Client{
		Jar: client.Jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	redirects := map[string]string{
		"/admin/plugins/cloud-storage":    "/blog/admin/settings/media",
		"/admin/plugins/image-optimizer":  "/blog/admin/settings/media#image-optimizer",
		"/admin/plugins/import-wordpress": "/blog/admin/settings/data#import",
		"/admin/plugins/backup":           "/blog/admin/settings/data#backup",
	}
	for oldPath, wantLoc := range redirects {
		r, err := noRedir.Get(base + oldPath)
		if err != nil {
			t.Fatalf("GET %s: %v", oldPath, err)
		}
		if err := r.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if r.StatusCode != http.StatusFound || r.Header.Get("Location") != wantLoc {
			t.Fatalf("C02 failed for %s: status=%d location=%q, want 302 %q", oldPath, r.StatusCode, r.Header.Get("Location"), wantLoc)
		}
	}
}

func TestC03ImageOptimizerToggleAndLegacyFallback(t *testing.T) {
	_, cfg, database, base := setupStandardCoreTestServer(t, "")
	siteSvc := content.NewSiteService(database)

	// 1. Fresh site: image-optimizer defaults to ON (including WebP & responsive thumbnails).
	stDefault := native.LoadImageOptimizerSettings(siteSvc)
	if !stDefault.Enabled || !stDefault.ConvertWebP || !stDefault.GenerateThumbnails {
		t.Fatalf("C03: expected image-optimizer defaults ON on fresh site, got %+v", stDefault)
	}

	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	wireCoreModules(cfg, database, siteSvc, mediaSvc, nil, nil)

	largeJPG := makeLargeTestJPEG(t, 1200, 800)
	if err := siteSvc.Set("plugin.image-optimizer.max_width", 400, "plugin:image-optimizer"); err != nil {
		t.Fatal(err)
	}
	it1, err := mediaSvc.Upload("orig1.jpg", bytes.NewReader(largeJPG), "", "")
	if err != nil {
		t.Fatalf("upload 1: %v", err)
	}
	if it1.Width != 400 || it1.MimeType != "image/webp" {
		t.Fatalf("C03: expected resized 400px WebP by default, got width=%d mime=%q", it1.Width, it1.MimeType)
	}

	// 2. Legacy plugins.enabled containing "image-optimizer" remains ON until explicitly disabled.
	if err := siteSvc.Set("plugins.enabled", []string{"image-optimizer"}, "plugins"); err != nil {
		t.Fatal(err)
	}
	if !native.IsImageOptimizerEnabled(siteSvc) {
		t.Fatal("C03: expected image-optimizer enabled with legacy plugins.enabled")
	}
	it2, err := mediaSvc.Upload("orig2.jpg", bytes.NewReader(largeJPG), "", "")
	if err != nil {
		t.Fatalf("upload 2: %v", err)
	}
	if it2.Width != 400 {
		t.Fatalf("C03: expected resized 400px while enabled, got %d", it2.Width)
	}

	// 3. Explicit toggle OFF via admin form overrides legacy plugins.enabled.
	client := newAdminTestClient(t, true)
	csrf := loginTestAdmin(t, client, base, "admin@example.com", "password12345")

	resp, err := client.PostForm(base+"/admin/settings/media/optimizer", url.Values{
		"_csrf_token":  {csrf},
		"max_width":    {"500"},
		"jpeg_quality": {"78"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST optimizer OFF status = %d", resp.StatusCode)
	}
	siteSvc.InvalidateCache()
	if native.IsImageOptimizerEnabled(siteSvc) {
		t.Fatal("C03: explicit toggle OFF must override legacy plugins.enabled")
	}
	it3, err := mediaSvc.Upload("orig3.jpg", bytes.NewReader(largeJPG), "", "")
	if err != nil {
		t.Fatalf("upload 3: %v", err)
	}
	if it3.Width != 1200 {
		t.Fatalf("C03: expected unresized 1200px after explicit OFF, got %d", it3.Width)
	}

	// 4. Explicit toggle ON via admin form persists enabled=1, max_width=500, jpeg_quality=78 and optimizes uploads.
	resp2, err := client.PostForm(base+"/admin/settings/media/optimizer", url.Values{
		"_csrf_token":  {csrf},
		"enabled":      {"1"},
		"max_width":    {"500"},
		"jpeg_quality": {"78"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp2.Body.Close(); err != nil {
		t.Fatal(err)
	}
	siteSvc.InvalidateCache()
	if !native.IsImageOptimizerEnabled(siteSvc) {
		t.Fatal("C03: expected optimizer enabled after explicit ON")
	}
	it4, err := mediaSvc.Upload("orig4.jpg", bytes.NewReader(largeJPG), "", "")
	if err != nil {
		t.Fatalf("upload 4: %v", err)
	}
	if it4.Width != 500 {
		t.Fatalf("C03: expected resized 500px after explicit ON, got %d", it4.Width)
	}

	// 5. Batch optimize in standard mode succeeds.
	resp3, err := client.PostForm(base+"/admin/settings/media/optimizer/optimize-all", url.Values{
		"_csrf_token": {csrf},
	})
	if err != nil {
		t.Fatal(err)
	}
	batchBody, err := io.ReadAll(resp3.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp3.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp3.StatusCode != http.StatusOK || !strings.Contains(string(batchBody), "Optimized") {
		t.Fatalf("C03: optimize-all failed: status=%d", resp3.StatusCode)
	}
}

func TestC04StandardMediaSettingsS3SaveSecretPreservationTestAndOffload(t *testing.T) {
	var (
		mu       sync.Mutex
		s3Stored = map[string][]byte{}
		headHits int
	)
	fakeS3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodHead, http.MethodGet:
			headHits++
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			raw, _ := io.ReadAll(r.Body)
			s3Stored[r.URL.Path] = raw
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			delete(s3Stored, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer fakeS3.Close()

	prevHTTP := mediaStorageHTTPClientOverride
	mediaStorageHTTPClientOverride = fakeS3.Client()
	defer func() { mediaStorageHTTPClientOverride = prevHTTP }()

	_, cfg, database, base := setupStandardCoreTestServer(t, "")
	client := newAdminTestClient(t, true)
	csrf := loginTestAdmin(t, client, base, "admin@example.com", "password12345")

	// 1. Upgrade compatibility: complete S3 credentials stored in DB while cloud-storage is
	// absent from plugins.enabled (disabled prior to upgrade) must keep uploads local.
	siteSvc := content.NewSiteService(database)
	for k, v := range map[string]string{
		"plugin.cloud-storage.endpoint":   fakeS3.URL,
		"plugin.cloud-storage.region":     "auto",
		"plugin.cloud-storage.bucket":     "media-bucket",
		"plugin.cloud-storage.prefix":     "site-a",
		"plugin.cloud-storage.access_key": "AKIA-PREEXISTING",
		"plugin.cloud-storage.secret_key": "SECRET-PREEXISTING",
		"plugin.cloud-storage.path_style": "1",
	} {
		if err := siteSvc.Set(k, v, "plugin:cloud-storage"); err != nil {
			t.Fatal(err)
		}
	}
	if native.IsCloudStorageEnabled(siteSvc) {
		t.Fatal("C04: pre-existing disabled cloud-storage must remain disabled after upgrade")
	}

	pngBytes := makeMinimalPNG(t)
	code, _, _ := postMultipartForm(t, client, base+"/admin/media/upload", map[string]string{
		"_csrf_token": csrf,
	}, "file", "local-fallback.png", pngBytes)
	if code != http.StatusOK {
		t.Fatalf("local fallback upload status = %d", code)
	}
	var localPath string
	if err := database.QueryRow(`SELECT path FROM media WHERE original_filename = 'local-fallback.png'`).Scan(&localPath); err != nil {
		t.Fatalf("query local fallback media: %v", err)
	}
	if strings.HasPrefix(localPath, "http") {
		t.Fatalf("expected local relative path while cloud-storage is disabled, got %q", localPath)
	}
	mu.Lock()
	preStoredCount := len(s3Stored)
	mu.Unlock()
	if preStoredCount != 0 {
		t.Fatalf("disabled cloud-storage must not upload to S3; got %d object(s)", preStoredCount)
	}

	// 2. Explicitly select S3/R2 storage driver on /admin/settings/media and save credentials.
	resp, err := client.PostForm(base+"/admin/settings/media/storage", url.Values{
		"_csrf_token":    {csrf},
		"storage_driver": {"s3"},
		"endpoint":       {fakeS3.URL},
		"region":         {"auto"},
		"bucket":         {"media-bucket"},
		"prefix":         {"site-a"},
		"access_key":     {"AKIA-STANDARD"},
		"secret_key":     {"SECRET-INITIAL-VALUE"},
		"public_url":     {"https://cdn.example.com"},
		"path_style":     {"1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save storage config status = %d", resp.StatusCode)
	}

	// 3. Re-save with blank secret_key must preserve existing secret key.
	resp2, err := client.PostForm(base+"/admin/settings/media/storage", url.Values{
		"_csrf_token":    {csrf},
		"storage_driver": {"s3"},
		"endpoint":       {fakeS3.URL},
		"region":         {"auto"},
		"bucket":         {"media-bucket"},
		"prefix":         {"site-a"},
		"access_key":     {"AKIA-STANDARD"},
		"secret_key":     {""},
		"public_url":     {"https://cdn.example.com"},
		"path_style":     {"1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp2.Body.Close(); err != nil {
		t.Fatal(err)
	}
	siteSvc.InvalidateCache()
	if got := siteSvc.GetString("plugin.cloud-storage.secret_key", ""); got != "SECRET-INITIAL-VALUE" {
		t.Fatalf("C04: blank secret_key overwrote stored secret; got %q", got)
	}

	// 4. Connection test succeeds against mock S3 server.
	resp3, err := client.PostForm(base+"/admin/settings/media/storage/test", url.Values{
		"_csrf_token": {csrf},
	})
	if err != nil {
		t.Fatal(err)
	}
	testBody, err := io.ReadAll(resp3.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp3.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp3.StatusCode != http.StatusOK || !strings.Contains(string(testBody), "Bucket connection succeeded") {
		t.Fatalf("C04: storage connection test failed: status=%d", resp3.StatusCode)
	}
	mu.Lock()
	gotHeads := headHits
	mu.Unlock()
	if gotHeads == 0 {
		t.Fatal("C04: expected connection test to contact mock S3 server")
	}

	// 5. Uploading media now offloads to mock S3 and stores CDN URL.
	code, _, _ = postMultipartForm(t, client, base+"/admin/media/upload", map[string]string{
		"_csrf_token": csrf,
	}, "file", "offloaded.png", pngBytes)
	if code != http.StatusOK {
		t.Fatalf("offload upload status = %d", code)
	}
	var offloadedPath string
	if err := database.QueryRow(`SELECT path FROM media WHERE original_filename = 'offloaded.png'`).Scan(&offloadedPath); err != nil {
		t.Fatalf("query offloaded media: %v", err)
	}
	if !strings.HasPrefix(offloadedPath, "https://cdn.example.com/uploads/") {
		t.Fatalf("C04: expected offloaded CDN URL, got %q", offloadedPath)
	}
	mu.Lock()
	storedCount := len(s3Stored)
	mu.Unlock()
	if storedCount != 1 {
		t.Fatalf("C04: expected 1 object uploaded to mock S3, got %d", storedCount)
	}

	// 6. Switching storage_driver back to local preserves S3 credentials and keeps new uploads local.
	resp4, err := client.PostForm(base+"/admin/settings/media/storage", url.Values{
		"_csrf_token":    {csrf},
		"storage_driver": {"local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp4.Body.Close(); err != nil {
		t.Fatal(err)
	}
	siteSvc.InvalidateCache()
	if native.IsCloudStorageEnabled(siteSvc) {
		t.Fatal("C04: expected cloud-storage disabled after switching back to local")
	}
	if got := siteSvc.GetString("plugin.cloud-storage.secret_key", ""); got != "SECRET-INITIAL-VALUE" {
		t.Fatalf("C04: switching to local must preserve stored S3 secret, got %q", got)
	}
	code, _, _ = postMultipartForm(t, client, base+"/admin/media/upload", map[string]string{
		"_csrf_token": csrf,
	}, "file", "back-to-local.png", pngBytes)
	if code != http.StatusOK {
		t.Fatalf("back-to-local upload status = %d", code)
	}
	var backLocalPath string
	if err := database.QueryRow(`SELECT path FROM media WHERE original_filename = 'back-to-local.png'`).Scan(&backLocalPath); err != nil {
		t.Fatalf("query back-to-local media: %v", err)
	}
	if strings.HasPrefix(backLocalPath, "http") {
		t.Fatalf("C04: expected local path after switching driver to local, got %q", backLocalPath)
	}
	_ = cfg
}

func TestC05C06C07ManagedModeMediaDataImportAndBackupPolicy(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	// First create a realistic portable backup ZIP from a source standard-mode site (with posts, page, media, SEO, user, mail, secret).
	srcTmp := t.TempDir()
	srcCfg := core.DefaultConfig(cwd)
	srcCfg.DataDir = filepath.Join(srcTmp, "storage")
	srcCfg.PublicDir = filepath.Join(srcTmp, "public")
	srcCfg.DBDriver = "sqlite"
	srcCfg.DBSQLitePath = filepath.Join(srcCfg.DataDir, "src.db")
	srcCfg.AppURL = "https://old-standard.example.com"
	srcCfg.AppKey = "base64:11111111111111111111111111111111"
	srcCfg.SessionSecret = "base64:22222222222222222222222222222222"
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
	srcAdminID, err := srcDB.SeedInitial(db.SeedOptions{
		SiteName:        "Migrated From Standard",
		SiteDescription: "Imported description",
		AdminName:       "Old Admin",
		AdminEmail:      "old-admin@example.com",
		AdminPassword:   "oldpassword123",
		WithDemo:        false,
	})
	if err != nil {
		t.Fatal(err)
	}
	srcSite := content.NewSiteService(srcDB)
	_ = srcSite.Set("mail.smtp_host", "smtp.old.example.com", "mail")
	_ = srcSite.Set("plugin.cloud-storage.secret_key", "OLD-SITE-SECRET-MUST-NOT-IMPORT", "plugin:cloud-storage")
	srcMedia := media.NewService(srcDB, srcCfg.UploadsDir(), srcCfg.UploadMaxBytes)
	srcImg, err := srcMedia.Upload("hero-backup.png", bytes.NewReader(makeMinimalPNG(t)), srcAdminID, "")
	if err != nil {
		t.Fatalf("upload src media: %v", err)
	}
	srcPosts := content.NewPostService(srcDB)
	if _, err := srcPosts.Create(content.PostInput{
		PostType:     "post",
		Title:        "Migrated Backup Post",
		Slug:         "migrated-backup-post",
		Status:       "published",
		AuthorID:     srcAdminID,
		Body:         `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hello from backup"}]},{"type":"image","attrs":{"src":"` + srcImg.CanonicalURL + `","alt":"Hero"}}]}`,
		BodyMarkdown: "Hello from backup ![Hero](" + srcImg.CanonicalURL + ")",
		OGImageID:    srcImg.ID,
	}); err != nil {
		t.Fatalf("create src post: %v", err)
	}
	if _, err := srcPosts.Create(content.PostInput{
		PostType: "page",
		Title:    "Migrated About Page",
		Slug:     "migrated-about",
		Status:   "published",
		AuthorID: srcAdminID,
		Body:     `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"About us"}]}]}`,
	}); err != nil {
		t.Fatalf("create src page: %v", err)
	}
	bakZipPath := filepath.Join(srcTmp, "standard-export.zip")
	if _, err := backup.Create(context.Background(), srcCfg, srcDB, backup.CreateOptions{
		Components: []backup.Component{
			backup.ComponentContent,
			backup.ComponentSettings,
			backup.ComponentMediaMeta,
			backup.ComponentUploads,
			backup.ComponentUsers,
			backup.ComponentMail,
		},
		OutputPath:     bakZipPath,
		ExcludeBundled: true,
	}); err != nil {
		t.Fatalf("create source backup zip: %v", err)
	}
	bakZipBytes, err := os.ReadFile(bakZipPath)
	if err != nil {
		t.Fatal(err)
	}

	// Start a managed-mode target server with fake object storage and a mock WXR image server.
	wxrImgServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(makeMinimalPNG(t))
	}))
	defer wxrImgServer.Close()

	storage := newFakeStatelessStorage()
	prevStorage := statelessStorageOverride
	statelessStorageOverride = storage
	defer func() { statelessStorageOverride = prevStorage }()

	prevImportHTTP := importHTTPClientOverride
	importHTTPClientOverride = wxrImgServer.Client()
	defer func() { importHTTPClientOverride = prevImportHTTP }()

	managedTmp := t.TempDir()
	dataDir := filepath.Join(managedTmp, "persistent")
	workDir := filepath.Join(managedTmp, "work")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TYPEDOCK_MODE", "managed")
	t.Setenv("TYPEDOCK_DATA_DIR", dataDir)
	t.Setenv("TYPEDOCK_WORK_DIR", workDir)
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("APP_ENV", "production")
	t.Setenv("APP_URL", "https://managed-target.example.com")
	t.Setenv("APP_KEY", "base64:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	t.Setenv("SESSION_SECRET", "base64:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	t.Setenv("TYPEDOCK_MEDIA_URI", "s3://managed-bucket/tenant-1/")
	t.Setenv("TYPEDOCK_MEDIA_BASE_URL", "https://cdn.managed.example.com/tenant-1")
	t.Setenv("S3_AUTH", "sigv4")
	t.Setenv("S3_ENDPOINT", "https://acct.r2.cloudflarestorage.com")
	t.Setenv("S3_REGION", "auto")
	t.Setenv("S3_ACCESS_KEY", "MANAGED_AK_DO_NOT_LEAK")
	t.Setenv("S3_SECRET_KEY", "MANAGED_SK_DO_NOT_LEAK")
	t.Setenv("TYPEDOCK_ADMIN_EMAIL", "managed-admin@example.com")
	t.Setenv("TYPEDOCK_ADMIN_PASSWORD", "managed-pass-12345")
	t.Setenv("TYPEDOCK_SITE_NAME", "Managed Target")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app, err := newReloadableAppWithOptions(cwd, "", logger, true)
	if err != nil {
		t.Fatalf("managed startup: %v", err)
	}
	defer app.Close()

	// Seed pre-existing backup schedule and environment mail/cloud-storage secrets to ensure preservation.
	targetSite := content.NewSiteService(app.DB())
	if err := targetSite.Set("plugin.backup.schedule", "daily", "plugin:backup"); err != nil {
		t.Fatal(err)
	}
	if err := targetSite.Set("mail.smtp_host", "smtp.managed.example.com", "mail"); err != nil {
		t.Fatal(err)
	}
	if err := targetSite.Set("plugin.cloud-storage.secret_key", "KEEP-THIS-ENV-SECRET", "plugin:cloud-storage"); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(app)
	defer ts.Close()

	client := newAdminTestClient(t, true)
	csrf := loginTestAdmin(t, client, ts.URL, "managed-admin@example.com", "managed-pass-12345")

	// --- C05: Managed mode /admin/settings/media read-only status, no secrets leaked, POST save rejected (403) ---
	mediaResp, err := client.Get(ts.URL + "/admin/settings/media")
	if err != nil {
		t.Fatal(err)
	}
	mediaHTMLBytes, err := io.ReadAll(mediaResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := mediaResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	mediaHTML := string(mediaHTMLBytes)
	if mediaResp.StatusCode != http.StatusOK {
		t.Fatalf("C05: GET /admin/settings/media = %d", mediaResp.StatusCode)
	}
	for _, want := range []string{"managed", "managed-bucket", "tenant-1", "sigv4", "https://acct.r2.cloudflarestorage.com", "https://cdn.managed.example.com/tenant-1", "/admin/settings/media/storage/test"} {
		if !strings.Contains(mediaHTML, want) {
			t.Errorf("C05: expected %q in managed /admin/settings/media HTML", want)
		}
	}
	for _, forbidden := range []string{"MANAGED_AK_DO_NOT_LEAK", "MANAGED_SK_DO_NOT_LEAK", "/admin/settings/media/optimizer/optimize-all", `action="/admin/settings/media/storage"`} {
		if strings.Contains(mediaHTML, forbidden) {
			t.Errorf("C05: forbidden string %q appeared in managed /admin/settings/media HTML", forbidden)
		}
	}

	// Test connection works in managed mode.
	testConnResp, err := client.PostForm(ts.URL+"/admin/settings/media/storage/test", url.Values{
		"_csrf_token": {csrf},
	})
	if err != nil {
		t.Fatal(err)
	}
	testConnBody, err := io.ReadAll(testConnResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := testConnResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if testConnResp.StatusCode != http.StatusOK || !strings.Contains(string(testConnBody), "Object storage connection succeeded") {
		t.Fatalf("C05: managed storage test failed: status=%d", testConnResp.StatusCode)
	}

	// POST save storage & optimize-all must be rejected with 403 in managed mode.
	for _, ep := range []string{"/admin/settings/media/storage", "/admin/settings/media/optimizer/optimize-all"} {
		r, err := client.PostForm(ts.URL+ep, url.Values{"_csrf_token": {csrf}, "bucket": {"evil"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("C05: POST %s in managed mode = %d, want 403", ep, r.StatusCode)
		}
	}

	// --- C07 (managed side): /admin/settings/data shows backup disabled + paused banner, backup POSTs return 403 ---
	dataResp, err := client.Get(ts.URL + "/admin/settings/data")
	if err != nil {
		t.Fatal(err)
	}
	dataHTMLBytes, err := io.ReadAll(dataResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := dataResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	dataHTML := string(dataHTMLBytes)
	if dataResp.StatusCode != http.StatusOK || !strings.Contains(dataHTML, "Previously configured automatic backups are paused") {
		t.Fatalf("C07: expected paused schedule notice on managed /admin/settings/data (status=%d)", dataResp.StatusCode)
	}
	for _, ep := range []string{"/admin/settings/data/backup/create", "/admin/settings/data/backup/settings", "/admin/settings/data/backup/delete", "/admin/settings/data/backup/test-s3"} {
		r, err := client.PostForm(ts.URL+ep, url.Values{"_csrf_token": {csrf}, "schedule": {"off"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("C07: POST %s in managed mode = %d, want 403", ep, r.StatusCode)
		}
	}
	targetSite.InvalidateCache()
	if got := targetSite.GetString("plugin.backup.schedule", ""); got != "daily" {
		t.Fatalf("C07: pre-existing plugin.backup.schedule altered in managed mode: got %q", got)
	}

	// --- C06A: TypeDock Backup ZIP content overwrite import in managed mode ---
	// First verify missing confirm_overwrite is rejected without overwriting.
	code, noConfirmBody, _ := postMultipartForm(t, client, ts.URL+"/admin/settings/data/import/backup", map[string]string{
		"_csrf_token":  csrf,
		"rewrite_urls": "1",
	}, "backup_zip", "standard-export.zip", bakZipBytes)
	if code != http.StatusOK || !strings.Contains(noConfirmBody, "confirm") {
		t.Fatalf("C06: expected confirmation warning when confirm_overwrite missing, got status=%d", code)
	}

	// Execute confirmed TypeDock backup content overwrite import.
	code, importBody, _ := postMultipartForm(t, client, ts.URL+"/admin/settings/data/import/backup", map[string]string{
		"_csrf_token":       csrf,
		"confirm_overwrite": "1",
		"rewrite_urls":      "1",
	}, "backup_zip", "standard-export.zip", bakZipBytes)
	if code != http.StatusOK || !strings.Contains(importBody, "TypeDock backup imported") {
		t.Fatalf("C06: backup content import failed: status=%d", code)
	}

	// Verify imported posts, pages, site name, media offloaded to object storage, and og_image_id remapped.
	targetPosts := content.NewPostService(app.DB())
	importedPost, err := targetPosts.GetBySlug("migrated-backup-post", "post", false)
	if err != nil || importedPost == nil {
		t.Fatalf("C06: migrated post not found: %v", err)
	}
	if importedPost.OGImageID == "" {
		t.Fatal("C06: expected remapped OGImageID on migrated post")
	}
	targetMedia := media.NewService(app.DB(), "", 16<<20)
	targetMedia.ConfigureStateless(storage, filepath.Join(workDir, "tmp"), "https://cdn.managed.example.com/tenant-1")
	remappedMedia, err := targetMedia.GetByID(importedPost.OGImageID, "")
	if err != nil || remappedMedia == nil {
		t.Fatalf("C06: remapped OG media %q not found: %v", importedPost.OGImageID, err)
	}
	if !storage.HasKey(remappedMedia.StorageKey) {
		t.Fatalf("C06: imported media key %q missing from managed object storage", remappedMedia.StorageKey)
	}
	if !strings.Contains(importedPost.Body, remappedMedia.CanonicalURL) {
		t.Fatalf("C06: expected post body to reference remapped canonical URL %q, got %s", remappedMedia.CanonicalURL, importedPost.Body)
	}
	targetSite.InvalidateCache()
	if got := targetSite.Info().Name; got != "Migrated From Standard" {
		t.Fatalf("C06: site.name = %q, want Migrated From Standard", got)
	}

	// Verify users, active session, mail.*, and plugin.cloud-storage.* secrets were preserved!
	if got := targetSite.GetString("mail.smtp_host", ""); got != "smtp.managed.example.com" {
		t.Fatalf("C06: mail.smtp_host was overwritten: got %q", got)
	}
	if got := targetSite.GetString("plugin.cloud-storage.secret_key", ""); got != "KEEP-THIS-ENV-SECRET" {
		t.Fatalf("C06: plugin.cloud-storage.secret_key was overwritten: got %q", got)
	}
	var managedUserCount, oldUserCount int
	_ = app.DB().QueryRow(`SELECT COUNT(*) FROM users WHERE email = 'managed-admin@example.com'`).Scan(&managedUserCount)
	_ = app.DB().QueryRow(`SELECT COUNT(*) FROM users WHERE email = 'old-admin@example.com'`).Scan(&oldUserCount)
	if managedUserCount != 1 || oldUserCount != 0 {
		t.Fatalf("C06: users table modified unexpectedly: managed=%d old=%d", managedUserCount, oldUserCount)
	}

	// Admin session must still work without re-login!
	stillAuthedResp, err := client.Get(ts.URL + "/admin/settings/data")
	if err != nil {
		t.Fatal(err)
	}
	stillAuthedBody, err := io.ReadAll(stillAuthedResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := stillAuthedResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if stillAuthedResp.StatusCode != http.StatusOK || !strings.Contains(string(stillAuthedBody), "Latest TypeDock Backup Import Report") {
		t.Fatalf("C06: expected active session & import report after overwrite (status=%d)", stillAuthedResp.StatusCode)
	}

	// --- C06B: WordPress WXR import in managed mode sideloads images into object storage ---
	wxr := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:wp="http://wordpress.org/export/1.2/">
<channel>
	<item>
		<title>WP Managed Post</title>
		<wp:post_id>901</wp:post_id>
		<wp:post_name>wp-managed-post</wp:post_name>
		<wp:post_type>post</wp:post_type>
		<wp:status>publish</wp:status>
		<content:encoded><![CDATA[<p>Imported from WP</p><p><img src="` + wxrImgServer.URL + `/wp-content/uploads/pic.png" alt="WP Pic" /></p>]]></content:encoded>
	</item>
</channel>
</rss>`
	code, wpBody, _ := postMultipartForm(t, client, ts.URL+"/admin/settings/data/import/wordpress", map[string]string{
		"_csrf_token":    csrf,
		"download_media": "1",
	}, "wxr_file", "export.xml", []byte(wxr))
	if code != http.StatusOK || !strings.Contains(wpBody, "WordPress import completed") {
		t.Fatalf("C06: WordPress WXR import failed: status=%d", code)
	}
	wpPost, err := targetPosts.GetBySlug("wp-managed-post", "post", false)
	if err != nil || wpPost == nil {
		t.Fatalf("C06: WP post not imported: %v", err)
	}
	var wpMediaKey string
	if err := app.DB().QueryRow(`SELECT storage_key FROM media WHERE original_filename = 'pic.png' LIMIT 1`).Scan(&wpMediaKey); err != nil {
		t.Fatalf("C06: WP media not recorded: %v", err)
	}
	if !storage.HasKey(wpMediaKey) {
		t.Fatalf("C06: WP media key %q missing from managed object storage", wpMediaKey)
	}
}

func TestC07StandardModeBackupCreateAndSchedule(t *testing.T) {
	_, cfg, database, base := setupStandardCoreTestServer(t, "")
	client := newAdminTestClient(t, true)
	csrf := loginTestAdmin(t, client, base, "admin@example.com", "password12345")

	// 1. Create local backup via /admin/settings/data/backup/create.
	resp, err := client.PostForm(base+"/admin/settings/data/backup/create", url.Values{
		"_csrf_token":     {csrf},
		"action":          {"local"},
		"components":      {"content", "settings"},
		"exclude_bundled": {"1"},
		"note":            {"manual-c07"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Created backup") {
		t.Fatalf("C07: local backup create failed: status=%d", resp.StatusCode)
	}

	var backupCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM backups WHERE note = 'manual-c07'`).Scan(&backupCount); err != nil {
		t.Fatal(err)
	}
	if backupCount != 1 {
		t.Fatalf("C07: expected 1 local backup row, got %d", backupCount)
	}

	// 2. Save daily backup schedule via /admin/settings/data/backup/settings.
	resp2, err := client.PostForm(base+"/admin/settings/data/backup/settings", url.Values{
		"_csrf_token":         {csrf},
		"s3_mode":             {"off"},
		"schedule":            {"daily"},
		"schedule_hour_utc":   {"0"},
		"schedule_weekday":    {"0"},
		"schedule_components": {"content"},
		"local_retention":     {"3"},
		"remote_retention":    {"7"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp2.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("C07: save backup schedule status = %d", resp2.StatusCode)
	}

	// 3. Verify core scheduled backup runner executes when due in standard mode.
	siteSvc := content.NewSiteService(database)
	runner := native.NewCoreBackupService(cfg, database, siteSvc, nil)
	ran, err := runner.RunScheduledIfDue(context.Background(), time.Date(2026, 12, 30, 5, 0, 0, 0, time.UTC))
	if err != nil || !ran {
		t.Fatalf("C07: scheduled backup did not run: ran=%v err=%v", ran, err)
	}
	var schedCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM backups WHERE kind = 'scheduled'`).Scan(&schedCount); err != nil {
		t.Fatal(err)
	}
	if schedCount != 1 {
		t.Fatalf("C07: expected 1 scheduled backup row, got %d", schedCount)
	}

	// Verify reserved native slug install via plugin.Manager fails closed.
	mgr := plugin.NewManager(cfg, database, siteSvc, nil, nil, nil, nil, nil, nil)
	if _, err := mgr.InstallZipBytes(makeReservedSlugPluginZip(t, "cloud-storage"), ""); !errors.Is(err, plugin.ErrPluginConflict) {
		t.Fatalf("expected ErrPluginConflict for reserved slug ZIP, got %v", err)
	}
}
