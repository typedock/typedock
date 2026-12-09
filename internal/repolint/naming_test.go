package repolint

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

var phaseRe = regexp.MustCompile(`(?i)phase_?\d`)

// TestTestsAreNamedAfterBehavior fails when a test file or Test function is named after a
// development phase ("phase2", "Phase1"). Name it after what it protects
// (e.g. app_admin_security_e2e_test.go, TestSiteServiceCacheCoherence).
func TestTestsAreNamedAfterBehavior(t *testing.T) {
	walkGo(t, true, func(path string, f *ast.File, fset *token.FileSet) {
		if phaseRe.MatchString(filepath.Base(path)) {
			t.Errorf("%s: test file named after a development phase; rename it after the behavior it covers", path)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if ok && fn.Recv == nil && phaseRe.MatchString(fn.Name.Name) {
				t.Errorf("%s: %s is named after a development phase; rename it after the behavior it covers", fset.Position(fn.Pos()), fn.Name.Name)
			}
		}
	})
}

// TestNoHandBuiltFlashQueries fails on string literals like "?msg=..." / "?err=...": text glued
// onto a URL unescaped breaks on '&', '#' or '%'. Use redirectWithMsg
// (internal/plugin/native/redirect.go), which query-escapes the message.
func TestNoHandBuiltFlashQueries(t *testing.T) {
	walkGo(t, false, func(path string, f *ast.File, fset *token.FileSet) {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err == nil && (strings.HasPrefix(s, "?msg=") || strings.HasPrefix(s, "?err=")) {
				t.Errorf("%s: hand-built flash query %q; use redirectWithMsg (internal/plugin/native/redirect.go)", fset.Position(lit.Pos()), s)
			}
			return true
		})
	})
}

// walkGo parses every Go file in the repository; tests selects _test.go files (true) or the rest.
func walkGo(t *testing.T, tests bool, visit func(path string, f *ast.File, fset *token.FileSet)) {
	t.Helper()
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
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
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") != tests {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		visit(rel, f, fset)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
