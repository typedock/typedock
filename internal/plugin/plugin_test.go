package plugin

import (
	"archive/zip"
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupPluginTestEnv(t *testing.T) (*Manager, *core.Config, *db.DB) {
	t.Helper()
	tmp := t.TempDir()
	cfg, err := core.LoadConfig(tmp, filepath.Join(tmp, "storage"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	if err := os.MkdirAll(cfg.PluginsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll plugins: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	site := content.NewSiteService(database)
	comps := component.NewRegistry()
	mgr := NewManager(cfg, database, site, nil, nil, nil, nil, comps, nil)
	return mgr, cfg, database
}

func writeJSPlugin(t *testing.T, pluginsDir, slug, manifestJSON, scriptJS string) {
	t.Helper()
	dir := filepath.Join(pluginsDir, slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(manifestJSON), 0o644); err != nil {
		t.Fatalf("write plugin.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.js"), []byte(scriptJS), 0o644); err != nil {
		t.Fatalf("write plugin.js: %v", err)
	}
}

func TestScopedDBPrefixEnforcement(t *testing.T) {
	_, _, database := setupPluginTestEnv(t)
	sdb := NewScopedDB(database, "my-demo")

	if got := sdb.Prefix(); got != "plugin_my_demo_" {
		t.Fatalf("unexpected prefix: %q", got)
	}
	if got := sdb.Table("items"); got != "plugin_my_demo_items" {
		t.Fatalf("unexpected table name: %q", got)
	}

	// Allowed: CREATE / INSERT / SELECT on plugin_my_demo_*
	if _, err := sdb.Exec(`CREATE TABLE IF NOT EXISTS plugin_my_demo_items (id TEXT PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatalf("create scoped table failed: %v", err)
	}
	if _, err := sdb.Exec(`INSERT INTO plugin_my_demo_items (id, name) VALUES (?, ?)`, "1", "alpha"); err != nil {
		t.Fatalf("insert scoped row failed: %v", err)
	}
	rows, err := sdb.Query(`SELECT id, name FROM plugin_my_demo_items WHERE id = ?`, "1")
	if err != nil {
		t.Fatalf("select scoped row failed: %v", err)
	}
	if len(rows) != 1 || rows[0]["name"] != "alpha" {
		t.Fatalf("unexpected rows: %#v", rows)
	}

	// Disallowed queries
	blocked := []string{
		`SELECT * FROM users`,
		`DELETE FROM posts`,
		`SELECT * FROM plugin_other_items`,
		`PRAGMA table_info(users)`,
		`ATTACH DATABASE '/tmp/x.db' AS x`,
		`SELECT * FROM sqlite_master`,
		`SELECT * FROM plugin_my_demo_items; DROP TABLE users`,
		`UPDATE plugin_my_demo_items SET name='x' WHERE id IN (SELECT id FROM users)`,
	}
	for _, q := range blocked {
		if _, err := sdb.Query(q); err == nil {
			t.Errorf("expected Query(%q) to be blocked, but succeeded", q)
		}
		if _, err := sdb.Exec(q); err == nil {
			t.Errorf("expected Exec(%q) to be blocked, but succeeded", q)
		}
	}
}

func TestGojaTimeoutSandbox(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)
	writeJSPlugin(t, cfg.PluginsDir, "infinite", `{
		"slug": "infinite",
		"name": "Infinite Loop",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `function boot(ctx) { while (true) {} }`)

	start := time.Now()
	err := mgr.Enable("infinite")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error when booting infinite loop plugin")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected timeout error message, got: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("sandbox took too long to interrupt infinite loop: %v", elapsed)
	}
}

func TestProvidesConflictDetection(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)
	writeJSPlugin(t, cfg.PluginsDir, "cap-a", `{
		"slug": "cap-a",
		"name": "Captcha A",
		"version": "1.0.0",
		"provides": ["captcha"]
	}`, `function boot(ctx) {}`)
	writeJSPlugin(t, cfg.PluginsDir, "cap-b", `{
		"slug": "cap-b",
		"name": "Captcha B",
		"version": "1.0.0",
		"provides": ["captcha"]
	}`, `function boot(ctx) {}`)

	if err := mgr.Enable("cap-a"); err != nil {
		t.Fatalf("enable cap-a: %v", err)
	}
	err := mgr.Enable("cap-b")
	if err == nil {
		t.Fatal("expected ErrProvidesConflict when enabling second captcha provider")
	}
	if !errors.Is(err, ErrProvidesConflict) {
		t.Fatalf("expected ErrProvidesConflict, got: %v", err)
	}
	if mgr.IsEnabled("cap-b") {
		t.Fatal("cap-b should not be marked enabled after conflict")
	}
}

func TestJSPluginLifecycleRoutesComponentsRedirects(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)
	writeJSPlugin(t, cfg.PluginsDir, "hello-js", `{
		"slug": "hello-js",
		"name": "Hello JS",
		"version": "1.0.0",
		"admin_csp": "default-src 'self'; script-src 'none'; frame-ancestors 'self'"
	}`, `
function boot(ctx) {
	var db = ctx.db();
	db.exec("CREATE TABLE IF NOT EXISTS " + db.table("notes") + " (id TEXT PRIMARY KEY, body TEXT)");
	db.exec("INSERT OR REPLACE INTO " + db.table("notes") + " (id, body) VALUES (?, ?)", "n1", "stored-note");

	ctx.setOption("greeting", "Hello from option");
	ctx.registerAdminMenu("Hello JS");

	ctx.registerAdminRoute("GET", "/", function(req) {
		var rows = ctx.db().query("SELECT body FROM " + ctx.db().table("notes"));
		return "<h1>" + ctx.escapeHtml(ctx.getOption("greeting", "")) + ": " + rows[0].body + "</h1>";
	});

	ctx.registerRoute("GET", "/ping", function(req) {
		ctx.cache().set("k", "cached-ok", 60);
		return {
			status: 200,
			json: { ok: true, cached: ctx.cache().get("k"), name: req.query.name || "world" }
		};
	});

	ctx.registerComponent("hello_badge", "Hello Badge", function(params, renderCtx) {
		return "<span class=\"badge\">" + ctx.escapeHtml(params.text || "default") + "</span>";
	});

	ctx.addRedirectResolver(function(reqPath, rawQuery) {
		if (reqPath === "/old-url") {
			return { target: "/new-url", status: 301 };
		}
		return null;
	});
}
`)

	if err := mgr.Enable("hello-js"); err != nil {
		t.Fatalf("Enable hello-js: %v", err)
	}

	// Admin menu registered
	menus := mgr.AdminMenu()
	if len(menus) != 1 || menus[0].Path != "/admin/plugins/hello-js" {
		t.Fatalf("unexpected admin menus: %#v", menus)
	}

	// Public route
	req := httptest.NewRequest(http.MethodGet, "/plugins/hello-js/ping?name=goja", nil)
	rec := httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"cached-ok"`) || !strings.Contains(rec.Body.String(), `"goja"`) {
		t.Fatalf("public route failed: %d %s", rec.Code, rec.Body.String())
	}

	// Admin frame route + custom admin_csp
	req = httptest.NewRequest(http.MethodGet, "/admin/plugins/hello-js/_frame/", nil)
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Hello from option: stored-note") {
		t.Fatalf("admin frame failed: %d %s", rec.Code, rec.Body.String())
	}
	if gotCSP := rec.Header().Get("Content-Security-Policy"); !strings.Contains(gotCSP, "script-src 'none'") {
		t.Fatalf("expected custom admin_csp header, got %q", gotCSP)
	}

	// Component rendering
	renderer := component.NewRenderer(mgr.Components, nil, nil)
	out, err := renderer.Render("hello_badge", map[string]any{"text": "Hi <Go>"}, &component.RenderContext{})
	if err != nil {
		t.Fatalf("render component: %v", err)
	}
	if out != `<span class="badge">Hi &lt;Go&gt;</span>` {
		t.Fatalf("unexpected component output: %q", out)
	}

	// Redirect middleware
	mw := mgr.RedirectMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req = httptest.NewRequest(http.MethodGet, "/old-url", nil)
	rec = httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/new-url" {
		t.Fatalf("expected 301 -> /new-url, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Disable unregisters component, routes, and redirects
	if err := mgr.Disable("hello-js"); err != nil {
		t.Fatalf("Disable hello-js: %v", err)
	}
	if mgr.Components.Get("hello_badge") != nil {
		t.Fatal("expected hello_badge component to be unregistered after Disable")
	}
	rec = httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/old-url", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected redirect to stop after Disable, got %d", rec.Code)
	}
}

func makeTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestInstallZipAndZipSlipProtection(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)

	// Valid archive inside a single top-level directory
	goodZip := makeTestZip(t, map[string]string{
		"demo-zip/plugin.json": `{"slug":"demo-zip","name":"Demo Zip","version":"1.0.0"}`,
		"demo-zip/plugin.js":   `function boot(ctx) {}`,
	})
	man, err := mgr.InstallZip(bytes.NewReader(goodZip), int64(len(goodZip)))
	if err != nil {
		t.Fatalf("InstallZip valid archive failed: %v", err)
	}
	if man.Slug != "demo-zip" {
		t.Fatalf("unexpected manifest slug: %q", man.Slug)
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginsDir, "demo-zip", "plugin.js")); err != nil {
		t.Fatalf("expected extracted plugin.js: %v", err)
	}

	// Malicious Zip-Slip archive
	evilZip := makeTestZip(t, map[string]string{
		"plugin.json":    `{"slug":"evil-zip","name":"Evil","version":"1.0.0"}`,
		"../../evil.txt": "pwned",
	})
	if _, err := mgr.InstallZip(bytes.NewReader(evilZip), int64(len(evilZip))); err == nil {
		t.Fatal("expected Zip-Slip archive to be rejected")
	}
}
