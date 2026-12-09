package db_test

import (
	"os"
	"strconv"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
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
