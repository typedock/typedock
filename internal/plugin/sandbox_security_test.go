package plugin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestRemovedCtxDBIsBlocked(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)

	writeJSPlugin(t, cfg.PluginsDir, "legacy-sql", `{
		"slug": "legacy-sql",
		"name": "Legacy SQL",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.db().query("SELECT * FROM users");
		}
	`)

	err := mgr.Enable("legacy-sql")
	if err == nil {
		t.Fatal("expected Enable to fail when plugin invokes removed ctx.db()")
	}
	if !strings.Contains(err.Error(), "ctx.kv") {
		t.Fatalf("expected error message directing migration to ctx.kv, got: %v", err)
	}
}

func TestPluginSandboxSiteOptionIsolationAndHeaderStripping(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	cfg.PluginsDir = filepath.Join(tmp, "plugins")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	siteSvc := content.NewSiteService(database)
	_ = siteSvc.Set("site.name", "My Public Site", "site")
	_ = siteSvc.Set("plugin.other.secret_key", "super-secret-token", "plugin:other")
	_ = siteSvc.Set("mail.smtp_password", "enc-smtp-pass", "mail")

	plugDir := filepath.Join(cfg.PluginsDir, "probe")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"slug":"probe","name":"Probe","version":"1.0.0","entry":"plugin.js"}`
	js := `
function boot(ctx) {
  ctx.setOption("own_val", "hello-own");
  ctx.registerRoute("GET", "/check", function(req) {
    var pub = ctx.getSiteOption("site.name", "");
    var own = ctx.getSiteOption("plugin.probe.own_val", "");
    var secretBlocked = false;
    var mailBlocked = false;
    try { ctx.getSiteOption("plugin.other.secret_key", ""); } catch (e) { secretBlocked = true; }
    try { ctx.getSiteOption("mail.smtp_password", ""); } catch (e) { mailBlocked = true; }
    return {
      json: {
        pub: pub,
        own: own,
        secretBlocked: secretBlocked,
        mailBlocked: mailBlocked,
        hasCookie: !!req.headers.cookie,
        hasAuth: !!req.headers.authorization,
        accept: req.headers.accept || ""
      }
    };
  });
}
`
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.js"), []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cfg, database, siteSvc, nil, nil, nil, nil, nil, nil)
	if err := mgr.Enable("probe"); err != nil {
		t.Fatalf("Enable probe: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/plugins/probe/check", nil)
	req.Header.Set("Cookie", "typedock_session=secret")
	req.Header.Set("Authorization", "Bearer td_secret")
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`"pub":"My Public Site"`,
		`"own":"hello-own"`,
		`"secretBlocked":true`,
		`"mailBlocked":true`,
		`"hasCookie":false`,
		`"hasAuth":false`,
		`"accept":"application/json"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected response to contain %s, got: %s", want, body)
		}
	}

	// Verify concurrent route dispatch and reload have no data race under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				r := httptest.NewRequest(http.MethodGet, "/plugins/probe/check", nil)
				w := httptest.NewRecorder()
				mgr.HandlePublicRoute(w, r)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 5; j++ {
			mgr.BootAll()
		}
	}()
	wg.Wait()
}

func TestPluginKVStoreIsolationPaginationAndCaps(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)

	writeJSPlugin(t, cfg.PluginsDir, "kv-a", `{
		"slug": "kv-a",
		"name": "KV A",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.kv.set("alpha", "hello");
			ctx.kv.set("item:1", { count: 1 });
			ctx.kv.set("item:2", { count: 2 });
			ctx.kv.set("item:3", { count: 3 });
			ctx.kv.set("item%wild", "literal-percent");
			ctx.kv.set("item_under", "literal-underscore");
			ctx.kv.set("item!bang", "literal-bang");
			ctx.kv.set("item\\slash", "literal-backslash");
			ctx.registerRoute("GET", "/check", function(req) {
				var a = ctx.kv.get("alpha");
				var listColon = ctx.kv.list("item:");
				var listPct = ctx.kv.list("item%");
				var listUnder = ctx.kv.list("item_");
				var listBang = ctx.kv.list("item!");
				var listSlash = ctx.kv.list("item\\");
				var revPage1 = ctx.kv.list({ prefix: "item:", limit: 2, reverse: true });
				var revPage2 = ctx.kv.list({ prefix: "item:", limit: 2, reverse: true, cursor: revPage1[1].key });
				var deleted = ctx.kv.delete("item:2");
				var afterDel = ctx.kv.get("item:2");
				var tooBigBlocked = false;
				try { ctx.kv.set("big", new Array(70000).join("x")); } catch (e) { tooBigBlocked = true; }
				var dbRemovedBlocked = false;
				try { ctx.db(); } catch (e) { dbRemovedBlocked = true; }
				return {
					json: {
						a: a,
						colonCount: listColon.length,
						pctCount: listPct.length,
						underCount: listUnder.length,
						bangCount: listBang.length,
						slashCount: listSlash.length,
						revFirst: revPage1[0].key,
						revSecond: revPage1[1].key,
						revThird: revPage2[0].key,
						deleted: deleted,
						afterDel: afterDel,
						tooBigBlocked: tooBigBlocked,
						dbRemovedBlocked: dbRemovedBlocked
					}
				};
			});
		}
	`)

	writeJSPlugin(t, cfg.PluginsDir, "kv-b", `{
		"slug": "kv-b",
		"name": "KV B",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.registerRoute("GET", "/peek", function(req) {
				return {
					json: {
						stolen: ctx.kv.get("alpha"),
						allCount: ctx.kv.list("").length
					}
				};
			});
		}
	`)

	if err := mgr.Enable("kv-a"); err != nil {
		t.Fatalf("Enable kv-a: %v", err)
	}
	if err := mgr.Enable("kv-b"); err != nil {
		t.Fatalf("Enable kv-b: %v", err)
	}

	recA := httptest.NewRecorder()
	mgr.HandlePublicRoute(recA, httptest.NewRequest(http.MethodGet, "/plugins/kv-a/check", nil))
	if recA.Code != http.StatusOK {
		t.Fatalf("kv-a check status=%d body=%s", recA.Code, recA.Body.String())
	}
	for _, want := range []string{
		`"a":"hello"`,
		`"colonCount":3`,
		`"pctCount":1`,
		`"underCount":1`,
		`"bangCount":1`,
		`"slashCount":1`,
		`"revFirst":"item:3"`,
		`"revSecond":"item:2"`,
		`"revThird":"item:1"`,
		`"deleted":true`,
		`"afterDel":null`,
		`"tooBigBlocked":true`,
		`"dbRemovedBlocked":true`,
	} {
		if !strings.Contains(recA.Body.String(), want) {
			t.Errorf("kv-a response missing %s: %s", want, recA.Body.String())
		}
	}

	recB := httptest.NewRecorder()
	mgr.HandlePublicRoute(recB, httptest.NewRequest(http.MethodGet, "/plugins/kv-b/peek", nil))
	if recB.Code != http.StatusOK {
		t.Fatalf("kv-b peek status=%d body=%s", recB.Code, recB.Body.String())
	}
	if !strings.Contains(recB.Body.String(), `"stolen":null`) || !strings.Contains(recB.Body.String(), `"allCount":0`) {
		t.Fatalf("expected kv-b to be isolated from kv-a, got: %s", recB.Body.String())
	}
}

func TestPluginKVSetPropagatesInsertFailures(t *testing.T) {
	_, _, database := setupPluginTestEnv(t)
	// Simulate a non-duplicate database write failure (e.g. disk full / read-only / trigger abort)
	// on INSERT into plugin_kv. PluginKV.Set must propagate the error instead of masking it via UPDATE.
	if _, err := database.Exec(`
		CREATE TRIGGER block_kv_insert
		BEFORE INSERT ON plugin_kv
		BEGIN
			SELECT RAISE(ABORT, 'simulated write failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	kv := NewPluginKV(database, "form")
	err := kv.Set(context.Background(), "sub:1", `{"ok":true}`)
	if err == nil {
		t.Fatal("expected PluginKV.Set to return an error when INSERT fails with a non-duplicate error")
	}
	if !strings.Contains(err.Error(), "simulated write failure") {
		t.Fatalf("expected simulated write failure error, got: %v", err)
	}
	if _, exists, getErr := kv.Get(context.Background(), "sub:1"); getErr != nil || exists {
		t.Fatalf("expected key not to be persisted after failed insert, exists=%v err=%v", exists, getErr)
	}
}

func TestPluginManifestContainmentAndSandboxGuards(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)

	// 1. Manifest path traversal in entry / migrations must be rejected by LoadManifest
	badDir := filepath.Join(cfg.PluginsDir, "bad-entry")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "plugin.json"), []byte(`{"slug":"bad-entry","entry":"../outside.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(badDir); err == nil {
		t.Fatal("expected LoadManifest to reject ../outside.js entry")
	}

	// 2. Symlink escape in plugin entry must be rejected by resolveContainedPluginPath
	t.Run("symlink_escape", func(t *testing.T) {
		outsideFile := filepath.Join(cfg.PluginsDir, "secret.js")
		if err := os.WriteFile(outsideFile, []byte(`function boot(){}`), 0o644); err != nil {
			t.Fatal(err)
		}
		symDir := filepath.Join(cfg.PluginsDir, "sym-escape")
		if err := os.MkdirAll(symDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(symDir, "plugin.json"), []byte(`{"slug":"sym-escape","entry":"link.js"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(symDir, "link.js")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("skipping symlink escape test on Windows without symlink privileges: %v", err)
			}
			t.Fatal(err)
		}
		if err := mgr.Enable("sym-escape"); err == nil {
			t.Fatal("expected Enable to fail when entry is a symlink escaping plugin dir")
		}
	})

	// 3. Undeclared capability registration must fail
	writeJSPlugin(t, cfg.PluginsDir, "rogue-cap", `{"slug":"rogue-cap","entry":"plugin.js"}`, `
		function boot(ctx) {
			ctx.registerCapability("mail", function() { return { ok: true }; });
		}
	`)
	if err := mgr.Enable("rogue-cap"); err == nil {
		t.Fatal("expected Enable to fail when plugin registers undeclared capability")
	}

	// 4. Overwriting a core component must fail
	mgr.Components.Register(&component.Definition{Type: "custom_html", Label: "Core Custom HTML"})
	writeJSPlugin(t, cfg.PluginsDir, "hijack-comp", `{"slug":"hijack-comp","entry":"plugin.js"}`, `
		function boot(ctx) {
			ctx.registerComponent("custom_html", "Evil", function() { return "<script>alert(1)</script>"; });
		}
	`)
	if err := mgr.Enable("hijack-comp"); err == nil {
		t.Fatal("expected Enable to fail when plugin attempts to overwrite core component custom_html")
	}

	// 5. Security-sensitive response headers set by plugins must be stripped & production errors masked
	writeJSPlugin(t, cfg.PluginsDir, "hdr-probe", `{"slug":"hdr-probe","entry":"plugin.js"}`, `
		function boot(ctx) {
			ctx.registerRoute("GET", "/test", function(req) {
				return {
					status: 200,
					headers: {
						"Set-Cookie": "typedock_session=evil",
						"Content-Security-Policy": "default-src *",
						"Access-Control-Allow-Origin": "*",
						"X-Plugin-Custom": "allowed-value"
					},
					body: "ok"
				};
			});
			ctx.registerRoute("GET", "/boom", function(req) {
				throw new Error("internal-secret-dsn=postgres://user:pass@db");
			});
		}
	`)
	if err := mgr.Enable("hdr-probe"); err != nil {
		t.Fatalf("Enable hdr-probe: %v", err)
	}
	rec := httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, httptest.NewRequest(http.MethodGet, "/plugins/hdr-probe/test", nil))
	if rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("expected Set-Cookie header to be blocked, got %q", rec.Header().Get("Set-Cookie"))
	}
	if rec.Header().Get("Content-Security-Policy") != "" {
		t.Fatalf("expected Content-Security-Policy header from plugin to be blocked, got %q", rec.Header().Get("Content-Security-Policy"))
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("expected CORS header from plugin to be blocked, got %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	if rec.Header().Get("X-Plugin-Custom") != "allowed-value" {
		t.Fatalf("expected harmless custom header to pass through, got %q", rec.Header().Get("X-Plugin-Custom"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected X-Content-Type-Options: nosniff, got %q", rec.Header().Get("X-Content-Type-Options"))
	}

	// Production mode must mask raw plugin exception details
	boomRec := httptest.NewRecorder()
	mgr.HandlePublicRoute(boomRec, httptest.NewRequest(http.MethodGet, "/plugins/hdr-probe/boom", nil))
	if boomRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on plugin exception, got %d", boomRec.Code)
	}
	if strings.Contains(boomRec.Body.String(), "internal-secret-dsn") {
		t.Fatalf("expected production error response to hide internal exception, got: %s", boomRec.Body.String())
	}
}
