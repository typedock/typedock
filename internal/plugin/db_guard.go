package plugin

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/typedock/typedock/internal/db"
)

var (
	ErrDisallowedSQL = errors.New("SQL rejected by plugin table prefix guard")

	// Reject multi-statement queries and dangerous SQLite admin/meta commands.
	forbiddenSQLRe = regexp.MustCompile(`(?i)\b(attach|detach|pragma|vacuum|reindex|sqlite_master|sqlite_schema|sqlite_temp_master)\b`)
	// Capture table references after SQL keywords.
	tableRefRe = regexp.MustCompile(`(?i)\b(?:from|join|into|update|table(?:\s+if\s+(?:not\s+)?exists)?|on)\s+["'\x60\[]?([a-zA-Z_][a-zA-Z0-9_]*)["'\x60\]]?`)
	// Strip single-quoted string literals before scanning for keywords/tables.
	sqlStringLitRe = regexp.MustCompile(`'(?:''|[^'])*'`)
	// Strip SQL comments.
	sqlCommentRe = regexp.MustCompile(`(?m)--.*$|/\*[\s\S]*?\*/`)
)

// ScopedDB restricts a plugin's SQL execution to tables prefixed with `plugin_<safe_slug>_`.
type ScopedDB struct {
	db     *db.DB
	prefix string
}

// NewScopedDB creates a prefix-enforced database wrapper for pluginSlug.
func NewScopedDB(database *db.DB, pluginSlug string) *ScopedDB {
	safe := strings.ReplaceAll(strings.ToLower(pluginSlug), "-", "_")
	return &ScopedDB{
		db:     database,
		prefix: "plugin_" + safe + "_",
	}
}

// Prefix returns the enforced table prefix, e.g. "plugin_redirect_".
func (s *ScopedDB) Prefix() string {
	return s.prefix
}

// Table returns a properly prefixed table name (e.g. Table("rules") -> "plugin_redirect_rules").
func (s *ScopedDB) Table(name string) string {
	clean := strings.TrimSpace(name)
	if strings.HasPrefix(clean, s.prefix) {
		return clean
	}
	return s.prefix + clean
}

// ValidateSQL ensures query is a single statement referencing only tables with s.prefix.
func (s *ScopedDB) ValidateSQL(query string) error {
	cleaned := sqlCommentRe.ReplaceAllString(query, " ")
	noStrings := sqlStringLitRe.ReplaceAllString(cleaned, "''")
	trimmed := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(noStrings), ";"))
	if trimmed == "" {
		return fmt.Errorf("%w: empty query", ErrDisallowedSQL)
	}
	if strings.Contains(trimmed, ";") {
		return fmt.Errorf("%w: multiple SQL statements are not allowed", ErrDisallowedSQL)
	}
	if forbiddenSQLRe.MatchString(trimmed) {
		return fmt.Errorf("%w: forbidden SQL command", ErrDisallowedSQL)
	}

	matches := tableRefRe.FindAllStringSubmatch(trimmed, -1)
	if len(matches) == 0 {
		// Allow simple expressions like SELECT 1, disallow unknown DDL/DML without table refs
		upper := strings.ToUpper(trimmed)
		if strings.HasPrefix(upper, "SELECT ") {
			return nil
		}
		return fmt.Errorf("%w: missing plugin table reference", ErrDisallowedSQL)
	}

	for _, m := range matches {
		tbl := strings.ToLower(m[1])
		// Ignore SQL keywords that follow ON in JOINs (e.g. `ON a.id = b.id` where tableRef matched alias/column)
		if isJoinOnColumn(trimmed, m[0]) {
			continue
		}
		if !strings.HasPrefix(tbl, s.prefix) {
			return fmt.Errorf("%w: table %q must start with %q", ErrDisallowedSQL, tbl, s.prefix)
		}
	}
	return nil
}

// isJoinOnColumn distinguishes `CREATE INDEX idx ON plugin_x_t` from `JOIN ... ON a.id = b.id`.
func isJoinOnColumn(fullSQL, match string) bool {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(match)), "on ") {
		return false
	}
	upper := strings.ToUpper(strings.TrimSpace(fullSQL))
	return !strings.HasPrefix(upper, "CREATE INDEX") && !strings.HasPrefix(upper, "CREATE UNIQUE INDEX")
}

// Query executes a validated SELECT statement and returns rows as []map[string]any.
func (s *ScopedDB) Query(query string, args ...any) ([]map[string]any, error) {
	if err := s.ValidateSQL(query); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(cols))
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				row[c] = string(b)
			} else {
				row[c] = vals[i]
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Exec executes a validated DDL/DML statement and returns affected rows count.
func (s *ScopedDB) Exec(query string, args ...any) (int64, error) {
	if err := s.ValidateSQL(query); err != nil {
		return 0, err
	}
	upper := strings.ToUpper(strings.TrimSpace(query))
	if strings.HasPrefix(upper, "CREATE TABLE") ||
		strings.HasPrefix(upper, "ALTER TABLE") ||
		strings.HasPrefix(upper, "CREATE INDEX") ||
		strings.HasPrefix(upper, "CREATE UNIQUE INDEX") {
		query = db.TranslateDDL(s.db.Driver, query)
	}
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
