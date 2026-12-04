package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/typedock/typedock/internal/core"
)

// DB wraps *sql.DB along with driver metadata and dialect-aware query rebinding.
type DB struct {
	*sql.DB
	Driver string
}

// Rebind converts standard `?` SQL placeholders into dialect-specific placeholders
// (e.g. `$1, $2, ...` for PostgreSQL) while skipping quoted string literals.
func (d *DB) Rebind(query string) string {
	return RebindForDriver(d.Driver, query)
}

// RebindForDriver rewrites `?` placeholders according to the target driver dialect.
func RebindForDriver(driver, query string) string {
	if driver != "postgres" {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	argIdx := 1
	inSingle := false
	inDouble := false

	for i := 0; i < len(query); i++ {
		ch := query[i]
		if ch == '\'' && !inDouble {
			b.WriteByte(ch)
			if inSingle && i+1 < len(query) && query[i+1] == '\'' {
				b.WriteByte(query[i+1])
				i++
				continue
			}
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			b.WriteByte(ch)
			continue
		}
		if ch == '?' && !inSingle && !inDouble {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(argIdx))
			argIdx++
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// TranslateDDL adjusts SQLite-oriented migration DDL for PostgreSQL or MySQL.
func TranslateDDL(driver, stmt string) string {
	switch driver {
	case "postgres":
		out := strings.ReplaceAll(stmt, "DATETIME", "TIMESTAMP")
		out = strings.ReplaceAll(out, "INTEGER PRIMARY KEY AUTOINCREMENT", "SERIAL PRIMARY KEY")
		return out
	case "mysql":
		out := strings.ReplaceAll(stmt, "TEXT PRIMARY KEY", "VARCHAR(255) PRIMARY KEY")
		trimmed := strings.TrimSpace(out)
		if strings.HasPrefix(strings.ToUpper(trimmed), "CREATE TABLE") && !strings.Contains(strings.ToUpper(trimmed), "ENGINE=") {
			out = strings.TrimRight(out, "; \t\n") + " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci"
		}
		return out
	default:
		return stmt
	}
}

func (d *DB) Exec(query string, args ...any) (sql.Result, error) {
	return d.DB.Exec(d.Rebind(query), args...)
}

func (d *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return d.DB.ExecContext(ctx, d.Rebind(query), args...)
}

func (d *DB) Query(query string, args ...any) (*sql.Rows, error) {
	return d.DB.Query(d.Rebind(query), args...)
}

func (d *DB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return d.DB.QueryContext(ctx, d.Rebind(query), args...)
}

func (d *DB) QueryRow(query string, args ...any) *sql.Row {
	return d.DB.QueryRow(d.Rebind(query), args...)
}

func (d *DB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return d.DB.QueryRowContext(ctx, d.Rebind(query), args...)
}

// Open initializes the database connection according to cfg.
// Supports pure-Go drivers: sqlite (default), mysql, postgres/pgsql, and libsql (Hrana WebSocket/HTTP).
func Open(cfg *core.Config) (*DB, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.DBDriver))
	if driver == "" {
		driver = "sqlite"
	}

	switch driver {
	case "sqlite", "sqlite3":
		return openSQLite(cfg.DBSQLitePath)
	case "mysql":
		return openMySQL(cfg)
	case "postgres", "postgresql", "pgsql":
		return openPostgres(cfg)
	case "libsql", "turso":
		return openLibSQL(cfg)
	default:
		return nil, fmt.Errorf("unsupported database driver %q (supported: sqlite, mysql, postgres, libsql)", driver)
	}
}

func openSQLite(path string) (*DB, error) {
	isMemory := path == ":memory:" || strings.HasPrefix(path, "file::memory:")
	if !isMemory {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create sqlite directory: %w", err)
		}
	}

	dsn := path
	if !strings.HasPrefix(dsn, "file:") && dsn != ":memory:" {
		dsn = "file:" + dsn
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	// modernc.org/sqlite honors _pragma query parameters on every pooled connection.
	if isMemory {
		dsn += sep + "_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)"
	} else {
		dsn += sep + "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)"
	}

	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	if isMemory {
		sqlDB.SetMaxOpenConns(1)
	} else {
		sqlDB.SetMaxOpenConns(4)
		sqlDB.SetMaxIdleConns(4)
	}

	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	// Ensure PRAGMAs are active on the primary connection as well.
	pragmas := []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
	}
	if !isMemory {
		pragmas = append(pragmas, "PRAGMA journal_mode = WAL", "PRAGMA synchronous = NORMAL")
	}
	for _, p := range pragmas {
		if _, err := sqlDB.Exec(p); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	return &DB{DB: sqlDB, Driver: "sqlite"}, nil
}

func openMySQL(cfg *core.Config) (*DB, error) {
	dsn := strings.TrimSpace(cfg.DBURL)
	if dsn == "" {
		port := cfg.DBPort
		if port <= 0 {
			port = 3306
		}
		host := cfg.DBHost
		if host == "" {
			host = "127.0.0.1"
		}
		dsn = fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=false&multiStatements=false&loc=UTC",
			cfg.DBUsername, cfg.DBPassword, host, port, cfg.DBDatabase)
	}
	sqlDB, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	sqlDB.SetMaxOpenConns(10)
	sqlDB.SetMaxIdleConns(5)
	sqlDB.SetConnMaxLifetime(5 * time.Minute)
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping mysql: %w", err)
	}
	return &DB{DB: sqlDB, Driver: "mysql"}, nil
}

func openPostgres(cfg *core.Config) (*DB, error) {
	dsn := strings.TrimSpace(cfg.DBURL)
	if dsn == "" {
		port := cfg.DBPort
		if port <= 0 {
			port = 5432
		}
		host := cfg.DBHost
		if host == "" {
			host = "127.0.0.1"
		}
		u := &url.URL{
			Scheme: "postgres",
			User:   url.UserPassword(cfg.DBUsername, cfg.DBPassword),
			Host:   fmt.Sprintf("%s:%d", host, port),
			Path:   "/" + cfg.DBDatabase,
		}
		q := u.Query()
		q.Set("sslmode", "prefer")
		u.RawQuery = q.Encode()
		dsn = u.String()
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	sqlDB.SetMaxOpenConns(10)
	sqlDB.SetMaxIdleConns(5)
	sqlDB.SetConnMaxLifetime(5 * time.Minute)
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &DB{DB: sqlDB, Driver: "postgres"}, nil
}

func openLibSQL(cfg *core.Config) (*DB, error) {
	dsn := strings.TrimSpace(cfg.DBURL)
	if dsn == "" {
		dsn = strings.TrimSpace(cfg.DBHost)
	}
	if dsn == "" {
		return nil, fmt.Errorf("libsql requires DB_URL (e.g. libsql://your-db.turso.io)")
	}
	token := strings.TrimSpace(cfg.DBAuthToken)
	if token == "" {
		token = strings.TrimSpace(cfg.DBPassword)
	}
	if token != "" && !strings.Contains(dsn, "authToken=") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		dsn += sep + "authToken=" + url.QueryEscape(token)
	}
	sqlDB, err := sql.Open("libsql", dsn)
	if err != nil {
		return nil, fmt.Errorf("open libsql: %w", err)
	}
	sqlDB.SetMaxOpenConns(4)
	sqlDB.SetMaxIdleConns(4)
	sqlDB.SetConnMaxIdleTime(2 * time.Minute)
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping libsql: %w", err)
	}
	return &DB{DB: sqlDB, Driver: "libsql"}, nil
}
