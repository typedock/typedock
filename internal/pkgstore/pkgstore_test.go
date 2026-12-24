package pkgstore

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/s3client"
)

type memStorage struct {
	mu      sync.RWMutex
	objects map[string][]byte
	types   map[string]string
}

func newMemStorage() *memStorage {
	return &memStorage{
		objects: make(map[string][]byte),
		types:   make(map[string]string),
	}
}

func (m *memStorage) DriverName() string { return "gcs" }

func (m *memStorage) PutObject(_ context.Context, relKey, contentType string, data []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := append([]byte(nil), data...)
	m.objects[relKey] = cp
	m.types[relKey] = contentType
	return relKey, nil
}

func (m *memStorage) OpenObject(_ context.Context, storageKey string, _ s3client.OpenOptions) (*s3client.ObjectStream, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectStream{
		StatusCode: http.StatusOK,
		Meta: s3client.ObjectMeta{
			ContentType:   m.types[storageKey],
			ContentLength: int64(len(data)),
			ETag:          `"mem-etag"`,
		},
		Body: io.NopCloser(bytes.NewReader(data)),
	}, nil
}

func (m *memStorage) HeadObject(_ context.Context, storageKey string) (*s3client.ObjectMeta, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectMeta{
		ContentType:   m.types[storageKey],
		ContentLength: int64(len(data)),
		ETag:          `"mem-etag"`,
	}, nil
}

func (m *memStorage) DeleteObject(_ context.Context, storageKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, storageKey)
	delete(m.types, storageKey)
	return nil
}

func (m *memStorage) TestConnection(_ context.Context) error { return nil }

func makeTestZip(t *testing.T, entries map[string][]byte, symlinks map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	for name, target := range symlinks {
		hdr := &zip.FileHeader{Name: name}
		hdr.SetMode(os.ModeSymlink | 0o777)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip create symlink %s: %v", name, err)
		}
		if _, err := w.Write([]byte(target)); err != nil {
			t.Fatalf("zip write symlink %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestExtractSafeZipSecurityGuards(t *testing.T) {
	// Symlink must be rejected
	symZip := makeTestZip(t, map[string][]byte{
		"theme.json": []byte(`{"name":"Test"}`),
	}, map[string]string{
		"layouts/evil.html": "/etc/passwd",
	})
	if _, _, err := ExtractSafeZip(bytes.NewReader(symZip), int64(len(symZip)), "theme.json"); err == nil {
		t.Fatal("expected symlink in ZIP to be rejected")
	}

	// Zip-Slip must be rejected
	slipZip := makeTestZip(t, map[string][]byte{
		"theme.json":       []byte(`{"name":"Test"}`),
		"../outside/x.txt": []byte("evil"),
	}, nil)
	if _, _, err := ExtractSafeZip(bytes.NewReader(slipZip), int64(len(slipZip)), "theme.json"); err == nil {
		t.Fatal("expected path traversal in ZIP to be rejected")
	}
}

func TestThreeTierPublishLightweightRuntimeAndRebuild(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	storage := newMemStorage()
	store := NewStore(database, storage, filepath.Join(tmp, "work"))

	// Heavy image asset (1.5 MiB) inside a custom theme ZIP
	heavyHero := bytes.Repeat([]byte{0x89, 0x50, 0x4E, 0x47}, 384*1024)
	themeZipV1 := makeTestZip(t, map[string][]byte{
		"brand/theme.json":            []byte(`{"name":"Brand","version":"1.0.0"}`),
		"brand/layouts/base.html":     []byte(`<!doctype html><html><body>{% block content %}{% endblock %}</body></html>`),
		"brand/assets/css/main.css":   []byte(`body{color:#111}`),
		"brand/assets/img/hero.png":   heavyHero,
		"brand/assets/screenshot.svg": []byte(`<svg></svg>`),
	}, nil)

	filesV1, slug, err := ExtractSafeZip(bytes.NewReader(themeZipV1), int64(len(themeZipV1)), "theme.json")
	if err != nil || slug != "brand" {
		t.Fatalf("ExtractSafeZip v1 = (%q, %v)", slug, err)
	}

	rel1, err := store.Publish(context.Background(), PublishInput{
		Kind:      KindTheme,
		Slug:      "brand",
		Version:   "1.0.0",
		SourceZip: themeZipV1,
		Files:     filesV1,
	})
	if err != nil {
		t.Fatalf("Publish v1: %v", err)
	}
	if rel1.Manifest == nil || rel1.Manifest.FormatVersion != RuntimeFormatVersion {
		t.Fatalf("unexpected runtime manifest: %+v", rel1.Manifest)
	}
	if rel1.Manifest.PreviewAsset != "screenshot.svg" {
		t.Fatalf("PreviewAsset = %q, want screenshot.svg", rel1.Manifest.PreviewAsset)
	}

	// Verify runtime_zip stored in DB is tiny (excludes 1.5 MiB hero.png)
	var rtZipLen int
	if err := database.QueryRow(`SELECT LENGTH(runtime_zip) FROM package_releases WHERE id = ?`, rel1.ID).Scan(&rtZipLen); err != nil {
		t.Fatalf("query runtime_zip len: %v", err)
	}
	if rtZipLen > 16*1024 {
		t.Fatalf("expected lightweight runtime_zip (<16KB), got %d bytes", rtZipLen)
	}

	// Verify extracted runtime dir on cold start does NOT contain assets/img/hero.png
	extractedDir, _, err := store.EnsureExtracted(context.Background(), KindTheme, "brand")
	if err != nil {
		t.Fatalf("EnsureExtracted: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(extractedDir, "assets", "img", "hero.png")); !os.IsNotExist(statErr) {
		t.Fatal("heavy image asset must not be extracted into runtime work dir")
	}
	if _, statErr := os.Stat(filepath.Join(extractedDir, "layouts", "base.html")); statErr != nil {
		t.Fatalf("expected layout file in runtime dir: %v", statErr)
	}

	// Verify public asset serving works for authorized assets and blocks source.zip / unknown keys
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/assets/themes/brand/"+rel1.ContentHash+"/css/main.css", nil)
	store.ServePublicAsset(rec, req, "themes", "brand", rel1.ContentHash, "css/main.css")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "color:#111") {
		t.Fatalf("ServePublicAsset CSS = %d %q", rec.Code, rec.Body.String())
	}

	recBlocked := httptest.NewRecorder()
	store.ServePublicAsset(recBlocked, req, "themes", "brand", rel1.ContentHash, "theme.json")
	if recBlocked.Code != http.StatusNotFound {
		t.Fatalf("expected private theme.json to return 404, got %d", recBlocked.Code)
	}

	// Publish v2, then rollback to v1
	themeZipV2 := makeTestZip(t, map[string][]byte{
		"brand/theme.json":          []byte(`{"name":"Brand","version":"2.0.0"}`),
		"brand/layouts/base.html":   []byte(`<!doctype html><html><body data-v="2">{% block content %}{% endblock %}</body></html>`),
		"brand/assets/css/main.css": []byte(`body{color:#222}`),
	}, nil)
	filesV2, _, _ := ExtractSafeZip(bytes.NewReader(themeZipV2), int64(len(themeZipV2)), "theme.json")
	rel2, err := store.Publish(context.Background(), PublishInput{
		Kind:      KindTheme,
		Slug:      "brand",
		Version:   "2.0.0",
		SourceZip: themeZipV2,
		Files:     filesV2,
	})
	if err != nil || rel2.Version != "2.0.0" {
		t.Fatalf("Publish v2: (%+v, %v)", rel2, err)
	}

	rolledBack, err := store.RollbackToPrevious(context.Background(), KindTheme, "brand")
	if err != nil || rolledBack.Version != "1.0.0" {
		t.Fatalf("RollbackToPrevious = (%+v, %v)", rolledBack, err)
	}

	// Rebuild runtime.zip from source.zip in object storage
	rebuilt, err := store.RebuildRuntime(context.Background(), KindTheme, "brand")
	if err != nil || rebuilt != 2 {
		t.Fatalf("RebuildRuntime = (%d, %v), want (2, nil)", rebuilt, err)
	}

	// Verify unknown future format_version is rejected fail-closed
	badZip := makeTestZip(t, map[string][]byte{
		RuntimeManifestFilename: []byte(`{"format_version":99,"kind":"theme","slug":"brand","runtime_sha256":"abc"}`),
	}, nil)
	if _, err := ExtractRuntimeZipToDir(badZip, filepath.Join(tmp, "future")); err == nil {
		t.Fatal("expected unsupported future format_version to be rejected")
	}

	// Verify traditional atomic filesystem installer
	tradDir := filepath.Join(tmp, "themes")
	if err := InstallToFilesystemAtomic(filesV1, tradDir, "brand"); err != nil {
		t.Fatalf("InstallToFilesystemAtomic v1: %v", err)
	}
	if err := InstallToFilesystemAtomic(filesV2, tradDir, "brand"); err != nil {
		t.Fatalf("InstallToFilesystemAtomic v2: %v", err)
	}
	rawJSON, err := os.ReadFile(filepath.Join(tradDir, "brand", "theme.json"))
	if err != nil || !strings.Contains(string(rawJSON), `"2.0.0"`) {
		t.Fatalf("expected replaced theme.json v2, got %q (%v)", string(rawJSON), err)
	}
}
