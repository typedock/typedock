package repolint

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestNoDuplicateHelperFunctions fails when two non-test, top-level functions have the same body.
// Copy-pasted helpers drift: a fix lands in one copy and not the other.
// Move the helper into a shared package (string/URL helpers live in internal/core/text.go) and
// call it from both places.
func TestNoDuplicateHelperFunctions(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	bodies := map[string][]string{}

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
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Recv != nil || len(fn.Body.List) < 2 {
				continue
			}
			var b bytes.Buffer
			if err := printer.Fprint(&b, fset, fn.Type); err != nil {
				return err
			}
			b.WriteString(" ")
			if err := printer.Fprint(&b, fset, fn.Body); err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			bodies[b.String()] = append(bodies[b.String()], rel+":"+fn.Name.Name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var dups []string
	for _, locs := range bodies {
		if len(locs) > 1 {
			sort.Strings(locs)
			dups = append(dups, strings.Join(locs, " == "))
		}
	}
	sort.Strings(dups)
	for _, d := range dups {
		t.Errorf("duplicate function body: %s\n\tmove it to a shared package (e.g. internal/core/text.go) and call that instead", d)
	}
}
