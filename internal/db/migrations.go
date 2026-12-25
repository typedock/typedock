package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/core"
)

// Migration represents a single forward-only schema migration compatible with TypeDock PHP.
type Migration struct {
	Version string
	Name    string
	SQL     []string
	Fn      func(d *DB) error
}

// MigrationResult reports applied migrations.
type MigrationResult struct {
	Applied []string
}

// MigrationStatusEntry reports whether a single known migration is applied.
type MigrationStatusEntry struct {
	Version string `json:"version"`
	Name    string `json:"name"`
	Applied bool   `json:"applied"`
}

// ErrIncompatibleSchema is returned when the database was migrated by a newer
// version of TypeDock than the running binary understands.
var ErrIncompatibleSchema = errors.New("database schema is newer than this TypeDock binary")

// MigrationStatusReport summarizes schema migration state without modifying the database.
type MigrationStatusReport struct {
	Driver               string                 `json:"driver"`
	TableExists          bool                   `json:"table_exists"`
	AppliedCount         int                    `json:"applied_count"`
	PendingCount         int                    `json:"pending_count"`
	UpToDate             bool                   `json:"up_to_date"`
	Pending              []string               `json:"pending,omitempty"`
	UnknownMigrations    []string               `json:"unknown_migrations,omitempty"`
	MinCompatibleVersion string                 `json:"min_compatible_version,omitempty"`
	Migrations           []MigrationStatusEntry `json:"migrations"`
}

// MigrationStatus inspects the database migration state without mutating schema.
func (d *DB) MigrationStatus() (*MigrationStatusReport, error) {
	all := allMigrations()
	known := make(map[string]bool, len(all))
	for _, m := range all {
		known[m.Version] = true
	}
	rep := &MigrationStatusReport{
		Driver:     d.Driver,
		Migrations: make([]MigrationStatusEntry, 0, len(all)),
	}
	exists, err := legacyTableExists(d, "migrations")
	if err != nil {
		return nil, fmt.Errorf("check migrations table: %w", err)
	}
	rep.TableExists = exists
	applied := make(map[string]bool)
	if exists {
		rows, err := d.Query(`SELECT version FROM migrations ORDER BY version ASC`)
		if err != nil {
			return nil, fmt.Errorf("query applied migrations: %w", err)
		}
		for rows.Next() {
			var v string
			if scanErr := rows.Scan(&v); scanErr != nil {
				return nil, errors.Join(scanErr, rows.Close())
			}
			applied[v] = true
			if !known[v] {
				rep.UnknownMigrations = append(rep.UnknownMigrations, v)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("read applied migrations: %w", err)
		}
	}
	optExists, optErr := legacyTableExists(d, "site_options")
	if optErr != nil {
		return nil, fmt.Errorf("check site_options table: %w", optErr)
	}
	if optExists {
		var raw string
		qErr := d.QueryRow(`SELECT value FROM site_options WHERE key_name = 'db.min_compatible_version' LIMIT 1`).Scan(&raw)
		if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return nil, fmt.Errorf("read db.min_compatible_version: %w", qErr)
		}
		if qErr == nil {
			var parsed string
			if json.Unmarshal([]byte(raw), &parsed) == nil && parsed != "" {
				rep.MinCompatibleVersion = parsed
			} else {
				rep.MinCompatibleVersion = strings.TrimSpace(raw)
			}
		}
	}
	for _, m := range all {
		isApplied := applied[m.Version]
		rep.Migrations = append(rep.Migrations, MigrationStatusEntry{
			Version: m.Version,
			Name:    m.Name,
			Applied: isApplied,
		})
		if isApplied {
			rep.AppliedCount++
		} else {
			rep.PendingCount++
			rep.Pending = append(rep.Pending, m.Version+"_"+m.Name)
		}
	}
	versionCompatible := true
	if rep.MinCompatibleVersion != "" {
		ok, err := core.SatisfiesMinVersion(core.Version, rep.MinCompatibleVersion)
		if err != nil || !ok {
			versionCompatible = false
		}
	}
	rep.UpToDate = rep.TableExists && rep.PendingCount == 0 && len(rep.UnknownMigrations) == 0 && versionCompatible
	return rep, nil
}

// CheckSchemaCompatibility verifies that this binary is not older than the database schema.
func (d *DB) CheckSchemaCompatibility() error {
	st, err := d.MigrationStatus()
	if err != nil {
		return err
	}
	if len(st.UnknownMigrations) > 0 {
		return fmt.Errorf("%w: unknown applied migrations %v (upgrade TypeDock before starting)", ErrIncompatibleSchema, st.UnknownMigrations)
	}
	if st.MinCompatibleVersion != "" {
		ok, err := core.SatisfiesMinVersion(core.Version, st.MinCompatibleVersion)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrIncompatibleSchema, err)
		}
		if !ok {
			return fmt.Errorf("%w: database requires TypeDock >= %s, running %s", ErrIncompatibleSchema, st.MinCompatibleVersion, core.Version)
		}
	}
	return nil
}

// MigrateWithLock acquires a session-scoped database advisory lock on a dedicated
// pinned *sql.Conn (for MySQL/PostgreSQL) and runs all migrations on that exact connection,
// ensuring lock continuity and compatibility even when DB_MAX_OPEN_CONNS=1.
func (d *DB) MigrateWithLock() (res *MigrationResult, err error) {
	if d.Driver != "mysql" && d.Driver != "postgres" {
		return d.Migrate()
	}

	ctx := context.Background()
	conn, err := d.sqlDB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire dedicated migration connection: %w", err)
	}
	defer func() {
		err = errors.Join(err, conn.Close())
	}()

	pinned := &DB{
		sqlDB:      d.sqlDB,
		pinnedConn: conn,
		Driver:     d.Driver,
	}

	switch d.Driver {
	case "mysql":
		var got sql.NullInt64
		if lockErr := pinned.QueryRowContext(ctx, `SELECT GET_LOCK('typedock_migrate', 30)`).Scan(&got); lockErr != nil {
			return nil, fmt.Errorf("acquire mysql migration lock: %w", lockErr)
		}
		if !got.Valid || got.Int64 != 1 {
			return nil, fmt.Errorf("another migration process holds the database migration lock")
		}
		defer func() {
			var released sql.NullInt64
			relErr := pinned.QueryRowContext(ctx, `SELECT RELEASE_LOCK('typedock_migrate')`).Scan(&released)
			if relErr != nil {
				err = errors.Join(err, fmt.Errorf("release mysql migration lock: %w", relErr))
			} else if !released.Valid || released.Int64 != 1 {
				err = errors.Join(err, fmt.Errorf("mysql migration lock was not held on release (result=%v)", released))
			}
		}()
	case "postgres":
		const pgMigrateLockKey int64 = 0x74697065646f636b // "typedock"
		if _, lockErr := pinned.ExecContext(ctx, `SELECT pg_advisory_lock(?)`, pgMigrateLockKey); lockErr != nil {
			return nil, fmt.Errorf("acquire postgres migration lock: %w", lockErr)
		}
		defer func() {
			var unlocked bool
			relErr := pinned.QueryRowContext(ctx, `SELECT pg_advisory_unlock(?)`, pgMigrateLockKey).Scan(&unlocked)
			if relErr != nil {
				err = errors.Join(err, fmt.Errorf("release postgres migration lock: %w", relErr))
			} else if !unlocked {
				err = errors.Join(err, fmt.Errorf("postgres migration advisory lock was not held on unlock"))
			}
		}()
	}

	return pinned.Migrate()
}

var (
	migrateProcessMu sync.Mutex
	reCreateTable    = regexp.MustCompile(`(?is)^\s*CREATE\s+TABLE\s+`)
	reCreateTableINE = regexp.MustCompile(`(?is)^\s*CREATE\s+TABLE\s+IF\s+NOT\s+EXISTS\b`)
	reCreateIndex    = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-zA-Z0-9_]+)\s+ON\s+([a-zA-Z0-9_]+)\b`)
	reAlterAddCol    = regexp.MustCompile(`(?is)^\s*ALTER\s+TABLE\s+([a-zA-Z0-9_]+)\s+ADD\s+(?:COLUMN\s+)?([a-zA-Z0-9_]+)\b`)
)

func execMigrationStatement(d *DB, rawStmt string) error {
	stmt := strings.TrimSpace(rawStmt)
	if stmt == "" {
		return nil
	}
	if reCreateTable.MatchString(stmt) && !reCreateTableINE.MatchString(stmt) {
		stmt = reCreateTable.ReplaceAllString(stmt, "CREATE TABLE IF NOT EXISTS ")
	}
	translated := TranslateDDL(d.Driver, stmt)
	if m := reCreateIndex.FindStringSubmatch(translated); len(m) == 3 {
		return ensureNamedIndex(d, m[2], m[1], translated)
	}
	if m := reAlterAddCol.FindStringSubmatch(translated); len(m) == 3 {
		cols, err := listTableColumns(d, m[1])
		if err != nil {
			return fmt.Errorf("inspect columns of %s before alter: %w", m[1], err)
		}
		if cols[strings.ToLower(m[2])] {
			return nil
		}
	}
	_, err := d.Exec(translated)
	return err
}

// Migrate runs all unapplied TypeDock-compatible migrations in version order.
func (d *DB) Migrate() (res *MigrationResult, err error) {
	migrateProcessMu.Lock()
	defer migrateProcessMu.Unlock()

	if d.Driver == "sqlite" && d.sqlitePath != "" {
		release, lockErr := acquireSQLiteMigrationLock(d.sqlitePath)
		if lockErr != nil {
			return nil, fmt.Errorf("acquire sqlite migration lock: %w", lockErr)
		}
		defer func() {
			err = errors.Join(err, release())
		}()
	}

	if err := d.CheckSchemaCompatibility(); err != nil {
		return nil, err
	}

	if _, err := d.Exec(TranslateDDL(d.Driver, `
		CREATE TABLE IF NOT EXISTS migrations (
			version VARCHAR(20) PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)
	`)); err != nil {
		return nil, fmt.Errorf("ensure migrations table: %w", err)
	}

	applied := make(map[string]bool)
	rows, err := d.Query(`SELECT version FROM migrations`)
	if err != nil {
		return nil, fmt.Errorf("query applied migrations: %w", err)
	}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		applied[v] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read applied migrations: %w", err)
	}

	res = &MigrationResult{}
	for _, m := range allMigrations() {
		if applied[m.Version] {
			continue
		}
		for _, stmt := range m.SQL {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if err := execMigrationStatement(d, stmt); err != nil {
				return res, fmt.Errorf("migration %s (%s) failed: %w", m.Version, m.Name, err)
			}
		}
		if m.Fn != nil {
			if err := m.Fn(d); err != nil {
				return res, fmt.Errorf("migration %s (%s) fn failed: %w", m.Version, m.Name, err)
			}
		}
		if _, err := d.Exec(
			`INSERT OR IGNORE INTO migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			m.Version, m.Name, core.NowUTC(),
		); err != nil {
			return res, fmt.Errorf("record migration %s: %w", m.Version, err)
		}
		res.Applied = append(res.Applied, m.Version+"_"+m.Name)
	}

	if optExists, optErr := legacyTableExists(d, "site_options"); optErr == nil && optExists {
		encodedVer, mErr := json.Marshal(core.MinCompatibleDBVersion)
		if mErr != nil {
			return res, fmt.Errorf("marshal min_compatible_version: %w", mErr)
		}
		if _, err := d.Exec(
			`INSERT INTO site_options (key_name, value, group_name, updated_at) VALUES ('db.min_compatible_version', ?, 'system', ?) ON CONFLICT(key_name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			string(encodedVer), core.NowUTC(),
		); err != nil {
			return res, fmt.Errorf("record min_compatible_version: %w", err)
		}
	}

	return res, nil
}

func acquireSQLiteMigrationLock(sqlitePath string) (func() error, error) {
	lockPath := sqlitePath + ".migrate.lock"
	deadline := time.Now().Add(30 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, writeErr := fmt.Fprintf(f, "pid=%d\n", os.Getpid())
			closeErr := f.Close()
			if err := errors.Join(writeErr, closeErr); err != nil {
				if rmErr := os.Remove(lockPath); rmErr != nil && !os.IsNotExist(rmErr) {
					return nil, errors.Join(err, rmErr)
				}
				return nil, err
			}
			done := make(chan struct{})
			go func() {
				ticker := time.NewTicker(15 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-done:
						return
					case now := <-ticker.C:
						if err := os.Chtimes(lockPath, now, now); err != nil {
							slog.Debug("refresh sqlite migration lock mtime failed", "path", lockPath, "err", err)
						}
					}
				}
			}()
			return func() error {
				close(done)
				if rmErr := os.Remove(lockPath); rmErr != nil && !os.IsNotExist(rmErr) {
					return rmErr
				}
				return nil
			}, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		// Reclaim clearly stale lock files left behind by crashed processes.
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > 2*time.Minute {
			if rmErr := os.Remove(lockPath); rmErr == nil || os.IsNotExist(rmErr) {
				continue
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for migration lock %s", lockPath)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func allMigrations() []Migration {
	return []Migration{
		{
			Version: "20240001000001",
			Name:    "CreateUsers",
			SQL: []string{
				`CREATE TABLE users (
					id VARCHAR(36) PRIMARY KEY,
					email VARCHAR(254) NOT NULL,
					password_hash VARCHAR(255) NOT NULL,
					name VARCHAR(255) NOT NULL,
					display_name VARCHAR(120) NULL,
					slug VARCHAR(120) NULL,
					bio TEXT NULL,
					avatar_media_id VARCHAR(36) NULL,
					website_url VARCHAR(500) NULL,
					social_links TEXT NULL,
					role VARCHAR(20) NOT NULL DEFAULT 'contributor',
					avatar_path VARCHAR(1000) NULL,
					two_factor_secret VARCHAR(255) NULL,
					two_factor_enabled INTEGER NOT NULL DEFAULT 0,
					login_attempts INTEGER NOT NULL DEFAULT 0,
					locked_until DATETIME NULL,
					last_login_at DATETIME NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME NOT NULL
				)`,
				`CREATE UNIQUE INDEX ux_users_email ON users (email)`,
				`CREATE UNIQUE INDEX ux_users_slug ON users (slug)`,
				`CREATE TABLE sessions (
					id VARCHAR(36) PRIMARY KEY,
					user_id VARCHAR(36) NOT NULL,
					token_hash VARCHAR(255) NOT NULL,
					ip_address VARCHAR(45) NULL,
					user_agent VARCHAR(500) NULL,
					two_factor_verified INTEGER NOT NULL DEFAULT 0,
					expires_at DATETIME NOT NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
				)`,
				`CREATE INDEX ix_sessions_token_hash ON sessions (token_hash)`,
				`CREATE TABLE password_resets (
					id VARCHAR(36) PRIMARY KEY,
					user_id VARCHAR(36) NOT NULL,
					token_hash VARCHAR(255) NOT NULL,
					expires_at DATETIME NOT NULL,
					used_at DATETIME NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
				)`,
				`CREATE TABLE api_keys (
					id VARCHAR(36) PRIMARY KEY,
					user_id VARCHAR(36) NOT NULL,
					name VARCHAR(255) NOT NULL,
					key_hash VARCHAR(255) NOT NULL,
					key_prefix VARCHAR(8) NOT NULL,
					permissions TEXT NULL,
					expires_at DATETIME NULL,
					last_used_at DATETIME NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
				)`,
				`CREATE INDEX ix_api_keys_key_prefix ON api_keys (key_prefix)`,
			},
		},
		{
			Version: "20240001000002",
			Name:    "CreatePosts",
			SQL: []string{
				`CREATE TABLE posts (
					id VARCHAR(36) PRIMARY KEY,
					slug VARCHAR(500) NOT NULL,
					title VARCHAR(500) NOT NULL,
					body TEXT NULL,
					body_markdown TEXT NULL,
					excerpt TEXT NULL,
					post_type VARCHAR(20) NOT NULL DEFAULT 'post',
					status VARCHAR(20) NOT NULL DEFAULT 'draft',
					author_id VARCHAR(36) NULL,
					parent_id VARCHAR(36) NULL,
					template VARCHAR(255) NULL,
					layout VARCHAR(100) NULL,
					locale VARCHAR(10) NOT NULL DEFAULT 'en',
					translation_group_id VARCHAR(36) NULL,
					published_at DATETIME NULL,
					scheduled_at DATETIME NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME NOT NULL,
					FOREIGN KEY (author_id) REFERENCES users(id) ON DELETE SET NULL,
					FOREIGN KEY (parent_id) REFERENCES posts(id) ON DELETE SET NULL
				)`,
				`CREATE INDEX ix_posts_slug ON posts (slug)`,
				`CREATE INDEX ix_posts_translation_group ON posts (translation_group_id)`,
				`CREATE INDEX ix_posts_type_status_pub ON posts (post_type, status, published_at)`,
				`CREATE TABLE post_revisions (
					id VARCHAR(36) PRIMARY KEY,
					post_id VARCHAR(36) NOT NULL,
					title VARCHAR(500) NOT NULL,
					body TEXT NULL,
					body_markdown TEXT NULL,
					author_id VARCHAR(36) NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					FOREIGN KEY (post_id) REFERENCES posts(id) ON DELETE CASCADE,
					FOREIGN KEY (author_id) REFERENCES users(id) ON DELETE SET NULL
				)`,
			},
		},
		{
			Version: "20240001000003",
			Name:    "CreateCategoriesTags",
			SQL: []string{
				`CREATE TABLE categories (
					id VARCHAR(36) PRIMARY KEY,
					slug VARCHAR(255) NOT NULL,
					name VARCHAR(255) NOT NULL,
					description TEXT NULL,
					parent_id VARCHAR(36) NULL,
					locale VARCHAR(10) NOT NULL DEFAULT 'en',
					sort_order INTEGER NOT NULL DEFAULT 0,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					FOREIGN KEY (parent_id) REFERENCES categories(id) ON DELETE SET NULL
				)`,
				`CREATE UNIQUE INDEX ux_categories_slug_locale ON categories (slug, locale)`,
				`CREATE TABLE tags (
					id VARCHAR(36) PRIMARY KEY,
					slug VARCHAR(255) NOT NULL,
					name VARCHAR(255) NOT NULL,
					locale VARCHAR(10) NOT NULL DEFAULT 'en',
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
				)`,
				`CREATE UNIQUE INDEX ux_tags_slug_locale ON tags (slug, locale)`,
				`CREATE TABLE post_categories (
					post_id VARCHAR(36) NOT NULL,
					category_id VARCHAR(36) NOT NULL,
					PRIMARY KEY (post_id, category_id),
					FOREIGN KEY (post_id) REFERENCES posts(id) ON DELETE CASCADE,
					FOREIGN KEY (category_id) REFERENCES categories(id) ON DELETE CASCADE
				)`,
				`CREATE TABLE post_tags (
					post_id VARCHAR(36) NOT NULL,
					tag_id VARCHAR(36) NOT NULL,
					PRIMARY KEY (post_id, tag_id),
					FOREIGN KEY (post_id) REFERENCES posts(id) ON DELETE CASCADE,
					FOREIGN KEY (tag_id) REFERENCES tags(id) ON DELETE CASCADE
				)`,
			},
		},
		{
			Version: "20240001000004",
			Name:    "CreateMedia",
			SQL: []string{
				`CREATE TABLE media (
					id VARCHAR(36) PRIMARY KEY,
					path VARCHAR(1000) NOT NULL,
					original_filename VARCHAR(500) NOT NULL,
					mime_type VARCHAR(127) NOT NULL,
					file_size INTEGER NOT NULL,
					width INTEGER NULL,
					height INTEGER NULL,
					alt_text VARCHAR(500) NULL,
					caption TEXT NULL,
					focal_point_x REAL NULL,
					focal_point_y REAL NULL,
					folder VARCHAR(500) NOT NULL DEFAULT '/',
					thumbnails TEXT NULL,
					uploaded_by VARCHAR(36) NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					FOREIGN KEY (uploaded_by) REFERENCES users(id) ON DELETE SET NULL
				)`,
				`CREATE INDEX ix_media_folder ON media (folder)`,
				`CREATE INDEX ix_media_mime_type ON media (mime_type)`,
			},
		},
		{
			Version: "20240001000005",
			Name:    "CreateMenus",
			SQL: []string{
				`CREATE TABLE menus (
					id VARCHAR(36) PRIMARY KEY,
					name VARCHAR(255) NOT NULL,
					location VARCHAR(100) NOT NULL,
					locale VARCHAR(10) NOT NULL DEFAULT 'en',
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME NOT NULL
				)`,
				`CREATE UNIQUE INDEX ux_menus_location_locale ON menus (location, locale)`,
				`CREATE TABLE menu_items (
					id VARCHAR(36) PRIMARY KEY,
					menu_id VARCHAR(36) NOT NULL,
					parent_id VARCHAR(36) NULL,
					label VARCHAR(255) NOT NULL,
					url VARCHAR(2000) NULL,
					target_type VARCHAR(20) NULL,
					target_id VARCHAR(36) NULL,
					css_class VARCHAR(255) NULL,
					icon VARCHAR(100) NULL,
					sort_order INTEGER NOT NULL DEFAULT 0,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					FOREIGN KEY (menu_id) REFERENCES menus(id) ON DELETE CASCADE,
					FOREIGN KEY (parent_id) REFERENCES menu_items(id) ON DELETE CASCADE
				)`,
				`CREATE INDEX ix_menu_items_menu_sort ON menu_items (menu_id, sort_order)`,
			},
		},
		{
			Version: "20240001000006",
			Name:    "CreateSiteOptions",
			SQL: []string{
				`CREATE TABLE site_options (
					key_name VARCHAR(255) PRIMARY KEY,
					value TEXT NULL,
					group_name VARCHAR(100) NULL,
					updated_at DATETIME NOT NULL
				)`,
				`CREATE INDEX ix_site_options_group ON site_options (group_name)`,
			},
		},
		{
			Version: "20240001000007",
			Name:    "CreateSeoMeta",
			SQL: []string{
				`CREATE TABLE seo_meta (
					id VARCHAR(36) PRIMARY KEY,
					target_type VARCHAR(50) NOT NULL,
					target_id VARCHAR(36) NULL,
					seo_title VARCHAR(500) NULL,
					meta_description TEXT NULL,
					canonical_url VARCHAR(2000) NULL,
					robots VARCHAR(100) NULL,
					og_title VARCHAR(500) NULL,
					og_description TEXT NULL,
					og_image_id VARCHAR(36) NULL,
					twitter_card VARCHAR(50) NULL,
					focus_keyword VARCHAR(255) NULL,
					schema_type VARCHAR(100) NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME NOT NULL,
					FOREIGN KEY (og_image_id) REFERENCES media(id) ON DELETE SET NULL
				)`,
				`CREATE UNIQUE INDEX ux_seo_meta_target ON seo_meta (target_type, target_id)`,
			},
		},
		{
			Version: "20240001000008",
			Name:    "CreateSlotPlacements",
			SQL: []string{
				`CREATE TABLE slot_placements (
					id VARCHAR(36) PRIMARY KEY,
					slot_name VARCHAR(100) NOT NULL,
					component_type VARCHAR(100) NOT NULL,
					params TEXT NULL,
					sort_order INTEGER NOT NULL DEFAULT 0,
					conditions TEXT NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
				)`,
				`CREATE INDEX ix_slot_placements_name_sort ON slot_placements (slot_name, sort_order)`,
			},
		},
		{
			Version: "20240001000010",
			Name:    "CreateChangeLog",
			SQL: []string{
				`CREATE TABLE change_log (
					id VARCHAR(36) PRIMARY KEY,
					target_type VARCHAR(100) NOT NULL,
					target_id VARCHAR(36) NOT NULL,
					action VARCHAR(50) NOT NULL,
					changes TEXT NULL,
					user_id VARCHAR(36) NULL,
					user_name VARCHAR(255) NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
				)`,
				`CREATE INDEX ix_change_log_target ON change_log (target_type, target_id)`,
				`CREATE INDEX ix_change_log_user ON change_log (user_id)`,
				`CREATE INDEX ix_change_log_created ON change_log (created_at)`,
			},
		},
		{
			Version: "20240001000011",
			Name:    "CreateSnapshots",
			SQL: []string{
				`CREATE TABLE snapshots (
					id VARCHAR(36) PRIMARY KEY,
					type VARCHAR(100) NOT NULL,
					data TEXT NOT NULL,
					label VARCHAR(255) NULL,
					auto_generated INTEGER NOT NULL DEFAULT 0,
					user_id VARCHAR(36) NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
				)`,
				`CREATE INDEX ix_snapshots_type ON snapshots (type)`,
				`CREATE INDEX ix_snapshots_created ON snapshots (created_at)`,
			},
		},
		{
			Version: "20240001000012",
			Name:    "CreateBackups",
			SQL: []string{
				`CREATE TABLE backups (
					id VARCHAR(36) PRIMARY KEY,
					filename VARCHAR(255) NOT NULL,
					size_bytes INTEGER NOT NULL DEFAULT 0,
					kind VARCHAR(20) NOT NULL DEFAULT 'full',
					note VARCHAR(500) NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
				)`,
				`CREATE INDEX ix_backups_created ON backups (created_at)`,
			},
		},
		{
			Version: "20240001000013",
			Name:    "CreateExternalSources",
			SQL: []string{
				`CREATE TABLE external_sources (
					id VARCHAR(36) PRIMARY KEY,
					slug VARCHAR(120) NOT NULL,
					name VARCHAR(255) NOT NULL,
					provider VARCHAR(50) NOT NULL DEFAULT 'contentful',
					status VARCHAR(20) NOT NULL DEFAULT 'active',
					config TEXT NULL,
					field_mapping TEXT NULL,
					detail_template TEXT NULL,
					cache_ttl_seconds INTEGER NOT NULL DEFAULT 600,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME NOT NULL
				)`,
				`CREATE UNIQUE INDEX ux_external_sources_slug ON external_sources (slug)`,
				`CREATE INDEX ix_external_sources_status_slug ON external_sources (status, slug)`,
				`CREATE TABLE external_source_credentials (
					source_id VARCHAR(36) PRIMARY KEY,
					payload TEXT NOT NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME NOT NULL,
					FOREIGN KEY (source_id) REFERENCES external_sources(id) ON DELETE CASCADE
				)`,
			},
		},
		{
			Version: "20240001000014",
			Name:    "CreateLocales",
			SQL: []string{
				`CREATE TABLE locales (
					code VARCHAR(10) PRIMARY KEY,
					name VARCHAR(100) NOT NULL,
					is_default INTEGER NOT NULL DEFAULT 0,
					is_active INTEGER NOT NULL DEFAULT 1,
					sort_order INTEGER NOT NULL DEFAULT 0,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
				)`,
			},
		},
		{
			Version: "20240001000015",
			Name:    "AddExternalSourceDescription",
			SQL: []string{
				`ALTER TABLE external_sources ADD COLUMN description TEXT NULL`,
			},
		},
		{
			Version: "20240001000016",
			Name:    "CreateJobs",
			SQL: []string{
				`CREATE TABLE jobs (
					id VARCHAR(36) PRIMARY KEY,
					queue VARCHAR(50) NOT NULL DEFAULT 'default',
					handler VARCHAR(100) NOT NULL,
					payload TEXT NULL,
					status VARCHAR(16) NOT NULL DEFAULT 'pending',
					batch_id VARCHAR(36) NULL,
					attempts INTEGER NOT NULL DEFAULT 0,
					run_after DATETIME NULL,
					lease_until DATETIME NULL,
					worker_id VARCHAR(64) NULL,
					last_error TEXT NULL,
					created_at DATETIME NOT NULL,
					updated_at DATETIME NOT NULL
				)`,
				`CREATE INDEX ix_jobs_queue_status_run ON jobs (queue, status, run_after)`,
				`CREATE INDEX ix_jobs_batch_status ON jobs (batch_id, status)`,
			},
		},
		{
			Version: "20240001000017",
			Name:    "CreateImports",
			SQL: []string{
				`CREATE TABLE imports (
					id VARCHAR(36) PRIMARY KEY,
					importer VARCHAR(50) NOT NULL,
					source_name VARCHAR(255) NULL,
					source_file VARCHAR(1000) NULL,
					status VARCHAR(16) NOT NULL DEFAULT 'ready',
					processed INTEGER NOT NULL DEFAULT 0,
					lease_until DATETIME NULL,
					options TEXT NULL,
					summary TEXT NULL,
					created_by VARCHAR(36) NULL,
					created_at DATETIME NOT NULL,
					updated_at DATETIME NOT NULL
				)`,
				`CREATE INDEX ix_imports_status ON imports (status)`,
				`ALTER TABLE posts ADD COLUMN external_source VARCHAR(50) NULL`,
				`ALTER TABLE posts ADD COLUMN external_id VARCHAR(255) NULL`,
				`ALTER TABLE posts ADD COLUMN external_parent_id VARCHAR(255) NULL`,
				`ALTER TABLE posts ADD COLUMN import_batch_id VARCHAR(36) NULL`,
				`CREATE UNIQUE INDEX ux_posts_external ON posts (external_source, external_id)`,
				`CREATE INDEX ix_posts_import_batch ON posts (import_batch_id)`,
			},
		},
		{
			Version: "20240001000018",
			Name:    "AddMediaImportColumns",
			SQL: []string{
				`ALTER TABLE media ADD COLUMN source_url VARCHAR(2000) NULL`,
				`ALTER TABLE media ADD COLUMN source_hash VARCHAR(64) NULL`,
				`ALTER TABLE media ADD COLUMN status VARCHAR(16) NOT NULL DEFAULT 'ready'`,
				`ALTER TABLE media ADD COLUMN import_batch_id VARCHAR(36) NULL`,
				`CREATE UNIQUE INDEX ux_media_source_hash ON media (source_hash)`,
				`CREATE INDEX ix_media_import_batch ON media (import_batch_id)`,
			},
		},
		{
			Version: "20240001000019",
			Name:    "AddPostExternalUrl",
			SQL: []string{
				`ALTER TABLE posts ADD COLUMN external_url VARCHAR(2000) NULL`,
			},
		},
		{
			Version: "20240001000020",
			Name:    "AddImportFeaturedImages",
			SQL: []string{
				`ALTER TABLE posts ADD COLUMN external_featured_id VARCHAR(255) NULL`,
				`ALTER TABLE media ADD COLUMN external_source VARCHAR(50) NULL`,
				`ALTER TABLE media ADD COLUMN external_id VARCHAR(255) NULL`,
				`CREATE UNIQUE INDEX ux_media_external ON media (external_source, external_id)`,
			},
		},
		{
			Version: "20240001000021",
			Name:    "DecodeTermSlugs",
			Fn:      decodeTermSlugs,
		},
		{
			Version: "20240001000022",
			Name:    "AddExternalSourceExposePages",
			SQL: []string{
				`ALTER TABLE external_sources ADD COLUMN expose_pages INTEGER NOT NULL DEFAULT 1`,
			},
		},
		{
			Version: "20240001000023",
			Name:    "MigrateLegacyAfterPostSlot",
			Fn:      migrateLegacyAfterPostSlot,
		},
		{
			Version: "20240001000024",
			Name:    "AddPerformanceIndexes",
			SQL: []string{
				`CREATE INDEX ix_post_categories_category_post ON post_categories (category_id, post_id)`,
				`CREATE INDEX ix_post_tags_tag_post ON post_tags (tag_id, post_id)`,
				`CREATE INDEX ix_posts_type_slug ON posts (post_type, slug)`,
				`CREATE INDEX ix_posts_author_type_status ON posts (author_id, post_type, status)`,
				`CREATE INDEX ix_posts_parent ON posts (parent_id)`,
				`CREATE INDEX ix_posts_status_scheduled ON posts (status, scheduled_at)`,
				`CREATE INDEX ix_post_revisions_post_created ON post_revisions (post_id, created_at)`,
				`CREATE INDEX ix_sessions_expires ON sessions (expires_at)`,
				`CREATE INDEX ix_sessions_user ON sessions (user_id)`,
				`CREATE INDEX ix_media_uploaded_created ON media (uploaded_by, created_at)`,
			},
		},
		{
			Version: "20240001000025",
			Name:    "CreateEmbeds",
			SQL: []string{
				`CREATE TABLE embeds (
					id VARCHAR(36) PRIMARY KEY,
					name VARCHAR(255) NOT NULL,
					slug VARCHAR(120) NOT NULL,
					template VARCHAR(120) NOT NULL,
					source_type VARCHAR(50) NOT NULL DEFAULT 'posts',
					source_config TEXT NULL,
					style_config TEXT NULL,
					custom_css TEXT NULL,
					inherit_theme_css INTEGER NOT NULL DEFAULT 1,
					allowed_origins TEXT NULL,
					cache_ttl_seconds INTEGER NOT NULL DEFAULT 3600,
					status VARCHAR(20) NOT NULL DEFAULT 'active',
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME NOT NULL
				)`,
				`CREATE UNIQUE INDEX ux_embeds_slug ON embeds (slug)`,
				`CREATE INDEX ix_embeds_status_slug ON embeds (status, slug)`,
			},
		},
		{
			Version: "20240001000026",
			Name:    "ExternalSourcesV2",
			SQL: []string{
				`ALTER TABLE external_sources ADD COLUMN mount_path VARCHAR(255) NOT NULL DEFAULT ''`,
				`ALTER TABLE external_sources ADD COLUMN include_in_sitemap INTEGER NOT NULL DEFAULT 1`,
				`ALTER TABLE external_sources ADD COLUMN refresh_interval_minutes INTEGER NOT NULL DEFAULT 0`,
				`ALTER TABLE external_sources ADD COLUMN last_refreshed_at VARCHAR(64) NULL`,
				`ALTER TABLE external_sources ADD COLUMN revalidate_secret VARCHAR(255) NOT NULL DEFAULT ''`,
				`CREATE INDEX ix_external_sources_mount_path ON external_sources (mount_path)`,
			},
		},
		{
			Version: "20240001000027",
			Name:    "AddPostSortOrder",
			SQL: []string{
				`ALTER TABLE posts ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0`,
				`CREATE INDEX ix_posts_parent_sort ON posts (parent_id, sort_order)`,
			},
		},
		{
			Version: "20240001000028",
			Name:    "CreatePluginKV",
			SQL: []string{
				`CREATE TABLE plugin_kv (
					plugin_slug VARCHAR(64) NOT NULL,
					k VARCHAR(255) NOT NULL,
					v TEXT NOT NULL,
					updated_at DATETIME NOT NULL,
					PRIMARY KEY (plugin_slug, k)
				)`,
			},
		},
		{
			Version: "20240001000029",
			Name:    "MigrateLegacyPluginTablesToKV",
			Fn:      migrateLegacyPluginTablesToKV,
		},
		{
			Version: "20240001000030",
			Name:    "CreateReaderScopesAndPostGateMetadata",
			SQL: []string{
				`CREATE TABLE reader_scopes (
					id VARCHAR(36) PRIMARY KEY,
					name VARCHAR(255) NOT NULL,
					scope VARCHAR(160) NOT NULL,
					unlock_type VARCHAR(32) NOT NULL DEFAULT 'passcode',
					passcode_hash VARCHAR(255) NOT NULL DEFAULT '',
					passcode_ver VARCHAR(32) NOT NULL DEFAULT '',
					form_slug VARCHAR(120) NOT NULL DEFAULT '',
					cta_label VARCHAR(255) NOT NULL DEFAULT '',
					cta_url VARCHAR(1024) NOT NULL DEFAULT '',
					ttl_seconds INTEGER NOT NULL DEFAULT 2592000,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME NOT NULL
				)`,
				`CREATE UNIQUE INDEX ux_reader_scopes_scope ON reader_scopes (scope)`,
				`ALTER TABLE posts ADD COLUMN has_reader_gate INTEGER NOT NULL DEFAULT 0`,
				`ALTER TABLE posts ADD COLUMN public_text TEXT NULL`,
			},
		},
		{
			Version: "20240001000031",
			Name:    "AddServiceAccountsAndAPIKeyMetadata",
			SQL: []string{
				`ALTER TABLE users ADD COLUMN kind VARCHAR(20) NOT NULL DEFAULT 'human'`,
				`ALTER TABLE api_keys ADD COLUMN purpose VARCHAR(255) NULL`,
				`ALTER TABLE api_keys ADD COLUMN created_by VARCHAR(255) NULL`,
			},
		},
		{
			Version: "20240001000032",
			Name:    "AddPostVersion",
			SQL: []string{
				`ALTER TABLE posts ADD COLUMN version INTEGER NOT NULL DEFAULT 1`,
			},
		},
		{
			Version: "20240001000033",
			Name:    "AddUserAdminLocale",
			Fn:      migrateUserAdminLocale,
		},
		{
			Version: "20240001000034",
			Name:    "NormalizePublicLocales",
			Fn:      migratePublicLocales,
		},
		{
			Version: "20240001000035",
			Name:    "AddMediaTags",
			SQL: []string{
				`CREATE TABLE IF NOT EXISTS media_tags (
					media_id VARCHAR(36) NOT NULL,
					tag VARCHAR(100) NOT NULL,
					source VARCHAR(20) NOT NULL DEFAULT 'manual',
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					PRIMARY KEY (media_id, tag),
					FOREIGN KEY (media_id) REFERENCES media(id) ON DELETE CASCADE
				)`,
			},
			Fn: func(d *DB) error {
				return ensureNamedIndex(d, "media_tags", "ix_media_tags_tag", `CREATE INDEX ix_media_tags_tag ON media_tags (tag)`)
			},
		},
		{
			Version: "20240001000036",
			Name:    "AddExternalSourceSearchable",
			SQL: []string{
				`ALTER TABLE external_sources ADD COLUMN searchable INTEGER NOT NULL DEFAULT 0`,
				// Only migrate providers known to be cache-only collection providers.
				// Plugin/query providers stay opt-in (conservative default 0).
				`UPDATE external_sources SET searchable = 1 WHERE COALESCE(mount_path, '') <> '' AND provider IN ('rss', 'generic_json', 'github_docs')`,
			},
		},
		{
			Version: "20240001000037",
			Name:    "AddPasswordResetsTokenHashIndex",
			Fn: func(d *DB) error {
				return ensureNamedIndex(d, "password_resets", "ix_password_resets_token_hash", `CREATE INDEX ix_password_resets_token_hash ON password_resets (token_hash)`)
			},
		},
		{
			Version: "20240001000038",
			Name:    "AddStatelessPackagesAndMediaStorage",
			SQL: []string{
				`CREATE TABLE IF NOT EXISTS package_releases (
					id VARCHAR(36) PRIMARY KEY,
					kind VARCHAR(20) NOT NULL,
					slug VARCHAR(120) NOT NULL,
					version VARCHAR(64) NOT NULL DEFAULT '',
					content_hash VARCHAR(64) NOT NULL,
					source_sha256 VARCHAR(64) NOT NULL,
					runtime_format_version INTEGER NOT NULL DEFAULT 1,
					runtime_manifest_json MEDIUMTEXT NOT NULL,
					runtime_zip BLOB NOT NULL,
					source_key VARCHAR(1024) NOT NULL DEFAULT '',
					assets_prefix VARCHAR(1024) NOT NULL DEFAULT '',
					status VARCHAR(32) NOT NULL DEFAULT 'inactive',
					created_by VARCHAR(36) NULL,
					created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME NOT NULL
				)`,
			},
			Fn: migrateStatelessPackagesAndMediaStorage,
		},
		{
			Version: "20240001000039",
			Name:    "DropUnusedSnapshotsTable",
			SQL: []string{
				`DROP TABLE IF EXISTS snapshots`,
			},
		},
	}
}

func migrateStatelessPackagesAndMediaStorage(d *DB) error {
	cols, err := listTableColumns(d, "media")
	if err != nil {
		return fmt.Errorf("inspect media columns: %w", err)
	}
	if !cols["storage_driver"] {
		if _, err := d.Exec(`ALTER TABLE media ADD COLUMN storage_driver VARCHAR(32) NOT NULL DEFAULT 'local'`); err != nil {
			return err
		}
	}
	if !cols["storage_key"] {
		if _, err := d.Exec(`ALTER TABLE media ADD COLUMN storage_key VARCHAR(1024) NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if err := ensureNamedIndex(d, "package_releases", "ix_package_releases_kind_slug_status", `CREATE INDEX ix_package_releases_kind_slug_status ON package_releases (kind, slug, status)`); err != nil {
		return err
	}
	return ensureNamedIndex(d, "package_releases", "ux_package_releases_kind_slug_hash", `CREATE UNIQUE INDEX ux_package_releases_kind_slug_hash ON package_releases (kind, slug, content_hash)`)
}

// listTableColumns inspects existing columns using driver-native metadata queries with stable result shapes
// (avoiding PostgreSQL "cached plan must not change result type" errors from repeated SELECT * queries).
func listTableColumns(d *DB, table string) (map[string]bool, error) {
	cols := make(map[string]bool)
	if d.Driver == "postgres" || d.Driver == "mysql" {
		query := `SELECT column_name FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ?`
		if d.Driver == "postgres" {
			query = `SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ?`
		}
		rows, err := d.Query(query, table)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			if scanErr := rows.Scan(&name); scanErr != nil {
				return nil, errors.Join(scanErr, rows.Close())
			}
			cols[strings.ToLower(name)] = true
		}
		return cols, errors.Join(rows.Err(), rows.Close())
	}
	rows, err := d.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); scanErr != nil {
			return nil, errors.Join(scanErr, rows.Close())
		}
		cols[strings.ToLower(name)] = true
	}
	return cols, errors.Join(rows.Err(), rows.Close())
}

func migrateUserAdminLocale(d *DB) error {
	rows, err := d.Query(`SELECT * FROM users WHERE 1 = 0`)
	if err != nil {
		return err
	}
	columns, colsErr := rows.Columns()
	closeErr := rows.Close()
	if err := errors.Join(colsErr, closeErr); err != nil {
		return err
	}
	if slices.Contains(columns, "admin_locale") {
		return nil
	}
	_, err = d.Exec(`ALTER TABLE users ADD COLUMN admin_locale VARCHAR(63) NOT NULL DEFAULT ''`)
	return err
}

func migrateLegacyAfterPostSlot(d *DB) error {
	rows, err := d.Query(`SELECT id, component_type FROM slot_placements WHERE slot_name = 'after_post'`)
	if err != nil {
		return fmt.Errorf("query legacy after_post slots: %w", err)
	}
	type legacyRow struct{ id, comp string }
	var legacy []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(&r.id, &r.comp); err != nil {
			return errors.Join(fmt.Errorf("scan legacy after_post slot: %w", err), rows.Close())
		}
		legacy = append(legacy, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("read legacy after_post slots: %w", err)
	}
	if len(legacy) == 0 {
		return nil
	}

	existing := map[string]bool{}
	erows, err := d.Query(`SELECT component_type FROM slot_placements WHERE slot_name = 'after_content'`)
	if err != nil {
		return fmt.Errorf("query after_content slots: %w", err)
	}
	for erows.Next() {
		var comp string
		if err := erows.Scan(&comp); err != nil {
			return errors.Join(fmt.Errorf("scan after_content slot: %w", err), erows.Close())
		}
		existing[comp] = true
	}
	if err := errors.Join(erows.Err(), erows.Close()); err != nil {
		return fmt.Errorf("read after_content slots: %w", err)
	}

	for _, it := range legacy {
		if existing[it.comp] {
			if _, err := d.Exec(`DELETE FROM slot_placements WHERE id = ?`, it.id); err != nil {
				return fmt.Errorf("delete duplicate legacy slot %s: %w", it.id, err)
			}
		} else {
			if _, err := d.Exec(`UPDATE slot_placements SET slot_name = 'after_content' WHERE id = ?`, it.id); err != nil {
				return fmt.Errorf("migrate legacy slot %s: %w", it.id, err)
			}
			existing[it.comp] = true
		}
	}
	return nil
}

func decodeTermSlugs(d *DB) error {
	for _, table := range []string{"categories", "tags"} {
		rows, err := d.Query("SELECT id, slug, locale FROM " + table)
		if err != nil {
			return fmt.Errorf("query %s slugs: %w", table, err)
		}
		type row struct{ id, slug, locale string }
		var items []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.slug, &r.locale); err != nil {
				return errors.Join(fmt.Errorf("scan %s slug: %w", table, err), rows.Close())
			}
			items = append(items, r)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("read %s slugs: %w", table, err)
		}

		for _, it := range items {
			decoded, err := url.PathUnescape(it.slug)
			if err != nil || decoded == it.slug || decoded == "" || strings.ContainsAny(decoded, "/\x00") {
				continue
			}
			var exists int
			qErr := d.QueryRow("SELECT 1 FROM "+table+" WHERE slug = ? AND locale = ? LIMIT 1", decoded, it.locale).Scan(&exists)
			if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("check %s slug collision: %w", table, qErr)
			}
			if qErr == nil && exists == 1 {
				continue
			}
			if _, err := d.Exec("UPDATE "+table+" SET slug = ? WHERE id = ?", decoded, it.id); err != nil {
				return fmt.Errorf("update %s slug %s: %w", table, it.id, err)
			}
		}
	}
	return nil
}

// migrateLegacyPluginTablesToKV performs a one-time, non-destructive copy of legacy
// raw-SQL plugin tables (plugin_redirect_rules, plugin_form_forms, plugin_form_submissions)
// into the isolated plugin_kv table. Missing legacy tables are skipped silently.
func migrateLegacyPluginTablesToKV(d *DB) error {
	now := core.NowUTC()

	// 1. Legacy redirect plugin rules -> plugin_slug="redirect", key="rule:<id>"
	redirectRows, err := readLegacyTableRows(d, "plugin_redirect_rules")
	if err != nil {
		return fmt.Errorf("read legacy plugin_redirect_rules: %w", err)
	}
	for _, r := range redirectRows {
		id := strings.TrimSpace(r["id"])
		if id == "" {
			id = core.NewID()
		}
		statusCode := parseLegacyInt(r["status_code"], 301)
		if statusCode < 300 || statusCode > 399 {
			statusCode = 301
		}
		isRegex := parseLegacyInt(r["is_regex"], 0) != 0 || strings.EqualFold(r["is_regex"], "true")
		hits := parseLegacyInt(r["hits"], 0)
		createdAt := strings.TrimSpace(r["created_at"])
		if createdAt == "" {
			createdAt = now
		}
		payload := map[string]any{
			"id":          id,
			"source_path": r["source_path"],
			"target_url":  r["target_url"],
			"status_code": statusCode,
			"is_regex":    isRegex,
			"hits":        hits,
			"created_at":  createdAt,
		}
		if err := insertPluginKVIfMissing(d, "redirect", "rule:"+id, payload, now); err != nil {
			return err
		}
	}

	// 2. Legacy form plugin definitions -> plugin_slug="form", key="form:<slug>"
	formRows, err := readLegacyTableRows(d, "plugin_form_forms")
	if err != nil {
		return fmt.Errorf("read legacy plugin_form_forms: %w", err)
	}
	for _, r := range formRows {
		slug := strings.TrimSpace(r["slug"])
		if slug == "" {
			continue
		}
		id := strings.TrimSpace(r["id"])
		if id == "" {
			id = core.NewID()
		}
		createdAt := strings.TrimSpace(r["created_at"])
		if createdAt == "" {
			createdAt = now
		}
		webhookMode := strings.TrimSpace(r["webhook_mode"])
		if webhookMode == "" {
			webhookMode = "sync"
		}
		payload := map[string]any{
			"id":              id,
			"slug":            slug,
			"title":           r["title"],
			"fields_json":     r["fields_json"],
			"success_message": r["success_message"],
			"redirect_url":    r["redirect_url"],
			"notify_email":    r["notify_email"],
			"webhook_url":     r["webhook_url"],
			"webhook_mode":    webhookMode,
			"created_at":      createdAt,
		}
		if err := insertPluginKVIfMissing(d, "form", "form:"+slug, payload, now); err != nil {
			return err
		}
	}

	// 3. Legacy form plugin submissions -> plugin_slug="form", key="sub:<created_at>:<id>"
	submissionRows, err := readLegacyTableRows(d, "plugin_form_submissions")
	if err != nil {
		return fmt.Errorf("read legacy plugin_form_submissions: %w", err)
	}
	for _, r := range submissionRows {
		id := strings.TrimSpace(r["id"])
		if id == "" {
			id = core.NewID()
		}
		createdAt := strings.TrimSpace(r["created_at"])
		if createdAt == "" {
			createdAt = "0000-00-00T00:00:00Z"
		}
		payload := map[string]any{
			"id":             id,
			"form_slug":      r["form_slug"],
			"payload_json":   r["payload_json"],
			"ip":             r["ip"],
			"mail_status":    r["mail_status"],
			"webhook_status": r["webhook_status"],
			"created_at":     createdAt,
		}
		if err := insertPluginKVIfMissing(d, "form", "sub:"+createdAt+":"+id, payload, now); err != nil {
			return err
		}
	}

	return nil
}

func legacyTableExists(d *DB, table string) (bool, error) {
	var query string
	switch d.Driver {
	case "postgres":
		query = `SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ? LIMIT 1`
	case "mysql":
		query = `SELECT 1 FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ? LIMIT 1`
	default:
		query = `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ? LIMIT 1`
	}
	var exists int
	err := d.QueryRow(query, table).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func readLegacyTableRows(d *DB, table string) ([]map[string]string, error) {
	exists, err := legacyTableExists(d, table)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}

	rows, err := d.Query("SELECT * FROM " + table)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Debug("close legacy table rows failed", "table", table, "err", closeErr)
		}
	}()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, nil
	}
	var out []map[string]string
	for rows.Next() {
		raw := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		rec := make(map[string]string, len(cols))
		for i, c := range cols {
			rec[strings.ToLower(c)] = legacyValToString(raw[i])
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func legacyValToString(v any) string {
	switch tv := v.(type) {
	case nil:
		return ""
	case []byte:
		return string(tv)
	case string:
		return tv
	case time.Time:
		return tv.UTC().Format(time.RFC3339)
	default:
		return fmt.Sprint(tv)
	}
}

func parseLegacyInt(raw string, def int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

func insertPluginKVIfMissing(d *DB, slug, key string, val any, updatedAt string) error {
	if len(key) == 0 || len(key) > 255 {
		return nil
	}
	var exists int
	err := d.QueryRow(`SELECT 1 FROM plugin_kv WHERE plugin_slug = ? AND k = ? LIMIT 1`, slug, key).Scan(&exists)
	if err == nil && exists == 1 {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	encoded, err := json.Marshal(val)
	if err != nil {
		return err
	}
	_, err = d.Exec(
		`INSERT INTO plugin_kv (plugin_slug, k, v, updated_at) VALUES (?, ?, ?, ?)`,
		slug, key, string(encoded), updatedAt,
	)
	return err
}
