package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	embedpkg "github.com/typedock/typedock/internal/embed"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
	"github.com/typedock/typedock/internal/s3client"
	"github.com/typedock/typedock/internal/state"
	"github.com/typedock/typedock/internal/theme"
)

type fakeStatelessStorage struct {
	mu      sync.RWMutex
	objects map[string][]byte
	types   map[string]string
	failPut bool
}

func newFakeStatelessStorage() *fakeStatelessStorage {
	return &fakeStatelessStorage{
		objects: make(map[string][]byte),
		types:   make(map[string]string),
	}
}

func (f *fakeStatelessStorage) DriverName() string { return "gcs" }

func (f *fakeStatelessStorage) PutObject(_ context.Context, relKey, contentType string, data []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPut {
		return "", io.ErrUnexpectedEOF
	}
	key := "site-a/" + strings.TrimLeft(relKey, "/")
	f.objects[key] = append([]byte(nil), data...)
	f.types[key] = contentType
	return key, nil
}

func (f *fakeStatelessStorage) OpenObject(_ context.Context, storageKey string, opts s3client.OpenOptions) (*s3client.ObjectStream, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	data, ok := f.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	etag := `"fake-etag"`
	if opts.IfNoneMatch == etag {
		return &s3client.ObjectStream{
			StatusCode: http.StatusNotModified,
			Meta:       s3client.ObjectMeta{ETag: etag},
		}, nil
	}
	return &s3client.ObjectStream{
		StatusCode: http.StatusOK,
		Meta: s3client.ObjectMeta{
			ContentType:   f.types[storageKey],
			ContentLength: int64(len(data)),
			ETag:          etag,
		},
		Body: io.NopCloser(bytes.NewReader(data)),
	}, nil
}

func (f *fakeStatelessStorage) HeadObject(_ context.Context, storageKey string) (*s3client.ObjectMeta, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	data, ok := f.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectMeta{
		ContentType:   f.types[storageKey],
		ContentLength: int64(len(data)),
		ETag:          `"fake-etag"`,
	}, nil
}

func (f *fakeStatelessStorage) DeleteObject(_ context.Context, storageKey string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, storageKey)
	delete(f.types, storageKey)
	return nil
}

func (f *fakeStatelessStorage) TestConnection(_ context.Context) error { return nil }

func (f *fakeStatelessStorage) HasKey(key string) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	_, ok := f.objects[key]
	return ok
}

func buildZipBytes(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestStatelessMultiInstanceJourneyCDNAndCacheSync(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	// Shared SQLite file simulates shared external DB across two container instances.
	sharedDir := t.TempDir()
	sharedDBPath := filepath.Join(sharedDir, "shared.db")
	storage := newFakeStatelessStorage()

	oldOverride := statelessStorageOverride
	statelessStorageOverride = storage
	defer func() { statelessStorageOverride = oldOverride }()

	makeCfg := func(workName, mediaBaseURL string) *core.Config {
		cfg := core.DefaultConfig(rootDir)
		cfg.DBDriver = "sqlite"
		cfg.DBSQLitePath = sharedDBPath
		cfg.Mode = core.ModeStateless
		cfg.WorkDir = filepath.Join(sharedDir, workName)
		cfg.AppURL = "https://cms.example.com"
		cfg.AppKey = "base64:0123456789abcdef0123456789abcdef"
		cfg.SessionSecret = "base64:fedcba9876543210fedcba9876543210"
		cfg.MediaURI = "gs://priv-bucket/site-a/"
		cfg.S3Auth = "gcp-metadata"
		cfg.MediaBaseURL = mediaBaseURL
		if err := cfg.EnsureWorkDirs(); err != nil {
			t.Fatalf("EnsureWorkDirs: %v", err)
		}
		return cfg
	}

	// 1. Open DB before migration: /readyz must fail with 503, /healthz must return 200.
	cfgUnmigrated := makeCfg("work-init", "")
	dbInit, err := db.Open(cfgUnmigrated)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	hUnmig, err := buildAppHandler(cfgUnmigrated, dbInit, slog.Default())
	if err != nil {
		t.Fatalf("buildAppHandler unmigrated: %v", err)
	}
	recHealth := httptest.NewRecorder()
	hUnmig.ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recHealth.Code != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200", recHealth.Code)
	}
	recReady := httptest.NewRecorder()
	hUnmig.ServeHTTP(recReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recReady.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before migrate = %d, want 503", recReady.Code)
	}

	// Verify web installer, .recovery, and backup CLI are blocked in stateless mode.
	recInstall := httptest.NewRecorder()
	hUnmig.ServeHTTP(recInstall, httptest.NewRequest(http.MethodGet, "/admin/install", nil))
	if recInstall.Code != http.StatusForbidden {
		t.Fatalf("/admin/install in stateless = %d, want 403", recInstall.Code)
	}
	recRecov := httptest.NewRecorder()
	hUnmig.ServeHTTP(recRecov, httptest.NewRequest(http.MethodGet, "/admin/recovery", nil))
	if recRecov.Code != http.StatusForbidden {
		t.Fatalf("/admin/recovery in stateless = %d, want 403", recRecov.Code)
	}
	if err := runCLI("backup", []string{"list"}, cfgUnmigrated, dbInit); err == nil {
		t.Fatal("expected -cli backup to fail in stateless mode")
	}
	if err := runCLI("update", nil, cfgUnmigrated, dbInit); err == nil {
		t.Fatal("expected -cli update to fail in stateless mode")
	}

	// 2. Run explicit migration & seed (seed without password must fail in stateless mode).
	if st, err := dbInit.MigrationStatus(); err != nil || st.UpToDate {
		t.Fatalf("expected pending migrations before migrate, got (%+v, %v)", st, err)
	}
	if _, err := dbInit.MigrateWithLock(); err != nil {
		t.Fatalf("MigrateWithLock: %v", err)
	}
	if err := runCLI("seed", []string{"-email", "admin@example.com", "-demo=false"}, cfgUnmigrated, dbInit); err == nil {
		t.Fatal("expected -cli seed without password to fail in stateless mode")
	}
	if err := runCLI("seed", []string{"-email", "admin@example.com", "-password", "super-secret-pass", "-demo=false"}, cfgUnmigrated, dbInit); err != nil {
		t.Fatalf("seed with explicit password failed: %v", err)
	}
	_ = dbInit.Close()

	// 3. Start Instance A (no CDN) and Instance B (with path-prefixed CDN) against same DB & object storage.
	cfgA := makeCfg("work-a", "")
	dbA, err := db.Open(cfgA)
	if err != nil {
		t.Fatalf("open dbA: %v", err)
	}
	defer func() { _ = dbA.Close() }()
	hA, err := buildAppHandler(cfgA, dbA, slog.Default())
	if err != nil {
		t.Fatalf("buildAppHandler A: %v", err)
	}

	cfgB := makeCfg("work-b", "https://cdn.example.com/site-a")
	dbB, err := db.Open(cfgB)
	if err != nil {
		t.Fatalf("open dbB: %v", err)
	}
	defer func() { _ = dbB.Close() }()
	hB, err := buildAppHandler(cfgB, dbB, slog.Default())
	if err != nil {
		t.Fatalf("buildAppHandler B: %v", err)
	}

	recReadyA := httptest.NewRecorder()
	hA.ServeHTTP(recReadyA, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recReadyA.Code != http.StatusOK {
		t.Fatalf("/readyz after migrate = %d (%s), want 200", recReadyA.Code, recReadyA.Body.String())
	}

	// 4. Upload media on Instance A (must persist to object storage, fail closed on storage error).
	mediaSvcA := media.NewService(dbA, cfgA.UploadsDir(), cfgA.UploadMaxBytes)
	mediaSvcA.ConfigureStateless(storage, filepath.Join(cfgA.EffectiveWorkDir(), "tmp"), "")
	pngBytes := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
		0x42, 0x60, 0x82,
	}
	storage.failPut = true
	if _, err := mediaSvcA.Upload("fail.png", bytes.NewReader(pngBytes), "", ""); err == nil {
		t.Fatal("expected upload failure when object storage rejects PUT")
	}
	storage.failPut = false

	item, err := mediaSvcA.Upload("hero.png", bytes.NewReader(pngBytes), "", "")
	if err != nil {
		t.Fatalf("stateless Upload: %v", err)
	}
	if item.StorageDriver != "gcs" || item.StorageKey == "" || !storage.HasKey(item.StorageKey) {
		t.Fatalf("unexpected uploaded item: %+v", item)
	}

	// Verify Instance A streams /uploads/<path> with ETag & 304, and rejects unregistered keys.
	uploadPath := "/uploads/" + item.Path
	recUp := httptest.NewRecorder()
	hA.ServeHTTP(recUp, httptest.NewRequest(http.MethodGet, uploadPath, nil))
	if recUp.Code != http.StatusOK || recUp.Header().Get("ETag") == "" {
		t.Fatalf("GET %s = %d (ETag=%q)", uploadPath, recUp.Code, recUp.Header().Get("ETag"))
	}
	req304 := httptest.NewRequest(http.MethodGet, uploadPath, nil)
	req304.Header.Set("If-None-Match", recUp.Header().Get("ETag"))
	rec304 := httptest.NewRecorder()
	hA.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("conditional GET %s = %d, want 304", uploadPath, rec304.Code)
	}
	recUnreg := httptest.NewRecorder()
	hA.ServeHTTP(recUnreg, httptest.NewRequest(http.MethodGet, "/uploads/2026/01/not-in-db.png", nil))
	if recUnreg.Code != http.StatusNotFound {
		t.Fatalf("unregistered upload key must return 404, got %d", recUnreg.Code)
	}

	// 5. Publish a post containing the relative upload URL + an external image, plus an active Embed (3600s TTL).
	siteSvcA := content.NewSiteService(dbA)
	postSvcA := content.NewPostService(dbA)
	post1, err := postSvcA.Create(content.PostInput{
		Title:        "First Stateless Post",
		Slug:         "first-stateless",
		BodyMarkdown: "Hello ![hero](" + uploadPath + ") and ![ext](https://external.example.org/pic.png)",
		PostType:     "post",
		Status:       "published",
		OGImageID:    item.ID,
	})
	if err != nil {
		t.Fatalf("create post1: %v", err)
	}
	siteSvcA.BumpSyncGen("content")

	// Render post on Instance A (no CDN) vs Instance B (CDN with path prefix) without re-saving post!
	recPostA := httptest.NewRecorder()
	hA.ServeHTTP(recPostA, httptest.NewRequest(http.MethodGet, "/posts/"+post1.Slug, nil))
	if recPostA.Code != http.StatusOK || !strings.Contains(recPostA.Body.String(), `src="`+uploadPath+`"`) {
		t.Fatalf("Instance A post render unexpected: status=%d", recPostA.Code)
	}

	recPostB := httptest.NewRecorder()
	hB.ServeHTTP(recPostB, httptest.NewRequest(http.MethodGet, "/posts/"+post1.Slug, nil))
	bodyB := recPostB.Body.String()
	wantCDNURL := "https://cdn.example.com/site-a" + uploadPath
	if recPostB.Code != http.StatusOK || !strings.Contains(bodyB, wantCDNURL) {
		t.Fatalf("Instance B expected CDN URL %q in HTML (status=%d)", wantCDNURL, recPostB.Code)
	}
	if !strings.Contains(bodyB, `https://external.example.org/pic.png`) {
		t.Fatalf("Instance B must preserve external image URL untouched; body=%s", bodyB)
	}
	if !strings.Contains(bodyB, `property="og:image" content="`+wantCDNURL+`"`) {
		t.Fatalf("Instance B expected CDN URL in OGP meta tag")
	}

	// 6. Verify multi-instance Embed cache (3600s TTL) refreshes when Instance A publishes a new post.
	embedLoaderA := embedpkg.NewLoader(cfgA.EmbedsDir)
	embedSvcA := embedpkg.NewService(dbA, embedLoaderA, nil)
	if _, err := embedSvcA.Create(embedpkg.EmbedInput{
		Name:            "Latest News",
		Slug:            "news",
		Template:        "text-list",
		SourceType:      "posts",
		SourceConfig:    embedpkg.SourceConfig{Count: 5},
		CacheTTLSeconds: 3600,
		Status:          "active",
	}); err != nil {
		t.Fatalf("create embed: %v", err)
	}

	// Warm Embed cache on Instance B
	recEmb1 := httptest.NewRecorder()
	hB.ServeHTTP(recEmb1, httptest.NewRequest(http.MethodGet, "/embeds/news/iframe", nil))
	if recEmb1.Code != http.StatusOK || !strings.Contains(recEmb1.Body.String(), "First Stateless Post") {
		t.Fatalf("Instance B initial embed render failed: %d", recEmb1.Code)
	}

	// Publish second post on Instance A and bump content_gen (as postSvc.OnChange does)
	if _, err := postSvcA.Create(content.PostInput{
		Title:    "Breaking Fresh Post",
		Slug:     "breaking-fresh",
		Body:     `<p>Fresh!</p>`,
		PostType: "post",
		Status:   "published",
	}); err != nil {
		t.Fatalf("create post2: %v", err)
	}
	siteSvcA.BumpSyncGen("content")
	// Force SiteService cache expiry simulation on dbB by bumping SiteOptionsGen locally (in prod TTL is 2s)
	dbB.BumpSiteOptionsGen()

	recEmb2 := httptest.NewRecorder()
	hB.ServeHTTP(recEmb2, httptest.NewRequest(http.MethodGet, "/embeds/news/iframe", nil))
	if recEmb2.Code != http.StatusOK || !strings.Contains(recEmb2.Body.String(), "Breaking Fresh Post") {
		t.Fatalf("Instance B embed must pick up new post via sync.content_gen despite 3600s TTL; body=%s", recEmb2.Body.String())
	}

	// 7. Install custom theme ZIP on Instance A -> activate -> verify Instance B serves it with CDN asset URL.
	pStoreA := pkgstore.NewStore(dbA, storage, cfgA.EffectiveWorkDir())
	themeLoaderA := theme.NewLoader(cfgA.ThemesDir, siteSvcA, nil)
	themeLoaderA.PkgStore = pStoreA

	customThemeZip := buildZipBytes(t, map[string][]byte{
		"corp/theme.json":          []byte(`{"name":"Corp Theme","version":"1.0.0"}`),
		"corp/layouts/single.html": []byte(`<!doctype html><html><head><link rel="stylesheet" href="{{ asset('css/corp.css') }}"></head><body><h1>{{ post.title }}</h1><div>{{ post.body|safe }}</div></body></html>`),
		"corp/assets/css/corp.css": []byte(`.corp{color:navy}`),
		"corp/assets/logo.png":     pngBytes,
	})
	installedTheme, _, err := themeLoaderA.InstallZip(customThemeZip, "", false, "")
	if err != nil {
		t.Fatalf("InstallZip theme: %v", err)
	}
	if _, err := themeLoaderA.Activate("corp", false); err != nil {
		t.Fatalf("Activate corp theme: %v", err)
	}
	siteSvcA.BumpSyncGen("packages")
	dbB.BumpSiteOptionsGen()

	recThemeB := httptest.NewRecorder()
	hB.ServeHTTP(recThemeB, httptest.NewRequest(http.MethodGet, "/posts/"+post1.Slug, nil))
	wantThemeCSS := "https://cdn.example.com/site-a/assets/themes/corp/" + installedTheme.ContentHash + "/css/corp.css"
	if recThemeB.Code != http.StatusOK || !strings.Contains(recThemeB.Body.String(), wantThemeCSS) {
		t.Fatalf("Instance B expected custom theme CDN asset %q, got status=%d body=%s", wantThemeCSS, recThemeB.Code, recThemeB.Body.String())
	}
	// Verify rendered CDN URL maps 1:1 to an existing object key in bucket (P2-1).
	wantBucketKey := "site-a/assets/themes/corp/" + installedTheme.ContentHash + "/css/corp.css"
	if !storage.HasKey(wantBucketKey) {
		t.Fatalf("expected object storage key %q to exist for direct CDN origin delivery", wantBucketKey)
	}

	// Verify asset is also directly streamable from /assets/... on Instance A (for CDN origin or no-CDN mode).
	recAssetA := httptest.NewRecorder()
	hA.ServeHTTP(recAssetA, httptest.NewRequest(http.MethodGet, "/assets/themes/corp/"+installedTheme.ContentHash+"/css/corp.css", nil))
	if recAssetA.Code != http.StatusOK || !strings.Contains(recAssetA.Body.String(), "color:navy") {
		t.Fatalf("GET /assets/... on Instance A = %d %q", recAssetA.Code, recAssetA.Body.String())
	}

	// 8. Verify Backup & Export plugin is disabled and never enabled in stateless mode.
	pmA := plugin.NewManager(cfgA, dbA, siteSvcA, postSvcA, nil, nil, mediaSvcA, nil, slog.Default())
	native.RegisterAll(pmA)
	if err := pmA.Enable("backup"); err == nil {
		t.Fatal("expected enabling backup plugin in stateless mode to be rejected")
	}

	// 9. Deleting media removes exact storage_key even while CDN URL is active.
	if err := mediaSvcA.Delete(item.ID); err != nil {
		t.Fatalf("media Delete: %v", err)
	}
	if storage.HasKey(item.StorageKey) {
		t.Fatalf("expected storage key %q to be deleted from object storage", item.StorageKey)
	}
}

func TestTraditionalBackupRestoreCompatibilityWithNewColumns(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = filepath.Join(tmp, "src.db")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	srcDB, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("open srcDB: %v", err)
	}
	defer func() { _ = srcDB.Close() }()
	if _, err := srcDB.Migrate(); err != nil {
		t.Fatalf("migrate srcDB: %v", err)
	}
	siteSvc := content.NewSiteService(srcDB)
	siteSvc.BumpSyncGen("content")
	if err := siteSvc.Set("site.name", "Backup Compat Site", "general"); err != nil {
		t.Fatalf("set site.name: %v", err)
	}

	bakRes, err := backup.Create(context.Background(), cfg, srcDB, backup.CreateOptions{
		Components:     backup.DefaultComponents(),
		ExcludeBundled: true,
	})
	if err != nil {
		t.Fatalf("backup.Create: %v", err)
	}

	destCfg := core.DefaultConfig(t.TempDir())
	destCfg.DBSQLitePath = filepath.Join(destCfg.DataDir, "dest.db")
	if err := destCfg.EnsureDirs(); err != nil {
		t.Fatalf("dest EnsureDirs: %v", err)
	}
	destDB, err := db.Open(destCfg)
	if err != nil {
		t.Fatalf("open destDB: %v", err)
	}
	defer func() { _ = destDB.Close() }()

	if _, err := backup.Restore(context.Background(), destCfg, destDB, bakRes.Path, backup.RestoreOptions{Force: true}); err != nil {
		t.Fatalf("backup.Restore: %v", err)
	}
	destSite := content.NewSiteService(destDB)
	if got := destSite.Info().Name; got != "Backup Compat Site" {
		t.Fatalf("restored site.name = %q, want Backup Compat Site", got)
	}
	if gen := destSite.SyncGen("content"); gen != "" {
		t.Fatalf("expected sync.content_gen to be cleared on restore, got %q", gen)
	}
	// Verify JSON encoding of MigrationStatusReport works cleanly
	st, err := destDB.MigrationStatus()
	if err != nil || !st.UpToDate {
		t.Fatalf("destDB.MigrationStatus = (%+v, %v)", st, err)
	}
	if b, err := json.Marshal(st); err != nil || !strings.Contains(string(b), `"up_to_date":true`) {
		t.Fatalf("MigrationStatus JSON = %s (%v)", string(b), err)
	}
}

func TestTraditionalThemeAndEmbedTemplateZipInstallAndReplace(t *testing.T) {
	tmp := t.TempDir()
	themesDir := filepath.Join(tmp, "themes")
	embedsDir := filepath.Join(tmp, "embeds")
	if err := os.MkdirAll(filepath.Join(themesDir, "default", "layouts"), 0o755); err != nil {
		t.Fatalf("mkdir default theme: %v", err)
	}
	if err := os.WriteFile(filepath.Join(themesDir, "default", "theme.json"), []byte(`{"name":"Default","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatalf("write default theme.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(themesDir, "default", "layouts", "base.html"), []byte(`<html>{% block content %}{% endblock %}</html>`), 0o644); err != nil {
		t.Fatalf("write default base.html: %v", err)
	}

	// Traditional (FastCGI / standalone) theme ZIP install & replace
	tl := theme.NewLoader(themesDir, nil, nil)
	zipV1 := buildZipBytes(t, map[string][]byte{
		"studio/theme.json":          []byte(`{"name":"Studio","version":"1.0.0"}`),
		"studio/layouts/single.html": []byte(`{% extends "layouts/base.html" %}{% block content %}v1{% endblock %}`),
	})
	m1, _, err := tl.InstallZip(zipV1, "", false, "")
	if err != nil || m1.Slug != "studio" || m1.Version != "1.0.0" {
		t.Fatalf("traditional theme InstallZip v1 = (%+v, %v)", m1, err)
	}
	// Duplicate add without replace must be rejected
	if _, _, err := tl.InstallZip(zipV1, "", false, ""); err == nil {
		t.Fatal("expected duplicate theme add without replace to fail")
	}
	zipV2 := buildZipBytes(t, map[string][]byte{
		"studio/theme.json":          []byte(`{"name":"Studio","version":"2.0.0"}`),
		"studio/layouts/single.html": []byte(`{% extends "layouts/base.html" %}{% block content %}v2{% endblock %}`),
	})
	m2, _, err := tl.InstallZip(zipV2, "studio", true, "")
	if err != nil || m2.Version != "2.0.0" {
		t.Fatalf("traditional theme Replace v2 = (%+v, %v)", m2, err)
	}

	// Traditional embed template ZIP install, source_types guard, and replace
	el := embedpkg.NewLoader(embedsDir)
	embV1 := buildZipBytes(t, map[string][]byte{
		"ticker/embed.json":    []byte(`{"name":"Ticker","version":"1.0.0","source_types":["posts","pages"]}`),
		"ticker/template.html": []byte(`<ul>{% for it in items %}<li>{{ it.title }}</li>{% endfor %}</ul>`),
		"ticker/style.css":     []byte(`ul{margin:0}`),
	})
	em1, err := el.InstallZip(embV1, "", false, "", nil)
	if err != nil || em1.Slug != "ticker" {
		t.Fatalf("traditional embed InstallZip v1 = (%+v, %v)", em1, err)
	}
	// Replacing with incompatible source_types while an existing embed references "pages" must be rejected
	embBad := buildZipBytes(t, map[string][]byte{
		"ticker/embed.json":    []byte(`{"name":"Ticker","version":"2.0.0","source_types":["posts"]}`),
		"ticker/template.html": []byte(`<ul></ul>`),
	})
	existingEmbeds := []*embedpkg.Embed{{Slug: "docs-ticker", Template: "ticker", SourceType: "pages", Status: "disabled"}}
	if _, err := el.InstallZip(embBad, "ticker", true, "", existingEmbeds); err == nil {
		t.Fatal("expected incompatible source_types replacement to be rejected even for disabled embeds")
	}
	embV2 := buildZipBytes(t, map[string][]byte{
		"ticker/embed.json":    []byte(`{"name":"Ticker","version":"2.0.0","source_types":["posts","pages"]}`),
		"ticker/template.html": []byte(`<ol>{% for it in items %}<li>{{ it.title }}</li>{% endfor %}</ol>`),
	})
	em2, err := el.InstallZip(embV2, "ticker", true, "", existingEmbeds)
	if err != nil || em2.Version != "2.0.0" {
		t.Fatalf("traditional embed Replace v2 = (%+v, %v)", em2, err)
	}
}

func TestStatelessReviewRegressions(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	sharedDir := t.TempDir()
	sharedDBPath := filepath.Join(sharedDir, "shared.db")
	storage := newFakeStatelessStorage()

	oldStorage := statelessStorageOverride
	statelessStorageOverride = storage
	defer func() { statelessStorageOverride = oldStorage }()

	oldSyncInterval := statelessSyncIntervalOverride
	statelessSyncIntervalOverride = 20 * time.Millisecond
	defer func() { statelessSyncIntervalOverride = oldSyncInterval }()

	makeCfg := func(workName, mediaBaseURL string) *core.Config {
		cfg := core.DefaultConfig(rootDir)
		cfg.DBDriver = "sqlite"
		cfg.DBSQLitePath = sharedDBPath
		cfg.Mode = core.ModeStateless
		cfg.WorkDir = filepath.Join(sharedDir, workName)
		cfg.AppURL = "https://cms.example.com"
		cfg.AppKey = "base64:0123456789abcdef0123456789abcdef"
		cfg.SessionSecret = "base64:fedcba9876543210fedcba9876543210"
		cfg.MediaURI = "gs://priv-bucket/site-a/"
		cfg.S3Auth = "gcp-metadata"
		cfg.MediaBaseURL = mediaBaseURL
		if err := cfg.EnsureWorkDirs(); err != nil {
			t.Fatalf("EnsureWorkDirs: %v", err)
		}
		return cfg
	}

	cfgA := makeCfg("work-a", "https://cdn-a.example.com/site-a")
	dbA, err := db.Open(cfgA)
	if err != nil {
		t.Fatalf("open dbA: %v", err)
	}
	defer func() { _ = dbA.Close() }()
	if _, err := dbA.MigrateWithLock(); err != nil {
		t.Fatalf("MigrateWithLock: %v", err)
	}
	if err := runCLI("seed", []string{"-email", "admin@example.com", "-password", "super-secret-pass", "-demo=false"}, cfgA, dbA); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cfgB := makeCfg("work-b", "https://cdn-b.example.com/site-a")
	dbB, err := db.Open(cfgB)
	if err != nil {
		t.Fatalf("open dbB: %v", err)
	}
	defer func() { _ = dbB.Close() }()

	hB, err := buildAppHandler(cfgB, dbB, slog.Default())
	if err != nil {
		t.Fatalf("buildAppHandler B: %v", err)
	}

	// 1. P1-4: Upload with CDN A enabled -> editor persists item.CanonicalURL -> Instance B renders CDN B.
	mediaSvcA := media.NewService(dbA, cfgA.UploadsDir(), cfgA.UploadMaxBytes)
	mediaSvcA.ConfigureStateless(storage, filepath.Join(cfgA.EffectiveWorkDir(), "tmp"), cfgA.MediaBaseURL)
	pngBytes := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
		0x42, 0x60, 0x82,
	}
	uploaded, err := mediaSvcA.Upload("cdn-switch.png", bytes.NewReader(pngBytes), "", "")
	if err != nil {
		t.Fatalf("Upload with CDN A: %v", err)
	}
	if !strings.HasPrefix(uploaded.URL, "https://cdn-a.example.com/site-a/uploads/") {
		t.Fatalf("expected CDN A preview URL, got %q", uploaded.URL)
	}
	if uploaded.CanonicalURL != "/uploads/"+uploaded.Path {
		t.Fatalf("CanonicalURL = %q, want %q", uploaded.CanonicalURL, "/uploads/"+uploaded.Path)
	}
	postSvcA := content.NewPostService(dbA)
	postCDN, err := postSvcA.Create(content.PostInput{
		Title:        "CDN Migration Post",
		Slug:         "cdn-migration",
		BodyMarkdown: "![hero](" + uploaded.CanonicalURL + ")",
		PostType:     "post",
		Status:       "published",
	})
	if err != nil {
		t.Fatalf("create postCDN: %v", err)
	}
	recCDN := httptest.NewRecorder()
	hB.ServeHTTP(recCDN, httptest.NewRequest(http.MethodGet, "/posts/"+postCDN.Slug, nil))
	if recCDN.Code != http.StatusOK {
		t.Fatalf("GET /posts/%s = %d", postCDN.Slug, recCDN.Code)
	}
	wantCDNB := "https://cdn-b.example.com/site-a/uploads/" + uploaded.Path
	if !strings.Contains(recCDN.Body.String(), wantCDNB) || strings.Contains(recCDN.Body.String(), "cdn-a.example.com") {
		t.Fatalf("expected post rendered on CDN B to use %q without cdn-a; body=%s", wantCDNB, recCDN.Body.String())
	}

	// 2. P2-3: CLI state.Engine.Apply() invalidates a warmed 3600s Embed cache on sibling Instance B.
	embedLoaderA := embedpkg.NewLoader(cfgA.EmbedsDir)
	embedSvcA := embedpkg.NewService(dbA, embedLoaderA, nil)
	if _, err := embedSvcA.Create(embedpkg.EmbedInput{
		Name:            "CLI Sync Feed",
		Slug:            "cli-sync",
		Template:        "text-list",
		SourceType:      "posts",
		SourceConfig:    embedpkg.SourceConfig{Count: 10},
		CacheTTLSeconds: 3600,
		Status:          "active",
	}); err != nil {
		t.Fatalf("create embed: %v", err)
	}
	recEmbWarm := httptest.NewRecorder()
	hB.ServeHTTP(recEmbWarm, httptest.NewRequest(http.MethodGet, "/embeds/cli-sync/iframe", nil))
	if recEmbWarm.Code != http.StatusOK || strings.Contains(recEmbWarm.Body.String(), "Applied Via CLI") {
		t.Fatalf("initial embed render unexpected: code=%d", recEmbWarm.Code)
	}

	eng, err := buildStateEngine(cfgA, dbA)
	if err != nil {
		t.Fatalf("buildStateEngine: %v", err)
	}
	bodyMD := "Published through CLI Apply"
	applyDoc := &state.Document{
		APIVersion: state.APIVersion,
		Posts: &state.ContentCollectionSpec{
			Items: []state.ContentItemSpec{{
				ExternalSource: "cli",
				ExternalID:     "cli-post-1",
				Slug:           "applied-via-cli",
				Title:          "Applied Via CLI",
				Status:         "published",
				BodyMarkdown:   &bodyMD,
			}},
		},
	}
	if _, err := eng.Apply(applyDoc, "", false); err != nil {
		t.Fatalf("state.Engine.Apply: %v", err)
	}
	// Refresh Instance B's site_options snapshot and request Embed again -> must be cache MISS with new post.
	dbB.BumpSiteOptionsGen()
	recEmbAfter := httptest.NewRecorder()
	hB.ServeHTTP(recEmbAfter, httptest.NewRequest(http.MethodGet, "/embeds/cli-sync/iframe", nil))
	if recEmbAfter.Code != http.StatusOK || !strings.Contains(recEmbAfter.Body.String(), "Applied Via CLI") {
		t.Fatalf("expected Embed on Instance B to reflect CLI Apply post; code=%d body=%s", recEmbAfter.Code, recEmbAfter.Body.String())
	}

	// 3. P2-4: Enabling a plugin on Instance A makes /plugins/{slug}/... return 200 on Instance B
	// directly without rendering any frontend page first.
	pStoreA := pkgstore.NewStore(dbA, storage, cfgA.EffectiveWorkDir())
	siteSvcA := content.NewSiteService(dbA)
	pluginZip := buildZipBytes(t, map[string][]byte{
		"hello-sync/plugin.json": []byte(`{"name":"Hello Sync","slug":"hello-sync","version":"1.0.0","runtime":"js","entry":"main.js"}`),
		"hello-sync/main.js": []byte(`
			function boot(ctx) {
				ctx.registerRoute("GET", "/ping", function(req) {
					return { status: 200, body: "pong-sync", content_type: "text/plain" };
				});
			}
		`),
	})
	pmA := plugin.NewManager(cfgA, dbA, siteSvcA, postSvcA, nil, nil, mediaSvcA, nil, slog.Default())
	pmA.PkgStore = pStoreA
	if _, err := pmA.InstallZip(bytes.NewReader(pluginZip), int64(len(pluginZip))); err != nil {
		t.Fatalf("InstallZip hello-sync: %v", err)
	}

	// Before enabling, Instance B returns 404 on the direct plugin route.
	recPlug404 := httptest.NewRecorder()
	hB.ServeHTTP(recPlug404, httptest.NewRequest(http.MethodGet, "/plugins/hello-sync/ping", nil))
	if recPlug404.Code != http.StatusNotFound {
		t.Fatalf("GET /plugins/hello-sync/ping before enable = %d, want 404", recPlug404.Code)
	}

	if err := pmA.Enable("hello-sync"); err != nil {
		t.Fatalf("Enable hello-sync on Instance A: %v", err)
	}
	time.Sleep(35 * time.Millisecond)

	// Hit the direct plugin route on Instance B WITHOUT rendering any frontend page.
	recPlug200 := httptest.NewRecorder()
	hB.ServeHTTP(recPlug200, httptest.NewRequest(http.MethodGet, "/plugins/hello-sync/ping", nil))
	if recPlug200.Code != http.StatusOK || strings.TrimSpace(recPlug200.Body.String()) != "pong-sync" {
		t.Fatalf("GET /plugins/hello-sync/ping after enable = %d %q, want 200 pong-sync", recPlug200.Code, recPlug200.Body.String())
	}

	// 4. P2-6: /readyz must return 503 when configured active theme does not exist.
	if err := siteSvcA.Set("theme.active", "nonexistent-theme", "theme"); err != nil {
		t.Fatalf("set theme.active: %v", err)
	}
	dbB.BumpSiteOptionsGen()
	recReadyFail := httptest.NewRecorder()
	hB.ServeHTTP(recReadyFail, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recReadyFail.Code != http.StatusServiceUnavailable || !strings.Contains(recReadyFail.Body.String(), "active_theme_unavailable") {
		t.Fatalf("/readyz with missing active theme = %d %q, want 503 active_theme_unavailable", recReadyFail.Code, recReadyFail.Body.String())
	}
}

func TestRetiredBundledKinariUpgradeReadinessE2E(t *testing.T) {
	rootDir, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("abs root: %v", err)
	}
	sharedDir := t.TempDir()
	dbPath := filepath.Join(sharedDir, "cms.db")

	storage := newFakeStatelessStorage()
	oldOverride := statelessStorageOverride
	statelessStorageOverride = storage
	defer func() { statelessStorageOverride = oldOverride }()

	cfg := core.DefaultConfig(rootDir)
	cfg.DBDriver = "sqlite"
	cfg.DBSQLitePath = dbPath
	cfg.Mode = core.ModeStateless
	cfg.WorkDir = filepath.Join(sharedDir, "work")
	cfg.AppURL = "https://cms.example.com"
	cfg.AppKey = "base64:0123456789abcdef0123456789abcdef"
	cfg.SessionSecret = "base64:fedcba9876543210fedcba9876543210"
	cfg.MediaURI = "gs://priv-bucket/site-a/"
	cfg.S3Auth = "gcp-metadata"
	if err := cfg.EnsureWorkDirs(); err != nil {
		t.Fatalf("EnsureWorkDirs: %v", err)
	}

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() {
		if cErr := database.Close(); cErr != nil {
			t.Errorf("close db: %v", cErr)
		}
	}()
	if _, err := database.MigrateWithLock(); err != nil {
		t.Fatalf("MigrateWithLock: %v", err)
	}
	if err := runCLI("seed", []string{"-email", "admin@example.com", "-password", "super-secret-pass", "-demo=true"}, cfg, database); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Simulate an existing installation upgraded from an older image where bundled kinari was active.
	siteSvc := content.NewSiteService(database)
	if err := siteSvc.Set("theme.active", "kinari", "theme"); err != nil {
		t.Fatalf("set theme.active=kinari: %v", err)
	}

	h, err := buildAppHandler(cfg, database, slog.Default())
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}

	// 1. /readyz stays HTTP 200 (safe fallback to default) and homepage renders HTTP 200.
	recReady := httptest.NewRecorder()
	h.ServeHTTP(recReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recReady.Code != http.StatusOK {
		t.Fatalf("/readyz after upgrade from bundled kinari = %d %q, want 200", recReady.Code, recReady.Body.String())
	}
	recHome := httptest.NewRecorder()
	h.ServeHTTP(recHome, httptest.NewRequest(http.MethodGet, "/", nil))
	if recHome.Code != http.StatusOK || !strings.Contains(recHome.Body.String(), "/themes/default/assets/css/style.css") {
		t.Fatalf("GET / after upgrade from bundled kinari = %d, expected default fallback stylesheet", recHome.Code)
	}

	// 2. Separately installed user kinari package in pkgstore takes precedence and remains untouched.
	pStore := pkgstore.NewStore(database, storage, cfg.EffectiveWorkDir())
	loader := theme.NewLoader(cfg.ThemesDir, siteSvc, nil)
	loader.PkgStore = pStore
	kinariZip := buildZipBytes(t, map[string][]byte{
		"kinari/theme.json":           []byte(`{"name":"Kinari User Package","version":"1.2.0"}`),
		"kinari/assets/css/style.css": []byte("body { background: #fbfaf7; }\n"),
		"kinari/layouts/home.html":    []byte(`{% extends "base.html" %}{% block content %}<main class="kinari-user-pkg">Custom Kinari Installed</main>{% endblock %}`),
	})
	if _, _, err := loader.InstallZip(kinariZip, "kinari", false, "admin"); err != nil {
		t.Fatalf("InstallZip user kinari: %v", err)
	}

	h2, err := buildAppHandler(cfg, database, slog.Default())
	if err != nil {
		t.Fatalf("buildAppHandler with user kinari: %v", err)
	}
	recReadyUser := httptest.NewRecorder()
	h2.ServeHTTP(recReadyUser, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recReadyUser.Code != http.StatusOK {
		t.Fatalf("/readyz with user-installed kinari = %d %q, want 200", recReadyUser.Code, recReadyUser.Body.String())
	}
	recHomeUser := httptest.NewRecorder()
	h2.ServeHTTP(recHomeUser, httptest.NewRequest(http.MethodGet, "/", nil))
	if recHomeUser.Code != http.StatusOK || !strings.Contains(recHomeUser.Body.String(), "Custom Kinari Installed") {
		t.Fatalf("GET / with user-installed kinari = %d, expected user kinari template", recHomeUser.Code)
	}
}
