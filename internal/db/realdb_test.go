package db_test

import (
	"context"
	"os"
	"strconv"
	"testing"

	"github.com/typedock/typedock/internal/backup"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
)

// openRealDB opens the MySQL/PostgreSQL server named by TYPEDOCK_TEST_DB_DRIVER
// (plus TYPEDOCK_TEST_DB_HOST/PORT/NAME/USER/PASSWORD). CI starts them as GitHub Actions
// service containers; locally the tests are skipped unless the variables are set.
func openRealDB(t *testing.T) *db.DB {
	t.Helper()
	driver := os.Getenv("TYPEDOCK_TEST_DB_DRIVER")
	if driver == "" {
		t.Skip("TYPEDOCK_TEST_DB_DRIVER not set; real MySQL/PostgreSQL tests run in CI")
	}
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBDriver = driver
	cfg.DBHost = os.Getenv("TYPEDOCK_TEST_DB_HOST")
	cfg.DBPort, _ = strconv.Atoi(os.Getenv("TYPEDOCK_TEST_DB_PORT"))
	cfg.DBDatabase = os.Getenv("TYPEDOCK_TEST_DB_NAME")
	cfg.DBUsername = os.Getenv("TYPEDOCK_TEST_DB_USER")
	cfg.DBPassword = os.Getenv("TYPEDOCK_TEST_DB_PASSWORD")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open(%s): %v", driver, err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate on %s: %v", driver, err)
	}
	return database
}

// TestRealDBMigrateAndCoreWrites runs migrations and the SQLite-flavoured upserts/inserts that
// RebindForDriver rewrites, against a real server, so dialect bugs (MySQL 8 Error 1071,
// ON CONFLICT / INSERT OR IGNORE rewrites, tx rebinding) fail CI instead of production.
func TestRealDBMigrateAndCoreWrites(t *testing.T) {
	database := openRealDB(t)

	site := content.NewSiteService(database)
	if err := site.Set("site.name", "first", "general"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := site.SetMany("general", []content.Option{
		{Key: "site.name", Value: "second"},
		{Key: "site.description", Value: "d"},
	}); err != nil {
		t.Fatalf("SetMany (upsert in tx): %v", err)
	}
	site.InvalidateCache()
	if got := site.GetString("site.name", ""); got != "second" {
		t.Fatalf("site.name = %q, want %q", got, "second")
	}

	cats := content.NewCategoryService(database)
	cat, err := cats.Create("Cat "+t.Name(), "", "", "", 0)
	if err != nil {
		t.Fatalf("category Create: %v", err)
	}
	posts := content.NewPostService(database)
	p, err := posts.Create(content.PostInput{Title: "Real DB", Status: "draft", CategoryIDs: []string{cat.ID, cat.ID}})
	if err != nil {
		t.Fatalf("post Create with categories (INSERT OR IGNORE): %v", err)
	}
	if _, err := posts.Update(p.ID, content.PostInput{Title: "Real DB 2", Status: "draft", CategoryIDs: []string{cat.ID}}); err != nil {
		t.Fatalf("post Update: %v", err)
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM post_categories WHERE post_id = ?`, p.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("post_categories rows = %d, want 1", n)
	}
}

// TestRealDBPluginKVPrefixAndCursor exercises PluginKV prefix LIKE escaping and
// cursor pagination against live MySQL/PostgreSQL instances in CI.
func TestRealDBPluginKVPrefixAndCursor(t *testing.T) {
	database := openRealDB(t)
	ctx := context.Background()
	slug := "realdb-kv-" + core.NewID()
	kv := plugin.NewPluginKV(database, slug)

	keys := []struct{ k, v string }{
		{"rule:1", "v1"},
		{"rule:2", "v2"},
		{"rule:3", "v3"},
		{"wild%pct", "pct"},
		{"wild_under", "under"},
		{"wild!bang", "bang"},
		{"wild\\slash", "slash"},
	}
	for _, item := range keys {
		if err := kv.Set(ctx, item.k, item.v); err != nil {
			t.Fatalf("kv.Set(%q): %v", item.k, err)
		}
	}
	// Update existing key
	if err := kv.Set(ctx, "rule:2", "v2-updated"); err != nil {
		t.Fatalf("kv.Set update: %v", err)
	}
	if got, ok, err := kv.Get(ctx, "rule:2"); err != nil || !ok || got != "v2-updated" {
		t.Fatalf("kv.Get(rule:2) = (%q, %v, %v)", got, ok, err)
	}

	// Forward cursor pagination
	page1, err := kv.ListWithOptions(ctx, plugin.KVListOptions{Prefix: "rule:", Limit: 2})
	if err != nil {
		t.Fatalf("ListWithOptions page1: %v", err)
	}
	if len(page1) != 2 || page1[0].Key != "rule:1" || page1[1].Key != "rule:2" {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	page2, err := kv.ListWithOptions(ctx, plugin.KVListOptions{Prefix: "rule:", Limit: 2, Cursor: page1[1].Key})
	if err != nil {
		t.Fatalf("ListWithOptions page2: %v", err)
	}
	if len(page2) != 1 || page2[0].Key != "rule:3" {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// Reverse cursor pagination
	rev1, err := kv.ListWithOptions(ctx, plugin.KVListOptions{Prefix: "rule:", Limit: 2, Reverse: true})
	if err != nil {
		t.Fatalf("ListWithOptions rev1: %v", err)
	}
	if len(rev1) != 2 || rev1[0].Key != "rule:3" || rev1[1].Key != "rule:2" {
		t.Fatalf("unexpected rev1: %+v", rev1)
	}
	rev2, err := kv.ListWithOptions(ctx, plugin.KVListOptions{Prefix: "rule:", Limit: 2, Reverse: true, Cursor: rev1[1].Key})
	if err != nil {
		t.Fatalf("ListWithOptions rev2: %v", err)
	}
	if len(rev2) != 1 || rev2[0].Key != "rule:1" {
		t.Fatalf("unexpected rev2: %+v", rev2)
	}

	// Literal LIKE meta-characters (%, _, !, \) must not act as wildcards or break SQL
	for _, tc := range []struct {
		prefix string
		want   string
	}{
		{"wild%", "wild%pct"},
		{"wild_", "wild_under"},
		{"wild!", "wild!bang"},
		{"wild\\", "wild\\slash"},
	} {
		got, err := kv.List(ctx, tc.prefix, 10)
		if err != nil {
			t.Fatalf("kv.List(%q): %v", tc.prefix, err)
		}
		if len(got) != 1 || got[0].Key != tc.want {
			t.Fatalf("kv.List(%q) = %+v, want single key %q", tc.prefix, got, tc.want)
		}
	}
}

// TestRealDBBackupPluginCreateAndVerify validates portable backup creation and backups table
// insertion (including VARCHAR(20) kind column enforcement) against live MySQL/PostgreSQL in CI.
func TestRealDBBackupPluginCreateAndVerify(t *testing.T) {
	database := openRealDB(t)
	tmp := t.TempDir()
	cfg, err := core.LoadConfig(tmp, tmp)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	site := content.NewSiteService(database)
	posts := content.NewPostService(database)
	cats := content.NewCategoryService(database)
	tags := content.NewTagService(database)
	med := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	mgr := plugin.NewManager(cfg, database, site, posts, cats, tags, med, component.NewRegistry(), nil)
	bp := native.NewBackupPlugin()
	mgr.RegisterNative(bp)
	if err := mgr.Enable("backup"); err != nil {
		t.Fatalf("Enable backup: %v", err)
	}

	rec, err := bp.CreateBackup("realdb-" + database.Driver)
	if err != nil {
		t.Fatalf("CreateBackup on %s: %v", database.Driver, err)
	}
	if len(rec.Kind) > 20 {
		t.Fatalf("backups.kind %q exceeds VARCHAR(20)", rec.Kind)
	}
	zipPath := cfg.BackupsDir() + "/" + rec.Filename
	if _, err := backup.VerifyArchive(zipPath); err != nil {
		t.Fatalf("VerifyArchive on %s: %v", database.Driver, err)
	}
	if err := bp.DeleteBackup(rec.ID); err != nil {
		t.Fatalf("DeleteBackup on %s: %v", database.Driver, err)
	}
}
