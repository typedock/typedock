package db

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var sqlStartRe = regexp.MustCompile(`(?is)^\s*(SELECT|INSERT|UPDATE|DELETE|REPLACE)\s`)

// leftovers are SQLite-only constructs that must never survive RebindForDriver.
var leftovers = map[string][]*regexp.Regexp{
	"mysql": {
		regexp.MustCompile(`(?i)\bINSERT\s+OR\s+(IGNORE|REPLACE)\b`),
		regexp.MustCompile(`(?i)\bON\s+CONFLICT\b`),
		regexp.MustCompile(`(?i)\bexcluded\.`),
	},
	"postgres": {
		regexp.MustCompile(`(?i)\bINSERT\s+OR\s+(IGNORE|REPLACE)\b`),
		regexp.MustCompile(`\?`),
	},
}

// TestEverySQLLiteralRebindsCleanly runs every SQL string literal in the repository through
// RebindForDriver for MySQL and PostgreSQL and fails if SQLite-only syntax is left over.
// If it fails, either write portable SQL or teach rewriteMySQLQuery / rewritePostgresQuery
// (internal/db/db.go) the construct, with a case in mysql_compat_test.go.
func TestEverySQLLiteralRebindsCleanly(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	count := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "storage", "public":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			q, err := strconv.Unquote(lit.Value)
			if err != nil || !sqlStartRe.MatchString(q) || !strings.ContainsAny(q, "?(") && !strings.Contains(strings.ToUpper(q), " FROM ") {
				return true
			}
			count++
			for driver, res := range leftovers {
				out := stripQuoted(RebindForDriver(driver, q))
				for _, re := range res {
					if re.MatchString(out) {
						t.Errorf("%s: %s leaves %q after RebindForDriver(%q):\n%s",
							fset.Position(lit.Pos()), driver, re.String(), driver, strings.TrimSpace(q))
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count < 50 {
		t.Fatalf("only %d SQL literals found; the scanner no longer matches the codebase", count)
	}
}

// stripQuoted blanks out '...' and "..." literals so text inside them is not matched.
func stripQuoted(s string) string {
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
		case c == '\'' || c == '"':
			quote = c
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
