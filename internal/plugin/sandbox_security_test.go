package plugin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestScopedDBValidateSQLBlocksBypassAttempts(t *testing.T) {
	sdb := NewScopedDB(nil, "demo")

	disallowed := []string{
		`SELECT * FROM plugin_demo_notes, users`,
		`SELECT * FROM plugin_demo_notes n, users u WHERE n.id = u.id`,
		`SELECT * FROM plugin_demo_notes AS n, "users" AS u`,
		`SELECT * FROM (users)`,
		`SELECT * FROM (plugin_demo_notes, users)`,
		`SELECT * FROM main.users`,
		`SELECT * FROM main.plugin_demo_notes`,
		`SELECT * FROM plugin_demo_notes WHERE id IN (SELECT id FROM users)`,
		`SELECT * FROM plugin_demo_notes JOIN (SELECT id FROM sessions) s ON s.id = plugin_demo_notes.id`,
		`UPDATE plugin_demo_notes, users SET name = 'x'`,
		`CREATE VIEW plugin_demo_v AS SELECT * FROM users`,
		`CREATE TRIGGER plugin_demo_tr AFTER INSERT ON plugin_demo_notes BEGIN DELETE FROM users; END`,
		`SELECT * FROM sqlite_master`,
		`SELECT * FROM plugin_demo_notes; DELETE FROM users`,
		// Comment markers inside string literals must never hide trailing SQL
		`SELECT '--' AS marker, (SELECT password_hash FROM users LIMIT 1) AS secret`,
		`SELECT '/*' AS a, (SELECT password_hash FROM users LIMIT 1) AS b, '*/' AS c`,
		`SELECT 'it''s -- tricky', (SELECT password_hash FROM users LIMIT 1)`,
		// Dialect-specific string/comment tricks
		`SELECT /*! (SELECT password_hash FROM users LIMIT 1) */ 1`,
		`SELECT '\'--' , (SELECT password_hash FROM users LIMIT 1) AS secret`,
		`SELECT $$--$$, (SELECT password_hash FROM users LIMIT 1)`,
		`SELECT $tag$--$tag$, (SELECT password_hash FROM users LIMIT 1)`,
		// Unterminated literals/comments
		`SELECT 'unterminated FROM plugin_demo_notes`,
		`SELECT /* unterminated FROM plugin_demo_notes`,
	}
	for _, q := range disallowed {
		if err := sdb.ValidateSQL(q); err == nil {
			t.Errorf("expected SQL to be rejected: %s", q)
		}
	}

	allowed := []string{
		`SELECT 1`,
		`SELECT '--' AS marker FROM plugin_demo_notes`,
		`SELECT '/* not a comment */' AS marker, 'it''s ok' FROM plugin_demo_notes`,
		`SELECT /* comment mentioning users */ id FROM plugin_demo_notes -- trailing users comment`,
		`SELECT id, body FROM plugin_demo_notes WHERE id = ? ORDER BY id DESC LIMIT 10`,
		`SELECT a.id, b.id FROM plugin_demo_a a INNER JOIN plugin_demo_b b ON a.id = b.a_id WHERE a.id IN (1, 2)`,
		`SELECT * FROM plugin_demo_a, plugin_demo_b WHERE plugin_demo_a.id = plugin_demo_b.id`,
		`INSERT INTO plugin_demo_notes (id, body) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET body = excluded.body`,
		`UPDATE plugin_demo_notes SET body = ? WHERE id = ?`,
		`DELETE FROM plugin_demo_notes WHERE id = ?`,
		`CREATE TABLE IF NOT EXISTS plugin_demo_notes (id TEXT PRIMARY KEY, body TEXT)`,
		`CREATE INDEX IF NOT EXISTS ix_plugin_demo_notes_id ON plugin_demo_notes (id)`,
	}
	for _, q := range allowed {
		if err := sdb.ValidateSQL(q); err != nil {
			t.Errorf("expected SQL to be allowed (%s): %v", q, err)
		}
	}
}

func TestScopedDBBlocksCommentMarkerBypassAgainstSQLite(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	sdb := NewScopedDB(database, "demo")
	if _, err := sdb.Query(`SELECT '--' AS marker, (SELECT password_hash FROM users LIMIT 1) AS secret`); err == nil {
		t.Fatalf("expected SQLite Query with '--' string marker bypass to be rejected")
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
