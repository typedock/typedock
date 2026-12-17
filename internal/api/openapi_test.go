package api

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestOpenAPIEndpointAndStructuredErrors(t *testing.T) {
	handler, _, _, adminKey := setupAPITest(t)

	// Unauthenticated /api/v1/openapi.json must return structured 401
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/openapi.json", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated openapi.json, got %d", rec.Code)
	}
	var authErr APIError
	if err := json.Unmarshal(rec.Body.Bytes(), &authErr); err != nil {
		t.Fatalf("decode structured auth error: %v", err)
	}
	if authErr.Error == "" || authErr.Code != "auth.unauthorized" || authErr.Retryable {
		t.Fatalf("unexpected structured 401 error: %+v", authErr)
	}

	// Authenticated /api/v1/openapi.json returns OpenAPI 3.1.0
	req := httptest.NewRequest(http.MethodGet, "/api/v1/openapi.json", nil)
	req.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/openapi.json: %d %s", rec.Code, rec.Body.String())
	}
	var spec map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("decode openapi spec: %v", err)
	}
	if spec["openapi"] != "3.1.0" {
		t.Fatalf("openapi version = %v, want 3.1.0", spec["openapi"])
	}

	// Verify structured validation error on missing parent_slug
	badPageReq := httptest.NewRequest(http.MethodPost, "/api/v1/pages", strings.NewReader(`{
		"title": "Orphan Child",
		"parent_slug": "does-not-exist"
	}`))
	badPageReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, badPageReq)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for missing parent_slug, got %d %s", rec.Code, rec.Body.String())
	}
	var valErr APIError
	if err := json.Unmarshal(rec.Body.Bytes(), &valErr); err != nil {
		t.Fatalf("decode structured 422 error: %v", err)
	}
	if valErr.Code != "page.parent_not_found" || valErr.Field != "parent_slug" || valErr.Hint == "" || valErr.Retryable {
		t.Fatalf("unexpected structured parent_slug error: %+v", valErr)
	}
}

func TestOpenAPISchemaNoDrift(t *testing.T) {
	// 1. Parse all non-test Go files in internal/api to collect every mux.HandleFunc("METHOD /api/v1...", ...)
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	registered := map[string]map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", e.Name(), err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 1 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "HandleFunc" {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			pattern := strings.Trim(lit.Value, `"`)
			parts := strings.SplitN(pattern, " ", 2)
			if len(parts) != 2 || !strings.HasPrefix(parts[1], "/api/v1") {
				return true
			}
			method := strings.ToLower(parts[0])
			path := parts[1]
			if registered[path] == nil {
				registered[path] = map[string]bool{}
			}
			registered[path][method] = true
			return true
		})
	}

	spec := BuildOpenAPISpec("")
	specBytes, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	specBytes = append(specBytes, '\n')

	// Normalize via JSON round-trip for clean map lookup
	var parsed map[string]any
	if err := json.Unmarshal(specBytes, &parsed); err != nil {
		t.Fatalf("unmarshal generated spec: %v", err)
	}
	pathsMap, ok := parsed["paths"].(map[string]any)
	if !ok {
		t.Fatalf("spec missing paths map")
	}

	// Check every registered route exists in OpenAPI spec
	for path, methods := range registered {
		rawOps, ok := pathsMap[path]
		if !ok {
			t.Errorf("registered route %q missing from OpenAPI spec", path)
			continue
		}
		opsMap, _ := rawOps.(map[string]any)
		for method := range methods {
			if _, ok := opsMap[method]; !ok {
				t.Errorf("registered route %s %s missing from OpenAPI spec", strings.ToUpper(method), path)
			}
		}
	}

	// Check OpenAPI spec has no stale paths/methods not registered in code
	for path, rawOps := range pathsMap {
		opsMap, _ := rawOps.(map[string]any)
		for method := range opsMap {
			if !registered[path][method] {
				t.Errorf("OpenAPI spec documents %s %s which is not registered in Handler", strings.ToUpper(method), path)
			}
		}
	}

	// 2. Compare against checked-in schemas/openapi.json
	repoRoot := filepath.Join("..", "..")
	openapiPath := filepath.Join(repoRoot, "schemas", "openapi.json")
	if os.Getenv("UPDATE_OPENAPI") == "1" {
		if err := os.WriteFile(openapiPath, specBytes, 0o644); err != nil {
			t.Fatalf("write schemas/openapi.json: %v", err)
		}
	}
	diskBytes, err := os.ReadFile(openapiPath)
	if err != nil {
		t.Fatalf("read schemas/openapi.json: %v (run UPDATE_OPENAPI=1 go test ./internal/api -run TestOpenAPISchemaNoDrift)", err)
	}
	var diskSpec map[string]any
	if err := json.Unmarshal(diskBytes, &diskSpec); err != nil {
		t.Fatalf("parse schemas/openapi.json: %v", err)
	}
	if !reflect.DeepEqual(parsed, diskSpec) {
		t.Fatalf("schemas/openapi.json drifted from BuildOpenAPISpec; run `UPDATE_OPENAPI=1 go test ./internal/api -run TestOpenAPISchemaNoDrift`")
	}

	// 3. Validate all checked-in schemas/*.schema.json are valid JSON with $schema
	schemaFiles, err := filepath.Glob(filepath.Join(repoRoot, "schemas", "*.schema.json"))
	if err != nil || len(schemaFiles) < 4 {
		t.Fatalf("expected at least 4 schemas/*.schema.json files, got %v (err=%v)", schemaFiles, err)
	}
	for _, sf := range schemaFiles {
		b, err := os.ReadFile(sf)
		if err != nil {
			t.Fatalf("read %s: %v", sf, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("invalid JSON in %s: %v", sf, err)
		}
		if _, ok := doc["$schema"].(string); !ok {
			t.Errorf("%s missing $schema", sf)
		}
	}
}
