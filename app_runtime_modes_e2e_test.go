package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "typedock-test-bin")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build binary failed: %v\n%s", err, string(out))
	}
	return binPath
}

func makeManagedTestConfig(t *testing.T, rootDir, dataDir, workDir, mediaBaseURL string) *core.Config {
	t.Helper()
	cfg := core.DefaultConfig(rootDir)
	cfg.Mode = core.ModeManaged
	cfg.DataDir = dataDir
	cfg.DataDirExplicit = true
	cfg.WorkDir = workDir
	cfg.DBDriver = "sqlite"
	cfg.DBSQLitePath = filepath.Join(dataDir, "cms.db")
	cfg.AppEnv = "production"
	cfg.AppURL = "https://managed.example.com"
	cfg.AppKey = "base64:0123456789abcdef0123456789abcdef"
	cfg.SessionSecret = "base64:fedcba9876543210fedcba9876543210"
	cfg.MediaURI = "s3://example-private/site-a/"
	cfg.S3Auth = "sigv4"
	cfg.S3Endpoint = "https://acct.r2.cloudflarestorage.com"
	cfg.S3Region = "auto"
	cfg.S3AccessKey = "ak-managed"
	cfg.S3SecretKey = "sk-managed"
	cfg.S3PathStyle = true
	cfg.MediaBaseURL = mediaBaseURL
	if err := cfg.ValidateRuntime(core.RuntimeValidateWeb); err != nil {
		t.Fatalf("ValidateRuntime(managed): %v", err)
	}
	if err := cfg.EnsureManagedDirs(); err != nil {
		t.Fatalf("EnsureManagedDirs: %v", err)
	}
	return cfg
}

func TestM01ReloadRejectsRuntimeModeChange(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dataDir := filepath.Join(t.TempDir(), "storage")
	t.Setenv("TYPEDOCK_MODE", "standard")
	app, err := newReloadableAppWithOptions(rootDir, dataDir, slog.New(slog.NewTextHandler(io.Discard, nil)), true)
	if err != nil {
		t.Fatalf("newReloadableAppWithOptions: %v", err)
	}
	defer app.Close()

	if app.Mode() != core.ModeStandard {
		t.Fatalf("initial Mode = %q, want standard", app.Mode())
	}

	// Attempt changing mode while running -> must fail and preserve existing mode & handler.
	t.Setenv("TYPEDOCK_MODE", "managed")
	if _, err := app.Reload(); err == nil || !strings.Contains(err.Error(), "not allowed while running") {
		t.Fatalf("expected live mode change error, got %v", err)
	}
	if app.Mode() != core.ModeStandard {
		t.Fatalf("mode mutated after failed reload: got %q", app.Mode())
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("handler broken after rejected reload: status=%d", rec.Code)
	}
}

func TestM03ProcessEntrypointAndInvalidModeRejection(t *testing.T) {
	binPath := buildTestBinary(t)

	// Help and version work without any runtime configuration.
	for _, args := range [][]string{{"-help"}, {"-cli", "version"}} {
		cmd := exec.Command(binPath, args...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("typedock %v failed without config: %v\n%s", args, err, string(out))
		}
	}

	cases := []struct {
		name        string
		args        []string
		env         []string
		wantContain string
	}{
		{
			name:        "managed rejected under FastCGI",
			args:        []string{"-fcgi"},
			env:         []string{"TYPEDOCK_MODE=managed"},
			wantContain: "not supported under FastCGI or CGI",
		},
		{
			name:        "managed rejected under CGI",
			args:        []string{"-cgi"},
			env:         []string{"TYPEDOCK_MODE=managed"},
			wantContain: "not supported under FastCGI or CGI",
		},
		{
			name:        "stateless rejected under FastCGI",
			args:        []string{"-fcgi"},
			env:         []string{"TYPEDOCK_MODE=stateless"},
			wantContain: "not supported under FastCGI or CGI",
		},
		{
			name:        "legacy TYPEDOCK_STATELESS=false rejected",
			args:        []string{"-http", "127.0.0.1:0"},
			env:         []string{"TYPEDOCK_STATELESS=false"},
			wantContain: "TYPEDOCK_STATELESS",
		},
		{
			name:        "uppercase TYPEDOCK_MODE rejected",
			args:        []string{"-http", "127.0.0.1:0"},
			env:         []string{"TYPEDOCK_MODE=MANAGED"},
			wantContain: "standard, managed, stateless",
		},
		{
			name:        "stateless with sqlite rejected",
			args:        []string{"-http", "127.0.0.1:0"},
			env:         []string{"TYPEDOCK_MODE=stateless", "DB_DRIVER=sqlite"},
			wantContain: "sqlite is not supported",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workRoot := t.TempDir()
			dataDir := filepath.Join(workRoot, "data")
			args := append([]string{"-root", workRoot, "-data", dataDir}, tc.args...)
			cmd := exec.Command(binPath, args...)
			cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, tc.env...)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected non-zero exit for %s, got 0\n%s", tc.name, string(out))
			}
			if !strings.Contains(string(out), tc.wantContain) {
				t.Fatalf("output %q does not contain %q", string(out), tc.wantContain)
			}
			// Must reject before creating dataDir, secrets, or DB.
			if _, statErr := os.Stat(dataDir); !os.IsNotExist(statErr) {
				t.Fatalf("data directory %s should not be created on rejected startup", dataDir)
			}
		})
	}
}

func TestM04M05M08ManagedSQLiteFullLifecycle(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	baseTmp := t.TempDir()
	dataDir := filepath.Join(baseTmp, "persistent")
	workDir1 := filepath.Join(baseTmp, "work-1")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	storage := newFakeStatelessStorage()
	oldOverride := statelessStorageOverride
	statelessStorageOverride = storage
	defer func() { statelessStorageOverride = oldOverride }()

	// Bootstrap via env in managed mode (inherits standard init/migration flow).
	t.Setenv("TYPEDOCK_MODE", "managed")
	t.Setenv("TYPEDOCK_DATA_DIR", dataDir)
	t.Setenv("TYPEDOCK_WORK_DIR", workDir1)
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("APP_ENV", "production")
	t.Setenv("APP_URL", "https://managed.example.com")
	t.Setenv("APP_KEY", "base64:0123456789abcdef0123456789abcdef")
	t.Setenv("SESSION_SECRET", "base64:fedcba9876543210fedcba9876543210")
	t.Setenv("TYPEDOCK_MEDIA_URI", "s3://example-private/site-a/")
	t.Setenv("S3_AUTH", "sigv4")
	t.Setenv("S3_ENDPOINT", "https://acct.r2.cloudflarestorage.com")
	t.Setenv("S3_REGION", "auto")
	t.Setenv("S3_ACCESS_KEY", "ak-managed")
	t.Setenv("S3_SECRET_KEY", "sk-managed")
	t.Setenv("TYPEDOCK_ADMIN_EMAIL", "admin@managed.example.com")
	t.Setenv("TYPEDOCK_ADMIN_PASSWORD", "managed-super-pass-123")
	t.Setenv("TYPEDOCK_SITE_NAME", "Managed SQLite Site")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app1, err := newReloadableAppWithOptions(rootDir, "", logger, false)
	if err != nil {
		t.Fatalf("managed startup failed: %v", err)
	}
	defer app1.Close()

	// Verify /readyz is 200 and no local uploads/backups dirs were created in persistent DataDir.
	rec := httptest.NewRecorder()
	app1.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("managed /readyz = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "backups")); !os.IsNotExist(err) {
		t.Fatal("managed mode should not create local backups directory")
	}

	// M08: Web installer & .recovery disabled (403).
	for _, path := range []string{"/admin/install", "/admin/recovery"} {
		r := httptest.NewRecorder()
		app1.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
		if r.Code != http.StatusForbidden {
			t.Fatalf("GET %s in managed mode = %d, want 403", path, r.Code)
		}
	}

	// Seed pre-existing backup schedule option to verify M08 preserves DB settings without running backup.
	siteSvc := content.NewSiteService(app1.DB())
	if err := siteSvc.Set("plugin.backup.schedule", "daily", "plugin:backup"); err != nil {
		t.Fatalf("seed backup schedule: %v", err)
	}
	cfg1 := makeManagedTestConfig(t, rootDir, dataDir, workDir1, "")
	if err := runCLI("backup", []string{"create"}, cfg1, app1.DB()); err == nil {
		t.Fatal("-cli backup must fail in managed mode")
	}
	if err := runCLI("update", nil, cfg1, app1.DB()); err == nil {
		t.Fatal("-cli update must fail in managed mode")
	}
	if err := runCLI("rollback", nil, cfg1, app1.DB()); err == nil {
		t.Fatal("-cli rollback must fail in managed mode")
	}
	if got := siteSvc.GetString("plugin.backup.schedule", ""); got != "daily" {
		t.Fatalf("pre-existing backup setting was altered: got %q", got)
	}

	// Backup plugin enable rejected; cloud-storage UI save blocked.
	pluginMgr := plugin.NewManager(cfg1, app1.DB(), siteSvc, nil, nil, nil, nil, nil, logger)
	native.RegisterAll(pluginMgr)
	if err := pluginMgr.Enable("backup"); err == nil {
		t.Fatal("backup plugin must not be enableable in managed mode")
	}

	// M04: Scheduled post published by web queue tick + plugin KV write.
	// Flush any initial piggyback tick before creating the scheduled post so Tick() deterministically publishes it.
	if _, err := app1.Queue().Tick(context.Background(), 10); err != nil {
		t.Fatalf("flush initial queue Tick: %v", err)
	}
	postSvc := content.NewPostService(app1.DB())
	past := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	schedPost, err := postSvc.Create(content.PostInput{
		Title:        "Scheduled Managed Post",
		Slug:         "scheduled-managed",
		PostType:     "post",
		Status:       "scheduled",
		ScheduledAt:  past,
		BodyMarkdown: "Scheduled body",
	})
	if err != nil {
		t.Fatalf("create scheduled post: %v", err)
	}
	tickRes, err := app1.Queue().Tick(context.Background(), 10)
	if err != nil {
		t.Fatalf("queue Tick: %v", err)
	}
	reloadedSched, err := postSvc.GetByID(schedPost.ID)
	if err != nil || reloadedSched.Status != "published" {
		t.Fatalf("scheduled post status = %v (err=%v, tick=%+v), want published", reloadedSched, err, tickRes)
	}
	formKV := plugin.NewPluginKV(app1.DB(), "form")
	if err := formKV.Set(context.Background(), "submission:1", `{"email":"reader@example.com"}`); err != nil {
		t.Fatalf("KVSet: %v", err)
	}

	// M05: Media upload -> object storage, failure never falls back to local disk, CDN swap needs no post re-save.
	mediaSvc := media.NewService(app1.DB(), cfg1.UploadsDir(), cfg1.UploadMaxBytes)
	mediaSvc.ConfigureStateless(storage, filepath.Join(workDir1, "tmp"), "")
	pngBytes := makeMinimalPNG(t)
	uploaded, err := mediaSvc.Upload("hero.png", bytes.NewReader(pngBytes), "", "")
	if err != nil {
		t.Fatalf("managed media upload: %v", err)
	}
	if !strings.HasPrefix(uploaded.CanonicalURL, "/uploads/") {
		t.Fatalf("expected canonical /uploads/ path, got %q", uploaded.CanonicalURL)
	}
	if !storage.HasKey(uploaded.StorageKey) {
		t.Fatalf("uploaded media key %q missing from object storage", uploaded.StorageKey)
	}

	// Media post using canonical path.
	if _, err := postSvc.Create(content.PostInput{
		Title:        "Media Post",
		Slug:         "media-managed",
		PostType:     "post",
		Status:       "published",
		BodyMarkdown: fmt.Sprintf("![Hero](%s)", uploaded.CanonicalURL),
	}); err != nil {
		t.Fatalf("create media post: %v", err)
	}

	// Fail storage PutObject -> must return error and NOT write local file.
	storage.mu.Lock()
	storage.failPut = true
	storage.mu.Unlock()
	if _, err := mediaSvc.Upload("fail.png", bytes.NewReader(pngBytes), "", ""); err == nil {
		t.Fatal("expected error when object storage PutObject fails")
	}
	storage.mu.Lock()
	storage.failPut = false
	storage.mu.Unlock()

	// Without CDN: rendered post uses /uploads/... and TypeDock streams it.
	rPostNoCDN := httptest.NewRecorder()
	app1.ServeHTTP(rPostNoCDN, httptest.NewRequest(http.MethodGet, "/posts/media-managed", nil))
	if rPostNoCDN.Code != http.StatusOK || !strings.Contains(rPostNoCDN.Body.String(), uploaded.CanonicalURL) {
		t.Fatalf("post without CDN failed: status=%d", rPostNoCDN.Code)
	}
	rStream := httptest.NewRecorder()
	app1.ServeHTTP(rStream, httptest.NewRequest(http.MethodGet, uploaded.CanonicalURL, nil))
	if rStream.Code != http.StatusOK {
		t.Fatalf("managed media stream = %d, want 200", rStream.Code)
	}

	// Restart with fresh empty WorkDir + CDN A, then CDN B, then remove CDN (with SkipStartupInit=true).
	app1.Close()
	for _, cdn := range []string{"https://cdn-a.example.com", "https://cdn-b.example.com", ""} {
		freshWork := filepath.Join(baseTmp, "work-cdn-"+strings.ReplaceAll(cdn, "/", "_"))
		t.Setenv("TYPEDOCK_WORK_DIR", freshWork)
		t.Setenv("TYPEDOCK_MEDIA_BASE_URL", cdn)
		t.Setenv("TYPEDOCK_SKIP_STARTUP_INIT", "true")

		appNext, err := newReloadableAppWithOptions(rootDir, "", logger, false)
		if err != nil {
			t.Fatalf("restart managed (cdn=%q): %v", cdn, err)
		}
		rPost := httptest.NewRecorder()
		appNext.ServeHTTP(rPost, httptest.NewRequest(http.MethodGet, "/posts/media-managed", nil))
		wantURL := uploaded.CanonicalURL
		if cdn != "" {
			wantURL = cdn + uploaded.CanonicalURL
		}
		if rPost.Code != http.StatusOK || !strings.Contains(rPost.Body.String(), wantURL) {
			appNext.Close()
			t.Fatalf("cdn=%q: expected %q in post HTML (status=%d)", cdn, wantURL, rPost.Code)
		}
		// Ensure private source.zip path is never exposed via /uploads/ or /assets/.
		rPriv := httptest.NewRecorder()
		appNext.ServeHTTP(rPriv, httptest.NewRequest(http.MethodGet, "/assets/packages/plugins/x/abc/source.zip", nil))
		if rPriv.Code != http.StatusNotFound {
			appNext.Close()
			t.Fatalf("private source.zip route returned %d, want 404", rPriv.Code)
		}
		appNext.Close()
	}

	// Verify CLI export-state works against the same managed SQLite DB and preserves KV/posts.
	t.Setenv("TYPEDOCK_MEDIA_BASE_URL", "")
	exportPath := filepath.Join(baseTmp, "exported.json")
	cfgExport := makeManagedTestConfig(t, rootDir, dataDir, filepath.Join(baseTmp, "work-cli"), "")
	dbCLI, err := db.Open(cfgExport)
	if err != nil {
		t.Fatalf("open db for CLI: %v", err)
	}
	defer func() { _ = dbCLI.Close() }()
	if err := runCLI("export-state", []string{"-out", exportPath}, cfgExport, dbCLI); err != nil {
		t.Fatalf("-cli export-state in managed mode failed: %v", err)
	}
	exportedRaw, err := os.ReadFile(exportPath)
	if err != nil || !strings.Contains(string(exportedRaw), "media-managed") {
		t.Fatalf("exported state missing expected post (err=%v)", err)
	}
}

func TestM06M07ManagedSQLitePkgstoreAndReadyz(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	baseTmp := t.TempDir()
	dataDir := filepath.Join(baseTmp, "persistent")
	workDir := filepath.Join(baseTmp, "work-1")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	storage := newFakeStatelessStorage()
	oldOverride := statelessStorageOverride
	statelessStorageOverride = storage
	defer func() { statelessStorageOverride = oldOverride }()

	cfg := makeManagedTestConfig(t, rootDir, dataDir, workDir, "")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.MigrateWithLock(); err != nil {
		t.Fatalf("MigrateWithLock: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "PkgStore SQLite",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "password-12345",
	}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}

	siteSvc := content.NewSiteService(database)
	pStore := pkgstore.NewStore(database, storage, cfg.EffectiveWorkDir())
	pStore.SyncGenFunc = func() string { return siteSvc.SyncGen("packages") }

	// M06: Install plugin v1 -> v2, rollback to v1, restore bundled fails when no bundled exists.
	plugV1 := buildZipBytes(t, map[string][]byte{
		"sqlplug/plugin.json": []byte(`{"slug":"sqlplug","name":"SQL Plug","version":"1.0.0","entry":"plugin.js"}`),
		"sqlplug/plugin.js":   []byte(`function init(ctx) { ctx.registerRoute("GET","/hello",function(){ return {status:200,body:"v1"}; }); }`),
	})
	plugV2 := buildZipBytes(t, map[string][]byte{
		"sqlplug/plugin.json": []byte(`{"slug":"sqlplug","name":"SQL Plug","version":"2.0.0","entry":"plugin.js"}`),
		"sqlplug/plugin.js":   []byte(`function init(ctx) { ctx.registerRoute("GET","/hello",function(){ return {status:200,body:"v2"}; }); }`),
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := plugin.NewManager(cfg, database, siteSvc, nil, nil, nil, nil, nil, logger)
	mgr.PkgStore = pStore
	if _, err := mgr.InstallZipBytes(plugV1, "admin"); err != nil {
		t.Fatalf("install plugin v1: %v", err)
	}
	if err := mgr.Enable("sqlplug"); err != nil {
		t.Fatalf("enable plugin: %v", err)
	}
	if _, err := mgr.InstallZipBytes(plugV2, "admin"); err != nil {
		t.Fatalf("install plugin v2: %v", err)
	}

	// M07: Corrupt ZIP and storage failure must leave active v2 intact.
	if _, err := mgr.InstallZipBytes([]byte("not-a-zip"), "admin"); err == nil {
		t.Fatal("corrupt ZIP should fail")
	}
	storage.mu.Lock()
	storage.failPut = true
	storage.mu.Unlock()
	if _, err := mgr.InstallZipBytes(plugV1, "admin"); err == nil {
		t.Fatal("storage failure during publish should fail")
	}
	storage.mu.Lock()
	storage.failPut = false
	storage.mu.Unlock()

	activeRel, err := pStore.GetActive(context.Background(), pkgstore.KindPlugin, "sqlplug")
	if err != nil || activeRel == nil || activeRel.Version != "2.0.0" {
		t.Fatalf("expected active v2.0.0 preserved, got %+v (err=%v)", activeRel, err)
	}

	// Rollback to v1.0.0.
	rolled, err := mgr.RollbackPlugin("sqlplug")
	if err != nil || rolled == nil || rolled.Version != "1.0.0" {
		t.Fatalf("rollback plugin = (%+v, %v), want v1.0.0", rolled, err)
	}
	// RestoreBundled must fail because sqlplug has no bundled version.
	if _, err := mgr.RestoreBundledPlugin("sqlplug"); err == nil {
		t.Fatal("RestoreBundledPlugin should fail when no bundled plugin exists")
	}

	// M07: Concurrent updates to same slug on SQLite must converge cleanly with exactly 1 active release.
	var wg sync.WaitGroup
	var successCount atomic.Int32
	for i := 0; i < 4; i++ {
		ver := fmt.Sprintf("3.0.%d", i)
		z := buildZipBytes(t, map[string][]byte{
			"raceplug/plugin.json": []byte(fmt.Sprintf(`{"slug":"raceplug","name":"Race Plug","version":"%s","entry":"plugin.js"}`, ver)),
			"raceplug/plugin.js":   []byte(`// ok`),
		})
		wg.Add(1)
		go func(zipData []byte, version string) {
			defer wg.Done()
			files := map[string][]byte{
				"plugin.json": []byte(fmt.Sprintf(`{"slug":"raceplug","name":"Race Plug","version":"%s","entry":"plugin.js"}`, version)),
				"plugin.js":   []byte(`// ok`),
			}
			if _, pubErr := pStore.Publish(context.Background(), pkgstore.PublishInput{
				Kind:      pkgstore.KindPlugin,
				Slug:      "raceplug",
				Version:   version,
				SourceZip: zipData,
				Files:     files,
			}); pubErr == nil {
				successCount.Add(1)
			}
		}(z, ver)
	}
	wg.Wait()
	if successCount.Load() == 0 {
		t.Fatal("expected at least one concurrent publish to succeed on SQLite")
	}
	var activeCnt int
	if err := database.QueryRow(`SELECT COUNT(*) FROM package_releases WHERE kind='plugin' AND slug='raceplug' AND status='active'`).Scan(&activeCnt); err != nil {
		t.Fatalf("count active releases: %v", err)
	}
	if activeCnt != 1 {
		t.Fatalf("expected exactly 1 active release after concurrent updates, got %d", activeCnt)
	}

	// M06 & /readyz: Start full app handler with fresh empty WorkDir -> plugin restores cleanly and /readyz is 200.
	workDir2 := filepath.Join(baseTmp, "work-2")
	cfg2 := makeManagedTestConfig(t, rootDir, dataDir, workDir2, "")
	h2, err := buildAppHandler(cfg2, database, logger)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	rHello := httptest.NewRecorder()
	h2.ServeHTTP(rHello, httptest.NewRequest(http.MethodGet, "/plugins/sqlplug/hello", nil))
	if rHello.Code != http.StatusOK || strings.TrimSpace(rHello.Body.String()) != "v1" {
		t.Fatalf("restored plugin route = (%d, %q), want (200, v1)", rHello.Code, rHello.Body.String())
	}
	rReady := httptest.NewRecorder()
	h2.ServeHTTP(rReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rReady.Code != http.StatusOK {
		t.Fatalf("/readyz = %d (%s), want 200", rReady.Code, rReady.Body.String())
	}

	// Corrupt active plugin runtime_zip in DB and boot with empty WorkDir -> /readyz must return 503 active_plugin_unavailable.
	if _, err := database.Exec(`UPDATE package_releases SET runtime_zip = ? WHERE kind='plugin' AND slug='sqlplug' AND status='active'`, []byte("corrupt-zip")); err != nil {
		t.Fatalf("corrupt runtime_zip: %v", err)
	}
	workDir3 := filepath.Join(baseTmp, "work-3")
	cfg3 := makeManagedTestConfig(t, rootDir, dataDir, workDir3, "")
	h3, err := buildAppHandler(cfg3, database, logger)
	if err != nil {
		t.Fatalf("buildAppHandler with broken plugin: %v", err)
	}
	rBroken := httptest.NewRecorder()
	h3.ServeHTTP(rBroken, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rBroken.Code != http.StatusServiceUnavailable || !strings.Contains(rBroken.Body.String(), "active_plugin_unavailable") {
		t.Fatalf("expected 503 active_plugin_unavailable, got %d (%s)", rBroken.Code, rBroken.Body.String())
	}
}

func TestM10HTTPGracefulShutdownAndProcessSIGTERM(t *testing.T) {
	// Part A: In-process gracefulShutdownHTTP with in-flight HTTP request + pre-reload queue tick + timeout case.
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dataDir := filepath.Join(t.TempDir(), "storage")
	t.Setenv("TYPEDOCK_MODE", "standard")
	app, err := newReloadableAppWithOptions(rootDir, dataDir, slog.New(slog.NewTextHandler(io.Discard, nil)), true)
	if err != nil {
		t.Fatalf("newReloadableAppWithOptions: %v", err)
	}

	// Start a slow periodic tick on pre-reload queue, then trigger Reload so it becomes a retired queue.
	preStarted := make(chan struct{})
	preRelease := make(chan struct{})
	preQ := app.Queue()
	preQ.RegisterPeriodic("pre-reload-slow", func(ctx context.Context) error {
		select {
		case <-preStarted:
		default:
			close(preStarted)
		}
		<-preRelease
		return nil
	})
	preCtx, preCancel := context.WithCancel(context.Background())
	defer preCancel()
	preQ.StartBackgroundTicker(preCtx, 10*time.Millisecond)
	<-preStarted

	if _, err := app.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	// Short timeout while pre-reload tick is still blocked -> must fail fast with deadline exceeded.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer shortCancel()
	if err := gracefulShutdownHTTP(shortCtx, nil, app); err == nil {
		t.Fatal("expected deadline error when pre-reload tick blocks past deadline")
	}

	// Release pre-reload tick -> shutdown completes cleanly with nil error.
	close(preRelease)
	okCtx, okCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer okCancel()
	if err := gracefulShutdownHTTP(okCtx, nil, app); err != nil {
		t.Fatalf("expected clean shutdown after tick released, got: %v", err)
	}

	// Part B: Real process SIGTERM test — POST via API, verify exit code 0, verify SQLite persisted in fresh process.
	binPath := buildTestBinary(t)
	procDataDir := filepath.Join(t.TempDir(), "proc-storage")
	keyFile := filepath.Join(t.TempDir(), "api.key")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close probe listener: %v", err)
	}

	cmd := exec.Command(binPath, "-root", rootDir, "-data", procDataDir, "-http", addr)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"TYPEDOCK_MODE=standard",
		"APP_ENV=development",
		"APP_URL=http://" + addr,
		"TYPEDOCK_ADMIN_EMAIL=ops@example.com",
		"TYPEDOCK_ADMIN_PASSWORD=sigterm-pass-1234",
		"TYPEDOCK_BOOTSTRAP_API_KEY_FILE=" + keyFile,
		"TYPEDOCK_BOOTSTRAP_SCOPES=posts:create,posts:read,posts:publish",
	}
	var procLogs bytes.Buffer
	cmd.Stdout = &procLogs
	cmd.Stderr = &procLogs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start typedock server: %v", err)
	}

	// Wait until /healthz responds 200.
	ready := false
	client := &http.Client{Timeout: 2 * time.Second}
	for i := 0; i < 60; i++ {
		resp, reqErr := client.Get("http://" + addr + "/healthz")
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		_ = cmd.Process.Kill()
		t.Fatalf("server did not become ready:\n%s", procLogs.String())
	}

	rawKey, err := os.ReadFile(keyFile)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("read bootstrap api key: %v", err)
	}
	var keyPayload bootstrapAPIKeyFilePayload
	if err := json.Unmarshal(rawKey, &keyPayload); err != nil || keyPayload.Key == "" {
		_ = cmd.Process.Kill()
		t.Fatalf("parse bootstrap api key json: err=%v raw=%s", err, string(rawKey))
	}
	apiKey := keyPayload.Key

	postBody := `{"title":"Graceful Persistence","slug":"graceful-post","status":"published","body_markdown":"Saved before SIGTERM"}`
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/api/v1/posts", strings.NewReader(postBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	postResp, err := client.Do(req)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("POST /api/v1/posts: %v", err)
	}
	postRespBytes, _ := io.ReadAll(postResp.Body)
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusCreated && postResp.StatusCode != http.StatusOK {
		_ = cmd.Process.Kill()
		t.Fatalf("POST /api/v1/posts status=%d body=%s", postResp.StatusCode, string(postRespBytes))
	}

	// Send SIGTERM and assert clean exit code 0.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case waitErr := <-waitCh:
		if waitErr != nil {
			t.Fatalf("expected exit code 0 after SIGTERM, got %v\n%s", waitErr, procLogs.String())
		}
	case <-time.After(12 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("server hung past SIGTERM timeout:\n%s", procLogs.String())
	}

	// Open SQLite DB independently and verify the committed post is intact.
	verifyCfg := core.DefaultConfig(rootDir)
	verifyCfg.DataDir = procDataDir
	verifyCfg.DBSQLitePath = filepath.Join(procDataDir, "cms.db")
	verifyDB, err := db.Open(verifyCfg)
	if err != nil {
		t.Fatalf("reopen SQLite after SIGTERM: %v", err)
	}
	defer func() { _ = verifyDB.Close() }()
	pSvc := content.NewPostService(verifyDB)
	gotPost, err := pSvc.GetBySlug("graceful-post", "post", false)
	if err != nil || gotPost == nil || gotPost.Title != "Graceful Persistence" {
		t.Fatalf("post not persisted after graceful SIGTERM: got=%+v err=%v", gotPost, err)
	}
}

func TestM11ManagedSQLiteRestoreToFreshVolumeAndNewImage(t *testing.T) {
	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	baseTmp := t.TempDir()
	volA := filepath.Join(baseTmp, "vol-a")
	workA := filepath.Join(baseTmp, "work-a")
	if err := os.MkdirAll(volA, 0o700); err != nil {
		t.Fatal(err)
	}

	storage := newFakeStatelessStorage()
	oldOverride := statelessStorageOverride
	statelessStorageOverride = storage
	defer func() { statelessStorageOverride = oldOverride }()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfgA := makeManagedTestConfig(t, repoRoot, volA, workA, "")
	dbA, err := db.Open(cfgA)
	if err != nil {
		t.Fatalf("open dbA: %v", err)
	}
	if _, err := dbA.MigrateWithLock(); err != nil {
		t.Fatalf("migrate dbA: %v", err)
	}
	if _, err := dbA.SeedInitial(db.SeedOptions{
		SiteName:      "Restore Site",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "restore-pass-1234",
	}); err != nil {
		t.Fatalf("seed dbA: %v", err)
	}

	siteA := content.NewSiteService(dbA)
	postA := content.NewPostService(dbA)
	mediaA := media.NewService(dbA, cfgA.UploadsDir(), cfgA.UploadMaxBytes)
	mediaA.ConfigureStateless(storage, filepath.Join(workA, "tmp"), "")
	pngBytes := makeMinimalPNG(t)
	up, err := mediaA.Upload("cover.png", bytes.NewReader(pngBytes), "", "")
	if err != nil {
		t.Fatalf("upload media: %v", err)
	}
	if _, err := postA.Create(content.PostInput{
		Title:        "Survived Restore",
		Slug:         "survived-restore",
		PostType:     "post",
		Status:       "published",
		BodyMarkdown: fmt.Sprintf("![Cover](%s)", up.CanonicalURL),
	}); err != nil {
		t.Fatalf("create post: %v", err)
	}

	pStoreA := pkgstore.NewStore(dbA, storage, workA)
	mgrA := plugin.NewManager(cfgA, dbA, siteA, postA, nil, nil, mediaA, nil, logger)
	mgrA.PkgStore = pStoreA
	plugZip := buildZipBytes(t, map[string][]byte{
		"custom-banner/plugin.json": []byte(`{"slug":"custom-banner","name":"Custom Banner","version":"1.2.3","entry":"plugin.js"}`),
		"custom-banner/plugin.js":   []byte(`function init(ctx) { ctx.registerRoute("GET","/ver",function(){ return {status:200,body:"banner-1.2.3"}; }); }`),
	})
	if _, err := mgrA.InstallZipBytes(plugZip, "admin"); err != nil {
		t.Fatalf("install plugin: %v", err)
	}
	if err := mgrA.Enable("custom-banner"); err != nil {
		t.Fatalf("enable plugin: %v", err)
	}
	kvA := plugin.NewPluginKV(dbA, "custom-banner")
	if err := kvA.Set(context.Background(), "answer:1", "kept-across-restore"); err != nil {
		t.Fatalf("KVSet: %v", err)
	}

	// Clean checkpoint + close before taking consistent SQLite copy.
	if _, err := dbA.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("wal_checkpoint: %v", err)
	}
	if err := dbA.Close(); err != nil {
		t.Fatalf("close dbA: %v", err)
	}

	// Copy consistent cms.db into a brand-new empty volume volB + fresh workB + new image root with updated bundled default theme.
	volB := filepath.Join(baseTmp, "vol-b")
	workB := filepath.Join(baseTmp, "work-b")
	imageB := filepath.Join(baseTmp, "image-b")
	if err := os.MkdirAll(volB, 0o700); err != nil {
		t.Fatal(err)
	}
	dbRaw, err := os.ReadFile(filepath.Join(volA, "cms.db"))
	if err != nil {
		t.Fatalf("read source cms.db: %v", err)
	}
	if err := os.WriteFile(filepath.Join(volB, "cms.db"), dbRaw, 0o600); err != nil {
		t.Fatalf("write restored cms.db: %v", err)
	}

	// Prepare imageB with an updated bundled default theme (marker "BUNDLED-IMAGE-V2") while keeping embeds/plugins empty or copied.
	copyDirForModeTest(t, filepath.Join(repoRoot, "themes"), filepath.Join(imageB, "themes"))
	copyDirForModeTest(t, filepath.Join(repoRoot, "embeds"), filepath.Join(imageB, "embeds"))
	copyDirForModeTest(t, filepath.Join(repoRoot, "plugins"), filepath.Join(imageB, "plugins"))
	baseTplPath := filepath.Join(imageB, "themes", "default", "layouts", "base.html")
	baseTplRaw, err := os.ReadFile(baseTplPath)
	if err != nil {
		t.Fatalf("read default base.html: %v", err)
	}
	if err := os.WriteFile(baseTplPath, append(baseTplRaw, []byte("\n<!-- BUNDLED-IMAGE-V2 -->\n")...), 0o644); err != nil {
		t.Fatalf("update bundled theme template: %v", err)
	}

	cfgB := makeManagedTestConfig(t, imageB, volB, workB, "")
	dbB, err := db.Open(cfgB)
	if err != nil {
		t.Fatalf("open dbB: %v", err)
	}
	defer func() { _ = dbB.Close() }()

	hB, err := buildAppHandler(cfgB, dbB, logger)
	if err != nil {
		t.Fatalf("buildAppHandler on restored volume: %v", err)
	}

	// 1. Post + image + updated bundled theme marker are rendered.
	rPost := httptest.NewRecorder()
	hB.ServeHTTP(rPost, httptest.NewRequest(http.MethodGet, "/posts/survived-restore", nil))
	if rPost.Code != http.StatusOK {
		t.Fatalf("restored post status=%d", rPost.Code)
	}
	body := rPost.Body.String()
	if !strings.Contains(body, up.CanonicalURL) || !strings.Contains(body, "BUNDLED-IMAGE-V2") {
		t.Fatalf("restored post missing media or updated bundled theme marker")
	}

	// 2. Media streams from object storage.
	rImg := httptest.NewRecorder()
	hB.ServeHTTP(rImg, httptest.NewRequest(http.MethodGet, up.CanonicalURL, nil))
	if rImg.Code != http.StatusOK {
		t.Fatalf("restored media stream status=%d", rImg.Code)
	}

	// 3. Overridden ZIP plugin restored into fresh workB and KV preserved.
	rPlug := httptest.NewRecorder()
	hB.ServeHTTP(rPlug, httptest.NewRequest(http.MethodGet, "/plugins/custom-banner/ver", nil))
	if rPlug.Code != http.StatusOK || strings.TrimSpace(rPlug.Body.String()) != "banner-1.2.3" {
		t.Fatalf("restored plugin route = (%d, %q), want (200, banner-1.2.3)", rPlug.Code, rPlug.Body.String())
	}
	kvB := plugin.NewPluginKV(dbB, "custom-banner")
	kvVal, ok, err := kvB.Get(context.Background(), "answer:1")
	if err != nil || !ok || kvVal != "kept-across-restore" {
		t.Fatalf("KVGet after restore = (%q, %v, %v)", kvVal, ok, err)
	}
	// Ensure auth helper unused warning does not happen if imported; verify users exist.
	authB := auth.NewService(dbB, cfgB.SessionSecret)
	if _, err := authB.Authenticate("admin@example.com", "restore-pass-1234"); err != nil {
		t.Fatalf("admin login after restore failed: %v", err)
	}
}

func TestM08AdminUpdatePageHidesSelfUpdateFormInManagedMode(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	baseTmp := t.TempDir()
	dataDir := filepath.Join(baseTmp, "persistent")
	workDir := filepath.Join(baseTmp, "work")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	storage := newFakeStatelessStorage()
	oldOverride := statelessStorageOverride
	statelessStorageOverride = storage
	defer func() { statelessStorageOverride = oldOverride }()

	cfg := makeManagedTestConfig(t, rootDir, dataDir, workDir, "")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.MigrateWithLock(); err != nil {
		t.Fatalf("MigrateWithLock: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Managed UI",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "password-12345",
	}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}
	h, err := buildAppHandler(cfg, database, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}

	// Sign in via /admin/login.
	loginGet := httptest.NewRecorder()
	h.ServeHTTP(loginGet, httptest.NewRequest(http.MethodGet, "/admin/login", nil))
	csrf := extractHiddenCSRF(t, loginGet.Body.String())
	cookies := loginGet.Result().Cookies()

	form := url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"password-12345"},
	}
	loginPostReq := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	loginPostReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range cookies {
		loginPostReq.AddCookie(c)
	}
	loginPost := httptest.NewRecorder()
	h.ServeHTTP(loginPost, loginPostReq)
	if loginPost.Code != http.StatusFound {
		t.Fatalf("admin login status=%d", loginPost.Code)
	}
	allCookies := append([]*http.Cookie{}, cookies...)
	allCookies = append(allCookies, loginPost.Result().Cookies()...)

	updReq := httptest.NewRequest(http.MethodGet, "/admin/settings/update", nil)
	for _, c := range allCookies {
		updReq.AddCookie(c)
	}
	updRec := httptest.NewRecorder()
	h.ServeHTTP(updRec, updReq)
	if updRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings/update status=%d", updRec.Code)
	}
	htmlBody := updRec.Body.String()
	if !strings.Contains(htmlBody, "TYPEDOCK_MODE=managed") {
		t.Fatalf("expected TYPEDOCK_MODE=managed indicator on update page")
	}
	if strings.Contains(htmlBody, "/admin/settings/update/apply") {
		t.Fatalf("self-update apply form must be hidden in managed mode")
	}
	// Direct POST to /admin/settings/update/apply must be rejected with flash error (302 redirect, no update run).
	allCookies = append(allCookies, updRec.Result().Cookies()...)
	applyForm := url.Values{"_csrf_token": {extractHiddenCSRF(t, htmlBody)}}
	applyReq := httptest.NewRequest(http.MethodPost, "/admin/settings/update/apply", strings.NewReader(applyForm.Encode()))
	applyReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range allCookies {
		applyReq.AddCookie(c)
	}
	applyRec := httptest.NewRecorder()
	h.ServeHTTP(applyRec, applyReq)
	if applyRec.Code != http.StatusFound {
		t.Fatalf("POST /admin/settings/update/apply status=%d, want 302", applyRec.Code)
	}
	// Verify JSON readyz response format as well.
	rdy := httptest.NewRecorder()
	h.ServeHTTP(rdy, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var rdyPayload map[string]string
	if err := json.Unmarshal(rdy.Body.Bytes(), &rdyPayload); err != nil || rdyPayload["status"] != "ready" {
		t.Fatalf("unexpected /readyz payload: %s (err=%v)", rdy.Body.String(), err)
	}
}

func makeMinimalPNG(t *testing.T) []byte {
	t.Helper()
	// Valid 1x1 transparent PNG.
	return []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
}

func copyDirForModeTest(t *testing.T, src, dst string) {
	t.Helper()
	if err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, info.Mode().Perm())
	}); err != nil {
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
}

func extractHiddenCSRF(t *testing.T, htmlBody string) string {
	t.Helper()
	marker := `name="_csrf_token" value="`
	idx := strings.Index(htmlBody, marker)
	if idx < 0 {
		t.Fatalf("csrf token not found in HTML")
	}
	rest := htmlBody[idx+len(marker):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		t.Fatalf("unterminated csrf token in HTML")
	}
	return rest[:end]
}

func TestReview1HTTPRequestSpansReloadWithoutClosingDB(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dataDir := filepath.Join(t.TempDir(), "storage")
	t.Setenv("TYPEDOCK_MODE", "standard")

	reqEntered := make(chan struct{})
	reqProceed := make(chan struct{})
	var genNum atomic.Int32
	var oldDB *db.DB

	ra := &reloadableApp{
		rootDir:          rootDir,
		dataDir:          dataDir,
		logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		disablePiggyback: true,
		wrapHandlerHook: func(next http.Handler, database *db.DB) http.Handler {
			n := genNum.Add(1)
			if n == 1 {
				oldDB = database
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/_test/span-reload" {
						close(reqEntered)
						<-reqProceed
						var one int
						if err := database.QueryRow(`SELECT 1`).Scan(&one); err != nil {
							http.Error(w, err.Error(), http.StatusInternalServerError)
							return
						}
						w.WriteHeader(http.StatusOK)
						return
					}
					next.ServeHTTP(w, r)
				})
			}
			return next
		},
	}
	if _, err := ra.Reload(); err != nil {
		t.Fatalf("initial Reload: %v", err)
	}
	defer ra.Close()

	// Start request A on generation 1 and pause it before its DB query.
	recA := httptest.NewRecorder()
	reqADone := make(chan struct{})
	go func() {
		defer close(reqADone)
		ra.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, "/_test/span-reload", nil))
	}()
	<-reqEntered

	// Trigger Reload() while request A is in flight and generation 1 has zero active queue ticks.
	if _, err := ra.Reload(); err != nil {
		t.Fatalf("second Reload: %v", err)
	}
	// Give retireGeneration goroutine a moment to prove it does NOT close oldDB prematurely.
	time.Sleep(50 * time.Millisecond)

	// Resume request A -> DB query on oldDB must succeed.
	close(reqProceed)
	<-reqADone
	if recA.Code != http.StatusOK {
		t.Fatalf("in-flight request across reload failed: status=%d body=%q", recA.Code, recA.Body.String())
	}

	// Once request A finishes, oldDB must eventually be closed by retireGeneration.
	deadline := time.Now().Add(2 * time.Second)
	closed := false
	for time.Now().Before(deadline) {
		if oldDB.Ping() != nil {
			closed = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !closed {
		t.Fatal("retired DB was not closed after in-flight HTTP request completed")
	}
}

func TestReview2ReadyzPluginMatrix(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	baseTmp := t.TempDir()
	dataDir := filepath.Join(baseTmp, "persistent")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	storage := newFakeStatelessStorage()
	oldOverride := statelessStorageOverride
	statelessStorageOverride = storage
	defer func() { statelessStorageOverride = oldOverride }()

	cfg := makeManagedTestConfig(t, rootDir, dataDir, filepath.Join(baseTmp, "work-init"), "")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.MigrateWithLock(); err != nil {
		t.Fatalf("MigrateWithLock: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Readyz Matrix",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "password-12345",
	}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}

	siteSvc := content.NewSiteService(database)
	pStore := pkgstore.NewStore(database, storage, cfg.EffectiveWorkDir())
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := plugin.NewManager(cfg, database, siteSvc, nil, nil, nil, nil, nil, logger)
	mgr.PkgStore = pStore
	pkgZip := buildZipBytes(t, map[string][]byte{
		"pkg-ok/plugin.json": []byte(`{"slug":"pkg-ok","name":"Pkg OK","version":"1.0.0","entry":"plugin.js"}`),
		"pkg-ok/plugin.js":   []byte(`function init(ctx) {}`),
	})
	if _, err := mgr.InstallZipBytes(pkgZip, "admin"); err != nil {
		t.Fatalf("install pkg-ok: %v", err)
	}

	checkReadyz := func(name string, enabled []string, corruptSlug string, wantStatus int) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			if err := siteSvc.Set("plugins.enabled", enabled, "plugins"); err != nil {
				t.Fatalf("set plugins.enabled: %v", err)
			}
			if corruptSlug != "" {
				if _, err := database.Exec(`UPDATE package_releases SET runtime_zip = ? WHERE kind='plugin' AND slug=? AND status='active'`, []byte("corrupt"), corruptSlug); err != nil {
					t.Fatalf("corrupt %s: %v", corruptSlug, err)
				}
			}
			freshCfg := makeManagedTestConfig(t, rootDir, dataDir, filepath.Join(baseTmp, "work-"+strings.ReplaceAll(name, " ", "-")), "")
			h, err := buildAppHandler(freshCfg, database, logger)
			if err != nil {
				t.Fatalf("buildAppHandler: %v", err)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if rec.Code != wantStatus {
				t.Fatalf("/readyz = %d (%s), want %d", rec.Code, rec.Body.String(), wantStatus)
			}
		})
	}

	checkReadyz("enabled bundled plugin exists", []string{"form"}, "", http.StatusOK)
	checkReadyz("enabled pkgstore plugin exists", []string{"pkg-ok"}, "", http.StatusOK)
	checkReadyz("enabled plugin disappeared", []string{"ghost-removed-plugin"}, "", http.StatusServiceUnavailable)
	checkReadyz("disabled plugin disappeared", []string{}, "", http.StatusOK)
	checkReadyz("backup disabled by runtime policy", []string{"backup"}, "", http.StatusOK)
	checkReadyz("enabled pkgstore plugin corrupted zip", []string{"pkg-ok"}, "pkg-ok", http.StatusServiceUnavailable)
}

func TestReview3ShutdownDuringReloadAndInFlightHTTP(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dataDir := filepath.Join(t.TempDir(), "storage")
	t.Setenv("TYPEDOCK_MODE", "standard")

	// Part A: SIGTERM / gracefulShutdownHTTP arrives while Reload() is blocked holding reloadMu.
	reloadBlocked := make(chan struct{})
	releaseReload := make(chan struct{})
	var reloadHookArmed atomic.Bool

	app, err := newReloadableAppWithOptions(rootDir, dataDir, slog.New(slog.NewTextHandler(io.Discard, nil)), true)
	if err != nil {
		t.Fatalf("newReloadableAppWithOptions: %v", err)
	}
	app.reloadBeforeSwapHook = func() {
		if reloadHookArmed.CompareAndSwap(true, false) {
			close(reloadBlocked)
			<-releaseReload
		}
	}
	reloadHookArmed.Store(true)
	reloadErrCh := make(chan error, 1)
	go func() {
		_, rErr := app.Reload()
		reloadErrCh <- rErr
	}()
	<-reloadBlocked

	// Shutdown must NOT block on Reload()'s mutex and must complete quickly.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutCancel()
	start := time.Now()
	if err := gracefulShutdownHTTP(shutCtx, nil, app); err != nil {
		t.Fatalf("gracefulShutdownHTTP during blocked Reload failed: %v", err)
	}
	if time.Since(start) > 1*time.Second {
		t.Fatalf("gracefulShutdownHTTP took too long while Reload blocked: %v", time.Since(start))
	}
	close(releaseReload)
	if rErr := <-reloadErrCh; rErr == nil || !strings.Contains(rErr.Error(), "shutting down") {
		t.Fatalf("expected Reload aborted with shutting down error, got %v", rErr)
	}

	// Part B: Real http.Server with an in-flight slow HTTP POST request during gracefulShutdownHTTP.
	dataDir2 := filepath.Join(t.TempDir(), "storage-http")
	reqEntered := make(chan struct{})
	reqRelease := make(chan struct{})
	app2 := &reloadableApp{
		rootDir:          rootDir,
		dataDir:          dataDir2,
		logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		disablePiggyback: true,
		wrapHandlerHook: func(next http.Handler, database *db.DB) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/_test/slow-post" {
					close(reqEntered)
					<-reqRelease
					w.WriteHeader(http.StatusCreated)
					if _, wErr := w.Write([]byte("committed")); wErr != nil {
						return
					}
					return
				}
				next.ServeHTTP(w, r)
			})
		},
	}
	if _, err := app2.Reload(); err != nil {
		t.Fatalf("app2 Reload: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: app2}
	serveErrCh := make(chan error, 1)
	go func() { serveErrCh <- srv.Serve(ln) }()

	// Launch in-flight POST request.
	respCh := make(chan *http.Response, 1)
	respErrCh := make(chan error, 1)
	go func() {
		resp, reqErr := http.Post("http://"+ln.Addr().String()+"/_test/slow-post", "text/plain", strings.NewReader("payload"))
		if reqErr != nil {
			respErrCh <- reqErr
			return
		}
		respCh <- resp
	}()
	<-reqEntered

	// Start gracefulShutdownHTTP while POST is in-flight; release POST shortly after.
	shutDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutDone <- gracefulShutdownHTTP(ctx, srv, app2)
	}()
	time.Sleep(60 * time.Millisecond)
	close(reqRelease)

	select {
	case reqErr := <-respErrCh:
		t.Fatalf("in-flight HTTP POST failed during graceful shutdown: %v", reqErr)
	case resp := <-respCh:
		body, _ := io.ReadAll(resp.Body)
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Fatalf("close resp body: %v", closeErr)
		}
		if resp.StatusCode != http.StatusCreated || string(body) != "committed" {
			t.Fatalf("unexpected in-flight POST response: status=%d body=%q", resp.StatusCode, string(body))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight HTTP POST response")
	}
	if err := <-shutDone; err != nil {
		t.Fatalf("gracefulShutdownHTTP with in-flight HTTP POST failed: %v", err)
	}
	if sErr := <-serveErrCh; sErr != nil && sErr != http.ErrServerClosed {
		t.Fatalf("unexpected srv.Serve error: %v", sErr)
	}
}

func TestReview5BuildStateEnginePropagatesStorageError(t *testing.T) {
	rootDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	baseTmp := t.TempDir()
	dataDir := filepath.Join(baseTmp, "persistent")
	workDir := filepath.Join(baseTmp, "work")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := makeManagedTestConfig(t, rootDir, dataDir, workDir, "")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.MigrateWithLock(); err != nil {
		t.Fatalf("MigrateWithLock: %v", err)
	}

	// Clear test override and set an invalid MediaURI so object storage initialization fails.
	oldOverride := statelessStorageOverride
	statelessStorageOverride = nil
	defer func() { statelessStorageOverride = oldOverride }()

	cfg.MediaURI = "invalid://not-supported"
	if _, err := buildStateEngine(cfg, database); err == nil {
		t.Fatal("expected buildStateEngine to propagate object storage initialization error")
	}
	if err := runCLI("export-state", []string{"-out", filepath.Join(baseTmp, "out.json")}, cfg, database); err == nil {
		t.Fatal("expected -cli export-state to fail when object storage initialization fails")
	}
}
