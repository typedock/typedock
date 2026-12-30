package plugin

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/s3client"
)

type stubNativePlugin struct {
	slug string
}

func (s *stubNativePlugin) Manifest() *Manifest {
	return &Manifest{Slug: s.slug, Name: s.slug, Version: "1.0.0", Native: true}
}

func (s *stubNativePlugin) Init(_ *NativeContext) error { return nil }
func (s *stubNativePlugin) Shutdown() error             { return nil }

type memKeyedStorage struct {
	mu      sync.RWMutex
	objects map[string][]byte
	types   map[string]string
	failPut bool
}

func newMemKeyedStorage() *memKeyedStorage {
	return &memKeyedStorage{
		objects: make(map[string][]byte),
		types:   make(map[string]string),
	}
}

func (m *memKeyedStorage) DriverName() string { return "gcs" }

func (m *memKeyedStorage) PutObject(_ context.Context, relKey, contentType string, data []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPut {
		return "", errors.New("object storage connection refused")
	}
	key := "test/" + strings.TrimLeft(relKey, "/")
	m.objects[key] = append([]byte(nil), data...)
	m.types[key] = contentType
	return key, nil
}

func (m *memKeyedStorage) OpenObject(_ context.Context, storageKey string, _ s3client.OpenOptions) (*s3client.ObjectStream, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectStream{
		StatusCode: http.StatusOK,
		Meta:       s3client.ObjectMeta{ContentType: m.types[storageKey], ContentLength: int64(len(data))},
		Body:       io.NopCloser(bytes.NewReader(data)),
	}, nil
}

func (m *memKeyedStorage) HeadObject(_ context.Context, storageKey string) (*s3client.ObjectMeta, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectMeta{ContentType: m.types[storageKey], ContentLength: int64(len(data))}, nil
}

func (m *memKeyedStorage) DeleteObject(_ context.Context, storageKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, storageKey)
	delete(m.types, storageKey)
	return nil
}

func (m *memKeyedStorage) TestConnection(_ context.Context) error { return nil }

func (m *memKeyedStorage) HasKey(key string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.objects[key]
	return ok
}

func TestInstallNewZipBytesFilesystemLayoutsAndNoJSBoot(t *testing.T) {
	mgr, cfg, database := setupPluginTestEnv(t)

	// Root-level ZIP with a boot() function that throws if executed.
	rootZip := makeTestZip(t, map[string]string{
		"plugin.json": `{"slug":"alpha","name":"Alpha","version":"1.2.3","entry":"plugin.js"}`,
		"plugin.js":   `function boot(ctx) { ctx.kv.set("ran", "yes"); throw new Error("must not run on install"); }`,
	})
	man, err := mgr.InstallNewZipBytes(rootZip, "")
	if err != nil {
		t.Fatalf("InstallNewZipBytes root layout: %v", err)
	}
	if man.Slug != "alpha" || man.Version != "1.2.3" {
		t.Fatalf("unexpected manifest: %+v", man)
	}
	if mgr.IsEnabled("alpha") {
		t.Fatal("newly installed plugin must remain disabled")
	}
	if val, ok, kvErr := NewPluginKV(database, "alpha").Get(context.Background(), "ran"); kvErr != nil || ok || val != "" {
		t.Fatalf("install must not execute plugin JS or touch KV; got (%q, %v, %v)", val, ok, kvErr)
	}

	// Single top-level directory ZIP whose directory name differs from manifest slug.
	nestedZip := makeTestZip(t, map[string]string{
		"wrapper-dir/plugin.json": `{"slug":"beta","name":"Beta","version":"2.0.0","entry":"main.js"}`,
		"wrapper-dir/main.js":     `function boot(ctx) {}`,
		"wrapper-dir/LICENSE":     "Apache-2.0",
		"wrapper-dir/NOTICE":      "TypeDock",
	})
	man2, err := mgr.InstallNewZipBytes(nestedZip, "")
	if err != nil {
		t.Fatalf("InstallNewZipBytes nested layout: %v", err)
	}
	if man2.Slug != "beta" || man2.Version != "2.0.0" {
		t.Fatalf("unexpected nested manifest: %+v", man2)
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginsDir, "beta", "main.js")); err != nil {
		t.Fatalf("expected extracted beta/main.js: %v", err)
	}
	if database == nil {
		t.Fatal("expected db")
	}
}

func TestInstallNewZipBytesConflictsAndAdminReplaceRegression(t *testing.T) {
	mgr, cfg, database := setupPluginTestEnv(t)
	mgr.RegisterNative(&stubNativePlugin{slug: "backup"})

	// 1. Install plugin v1.0.0
	v1Zip := makeTestZip(t, map[string]string{
		"myplug/plugin.json": `{"slug":"myplug","name":"My Plug","version":"1.0.0","entry":"plugin.js"}`,
		"myplug/plugin.js":   `function boot(ctx) {}`,
	})
	if _, err := mgr.InstallNewZipBytes(v1Zip, ""); err != nil {
		t.Fatalf("initial install: %v", err)
	}

	// Seed manual edit + KV entry to verify failed re-installs preserve both.
	customNotePath := filepath.Join(cfg.PluginsDir, "myplug", "custom-note.txt")
	if err := os.WriteFile(customNotePath, []byte("manual-edit"), 0o644); err != nil {
		t.Fatalf("write manual edit: %v", err)
	}
	kv := NewPluginKV(database, "myplug")
	if err := kv.Set(context.Background(), "state", "keep-me"); err != nil {
		t.Fatalf("kv.Set: %v", err)
	}

	// 2. Re-installing same version must fail with ErrPluginConflict and keep files/KV intact.
	if _, err := mgr.InstallNewZipBytes(v1Zip, ""); !errors.Is(err, ErrPluginConflict) {
		t.Fatalf("same version reinstall = %v, want ErrPluginConflict", err)
	}
	// 3. Installing different version of same slug must also fail with ErrPluginConflict.
	v2Zip := makeTestZip(t, map[string]string{
		"myplug/plugin.json": `{"slug":"myplug","name":"My Plug","version":"2.0.0","entry":"plugin.js"}`,
		"myplug/plugin.js":   `function boot(ctx) {}`,
	})
	if _, err := mgr.InstallNewZipBytes(v2Zip, ""); !errors.Is(err, ErrPluginConflict) {
		t.Fatalf("different version install = %v, want ErrPluginConflict", err)
	}
	if raw, err := os.ReadFile(customNotePath); err != nil || string(raw) != "manual-edit" {
		t.Fatalf("manual edit must be preserved on conflict: (%q, %v)", string(raw), err)
	}
	if val, ok, err := kv.Get(context.Background(), "state"); err != nil || !ok || val != "keep-me" {
		t.Fatalf("KV must be preserved on conflict: (%q, %v, %v)", val, ok, err)
	}

	// 4. Regression: admin InstallZipBytes still permits in-place replacement.
	replaced, err := mgr.InstallZipBytes(v2Zip, "admin-1")
	if err != nil {
		t.Fatalf("admin InstallZipBytes replace regression failed: %v", err)
	}
	if replaced.Version != "2.0.0" {
		t.Fatalf("replaced version = %q, want 2.0.0", replaced.Version)
	}

	// 5. Broken directory (no plugin.json) is treated as existing and protected.
	brokenDir := filepath.Join(cfg.PluginsDir, "broken-dir")
	if err := os.MkdirAll(brokenDir, 0o755); err != nil {
		t.Fatalf("mkdir broken-dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write broken-dir file: %v", err)
	}
	brokenZip := makeTestZip(t, map[string]string{
		"plugin.json": `{"slug":"broken-dir","name":"Broken","version":"1.0.0","entry":"plugin.js"}`,
		"plugin.js":   `function boot(ctx) {}`,
	})
	if _, err := mgr.InstallNewZipBytes(brokenZip, ""); !errors.Is(err, ErrPluginConflict) {
		t.Fatalf("broken directory conflict = %v, want ErrPluginConflict", err)
	}
	if _, err := os.Stat(filepath.Join(brokenDir, "keep.txt")); err != nil {
		t.Fatalf("broken directory contents must remain intact: %v", err)
	}

	// 6. Dangling symlink in PluginsDir is also treated as existing.
	symlinkPath := filepath.Join(cfg.PluginsDir, "link-plug")
	if err := os.Symlink(filepath.Join(cfg.PluginsDir, "does-not-exist"), symlinkPath); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}
	linkZip := makeTestZip(t, map[string]string{
		"plugin.json": `{"slug":"link-plug","name":"Link Plug","version":"1.0.0","entry":"plugin.js"}`,
		"plugin.js":   `function boot(ctx) {}`,
	})
	if _, err := mgr.InstallNewZipBytes(linkZip, ""); !errors.Is(err, ErrPluginConflict) {
		t.Fatalf("dangling symlink conflict = %v, want ErrPluginConflict", err)
	}
	if _, err := os.Lstat(symlinkPath); err != nil {
		t.Fatalf("dangling symlink must remain intact: %v", err)
	}

	// 7. Reserved native slug is rejected.
	nativeZip := makeTestZip(t, map[string]string{
		"plugin.json": `{"slug":"backup","name":"Fake Backup","version":"1.0.0","entry":"plugin.js"}`,
		"plugin.js":   `function boot(ctx) {}`,
	})
	if _, err := mgr.InstallNewZipBytes(nativeZip, ""); !errors.Is(err, ErrPluginConflict) {
		t.Fatalf("native collision = %v, want ErrPluginConflict", err)
	}

	// 8. Leftover plugins.enabled entry (even with no directory on disk) is rejected.
	if err := mgr.Site.Set(enabledPluginsOptionKey, []string{"ghost-enabled"}, "plugins"); err != nil {
		t.Fatalf("set plugins.enabled: %v", err)
	}
	ghostZip := makeTestZip(t, map[string]string{
		"plugin.json": `{"slug":"ghost-enabled","name":"Ghost","version":"1.0.0","entry":"plugin.js"}`,
		"plugin.js":   `function boot(ctx) {}`,
	})
	if _, err := mgr.InstallNewZipBytes(ghostZip, ""); !errors.Is(err, ErrPluginConflict) {
		t.Fatalf("leftover enabled slug conflict = %v, want ErrPluginConflict", err)
	}
	if _, err := os.Lstat(filepath.Join(cfg.PluginsDir, "ghost-enabled")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected plugin must not be written to disk; lstat err=%v", err)
	}
}

func TestInstallNewZipBytesValidationAndReadErrors(t *testing.T) {
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.8.1"

	mgr, cfg, database := setupPluginTestEnv(t)

	cases := []struct {
		name string
		zip  []byte
		want string
	}{
		{
			name: "empty",
			zip:  nil,
			want: "empty zip",
		},
		{
			name: "corrupt",
			zip:  []byte("not-a-zip"),
			want: "open zip",
		},
		{
			name: "theme zip rejected",
			zip: makeTestZip(t, map[string]string{
				"theme.json": `{"slug":"t1","name":"T1","version":"1.0.0"}`,
			}),
			want: "plugin.json not found",
		},
		{
			name: "embed zip rejected",
			zip: makeTestZip(t, map[string]string{
				"embed.json": `{"slug":"e1","name":"E1","version":"1.0.0"}`,
			}),
			want: "plugin.json not found",
		},
		{
			name: "missing entry",
			zip: makeTestZip(t, map[string]string{
				"plugin.json": `{"slug":"no-entry","name":"No Entry","version":"1.0.0","entry":"missing.js"}`,
			}),
			want: "entry file",
		},
		{
			name: "unsafe entry path",
			zip: makeTestZip(t, map[string]string{
				"plugin.json": `{"slug":"bad-entry","name":"Bad","version":"1.0.0","entry":"../escape.js"}`,
			}),
			want: "invalid plugin entry",
		},
		{
			name: "invalid migration path",
			zip: makeTestZip(t, map[string]string{
				"plugin.json": `{"slug":"bad-mig","name":"Bad","version":"1.0.0","entry":"plugin.js","migrations":["../x.sql"]}`,
				"plugin.js":   `function boot(ctx) {}`,
			}),
			want: "invalid plugin migration path",
		},
		{
			name: "invalid reader_scopes",
			zip: makeTestZip(t, map[string]string{
				"plugin.json": `{"slug":"bad-scope","name":"Bad","version":"1.0.0","entry":"plugin.js","reader_scopes":["*"]}`,
				"plugin.js":   `function boot(ctx) {}`,
			}),
			want: "reader_scopes",
		},
		{
			name: "unsupported api_version",
			zip: makeTestZip(t, map[string]string{
				"plugin.json": `{"slug":"bad-api","name":"Bad","version":"1.0.0","api_version":99,"entry":"plugin.js"}`,
				"plugin.js":   `function boot(ctx) {}`,
			}),
			want: "unsupported api_version",
		},
		{
			name: "requires future typedock",
			zip: makeTestZip(t, map[string]string{
				"plugin.json": `{"slug":"future-td","name":"Future","version":"1.0.0","requires_typedock":">=99.0.0","entry":"plugin.js"}`,
				"plugin.js":   `function boot(ctx) {}`,
			}),
			want: "requires TypeDock",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := mgr.InstallNewZipBytes(tc.zip, ""); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}

	// Corrupt plugins.enabled JSON must fail rather than be treated as empty.
	if _, err := database.Exec(
		`INSERT INTO site_options (key_name, value, group_name, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(key_name) DO UPDATE SET value = excluded.value`,
		enabledPluginsOptionKey, "{not-valid-json", "plugins", "2026-12-29T00:00:00Z",
	); err != nil {
		t.Fatalf("insert corrupt plugins.enabled: %v", err)
	}
	validZip := makeTestZip(t, map[string]string{
		"plugin.json": `{"slug":"fresh","name":"Fresh","version":"1.0.0","entry":"plugin.js"}`,
		"plugin.js":   `function boot(ctx) {}`,
	})
	if _, err := mgr.InstallNewZipBytes(validZip, ""); err == nil || errors.Is(err, ErrPluginConflict) {
		t.Fatalf("expected non-conflict read/parse error for corrupt plugins.enabled, got %v", err)
	}

	// Restore valid plugins.enabled, then simulate non-directory PluginsDir (ENOTDIR on Lstat).
	if err := mgr.Site.Set(enabledPluginsOptionKey, []string{}, "plugins"); err != nil {
		t.Fatalf("reset plugins.enabled: %v", err)
	}
	blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("write blocking file: %v", err)
	}
	cfg.PluginsDir = blockingFile
	if _, err := mgr.InstallNewZipBytes(validZip, ""); err == nil || errors.Is(err, ErrPluginConflict) {
		t.Fatalf("expected path inspection error when PluginsDir is a regular file, got %v", err)
	}
}

func TestInstallNewZipBytesStatelessPreAndPostPublishFailures(t *testing.T) {
	mgr, cfg, database := setupPluginTestEnv(t)
	cfg.Mode = core.ModeStateless
	cfg.WorkDir = filepath.Join(t.TempDir(), "work")
	if err := cfg.EnsureWorkDirs(); err != nil {
		t.Fatalf("EnsureWorkDirs: %v", err)
	}

	storage := newMemKeyedStorage()
	store := pkgstore.NewStore(database, storage, cfg.EffectiveWorkDir())
	store.SyncGenFunc = func() string { return mgr.Site.SyncGen("packages") }
	mgr.PkgStore = store

	zipV1 := makeTestZip(t, map[string]string{
		"cloudplug/plugin.json": `{"slug":"cloudplug","name":"Cloud Plug","version":"1.0.0","entry":"plugin.js"}`,
		"cloudplug/plugin.js":   `function boot(ctx) { throw new Error("must not execute during install"); }`,
	})

	// 1. Pre-publish storage failure: fails before DB activation, not PostPublishError, no local fallback.
	storage.failPut = true
	_, err := mgr.InstallNewZipBytes(zipV1, "")
	if err == nil {
		t.Fatal("expected pre-publish storage failure")
	}
	var postErr *PostPublishError
	if errors.As(err, &postErr) {
		t.Fatalf("storage failure before publish must not be PostPublishError: %v", err)
	}
	if active, getErr := store.GetActive(context.Background(), pkgstore.KindPlugin, "cloudplug"); getErr != nil || active != nil {
		t.Fatalf("expected no active release after pre-publish failure, got (%+v, %v)", active, getErr)
	}
	if _, statErr := os.Lstat(filepath.Join(cfg.PluginsDir, "cloudplug")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("stateless failure must not fall back to local PluginsDir; err=%v", statErr)
	}

	// 2. Successful stateless publish.
	storage.failPut = false
	beforeGen := mgr.Site.SyncGenFresh("packages")
	man, err := mgr.InstallNewZipBytes(zipV1, "")
	if err != nil {
		t.Fatalf("stateless InstallNewZipBytes: %v", err)
	}
	if man.Slug != "cloudplug" || man.Version != "1.0.0" {
		t.Fatalf("unexpected stateless manifest: %+v", man)
	}
	if mgr.IsEnabled("cloudplug") {
		t.Fatal("stateless installed plugin must remain disabled")
	}
	afterGen := mgr.Site.SyncGenFresh("packages")
	if afterGen == "" || afterGen == beforeGen {
		t.Fatalf("expected sync.packages_gen to advance; before=%q after=%q", beforeGen, afterGen)
	}
	activeRel, err := store.GetActive(context.Background(), pkgstore.KindPlugin, "cloudplug")
	if err != nil || activeRel == nil || activeRel.Version != "1.0.0" || !storage.HasKey(activeRel.SourceKey) {
		t.Fatalf("unexpected active release: (%+v, %v)", activeRel, err)
	}

	// 3. Re-install conflicts against active pkgstore release.
	if _, err := mgr.InstallNewZipBytes(zipV1, ""); !errors.Is(err, ErrPluginConflict) {
		t.Fatalf("stateless duplicate install = %v, want ErrPluginConflict", err)
	}

	// 4. Post-publish failure (e.g. manifest unreadable after Publish already activated the release):
	// must return PostPublishError, report saved state + slug + recovery guidance, and keep active release intact.
	zipPostFail := makeTestZip(t, map[string]string{
		"postfail/plugin.json": `{"slug":"postfail","name":"Post Fail","version":"1.5.0","entry":"plugin.js"}`,
		"postfail/plugin.js":   `function boot(ctx) {}`,
	})
	mgr.afterPublishHook = func(slug string) {
		// Corrupt extracted plugin.json after Publish verified extraction, forcing LoadManifest failure.
		rel, rErr := store.GetActive(context.Background(), pkgstore.KindPlugin, slug)
		if rErr == nil && rel != nil {
			p := filepath.Join(cfg.EffectiveWorkDir(), "plugins", slug, rel.ContentHash, "plugin.json")
			if wErr := os.WriteFile(p, []byte("{corrupt"), 0o600); wErr != nil {
				t.Errorf("corrupt extracted plugin.json: %v", wErr)
			}
		}
	}
	defer func() { mgr.afterPublishHook = nil }()

	_, err = mgr.InstallNewZipBytes(zipPostFail, "")
	if err == nil {
		t.Fatal("expected post-publish failure")
	}
	if !errors.As(err, &postErr) {
		t.Fatalf("expected PostPublishError, got %T: %v", err, err)
	}
	if postErr.Slug != "postfail" || !strings.Contains(err.Error(), "published to pkgstore") || !strings.Contains(err.Error(), "packages rebuild") {
		t.Fatalf("unexpected PostPublishError message: %v", err)
	}
	// Active release must remain preserved (not deleted to cover up failure).
	preservedRel, err := store.GetActive(context.Background(), pkgstore.KindPlugin, "postfail")
	if err != nil || preservedRel == nil || preservedRel.Version != "1.5.0" {
		t.Fatalf("active release must be preserved after PostPublishError; got (%+v, %v)", preservedRel, err)
	}
	if _, statErr := os.Lstat(filepath.Join(cfg.PluginsDir, "postfail")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("post-publish failure must not fall back to local PluginsDir; err=%v", statErr)
	}
}
