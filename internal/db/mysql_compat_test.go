package db

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestRebindForDriverMySQLAndPostgresUpserts(t *testing.T) {
	t.Run("mysql INSERT OR IGNORE", func(t *testing.T) {
		q := `INSERT OR IGNORE INTO post_categories (post_id, category_id) VALUES (?, ?)`
		got := RebindForDriver("mysql", q)
		want := `INSERT IGNORE INTO post_categories (post_id, category_id) VALUES (?, ?)`
		if got != want {
			t.Fatalf("mismatch:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("mysql INSERT OR REPLACE", func(t *testing.T) {
		q := `INSERT OR REPLACE INTO plugin_form_forms (id, slug) VALUES (?, ?)`
		got := RebindForDriver("mysql", q)
		want := `REPLACE INTO plugin_form_forms (id, slug) VALUES (?, ?)`
		if got != want {
			t.Fatalf("mismatch:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("mysql ON CONFLICT DO UPDATE (site_options)", func(t *testing.T) {
		q := `
		INSERT INTO site_options (key_name, value, group_name, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key_name) DO UPDATE SET value = excluded.value, group_name = excluded.group_name, updated_at = excluded.updated_at
	`
		got := RebindForDriver("mysql", q)
		if strings.Contains(strings.ToUpper(got), "ON CONFLICT") {
			t.Fatalf("still contains ON CONFLICT: %s", got)
		}
		if !strings.Contains(got, "ON DUPLICATE KEY UPDATE value = VALUES(value), group_name = VALUES(group_name), updated_at = VALUES(updated_at)") {
			t.Fatalf("unexpected MySQL upsert rewrite:\n%s", got)
		}
	})

	t.Run("mysql ON CONFLICT DO UPDATE multiline (seo_meta)", func(t *testing.T) {
		q := `
		INSERT INTO seo_meta (id, target_type, target_id, seo_title, meta_description, canonical_url, og_image_id, robots, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(target_type, target_id) DO UPDATE SET
			seo_title = excluded.seo_title,
			meta_description = excluded.meta_description,
			canonical_url = excluded.canonical_url,
			og_image_id = excluded.og_image_id,
			robots = excluded.robots,
			updated_at = excluded.updated_at
	`
		got := RebindForDriver("mysql", q)
		if strings.Contains(strings.ToUpper(got), "ON CONFLICT") || strings.Contains(strings.ToLower(got), "excluded.") {
			t.Fatalf("incomplete rewrite:\n%s", got)
		}
		if !strings.Contains(got, "ON DUPLICATE KEY UPDATE") ||
			!strings.Contains(got, "seo_title = VALUES(seo_title)") ||
			!strings.Contains(got, "updated_at = VALUES(updated_at)") {
			t.Fatalf("unexpected multiline rewrite:\n%s", got)
		}
	})

	t.Run("mysql ON CONFLICT DO UPDATE preserves excluded.* inside string literals", func(t *testing.T) {
		q := `INSERT INTO posts (id, body, note, updated_at) VALUES (?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET body = 'it''s excluded.title', note = "excluded.note", updated_at = excluded.updated_at`
		got := RebindForDriver("mysql", q)
		want := `INSERT INTO posts (id, body, note, updated_at) VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE body = 'it''s excluded.title', note = "excluded.note", updated_at = VALUES(updated_at)`
		if got != want {
			t.Fatalf("mismatch:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("mysql ON CONFLICT DO NOTHING", func(t *testing.T) {
		q := `INSERT INTO locales (code, name) VALUES (?, ?) ON CONFLICT(code) DO NOTHING`
		got := RebindForDriver("mysql", q)
		want := `INSERT IGNORE INTO locales (code, name) VALUES (?, ?)`
		if got != want {
			t.Fatalf("mismatch:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("mysql skips quoted literal containing ON CONFLICT", func(t *testing.T) {
		q := `INSERT INTO posts (id, title) VALUES (?, 'Learn ON CONFLICT(x) DO UPDATE SET a = excluded.a')`
		got := RebindForDriver("mysql", q)
		if got != q {
			t.Fatalf("quoted literal should not be rewritten:\ngot:  %q\nwant: %q", got, q)
		}
	})

	t.Run("postgres INSERT OR IGNORE", func(t *testing.T) {
		q := `INSERT OR IGNORE INTO post_categories (post_id, category_id) VALUES (?, ?)`
		got := RebindForDriver("postgres", q)
		want := `INSERT INTO post_categories (post_id, category_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`
		if got != want {
			t.Fatalf("mismatch:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("postgres ON CONFLICT DO UPDATE preserved with $N", func(t *testing.T) {
		q := `INSERT INTO site_options (key_name, value) VALUES (?, ?) ON CONFLICT(key_name) DO UPDATE SET value = excluded.value`
		got := RebindForDriver("postgres", q)
		want := `INSERT INTO site_options (key_name, value) VALUES ($1, $2) ON CONFLICT(key_name) DO UPDATE SET value = excluded.value`
		if got != want {
			t.Fatalf("mismatch:\ngot:  %q\nwant: %q", got, want)
		}
	})
}

func TestTranslateDDLMySQLPluginColumns(t *testing.T) {
	ddl := `CREATE TABLE IF NOT EXISTS plugin_form_forms (id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, redirect_url TEXT NOT NULL DEFAULT '', body TEXT NOT NULL)`
	got := TranslateDDL("mysql", ddl)
	for _, want := range []string{
		"id VARCHAR(255) PRIMARY KEY",
		"slug VARCHAR(255) NOT NULL UNIQUE",
		"redirect_url VARCHAR(500) NOT NULL DEFAULT ''",
		"ENGINE=InnoDB DEFAULT CHARSET=utf8mb4",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("TranslateDDL(mysql) missing %q in:\n%s", want, got)
		}
	}
}

func TestMigrationsMySQL8InnoDBIndexKeyLimit(t *testing.T) {
	const maxInnoDBKeyBytes = 3072

	createTableRe := regexp.MustCompile(`(?is)^CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-zA-Z0-9_]+)\s*\((.*)\)\s*$`)
	alterAddColRe := regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+([a-zA-Z0-9_]+)\s+ADD\s+COLUMN\s+([a-zA-Z0-9_]+)\s+([a-zA-Z]+(?:\(\d+\))?)`)
	createIndexRe := regexp.MustCompile(`(?is)^CREATE\s+(?:UNIQUE\s+)?INDEX\s+([a-zA-Z0-9_]+)\s+ON\s+([a-zA-Z0-9_]+)\s*\(([^)]+)\)`)
	colDefRe := regexp.MustCompile(`(?i)^([a-zA-Z0-9_]+)\s+([a-zA-Z]+(?:\(\d+\))?)`)
	varcharRe := regexp.MustCompile(`(?i)^VARCHAR\((\d+)\)$`)

	// Track table -> column -> MySQL utf8mb4 max index byte length
	colBytes := map[string]map[string]int{}
	recordCol := func(table, col, typ string) {
		table = strings.ToLower(table)
		col = strings.ToLower(col)
		if colBytes[table] == nil {
			colBytes[table] = map[string]int{}
		}
		if m := varcharRe.FindStringSubmatch(typ); m != nil {
			n, _ := strconv.Atoi(m[1])
			colBytes[table][col] = n * 4 // utf8mb4 = up to 4 bytes per char
			return
		}
		switch strings.ToUpper(typ) {
		case "DATETIME", "TIMESTAMP":
			colBytes[table][col] = 5
		case "INTEGER", "INT":
			colBytes[table][col] = 4
		case "REAL", "DOUBLE":
			colBytes[table][col] = 8
		case "TEXT":
			// TEXT cannot be indexed without prefix in MySQL
			colBytes[table][col] = maxInnoDBKeyBytes + 1
		default:
			colBytes[table][col] = 8
		}
	}

	var allStmts []string
	allStmts = append(allStmts, `
		CREATE TABLE IF NOT EXISTS migrations (
			version VARCHAR(20) PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)
	`)
	for _, m := range allMigrations() {
		allStmts = append(allStmts, m.SQL...)
	}

	for _, raw := range allStmts {
		stmt := strings.TrimSpace(raw)
		if stmt == "" {
			continue
		}
		if m := createTableRe.FindStringSubmatch(stmt); m != nil {
			table := m[1]
			for _, line := range strings.Split(m[2], "\n") {
				line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ","))
				if line == "" {
					continue
				}
				upper := strings.ToUpper(line)
				if strings.HasPrefix(upper, "PRIMARY KEY") || strings.HasPrefix(upper, "FOREIGN KEY") || strings.HasPrefix(upper, "UNIQUE") {
					continue
				}
				if cm := colDefRe.FindStringSubmatch(line); cm != nil {
					recordCol(table, cm[1], cm[2])
					if strings.Contains(upper, "PRIMARY KEY") {
						b := colBytes[strings.ToLower(table)][strings.ToLower(cm[1])]
						if b > maxInnoDBKeyBytes {
							t.Errorf("PRIMARY KEY %s.%s exceeds MySQL 8 InnoDB limit: %d > %d bytes", table, cm[1], b, maxInnoDBKeyBytes)
						}
					}
				}
			}
			continue
		}
		if m := alterAddColRe.FindStringSubmatch(stmt); m != nil {
			recordCol(m[1], m[2], m[3])
			continue
		}
		if m := createIndexRe.FindStringSubmatch(stmt); m != nil {
			idxName := m[1]
			table := strings.ToLower(m[2])
			totalBytes := 0
			for _, col := range strings.Split(m[3], ",") {
				col = strings.ToLower(strings.TrimSpace(col))
				b, ok := colBytes[table][col]
				if !ok {
					t.Errorf("index %s references unknown column %s.%s", idxName, table, col)
					continue
				}
				totalBytes += b
			}
			if totalBytes > maxInnoDBKeyBytes {
				t.Errorf("index %s on %s(%s) exceeds MySQL 8 InnoDB utf8mb4 key limit: %d > %d bytes", idxName, table, m[3], totalBytes, maxInnoDBKeyBytes)
			}
		}
	}
}
