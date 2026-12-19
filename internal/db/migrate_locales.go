package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/typedock/typedock/internal/core"
)

func migratePublicLocales(d *DB) error {
	locale, stored, err := d.readSiteLocale(context.Background())
	if err != nil {
		return err
	}

	// Compare the old rows using their future keys before writing any locale.
	conflicts := []struct{ table, key, match string }{
		{"posts", "a.slug", "a.slug = b.slug AND a.post_type = b.post_type"},
		{"posts", "a.translation_group_id", "a.translation_group_id <> '' AND a.translation_group_id = b.translation_group_id"},
		{"categories", "a.slug", "a.slug = b.slug"},
		{"tags", "a.slug", "a.slug = b.slug"},
		{"menus", "a.location", "a.location = b.location"},
	}
	for _, check := range conflicts {
		query := fmt.Sprintf(`SELECT a.id, b.id, %s FROM %s a JOIN %s b ON a.id < b.id AND %s LIMIT 1`,
			check.key, check.table, check.table, check.match)
		var first, second, key string
		err := d.QueryRow(query).Scan(&first, &second, &key)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return fmt.Errorf("check locale conflicts in %s: %w", check.table, err)
		default:
			return fmt.Errorf("cannot merge %s into language %q: %q collides for IDs %q and %q", check.table, locale, key, first, second)
		}
	}

	for _, stmt := range []string{
		`UPDATE posts SET locale = ? WHERE locale <> ?`,
		`UPDATE categories SET locale = ? WHERE locale <> ?`,
		`UPDATE tags SET locale = ? WHERE locale <> ?`,
		`UPDATE menus SET locale = ? WHERE locale <> ?`,
	} {
		if _, err := d.Exec(stmt, locale, locale); err != nil {
			return fmt.Errorf("normalize public content languages: %w", err)
		}
	}
	if err := backfillTranslationGroups(d); err != nil {
		return err
	}
	for _, index := range []struct{ name, ddl string }{
		{"ux_posts_type_locale_slug", `CREATE UNIQUE INDEX ux_posts_type_locale_slug ON posts (post_type, locale, slug)`},
		{"ux_posts_group_locale", `CREATE UNIQUE INDEX ux_posts_group_locale ON posts (translation_group_id, locale)`},
		{"ix_posts_locale_type_status_pub", `CREATE INDEX ix_posts_locale_type_status_pub ON posts (locale, post_type, status, published_at)`},
	} {
		if err := ensureNamedIndex(d, "posts", index.name, index.ddl); err != nil {
			return err
		}
	}
	if err := migrateTranslationGroups(d); err != nil {
		return err
	}
	if err := d.seedPublicLocales(locale); err != nil {
		return err
	}
	if stored != locale {
		if err := d.UpsertSiteOption("site.language", locale, "general"); err != nil {
			return fmt.Errorf("save default site language: %w", err)
		}
	}
	return nil
}

// Collect a bounded batch and close its cursor before writing on connections
// that cannot perform another operation while a read is in progress.
func backfillTranslationGroups(d *DB) error {
	for {
		rows, err := d.Query(`
			SELECT id FROM posts WHERE translation_group_id IS NULL OR translation_group_id = ''
			ORDER BY id LIMIT 256
		`)
		if err != nil {
			return fmt.Errorf("read posts without translation groups: %w", err)
		}
		ids := make([]string, 0, 256)
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			ids = append(ids, id)
		}
		if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("scan posts without translation groups: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}
		for _, id := range ids {
			if _, err := d.Exec(`
				UPDATE posts SET translation_group_id = ? WHERE id = ?
				  AND (translation_group_id IS NULL OR translation_group_id = '')
			`, core.NewID(), id); err != nil {
				return fmt.Errorf("assign translation group to %q: %w", id, err)
			}
		}
	}
}

func ensureNamedIndex(d *DB, table, name, ddl string) error {
	query := `SELECT 1 FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND name = ?`
	switch d.Driver {
	case "mysql":
		query = `SELECT 1 FROM information_schema.statistics
		         WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ? LIMIT 1`
	case "postgres":
		query = `SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND tablename = ? AND indexname = ?`
	}
	var found int
	err := d.QueryRow(query, table, name).Scan(&found)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("look up index %s: %w", name, err)
	}
	if _, err := d.Exec(ddl); err != nil {
		return fmt.Errorf("create index %s: %w", name, err)
	}
	return nil
}
