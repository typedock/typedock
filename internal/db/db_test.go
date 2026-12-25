package db

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestOpenAndMigrate(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"

	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer d.Close()

	res, err := d.Migrate()
	if err != nil {
		t.Fatalf("Migrate() error: %v", err)
	}
	if len(res.Applied) != 38 {
		// TypeDock migrations skip number 09 (1..8, 10..39 = 38 migrations)
		t.Fatalf("applied migrations = %d, want 38: %v", len(res.Applied), res.Applied)
	}

	// Re-running Migrate must be a no-op
	res2, err := d.Migrate()
	if err != nil {
		t.Fatalf("second Migrate() error: %v", err)
	}
	if len(res2.Applied) != 0 {
		t.Fatalf("second Migrate() applied %d, want 0", len(res2.Applied))
	}

	// Verify seed works cleanly
	hasUsers, err := d.HasUsers()
	if err != nil || hasUsers {
		t.Fatalf("HasUsers() = %v, %v; want false, nil", hasUsers, err)
	}

	adminID, err := d.SeedInitial(SeedOptions{
		SiteName:      "Test Site",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "password123456",
		WithDemo:      true,
	})
	if err != nil {
		t.Fatalf("SeedInitial() error: %v", err)
	}
	if adminID == "" {
		t.Fatal("expected non-empty adminID")
	}

	hasUsers, err = d.HasUsers()
	if err != nil || !hasUsers {
		t.Fatalf("HasUsers() after seed = %v, %v; want true, nil", hasUsers, err)
	}

	// Seed must place author_profile in after_content (not legacy after_post)
	var afterPostCount, afterContentAuthorCount int
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_post'`).Scan(&afterPostCount)
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_content' AND component_type = 'author_profile'`).Scan(&afterContentAuthorCount)
	if afterPostCount != 0 || afterContentAuthorCount != 1 {
		t.Fatalf("seeded slots mismatch: after_post=%d after_content_author=%d", afterPostCount, afterContentAuthorCount)
	}

	// Simulate legacy DB with duplicate after_post + custom component and verify migration deduplicates safely
	now := core.NowUTC()
	_, _ = d.Exec(`INSERT INTO slot_placements (id, slot_name, component_type, params, sort_order, created_at) VALUES (?, 'after_post', 'author_profile', '{}', 0, ?)`, core.NewID(), now)
	_, _ = d.Exec(`INSERT INTO slot_placements (id, slot_name, component_type, params, sort_order, created_at) VALUES (?, 'after_post', 'custom_banner', '{}', 5, ?)`, core.NewID(), now)
	if err := migrateLegacyAfterPostSlot(d); err != nil {
		t.Fatalf("migrateLegacyAfterPostSlot: %v", err)
	}
	var customMoved int
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_post'`).Scan(&afterPostCount)
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_content' AND component_type = 'author_profile'`).Scan(&afterContentAuthorCount)
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_content' AND component_type = 'custom_banner'`).Scan(&customMoved)
	if afterPostCount != 0 || afterContentAuthorCount != 1 || customMoved != 1 {
		t.Fatalf("legacy migration result mismatch: after_post=%d author=%d custom=%d", afterPostCount, afterContentAuthorCount, customMoved)
	}
}

func TestMigrateLegacyPluginTablesToKV(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"

	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer d.Close()

	// Seed legacy tables BEFORE running Migrate() to simulate an upgrade from a pre-KV version.
	legacyDDL := []string{
		`CREATE TABLE plugin_redirect_rules (id TEXT PRIMARY KEY, source_path TEXT NOT NULL, target_url TEXT NOT NULL, status_code INTEGER NOT NULL DEFAULT 301, is_regex INTEGER NOT NULL DEFAULT 0, hits INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL)`,
		`CREATE TABLE plugin_form_forms (id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, title TEXT NOT NULL, fields_json TEXT NOT NULL, success_message TEXT NOT NULL, redirect_url TEXT NOT NULL DEFAULT '', notify_email TEXT NOT NULL DEFAULT '', webhook_url TEXT NOT NULL DEFAULT '', webhook_mode TEXT NOT NULL DEFAULT 'sync', created_at TEXT NOT NULL)`,
		`CREATE TABLE plugin_form_submissions (id TEXT PRIMARY KEY, form_slug TEXT NOT NULL, payload_json TEXT NOT NULL, ip TEXT NOT NULL, mail_status TEXT NOT NULL DEFAULT '', webhook_status TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
	}
	for _, q := range legacyDDL {
		if _, err := d.Exec(q); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}
	}
	if _, err := d.Exec(`INSERT INTO plugin_redirect_rules (id, source_path, target_url, status_code, is_regex, hits, created_at) VALUES ('r1', '/old', '/new', 301, 0, 7, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO plugin_form_forms (id, slug, title, fields_json, success_message, redirect_url, notify_email, webhook_url, webhook_mode, created_at) VALUES ('f1', 'contact', 'Legacy Contact', '[]', 'Done!', '/thanks', 'ops@example.com', '', 'sync', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO plugin_form_submissions (id, form_slug, payload_json, ip, mail_status, webhook_status, created_at) VALUES ('s1', 'contact', '{"name":"LegacyUser"}', '127.0.0.1', 'sent', 'skipped', '2026-01-02T03:04:05Z')`); err != nil {
		t.Fatal(err)
	}

	if _, err := d.Migrate(); err != nil {
		t.Fatalf("Migrate() error: %v", err)
	}

	// Verify redirect rule copied
	var ruleRaw string
	if err := d.QueryRow(`SELECT v FROM plugin_kv WHERE plugin_slug = 'redirect' AND k = 'rule:r1'`).Scan(&ruleRaw); err != nil {
		t.Fatalf("expected migrated redirect rule: %v", err)
	}
	var rule map[string]any
	if err := json.Unmarshal([]byte(ruleRaw), &rule); err != nil {
		t.Fatalf("unmarshal rule: %v", err)
	}
	if rule["source_path"] != "/old" || rule["target_url"] != "/new" || rule["hits"] != float64(7) {
		t.Fatalf("unexpected migrated rule: %#v", rule)
	}

	// Verify form copied
	var formRaw string
	if err := d.QueryRow(`SELECT v FROM plugin_kv WHERE plugin_slug = 'form' AND k = 'form:contact'`).Scan(&formRaw); err != nil {
		t.Fatalf("expected migrated form: %v", err)
	}
	var formObj map[string]any
	if err := json.Unmarshal([]byte(formRaw), &formObj); err != nil {
		t.Fatalf("unmarshal form: %v", err)
	}
	if formObj["title"] != "Legacy Contact" || formObj["redirect_url"] != "/thanks" {
		t.Fatalf("unexpected migrated form: %#v", formObj)
	}

	// Verify submission copied
	var subRaw string
	if err := d.QueryRow(`SELECT v FROM plugin_kv WHERE plugin_slug = 'form' AND k = 'sub:2026-01-02T03:04:05Z:s1'`).Scan(&subRaw); err != nil {
		t.Fatalf("expected migrated submission: %v", err)
	}
	var subObj map[string]any
	if err := json.Unmarshal([]byte(subRaw), &subObj); err != nil {
		t.Fatalf("unmarshal submission: %v", err)
	}
	if subObj["form_slug"] != "contact" || subObj["mail_status"] != "sent" {
		t.Fatalf("unexpected migrated submission: %#v", subObj)
	}

	// Idempotency: modifying KV row and re-running migration must NOT overwrite existing KV entry
	if _, err := d.Exec(`UPDATE plugin_kv SET v = '{"title":"Updated"}' WHERE plugin_slug = 'form' AND k = 'form:contact'`); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyPluginTablesToKV(d); err != nil {
		t.Fatalf("second migrateLegacyPluginTablesToKV: %v", err)
	}
	if err := d.QueryRow(`SELECT v FROM plugin_kv WHERE plugin_slug = 'form' AND k = 'form:contact'`).Scan(&formRaw); err != nil {
		t.Fatal(err)
	}
	if formRaw != `{"title":"Updated"}` {
		t.Fatalf("expected existing KV entry to be preserved, got: %s", formRaw)
	}
}

func TestValidateLibSQLBaseURL(t *testing.T) {
	configured := "https://mydb-org.turso.io/v2/pipeline"
	// Same host and regional replica subdomain are allowed
	for _, okURL := range []string{
		"https://mydb-org.turso.io",
		"https://iad.mydb-org.turso.io",
	} {
		if _, err := validateLibSQLBaseURL(configured, okURL); err != nil {
			t.Errorf("expected %q to be allowed, got error: %v", okURL, err)
		}
	}
	// Cross-host redirect, HTTPS->HTTP downgrade, userinfo, and non-HTTP schemes must be rejected
	for _, badURL := range []string{
		"https://evil.example/steal",
		"https://mydb-org.turso.io.evil.example",
		"http://mydb-org.turso.io",
		"https://user:pass@mydb-org.turso.io",
		"file:///etc/passwd",
	} {
		if _, err := validateLibSQLBaseURL(configured, badURL); err == nil {
			t.Errorf("expected %q to be rejected", badURL)
		}
	}
}

func TestMigrateLegacyPluginTablesFailsOnReadErrorAndRetries(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	// Create a real legacy table, insert a row, then attach a virtual generated column whose evaluation
	// fails on SELECT * so readLegacyTableRows hits a genuine DB read error.
	if _, err := d.Exec(`CREATE TABLE plugin_redirect_rules (id TEXT PRIMARY KEY, source_path TEXT NOT NULL, target_url TEXT NOT NULL, status_code INTEGER NOT NULL DEFAULT 301, is_regex INTEGER NOT NULL DEFAULT 0, hits INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO plugin_redirect_rules (id, source_path, target_url, status_code, is_regex, hits, created_at) VALUES ('r1', '/old', '/new', 301, 0, 1, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	if _, err := d.Exec(`ALTER TABLE plugin_redirect_rules ADD COLUMN broken TEXT GENERATED ALWAYS AS (json_extract('{malformed', '$')) VIRTUAL`); err != nil {
		t.Fatalf("add broken generated column: %v", err)
	}

	if _, err := d.Migrate(); err == nil {
		t.Fatal("expected Migrate() to fail when reading an existing legacy table errors")
	}

	var applied int
	if err := d.QueryRow(`SELECT COUNT(*) FROM migrations WHERE version = '20240001000029'`).Scan(&applied); err != nil {
		t.Fatalf("check migrations table: %v", err)
	}
	if applied != 0 {
		t.Fatalf("expected migration 20240001000029 NOT to be recorded after read failure, got count=%d", applied)
	}

	// Restore readable legacy table and retry Migrate() -> must succeed and copy the row.
	if _, err := d.Exec(`DROP TABLE plugin_redirect_rules`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`CREATE TABLE plugin_redirect_rules (id TEXT PRIMARY KEY, source_path TEXT NOT NULL, target_url TEXT NOT NULL, status_code INTEGER NOT NULL DEFAULT 301, is_regex INTEGER NOT NULL DEFAULT 0, hits INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO plugin_redirect_rules (id, source_path, target_url, status_code, is_regex, hits, created_at) VALUES ('r1', '/old', '/new', 301, 0, 4, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	if _, err := d.Migrate(); err != nil {
		t.Fatalf("retry Migrate() after restoring readable legacy table failed: %v", err)
	}
	var ruleRaw string
	if err := d.QueryRow(`SELECT v FROM plugin_kv WHERE plugin_slug = 'redirect' AND k = 'rule:r1'`).Scan(&ruleRaw); err != nil {
		t.Fatalf("expected migrated rule after retry: %v", err)
	}
	if !strings.Contains(ruleRaw, `"/old"`) || !strings.Contains(ruleRaw, `"/new"`) {
		t.Fatalf("unexpected migrated rule payload: %s", ruleRaw)
	}
}

func TestMigration38MetadataInspectionAndPinnedLockSingleConn(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	cfg.DBMaxOpenConns = 1

	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	res, err := d.MigrateWithLock()
	if err != nil {
		t.Fatalf("MigrateWithLock with max_open_conns=1 failed: %v", err)
	}
	if len(res.Applied) != 38 {
		t.Fatalf("applied = %d, want 38", len(res.Applied))
	}

	cols, err := listTableColumns(d, "media")
	if err != nil {
		t.Fatalf("listTableColumns(media): %v", err)
	}
	if !cols["storage_driver"] || !cols["storage_key"] {
		t.Fatalf("expected storage_driver and storage_key columns, got %v", cols)
	}

	// Simulate upgrade re-running migration 38 idempotently without SELECT *.
	if _, err := d.Exec(`DELETE FROM migrations WHERE version = '20240001000038'`); err != nil {
		t.Fatalf("delete migration 38 record: %v", err)
	}
	res2, err := d.MigrateWithLock()
	if err != nil {
		t.Fatalf("re-run migration 38 failed: %v", err)
	}
	if len(res2.Applied) != 1 || !strings.HasPrefix(res2.Applied[0], "20240001000038_") {
		t.Fatalf("re-run applied = %v, want [20240001000038_*]", res2.Applied)
	}
}
