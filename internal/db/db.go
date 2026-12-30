package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/typedock/typedock/internal/core"
)

var (
	insertOrIgnoreRe    = regexp.MustCompile(`(?is)^(\s*)INSERT\s+OR\s+IGNORE\s+INTO\b`)
	insertOrReplaceRe   = regexp.MustCompile(`(?is)^(\s*)INSERT\s+OR\s+REPLACE\s+INTO\b`)
	insertIntoLeadRe    = regexp.MustCompile(`(?is)^(\s*)INSERT\s+INTO\b`)
	onConflictUpdateRe  = regexp.MustCompile(`(?is)\bON\s+CONFLICT\s*\([^)]*\)\s*DO\s+UPDATE\s+SET\b`)
	onConflictNothingRe = regexp.MustCompile(`(?is)\s*\bON\s+CONFLICT(?:\s*\([^)]*\))?\s*DO\s+NOTHING\s*;?\s*$`)
	excludedColRe       = regexp.MustCompile(`(?i)\bexcluded\.([a-zA-Z_][a-zA-Z0-9_]*)`)
)

// DB wraps *sql.DB along with driver metadata and dialect-aware query rebinding.
//
// The *sql.DB is deliberately not embedded: every query method must go through Rebind,
// and an embedded handle would silently expose un-rebound methods (as happened with
// transactions before Tx existed). Add a forwarding method here instead of reaching for it.
type DB struct {
	sqlDB          *sql.DB
	pinnedConn     *sql.Conn
	Driver         string
	sqlitePath     string
	siteOptionsGen atomic.Uint64
	contentGen     atomic.Uint64
	taxonomyGen    atomic.Uint64
}

// ContentGen returns the shared in-process content mutation generation.
func (d *DB) ContentGen() uint64 {
	if d == nil {
		return 0
	}
	return d.contentGen.Load()
}

// BumpContentGen increments the shared content mutation generation.
func (d *DB) BumpContentGen() {
	if d == nil {
		return
	}
	d.contentGen.Add(1)
}

// TaxonomyGen returns the shared in-process taxonomy mutation generation.
func (d *DB) TaxonomyGen() uint64 {
	if d == nil {
		return 0
	}
	return d.taxonomyGen.Load()
}

// BumpTaxonomyGen increments the shared taxonomy mutation generation.
func (d *DB) BumpTaxonomyGen() {
	if d == nil {
		return
	}
	d.taxonomyGen.Add(1)
}

// SiteOptionsGen returns a monotonic counter bumped whenever site_options is mutated
// through this DB handle (allowing in-process caches to invalidate immediately).
func (d *DB) SiteOptionsGen() uint64 {
	if d == nil {
		return 0
	}
	return d.siteOptionsGen.Load()
}

// BumpSiteOptionsGen increments the in-process site_options generation counter.
func (d *DB) BumpSiteOptionsGen() {
	if d == nil {
		return
	}
	d.siteOptionsGen.Add(1)
}

// Tx wraps *sql.Tx with dialect-aware query rebinding so transactions using `?`
// placeholders work identically across SQLite, MySQL, PostgreSQL, and libSQL.
//
// *sql.Tx is not embedded for the same reason as in DB.
type Tx struct {
	tx     *sql.Tx
	driver string
}

// Rebind converts standard `?` SQL placeholders and SQLite-oriented upsert syntax
// into dialect-specific SQL (e.g. `$1, $2, ...` for PostgreSQL, `ON DUPLICATE KEY UPDATE`
// and `INSERT IGNORE` for MySQL) while skipping quoted string literals.
func (d *DB) Rebind(query string) string {
	return RebindForDriver(d.Driver, query)
}

// RebindForDriver rewrites placeholders and dialect-specific DML clauses according to driver.
func RebindForDriver(driver, query string) string {
	switch driver {
	case "mysql":
		return rewriteMySQLQuery(query)
	case "postgres":
		return rewritePostgresQuery(query)
	default:
		return query
	}
}

func isPosInsideQuotes(s string, pos int) bool {
	inSingle := false
	inDouble := false
	for i := 0; i < pos && i < len(s); i++ {
		ch := s[i]
		if ch == '\'' && !inDouble {
			if inSingle && i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			if inDouble && i+1 < len(s) && s[i+1] == '"' {
				i++
				continue
			}
			inDouble = !inDouble
		}
	}
	return inSingle || inDouble
}

func replaceUnquotedExcluded(s string) string {
	matches := excludedColRe.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	last := 0
	for _, m := range matches {
		if isPosInsideQuotes(s, m[0]) {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString("VALUES(")
		b.WriteString(s[m[2]:m[3]])
		b.WriteByte(')')
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func rewriteMySQLQuery(query string) string {
	out := query
	if insertOrIgnoreRe.MatchString(out) {
		out = insertOrIgnoreRe.ReplaceAllString(out, "${1}INSERT IGNORE INTO")
	} else if insertOrReplaceRe.MatchString(out) {
		out = insertOrReplaceRe.ReplaceAllString(out, "${1}REPLACE INTO")
	}

	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(out)), "INSERT") {
		return out
	}

	if loc := onConflictNothingRe.FindStringIndex(out); loc != nil && !isPosInsideQuotes(out, loc[0]) {
		out = strings.TrimRight(out[:loc[0]], " \t\n\r")
		out = insertIntoLeadRe.ReplaceAllString(out, "${1}INSERT IGNORE INTO")
		return out
	}

	matches := onConflictUpdateRe.FindAllStringIndex(out, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		loc := matches[i]
		if isPosInsideQuotes(out, loc[0]) {
			continue
		}
		prefix := out[:loc[0]]
		tail := replaceUnquotedExcluded(out[loc[1]:])
		return prefix + "ON DUPLICATE KEY UPDATE" + tail
	}

	return out
}

func rewritePostgresQuery(query string) string {
	out := query
	if insertOrIgnoreRe.MatchString(out) {
		out = insertOrIgnoreRe.ReplaceAllString(out, "${1}INSERT INTO")
		if !strings.Contains(strings.ToUpper(out), "ON CONFLICT") {
			out = strings.TrimRight(out, "; \t\n\r") + " ON CONFLICT DO NOTHING"
		}
	}

	var b strings.Builder
	b.Grow(len(out) + 16)
	argIdx := 1
	inSingle := false
	inDouble := false

	for i := 0; i < len(out); i++ {
		ch := out[i]
		if ch == '\'' && !inDouble {
			b.WriteByte(ch)
			if inSingle && i+1 < len(out) && out[i+1] == '\'' {
				b.WriteByte(out[i+1])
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

// TranslateDDL adjusts SQLite-oriented migration and plugin DDL for PostgreSQL or MySQL.
func TranslateDDL(driver, stmt string) string {
	switch driver {
	case "postgres":
		out := strings.ReplaceAll(stmt, "DATETIME", "TIMESTAMP")
		out = strings.ReplaceAll(out, "INTEGER PRIMARY KEY AUTOINCREMENT", "SERIAL PRIMARY KEY")
		out = strings.ReplaceAll(out, " MEDIUMTEXT", " TEXT")
		out = strings.ReplaceAll(out, " BLOB", " BYTEA")
		return out
	case "mysql":
		out := strings.ReplaceAll(stmt, "TEXT PRIMARY KEY", "VARCHAR(255) PRIMARY KEY")
		out = strings.ReplaceAll(out, "TEXT NOT NULL UNIQUE", "VARCHAR(255) NOT NULL UNIQUE")
		out = strings.ReplaceAll(out, "TEXT UNIQUE", "VARCHAR(255) UNIQUE")
		out = strings.ReplaceAll(out, "TEXT NOT NULL DEFAULT ''", "VARCHAR(500) NOT NULL DEFAULT ''")
		out = strings.ReplaceAll(out, "TEXT DEFAULT ''", "VARCHAR(500) DEFAULT ''")
		out = strings.ReplaceAll(out, " BLOB", " MEDIUMBLOB")
		trimmed := strings.TrimSpace(out)
		if strings.HasPrefix(strings.ToUpper(trimmed), "CREATE TABLE") && !strings.Contains(strings.ToUpper(trimmed), "ENGINE=") {
			out = strings.TrimRight(out, "; \t\n") + " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci"
		}
		return out
	default:
		out := strings.ReplaceAll(stmt, " MEDIUMTEXT", " TEXT")
		return out
	}
}

func (d *DB) Exec(query string, args ...any) (sql.Result, error) {
	if d.pinnedConn != nil {
		return d.pinnedConn.ExecContext(context.Background(), d.Rebind(query), args...)
	}
	return d.sqlDB.Exec(d.Rebind(query), args...)
}

func (d *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if d.pinnedConn != nil {
		return d.pinnedConn.ExecContext(ctx, d.Rebind(query), args...)
	}
	return d.sqlDB.ExecContext(ctx, d.Rebind(query), args...)
}

func (d *DB) Query(query string, args ...any) (*sql.Rows, error) {
	if d.pinnedConn != nil {
		return d.pinnedConn.QueryContext(context.Background(), d.Rebind(query), args...)
	}
	return d.sqlDB.Query(d.Rebind(query), args...)
}

func (d *DB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if d.pinnedConn != nil {
		return d.pinnedConn.QueryContext(ctx, d.Rebind(query), args...)
	}
	return d.sqlDB.QueryContext(ctx, d.Rebind(query), args...)
}

func (d *DB) QueryRow(query string, args ...any) *sql.Row {
	if d.pinnedConn != nil {
		return d.pinnedConn.QueryRowContext(context.Background(), d.Rebind(query), args...)
	}
	return d.sqlDB.QueryRow(d.Rebind(query), args...)
}

func (d *DB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if d.pinnedConn != nil {
		return d.pinnedConn.QueryRowContext(ctx, d.Rebind(query), args...)
	}
	return d.sqlDB.QueryRowContext(ctx, d.Rebind(query), args...)
}

func (d *DB) Prepare(query string) (*sql.Stmt, error) {
	if d.pinnedConn != nil {
		return d.pinnedConn.PrepareContext(context.Background(), d.Rebind(query))
	}
	return d.sqlDB.Prepare(d.Rebind(query))
}

func (d *DB) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	if d.pinnedConn != nil {
		return d.pinnedConn.PrepareContext(ctx, d.Rebind(query))
	}
	return d.sqlDB.PrepareContext(ctx, d.Rebind(query))
}

func (d *DB) Begin() (*Tx, error) {
	if d.pinnedConn != nil {
		tx, err := d.pinnedConn.BeginTx(context.Background(), nil)
		if err != nil {
			return nil, err
		}
		return &Tx{tx: tx, driver: d.Driver}, nil
	}
	tx, err := d.sqlDB.Begin()
	if err != nil {
		return nil, err
	}
	return &Tx{tx: tx, driver: d.Driver}, nil
}

func (d *DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Tx, error) {
	if d.pinnedConn != nil {
		tx, err := d.pinnedConn.BeginTx(ctx, opts)
		if err != nil {
			return nil, err
		}
		return &Tx{tx: tx, driver: d.Driver}, nil
	}
	tx, err := d.sqlDB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &Tx{tx: tx, driver: d.Driver}, nil
}

func (t *Tx) Commit() error   { return t.tx.Commit() }
func (t *Tx) Rollback() error { return t.tx.Rollback() }

// Close closes the underlying connection pool.
func (d *DB) Close() error { return d.sqlDB.Close() }

// Ping verifies the connection is alive.
func (d *DB) Ping() error { return d.sqlDB.Ping() }

// PingContext verifies the connection is alive.
func (d *DB) PingContext(ctx context.Context) error { return d.sqlDB.PingContext(ctx) }

func (t *Tx) Exec(query string, args ...any) (sql.Result, error) {
	return t.tx.Exec(RebindForDriver(t.driver, query), args...)
}

func (t *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, RebindForDriver(t.driver, query), args...)
}

func (t *Tx) Query(query string, args ...any) (*sql.Rows, error) {
	return t.tx.Query(RebindForDriver(t.driver, query), args...)
}

func (t *Tx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, RebindForDriver(t.driver, query), args...)
}

func (t *Tx) QueryRow(query string, args ...any) *sql.Row {
	return t.tx.QueryRow(RebindForDriver(t.driver, query), args...)
}

func (t *Tx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, RebindForDriver(t.driver, query), args...)
}

func (t *Tx) Prepare(query string) (*sql.Stmt, error) {
	return t.tx.Prepare(RebindForDriver(t.driver, query))
}

func (t *Tx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return t.tx.PrepareContext(ctx, RebindForDriver(t.driver, query))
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
		dsn += sep + "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-16000)&_pragma=temp_store(MEMORY)"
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
		sqlDB.SetConnMaxIdleTime(5 * time.Minute)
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
		pragmas = append(pragmas,
			"PRAGMA journal_mode = WAL",
			"PRAGMA synchronous = NORMAL",
			"PRAGMA cache_size = -16000",
			"PRAGMA temp_store = MEMORY",
		)
	}
	for _, p := range pragmas {
		if _, err := sqlDB.Exec(p); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	sqlitePath := ""
	if !isMemory {
		sqlitePath = path
	}
	return &DB{sqlDB: sqlDB, Driver: "sqlite", sqlitePath: sqlitePath}, nil
}

func applyPoolConfig(sqlDB *sql.DB, cfg *core.Config, defOpen, defIdle int) {
	maxOpen := defOpen
	maxIdle := defIdle
	if cfg != nil {
		if cfg.DBMaxOpenConns > 0 {
			maxOpen = cfg.DBMaxOpenConns
		}
		if cfg.DBMaxIdleConns > 0 {
			maxIdle = cfg.DBMaxIdleConns
		}
	}
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}
	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(maxIdle)
	sqlDB.SetConnMaxLifetime(5 * time.Minute)
}

func pingWithRetry(sqlDB *sql.DB, attempts int) error {
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := sqlDB.PingContext(ctx)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if i+1 < attempts {
			time.Sleep(time.Duration(i+1) * 500 * time.Millisecond)
		}
	}
	return lastErr
}

// BuildMySQLDSN constructs a go-sql-driver/mysql DSN from cfg without exposing secrets in errors.
func BuildMySQLDSN(cfg *core.Config) (string, error) {
	dsn := strings.TrimSpace(cfg.DBURL)
	socket := strings.TrimSpace(cfg.DBSocket)
	if dsn != "" && socket != "" {
		return "", fmt.Errorf("DB_URL and DB_SOCKET cannot be used together")
	}
	if dsn != "" {
		return dsn, nil
	}
	mc := mysql.NewConfig()
	mc.User = cfg.DBUsername
	mc.Passwd = cfg.DBPassword
	if socket != "" {
		mc.Net = "unix"
		mc.Addr = socket
	} else {
		port := cfg.DBPort
		if port <= 0 {
			port = 3306
		}
		host := cfg.DBHost
		if host == "" {
			host = "127.0.0.1"
		}
		mc.Net = "tcp"
		mc.Addr = fmt.Sprintf("%s:%d", host, port)
	}
	mc.DBName = cfg.DBDatabase
	mc.Params = map[string]string{"charset": "utf8mb4"}
	if tlsMode := strings.TrimSpace(cfg.DBTLS); tlsMode != "" {
		mc.TLSConfig = tlsMode
	}
	mc.Loc = time.UTC
	mc.ParseTime = false
	mc.MultiStatements = false
	return mc.FormatDSN(), nil
}

func openMySQL(cfg *core.Config) (*DB, error) {
	dsn, err := BuildMySQLDSN(cfg)
	if err != nil {
		return nil, err
	}
	sqlDB, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	applyPoolConfig(sqlDB, cfg, 10, 5)
	attempts := 1
	if cfg != nil && cfg.UsesDBPingRetry() {
		attempts = 3
	}
	if err := pingWithRetry(sqlDB, attempts); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping mysql: %w", err)
	}
	return &DB{sqlDB: sqlDB, Driver: "mysql"}, nil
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
		sslMode := strings.TrimSpace(cfg.DBTLS)
		if sslMode == "" {
			sslMode = "prefer"
		} else if strings.EqualFold(sslMode, "true") || sslMode == "1" {
			sslMode = "require"
		} else if strings.EqualFold(sslMode, "false") || sslMode == "0" {
			sslMode = "disable"
		}
		q.Set("sslmode", sslMode)
		u.RawQuery = q.Encode()
		dsn = u.String()
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	applyPoolConfig(sqlDB, cfg, 10, 5)
	attempts := 1
	if cfg != nil && cfg.UsesDBPingRetry() {
		attempts = 3
	}
	if err := pingWithRetry(sqlDB, attempts); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &DB{sqlDB: sqlDB, Driver: "postgres"}, nil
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
	return &DB{sqlDB: sqlDB, Driver: "libsql"}, nil
}
