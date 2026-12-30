package cli

import (
	"archive/zip"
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

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/registry"
	"github.com/typedock/typedock/internal/s3client"
	"github.com/typedock/typedock/internal/update"
)

type cliFakeStorage struct {
	mu      sync.RWMutex
	objects map[string][]byte
	types   map[string]string
	failPut bool
}

func newCLIFakeStorage() *cliFakeStorage {
	return &cliFakeStorage{
		objects: make(map[string][]byte),
		types:   make(map[string]string),
	}
}

func (f *cliFakeStorage) DriverName() string { return "s3" }

func (f *cliFakeStorage) PutObject(_ context.Context, relKey, contentType string, data []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPut {
		return "", errors.New("put failed: postgres://admin:topsecret@db.internal:5432/typedock")
	}
	key := "prefix/" + strings.TrimLeft(relKey, "/")
	f.objects[key] = append([]byte(nil), data...)
	f.types[key] = contentType
	return key, nil
}

func (f *cliFakeStorage) OpenObject(_ context.Context, storageKey string, _ s3client.OpenOptions) (*s3client.ObjectStream, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	data, ok := f.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectStream{
		StatusCode: http.StatusOK,
		Meta:       s3client.ObjectMeta{ContentType: f.types[storageKey], ContentLength: int64(len(data))},
		Body:       io.NopCloser(bytes.NewReader(data)),
	}, nil
}

func (f *cliFakeStorage) HeadObject(_ context.Context, storageKey string) (*s3client.ObjectMeta, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	data, ok := f.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectMeta{ContentType: f.types[storageKey], ContentLength: int64(len(data))}, nil
}

func (f *cliFakeStorage) DeleteObject(_ context.Context, storageKey string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, storageKey)
	delete(f.types, storageKey)
	return nil
}

func (f *cliFakeStorage) TestConnection(_ context.Context) error { return nil }

func writeTestPluginZipFile(t *testing.T, dest string, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	if err := os.WriteFile(dest, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write zip %s: %v", dest, err)
	}
}

func setupPackagesCLITestEnv(t *testing.T, stateless bool) (*core.Config, *db.DB, *cliFakeStorage) {
	t.Helper()
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DataDir = filepath.Join(tmp, "storage")
	cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "cms.db")
	cfg.PluginsDir = filepath.Join(tmp, "empty-plugins")
	if stateless {
		cfg.Mode = core.ModeStateless
		cfg.WorkDir = filepath.Join(tmp, "work")
		if err := cfg.EnsureWorkDirs(); err != nil {
			t.Fatalf("EnsureWorkDirs: %v", err)
		}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("close db: %v", closeErr)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return cfg, database, newCLIFakeStorage()
}

func TestPreflightAndArgumentValidation(t *testing.T) {
	tmp := t.TempDir()
	emptyFile := filepath.Join(tmp, "empty.zip")
	if err := os.WriteFile(emptyFile, nil, 0o644); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	oversizeFile := filepath.Join(tmp, "oversize.zip")
	f, err := os.Create(oversizeFile)
	if err != nil {
		t.Fatalf("create oversize file: %v", err)
	}
	if err := f.Truncate(pkgstore.MaxZipBytes + 1); err != nil {
		_ = f.Close()
		t.Fatalf("truncate oversize file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close oversize file: %v", err)
	}
	validFile := filepath.Join(tmp, "2.0.1.zip")
	writeTestPluginZipFile(t, validFile, map[string]string{
		"plugin.json": `{"slug":"demo","name":"Demo","version":"2.0.1","entry":"plugin.js"}`,
		"plugin.js":   `function boot(ctx) {}`,
	})

	badCases := []struct {
		name string
		args []string
		want string
	}{
		{"no subcommand", nil, "usage:"},
		{"unknown subcommand", []string{"bogus"}, "unknown packages subcommand"},
		{"list extra args", []string{"list", "extra"}, "extra arguments"},
		{"enable missing target", []string{"enable"}, "expected a single target"},
		{"enable bad prefix", []string{"enable", "theme/default"}, "plugin/<slug>"},
		{"disable bad prefix", []string{"disable", "form"}, "plugin/<slug>"},
		{"remove bad slug", []string{"remove", "plugin/Bad!Slug"}, "invalid package slug"},
		{"install missing file", []string{"install"}, "typedock.json not found"},
		{"install bad range version", []string{"install", "plugin/form@^2.0.0"}, "exact MAJOR.MINOR.PATCH"},
		{"install unknown flag", []string{"install", "-bogus"}, "packages install:"},
		{"install extra positional", []string{"install", "-file", validFile, "extra.zip"}, "extra arguments"},
		{"install duplicate file flag", []string{"install", "-file", validFile, "-file", validFile}, "specified once"},
		{"install url https", []string{"install", "-file", "https://example.com/a.zip"}, "URLs are not supported"},
		{"install url file scheme", []string{"install", "-file", "file:///tmp/a.zip"}, "URLs are not supported"},
		{"install stdin dash", []string{"install", "-file", "-"}, "standard input"},
		{"install directory", []string{"install", "-file", tmp}, "directory"},
		{"install missing file path", []string{"install", "-file", filepath.Join(tmp, "missing.zip")}, "does not exist"},
		{"install empty file", []string{"install", "-file", emptyFile}, "is empty"},
		{"install oversize file", []string{"install", "-file", oversizeFile}, "exceeds maximum ZIP size"},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf bytes.Buffer
			err := PreflightPackagesArgs(tc.args, &errBuf)
			if err == nil {
				t.Fatalf("expected error for args %v", tc.args)
			}
			if ExitCode(err) == 0 {
				t.Fatalf("expected non-zero exit code for %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}

	var errBuf bytes.Buffer
	if err := PreflightPackagesArgs([]string{"install", "-file", validFile}, &errBuf); err != nil {
		t.Fatalf("expected valid preflight, got %v", err)
	}
}

func TestRunPackagesInstallRelativePathArbitraryFilenameAndFilesystem(t *testing.T) {
	cfg, database, _ := setupPackagesCLITestEnv(t, false)

	// Place ZIP in a separate working directory with a version-only filename (2.0.1.zip).
	workCWD := t.TempDir()
	zipRel := filepath.Join("zips", "2.0.1.zip")
	if err := os.MkdirAll(filepath.Join(workCWD, "zips"), 0o755); err != nil {
		t.Fatalf("mkdir zips: %v", err)
	}
	writeTestPluginZipFile(t, filepath.Join(workCWD, zipRel), map[string]string{
		"ignored-top/plugin.json": `{"slug":"custom-form","name":"Custom Form","version":"2.0.1","entry":"plugin.js"}`,
		"ignored-top/plugin.js":   `function boot(ctx) {}`,
	})

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(workCWD); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		if chErr := os.Chdir(origWD); chErr != nil {
			t.Errorf("restore wd: %v", chErr)
		}
	})

	var out, errBuf bytes.Buffer
	err = RunPackages([]string{"install", "-file", zipRel}, PackagesDeps{
		Config: cfg,
		DB:     database,
	}, &out, &errBuf)
	if err != nil {
		t.Fatalf("RunPackages install: %v (stderr=%s)", err, errBuf.String())
	}
	wantOut := "Installed plugin custom-form 2.0.1 (filesystem, disabled)\n"
	if out.String() != wantOut {
		t.Fatalf("stdout = %q, want %q", out.String(), wantOut)
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginsDir, "custom-form", "plugin.json")); err != nil {
		t.Fatalf("expected installed plugin.json: %v", err)
	}
	// Existing plugin validate CLI still works on the installed plugin.
	var valOut, valErr bytes.Buffer
	if err := RunPlugin([]string{"validate", "custom-form", "-json"}, cfg, &valOut, &valErr); err != nil {
		t.Fatalf("RunPlugin validate regression: %v (%s)", err, valErr.String())
	}

	// packages rebuild must still fail in non-stateless mode.
	out.Reset()
	errBuf.Reset()
	err = RunPackages([]string{"rebuild"}, PackagesDeps{Config: cfg, DB: database}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "TYPEDOCK_MODE=managed|stateless") {
		t.Fatalf("expected managed/stateless-only error for rebuild in standard mode, got %v", err)
	}
}

func TestRunPackagesInstallStatelessRebuildAndSecretRedaction(t *testing.T) {
	cfg, database, storage := setupPackagesCLITestEnv(t, true)
	zipPath := filepath.Join(t.TempDir(), "1.0.0.zip")
	writeTestPluginZipFile(t, zipPath, map[string]string{
		"stateless-plug/plugin.json": `{"slug":"stateless-plug","name":"Stateless Plug","version":"1.0.0","entry":"plugin.js"}`,
		"stateless-plug/plugin.js":   `function boot(ctx) { /* ZIP_BODY_SECRET_TOKEN */ }`,
	})

	deps := PackagesDeps{
		Config: cfg,
		DB:     database,
		BuildStorage: func() (media.KeyedStorageDriver, error) {
			return storage, nil
		},
	}

	// Storage failure with a DSN credential in the underlying error must redact credentials and omit ZIP body.
	storage.failPut = true
	var out, errBuf bytes.Buffer
	err := RunPackages([]string{"install", "-file", zipPath}, deps, &out, &errBuf)
	if err == nil {
		t.Fatal("expected storage failure")
	}
	if strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), "ZIP_BODY_SECRET_TOKEN") {
		t.Fatalf("error leaked sensitive data: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted DSN in error, got %q", err.Error())
	}

	// Succeed when storage is healthy.
	storage.failPut = false
	out.Reset()
	errBuf.Reset()
	if err := RunPackages([]string{"install", "-file", zipPath}, deps, &out, &errBuf); err != nil {
		t.Fatalf("stateless install failed: %v", err)
	}
	wantOut := "Installed plugin stateless-plug 1.0.0 (pkgstore, disabled)\n"
	if out.String() != wantOut {
		t.Fatalf("stdout = %q, want %q", out.String(), wantOut)
	}

	// Verify sync.packages_gen updated and plugin remains disabled.
	siteSvc := content.NewSiteService(database)
	if siteSvc.SyncGenFresh("packages") == "" {
		t.Fatal("expected sync.packages_gen to be set")
	}
	mgr := plugin.NewManager(cfg, database, siteSvc, nil, nil, nil, nil, nil, nil)
	if mgr.IsEnabled("stateless-plug") {
		t.Fatal("newly installed stateless plugin must remain disabled")
	}

	// Regression: packages rebuild still works in stateless mode.
	out.Reset()
	errBuf.Reset()
	if err := RunPackages([]string{"rebuild", "-kind", "plugin", "-slug", "stateless-plug"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("packages rebuild failed: %v", err)
	}
	if !strings.Contains(out.String(), "Rebuilt 1 package runtime bundle(s)") {
		t.Fatalf("unexpected rebuild stdout: %q", out.String())
	}
}

func TestRunPackagesListEnableDisableRemove(t *testing.T) {
	cfg, database, _ := setupPackagesCLITestEnv(t, false)
	zipPath := filepath.Join(t.TempDir(), "local-plug.zip")
	writeTestPluginZipFile(t, zipPath, map[string]string{
		"local-plug/plugin.json": `{"slug":"local-plug","name":"Local Plug","version":"1.0.0","entry":"plugin.js"}`,
		"local-plug/plugin.js":   `function boot(ctx) { ctx.kv.set("persisted", "yes"); }`,
	})
	deps := PackagesDeps{Config: cfg, DB: database}

	// Install local plugin via -file.
	var out, errBuf bytes.Buffer
	if err := RunPackages([]string{"install", "-file", zipPath}, deps, &out, &errBuf); err != nil {
		t.Fatalf("install: %v", err)
	}

	// List offline (text + JSON).
	out.Reset()
	if err := RunPackages([]string{"list"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out.String(), "plugin/local-plug") || !strings.Contains(out.String(), "origin=local") || !strings.Contains(out.String(), "disabled") {
		t.Fatalf("unexpected list output:\n%s", out.String())
	}
	out.Reset()
	if err := RunPackages([]string{"list", "-json"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("list -json: %v", err)
	}
	if !strings.Contains(out.String(), `"origin": "local"`) {
		t.Fatalf("unexpected list -json output:\n%s", out.String())
	}

	// Enable -> remove must fail while enabled -> disable -> remove succeeds and preserves KV.
	out.Reset()
	if err := RunPackages([]string{"enable", "plugin/local-plug"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if err := RunPackages([]string{"remove", "plugin/local-plug"}, deps, &out, &errBuf); err == nil {
		t.Fatal("expected remove while enabled to fail")
	}
	out.Reset()
	if err := RunPackages([]string{"disable", "plugin/local-plug"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("disable: %v", err)
	}
	out.Reset()
	if err := RunPackages([]string{"remove", "plugin/local-plug"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !strings.Contains(out.String(), "Removed plugin local-plug") {
		t.Fatalf("unexpected remove stdout: %q", out.String())
	}
	if val, ok, err := plugin.NewPluginKV(database, "local-plug").Get(context.Background(), "persisted"); err != nil || !ok || val != "yes" {
		t.Fatalf("KV must be preserved after CLI remove: (%q, %v, %v)", val, ok, err)
	}
	// Native module cannot be removed.
	if err := RunPackages([]string{"remove", "plugin/backup"}, deps, &out, &errBuf); err == nil {
		t.Fatal("expected native plugin remove to fail")
	}
}

func TestRunPackagesOnlineInstallAndUpdate(t *testing.T) {
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.9.0"

	priv, pub, err := update.GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	v1Path := filepath.Join(t.TempDir(), "1.0.0.zip")
	v2Path := filepath.Join(t.TempDir(), "1.1.0.zip")
	writeTestPluginZipFile(t, v1Path, map[string]string{
		"demo-online/plugin.json": `{"slug":"demo-online","name":"Demo Online","version":"1.0.0","entry":"plugin.js"}`,
		"demo-online/plugin.js":   `function boot(ctx) {}`,
	})
	writeTestPluginZipFile(t, v2Path, map[string]string{
		"demo-online/plugin.json": `{"slug":"demo-online","name":"Demo Online","version":"1.1.0","entry":"plugin.js"}`,
		"demo-online/plugin.js":   `function boot(ctx) {}`,
	})
	v1Raw, err := os.ReadFile(v1Path)
	if err != nil {
		t.Fatalf("read v1: %v", err)
	}
	v2Raw, err := os.ReadFile(v2Path)
	if err != nil {
		t.Fatalf("read v2: %v", err)
	}
	v1SHA := sha256HexCLI(v1Raw)
	v2SHA := sha256HexCLI(v2Raw)

	now := timeNowFixed()
	var (
		mu     sync.RWMutex
		catRaw []byte
		sigRaw []byte
	)
	setCat := func(gen uint64, rels []registry.CatalogRelease) {
		cat := registry.CatalogV2{
			SchemaVersion:    2,
			RegistryID:       "typedock-official",
			Generation:       gen,
			IssuedAt:         now.Add(-timeHour()).Format("2006-01-02T15:04:05Z07:00"),
			ExpiresAt:        now.Add(24 * timeHour()).Format("2006-01-02T15:04:05Z07:00"),
			SignatureSubject: "catalog.json",
			Plugins: []registry.CatalogPlugin{
				{
					Slug:          "demo-online",
					DefaultLocale: "en",
					Author:        "TypeDock",
					Translations:  map[string]registry.LocalizedMeta{"en": {Name: "Demo Online", Summary: "Demo"}},
					Releases:      rels,
				},
			},
		}
		b, mErr := jsonMarshalCLI(cat)
		if mErr != nil {
			t.Fatalf("marshal cat: %v", mErr)
		}
		s, sErr := update.SignHybridWithContext(priv, update.RegistryCatalogSignatureContext, b, "gen", "cli test")
		if sErr != nil {
			t.Fatalf("sign cat: %v", sErr)
		}
		mu.Lock()
		catRaw = b
		sigRaw = []byte(s)
		mu.Unlock()
	}

	srv := newLocalRegistryServer(t, &mu, &catRaw, &sigRaw, map[string][]byte{
		"/v2/packages/plugins/demo-online/1.0.0.zip": v1Raw,
		"/v2/packages/plugins/demo-online/1.1.0.zip": v2Raw,
	})
	defer srv.Close()

	cfg, database, _ := setupPackagesCLITestEnv(t, false)
	deps := PackagesDeps{
		Config: cfg,
		DB:     database,
		BuildRegistry: func(site *content.SiteService) (*registry.Client, error) {
			return &registry.Client{
				BaseURL:           srv.URL + "/v2",
				TrustedKeys:       []string{pub.FormatPublicKey()},
				Site:              site,
				HTTPClient:        srv.Client(),
				Now:               timeNowFixed,
				AllowInsecureHTTP: true,
			}, nil
		},
	}

	rel1 := registry.CatalogRelease{
		Version: "1.0.0", MinTypeDockVersion: ">=0.8.1",
		DownloadPath: "packages/plugins/demo-online/1.0.0.zip", SHA256: v1SHA, Size: int64(len(v1Raw)),
	}
	rel2 := registry.CatalogRelease{
		Version: "1.1.0", MinTypeDockVersion: ">=0.8.1",
		DownloadPath: "packages/plugins/demo-online/1.1.0.zip", SHA256: v2SHA, Size: int64(len(v2Raw)),
	}
	setCat(1, []registry.CatalogRelease{rel1})

	var out, errBuf bytes.Buffer
	if err := RunPackages([]string{"install", "plugin/demo-online@1.0.0"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("online install failed: %v", err)
	}
	if !strings.Contains(out.String(), "Installed plugin demo-online 1.0.0 (registry -> filesystem, disabled)") {
		t.Fatalf("unexpected online install stdout: %q", out.String())
	}

	// Publish v1.1.0 and update via CLI.
	setCat(2, []registry.CatalogRelease{rel1, rel2})
	out.Reset()
	if err := RunPackages([]string{"update", "plugin/demo-online"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("online update failed: %v", err)
	}
	if !strings.Contains(out.String(), "Updated plugin demo-online to 1.1.0 (filesystem, disabled)") {
		t.Fatalf("unexpected online update stdout: %q", out.String())
	}
}
