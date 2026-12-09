package admin

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// readPermOnWriteAllowlist lists state-changing routes that may be guarded only by a ":read"
// permission. Add an entry only with a reason.
var readPermOnWriteAllowlist = map[string]string{}

// TestWriteRoutesDoNotUseReadPermissions fails when a POST/PUT/PATCH/DELETE admin route is
// registered with requirePerm("<x>:read", ...). Use the action permission instead
// (e.g. "posts:edit_own" / "posts:delete_own") and load the object with h.loadPostFor so the
// per-object ownership check runs too.
func TestWriteRoutesDoNotUseReadPermissions(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Handle" {
				return true
			}
			pattern, ok := stringLit(call.Args[0])
			if !ok {
				return true
			}
			method, _, _ := strings.Cut(pattern, " ")
			inner, ok := call.Args[1].(*ast.CallExpr)
			if !ok || len(inner.Args) == 0 {
				return true
			}
			if id, ok := inner.Fun.(*ast.Ident); !ok || id.Name != "requirePerm" {
				return true
			}
			perm, ok := stringLit(inner.Args[0])
			if !ok {
				return true
			}
			checked++
			switch method {
			case "POST", "PUT", "PATCH", "DELETE":
			default:
				return true
			}
			if strings.HasSuffix(perm, ":read") {
				if _, allowed := readPermOnWriteAllowlist[pattern]; !allowed {
					t.Errorf("%s: %q is registered with requirePerm(%q); use the action permission (e.g. \"posts:edit_own\") and h.loadPostFor for the per-post check",
						fset.Position(call.Pos()), pattern, perm)
				}
			}
			return true
		})
	}
	if checked < 20 {
		t.Fatalf("only %d requirePerm routes found; the scanner no longer matches how routes are registered", checked)
	}
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}
