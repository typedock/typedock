package db

import (
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func legacyLocaleDB(t *testing.T) *DB {
	t.Helper()
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	d, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, migration := range allMigrations() {
		if migration.Name == "NormalizePublicLocales" {
			break
		}
		for _, stmt := range migration.SQL {
			if _, err := d.Exec(stmt); err != nil {
				t.Fatalf("legacy migration %s: %v", migration.Name, err)
			}
		}
		if migration.Fn != nil {
			if err := migration.Fn(d); err != nil {
				t.Fatalf("legacy migration %s: %v", migration.Name, err)
			}
		}
	}
	return d
}

func TestMigratePublicLocales(t *testing.T) {
	d := legacyLocaleDB(t)
	if err := d.UpsertSiteOption("site.language", "en", "general"); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO locales (code, name) VALUES ('en', 'English'), ('ja', 'Japanese')`,
		`INSERT INTO categories (id, slug, name, locale) VALUES ('cat-en','news','News','en'), ('cat-ja','news','News','ja')`,
		`INSERT INTO posts (id, slug, title, post_type, locale, status, updated_at)
		  VALUES ('a','hello','Hello','post','ja','published','2026-12-15 00:00:00')`,
		`INSERT INTO post_categories (post_id, category_id) VALUES ('a', 'cat-ja')`,
	} {
		if _, err := d.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	err := migratePublicLocales(d)
	if err == nil || !strings.Contains(err.Error(), "cat-en") || !strings.Contains(err.Error(), "cat-ja") {
		t.Fatalf("expected preflight error with both IDs, got %v", err)
	}
	var language string
	if err := d.QueryRow(`SELECT locale FROM posts WHERE id = 'a'`).Scan(&language); err != nil || language != "ja" {
		t.Fatalf("locale changed before validation: %s, %v", language, err)
	}
	if _, err := d.Exec(`UPDATE categories SET slug = 'japan-news' WHERE id = 'cat-ja'`); err != nil {
		t.Fatal(err)
	}

	var previousGroup string
	for i := range 2 {
		if err := migratePublicLocales(d); err != nil {
			t.Fatalf("migration attempt %d: %v", i, err)
		}
		var locale, groupID, linkedCategory string
		if err := d.QueryRow(`
			SELECT p.locale, p.translation_group_id, pc.category_id FROM posts p
			JOIN post_categories pc ON p.id = pc.post_id WHERE p.id = 'a'
		`).Scan(&locale, &groupID, &linkedCategory); err != nil {
			t.Fatal(err)
		}
		if locale != "en" || groupID == "" || linkedCategory != "cat-ja" {
			t.Fatalf("unexpected migrated post: locale=%s group=%s category=%s", locale, groupID, linkedCategory)
		}
		if i == 1 && previousGroup != groupID {
			t.Fatal("rerun changed the translation group")
		}
		previousGroup = groupID
	}
	var count int
	if err := d.QueryRow(`SELECT COUNT(*) FROM locales WHERE is_active = 1 AND code = 'en'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("active default count = %d, err = %v", count, err)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM locales WHERE is_active = 1 AND code <> 'en'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("active additional language count = %d, err = %v", count, err)
	}

	for _, invalid := range []struct{ postType, locale, slug string }{
		{"page", "ja", "mixed-kind"},
		{"post", "en", "duplicate-language"},
	} {
		if _, err := d.Exec(`
			INSERT INTO posts (id, slug, title, post_type, locale, translation_group_id, updated_at)
			VALUES (?, ?, 'Invalid', ?, ?, ?, ?)
		`, core.NewID(), invalid.slug, invalid.postType, invalid.locale, previousGroup, core.NowUTC()); err == nil {
			t.Fatalf("database accepted %s", invalid.slug)
		}
	}
}
