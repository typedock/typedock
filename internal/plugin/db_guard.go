package plugin

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/typedock/typedock/internal/db"
)

var (
	ErrDisallowedSQL = errors.New("SQL rejected by plugin table prefix guard")

	// Reject multi-statement queries and dangerous admin/meta commands or indirect views/triggers.
	forbiddenSQLRe = regexp.MustCompile(`(?i)\b(attach|detach|pragma|vacuum|reindex|sqlite_master|sqlite_schema|sqlite_temp_master|sqlite_temp_schema|pg_catalog|information_schema|trigger|view|explain)\b`)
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

// stripSQLCommentsAndStrings performs a single-pass lexical scan over query so
// comment markers inside quoted strings or identifiers (e.g. '--' or '/*') are
// never misinterpreted as comments, and real SQL comments/string literals are
// neutralized before keyword and table-reference inspection.
func stripSQLCommentsAndStrings(query string) (string, error) {
	var b strings.Builder
	b.Grow(len(query))

	for i := 0; i < len(query); {
		ch := query[i]

		// Single-quoted string literal: consume verbatim (handling '' escapes) and emit ''
		if ch == '\'' {
			i++
			closed := false
			backslashes := 0
			for i < len(query) {
				if query[i] == '\\' {
					backslashes++
					i++
					continue
				}
				if query[i] == '\'' {
					// Reject odd backslashes right before a quote because MySQL/Postgres E'...'
					// treat \' as an escaped quote while SQLite treats it as closing the literal.
					if backslashes%2 == 1 {
						return "", errors.New("backslash-escaped quotes in string literals are not allowed")
					}
					i++
					if i < len(query) && query[i] == '\'' {
						backslashes = 0
						i++
						continue
					}
					closed = true
					break
				}
				backslashes = 0
				i++
			}
			if !closed {
				return "", errors.New("unterminated string literal")
			}
			b.WriteString("''")
			continue
		}

		// Reject PostgreSQL dollar-quoted string literals ($$...$$ or $tag$...$tag$)
		// which could otherwise hide comment markers across dialects.
		if ch == '$' && i+1 < len(query) {
			next := query[i+1]
			if next == '$' || (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || next == '_' {
				return "", errors.New("dollar-quoted string literals are not allowed")
			}
		}

		// Quoted identifiers ("...", `...`, [...]): preserve verbatim for identifier extraction
		if ch == '"' || ch == '`' || ch == '[' {
			closeCh := ch
			if ch == '[' {
				closeCh = ']'
			}
			start := i
			i++
			closed := false
			for i < len(query) {
				if query[i] == closeCh {
					i++
					if closeCh != ']' && i < len(query) && query[i] == closeCh {
						i++
						continue
					}
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", errors.New("unterminated quoted identifier")
			}
			b.WriteString(query[start:i])
			continue
		}

		// Line comment: -- ... until newline or EOF
		if ch == '-' && i+1 < len(query) && query[i+1] == '-' {
			i += 2
			for i < len(query) && query[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
			continue
		}

		// Block comment: /* ... */ (reject MySQL executable conditional comments /*! ... */)
		if ch == '/' && i+1 < len(query) && query[i+1] == '*' {
			if i+2 < len(query) && query[i+2] == '!' {
				return "", errors.New("conditional SQL comments are not allowed")
			}
			i += 2
			closed := false
			for i+1 < len(query) {
				if query[i] == '*' && query[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", errors.New("unterminated block comment")
			}
			b.WriteByte(' ')
			continue
		}

		b.WriteByte(ch)
		i++
	}

	return b.String(), nil
}

// ValidateSQL ensures query is a single statement referencing only tables with s.prefix.
func (s *ScopedDB) ValidateSQL(query string) error {
	noStrings, err := stripSQLCommentsAndStrings(query)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrDisallowedSQL, err)
	}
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

	tables, err := extractSQLTableRefs(trimmed)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrDisallowedSQL, err)
	}
	if len(tables) == 0 {
		// Allow simple expressions like SELECT 1, disallow unknown DDL/DML without table refs.
		upper := strings.ToUpper(trimmed)
		if strings.HasPrefix(upper, "SELECT ") {
			return nil
		}
		return fmt.Errorf("%w: missing plugin table reference", ErrDisallowedSQL)
	}

	for _, tbl := range tables {
		lower := strings.ToLower(tbl)
		if !strings.HasPrefix(lower, s.prefix) {
			return fmt.Errorf("%w: table %q must start with %q", ErrDisallowedSQL, lower, s.prefix)
		}
	}
	return nil
}

type sqlTokKind int

const (
	tokWord sqlTokKind = iota
	tokQuotedIdent
	tokPunct
)

type sqlToken struct {
	kind sqlTokKind
	val  string // unquoted text for identifiers/words, single char for punctuation
}

func tokenizeSQL(s string) ([]sqlToken, error) {
	var toks []sqlToken
	for i := 0; i < len(s); {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			i++
			continue
		}
		// Skip single-quoted string placeholders ('')
		if ch == '\'' {
			i++
			for i < len(s) {
				if s[i] == '\'' {
					i++
					if i < len(s) && s[i] == '\'' {
						i++
						continue
					}
					break
				}
				i++
			}
			continue
		}
		// Quoted identifiers: "...", `...`, [...]
		if ch == '"' || ch == '`' || ch == '[' {
			closeCh := ch
			if ch == '[' {
				closeCh = ']'
			}
			i++
			start := i
			var b strings.Builder
			closed := false
			for i < len(s) {
				if s[i] == closeCh {
					b.WriteString(s[start:i])
					i++
					if closeCh != ']' && i < len(s) && s[i] == closeCh {
						b.WriteByte(closeCh)
						i++
						start = i
						continue
					}
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, errors.New("unterminated quoted identifier")
			}
			toks = append(toks, sqlToken{kind: tokQuotedIdent, val: b.String()})
			continue
		}
		// Word / unquoted identifier / number
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' || (ch >= '0' && ch <= '9') {
			start := i
			for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_') {
				i++
			}
			toks = append(toks, sqlToken{kind: tokWord, val: s[start:i]})
			continue
		}
		toks = append(toks, sqlToken{kind: tokPunct, val: string(ch)})
		i++
	}
	return toks, nil
}

var fromClauseTerminators = map[string]bool{
	"WHERE":     true,
	"GROUP":     true,
	"HAVING":    true,
	"ORDER":     true,
	"LIMIT":     true,
	"OFFSET":    true,
	"UNION":     true,
	"INTERSECT": true,
	"EXCEPT":    true,
	"SET":       true,
	"VALUES":    true,
	"RETURNING": true,
	"WINDOW":    true,
	"FOR":       true,
	"FETCH":     true,
	"INTO":      true,
}

func isWord(t sqlToken, upper string) bool {
	return t.kind == tokWord && strings.EqualFold(t.val, upper)
}

func isIdentToken(t sqlToken) bool {
	return t.kind == tokWord || t.kind == tokQuotedIdent
}

// readTableIdent parses a table name at toks[idx] and rejects schema-qualified names (e.g. main.users).
func readTableIdent(toks []sqlToken, idx int) (string, int, error) {
	if idx >= len(toks) || !isIdentToken(toks[idx]) {
		return "", idx, errors.New("expected table identifier")
	}
	name := toks[idx].val
	next := idx + 1
	if next+1 < len(toks) && toks[next].kind == tokPunct && toks[next].val == "." && isIdentToken(toks[next+1]) {
		return "", next + 2, fmt.Errorf("schema-qualified table %q.%q is not allowed", name, toks[next+1].val)
	}
	return name, next, nil
}

// extractSQLTableRefs inspects every table-introducing SQL clause, including comma joins,
// parenthesized table factors, subqueries, DML targets, and DDL targets.
func extractSQLTableRefs(sqlStr string) ([]string, error) {
	toks, err := tokenizeSQL(sqlStr)
	if err != nil {
		return nil, err
	}
	var tables []string
	isCreateIndex := len(toks) >= 2 && isWord(toks[0], "CREATE") &&
		(isWord(toks[1], "INDEX") || (len(toks) >= 3 && isWord(toks[1], "UNIQUE") && isWord(toks[2], "INDEX")))

	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind != tokWord {
			continue
		}
		upper := strings.ToUpper(t.val)

		switch upper {
		case "FROM":
			// Walk the FROM clause at its own paren scope, catching comma joins, JOINs,
			// and parenthesized table factors like `FROM (users)` or `FROM plugin_x_a, users`.
			// Subqueries `(SELECT ...)` are skipped here and scanned naturally by the outer loop.
			expectTable := true
			relDepth := 0
			for j := i + 1; j < len(toks); j++ {
				tk := toks[j]
				if tk.kind == tokPunct && tk.val == ")" {
					if relDepth == 0 {
						break
					}
					relDepth--
					continue
				}
				if relDepth == 0 && tk.kind == tokWord && fromClauseTerminators[strings.ToUpper(tk.val)] {
					break
				}
				if expectTable {
					if tk.kind == tokPunct && tk.val == "(" {
						// Subquery `(SELECT ...)` or `(WITH ...)`: skip balanced parens;
						// outer loop will inspect its inner FROM/JOIN clauses.
						if j+1 < len(toks) && (isWord(toks[j+1], "SELECT") || isWord(toks[j+1], "WITH")) {
							depth := 1
							for j++; j < len(toks) && depth > 0; j++ {
								if toks[j].kind == tokPunct && toks[j].val == "(" {
									depth++
								} else if toks[j].kind == tokPunct && toks[j].val == ")" {
									depth--
								}
							}
							j-- // compensate for loop j++
							expectTable = false
							continue
						}
						// Parenthesized table factor `(users)` or `(a JOIN b)`
						relDepth++
						continue
					}
					name, nextIdx, err := readTableIdent(toks, j)
					if err != nil {
						return nil, err
					}
					tables = append(tables, name)
					j = nextIdx - 1
					expectTable = false
					continue
				}
				// !expectTable
				if tk.kind == tokPunct && tk.val == "," {
					expectTable = true
					continue
				}
				if isWord(tk, "JOIN") {
					expectTable = true
					continue
				}
				if tk.kind == tokPunct && tk.val == "(" {
					// Skip expression parens inside ON (...) or USING (...)
					depth := 1
					for j++; j < len(toks) && depth > 0; j++ {
						if toks[j].kind == tokPunct && toks[j].val == "(" {
							depth++
						} else if toks[j].kind == tokPunct && toks[j].val == ")" {
							depth--
						}
					}
					j--
					continue
				}
			}

		case "JOIN":
			// Safety net in case a JOIN appears inside a complex expression
			if i+1 < len(toks) && !(toks[i+1].kind == tokPunct && toks[i+1].val == "(") {
				name, _, err := readTableIdent(toks, i+1)
				if err != nil {
					return nil, err
				}
				tables = append(tables, name)
			}

		case "INTO":
			name, _, err := readTableIdent(toks, i+1)
			if err != nil {
				return nil, err
			}
			tables = append(tables, name)

		case "UPDATE":
			// Skip `ON CONFLICT (...) DO UPDATE SET ...`
			if i > 0 && isWord(toks[i-1], "DO") {
				continue
			}
			j := i + 1
			// Optional `OR ABORT|FAIL|IGNORE|REPLACE|ROLLBACK` in SQLite
			if j+1 < len(toks) && isWord(toks[j], "OR") {
				j += 2
			}
			for j < len(toks) {
				if isWord(toks[j], "SET") {
					break
				}
				name, nextIdx, err := readTableIdent(toks, j)
				if err != nil {
					return nil, err
				}
				tables = append(tables, name)
				j = nextIdx
				// Skip optional alias `[AS] alias`
				if j < len(toks) && isWord(toks[j], "AS") {
					j += 2
				} else if j < len(toks) && isIdentToken(toks[j]) && !isWord(toks[j], "SET") && !isWord(toks[j], "JOIN") {
					j++
				}
				if j < len(toks) && toks[j].kind == tokPunct && toks[j].val == "," {
					j++
					continue
				}
				break
			}

		case "TABLE":
			j := i + 1
			if j < len(toks) && isWord(toks[j], "IF") {
				j++
				if j < len(toks) && isWord(toks[j], "NOT") {
					j++
				}
				if j < len(toks) && isWord(toks[j], "EXISTS") {
					j++
				}
			}
			name, _, err := readTableIdent(toks, j)
			if err != nil {
				return nil, err
			}
			tables = append(tables, name)

		case "ON":
			if isCreateIndex {
				name, _, err := readTableIdent(toks, i+1)
				if err != nil {
					return nil, err
				}
				tables = append(tables, name)
			}
		}
	}
	return tables, nil
}

// Query executes a validated SELECT statement and returns rows as []map[string]any.
func (s *ScopedDB) Query(query string, args ...any) ([]map[string]any, error) {
	return s.QueryContext(context.Background(), query, args...)
}

// QueryContext executes a validated SELECT statement honoring ctx cancellation/deadlines.
func (s *ScopedDB) QueryContext(ctx context.Context, query string, args ...any) (out []map[string]any, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err = s.ValidateSQL(query); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err = rows.Scan(ptrs...); err != nil {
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
	return s.ExecContext(context.Background(), query, args...)
}

// ExecContext executes a validated DDL/DML statement honoring ctx cancellation/deadlines.
func (s *ScopedDB) ExecContext(ctx context.Context, query string, args ...any) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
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
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, rowsErr := res.RowsAffected()
	if rowsErr != nil {
		return 0, nil
	}
	return n, nil
}
