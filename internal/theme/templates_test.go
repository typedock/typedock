package theme

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestCustomTemplateDiscoveryAndResolution(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	siteSvc := content.NewSiteService(database)
	slotSvc := component.NewSlotService(database)

	themesDir, err := filepath.Abs("../../themes")
	if err != nil {
		t.Fatalf("abs themesDir: %v", err)
	}
	loader := NewLoader(themesDir, siteSvc, slotSvc)

	// 1. Built-in default theme discovers page-docs with label from theme.json
	opts := loader.ListCustomTemplates("page")
	foundDocs := false
	for _, o := range opts {
		if o.Name == "page-docs" && o.File == "page-docs.html" && o.Label == "Documentation" {
			foundDocs = true
		}
	}
	if !foundDocs {
		t.Fatalf("expected page-docs (Documentation) in default theme, got %#v", opts)
	}

	// 2. ResolveLayout validates and resolves existing custom templates, and falls back safely
	if got := loader.ResolveLayout("page", "page-docs"); got != "page-docs.html" {
		t.Fatalf("ResolveLayout(page, page-docs) = %q, want page-docs.html", got)
	}
	if got := loader.ResolveLayout("page", "page-docs.html"); got != "page-docs.html" {
		t.Fatalf("ResolveLayout(page, page-docs.html) = %q, want page-docs.html", got)
	}
	if got := loader.ResolveLayout("page", "page-nonexistent"); got != "page.html" {
		t.Fatalf("ResolveLayout(page, nonexistent) = %q, want page.html", got)
	}
	if got := loader.ResolveLayout("page", "../base"); got != "page.html" {
		t.Fatalf("ResolveLayout(page, ../base) = %q, want page.html", got)
	}
	if got := loader.ResolveLayout("post", "page-docs"); got != "single.html" {
		t.Fatalf("ResolveLayout(post, page-docs) = %q, want single.html", got)
	}

	// 3. Custom theme without its own page-docs.html still inherits default's page-docs.html
	// and can define its own single-landing.html with auto-formatted label.
	tmpThemes := t.TempDir()
	mustWrite := func(rel, body string) {
		full := filepath.Join(tmpThemes, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustWrite("default/theme.json", `{"name":"Default","templates":{"page-docs":"Documentation"}}`)
	mustWrite("default/layouts/page.html", `<p>default page</p>`)
	mustWrite("default/layouts/page-docs.html", `<p>default docs</p>`)
	mustWrite("custom/theme.json", `{"name":"Custom"}`)
	mustWrite("custom/layouts/single-full-width.html", `<p>wide post</p>`)

	customLoader := NewLoader(tmpThemes, siteSvc, slotSvc)
	if _, err := customLoader.Activate("custom", false); err != nil {
		t.Fatalf("Activate(custom): %v", err)
	}

	pageOpts := customLoader.ListCustomTemplates("page")
	if len(pageOpts) != 1 || pageOpts[0].Name != "page-docs" || pageOpts[0].Label != "Documentation" {
		t.Fatalf("expected fallback page-docs from default theme, got %#v", pageOpts)
	}
	postOpts := customLoader.ListCustomTemplates("post")
	if len(postOpts) != 1 || postOpts[0].Name != "single-full-width" || postOpts[0].Label != "Full Width" {
		t.Fatalf("expected single-full-width (Full Width), got %#v", postOpts)
	}
	if got := customLoader.ResolveLayout("post", "single-full-width"); got != "single-full-width.html" {
		t.Fatalf("ResolveLayout(post, single-full-width) = %q", got)
	}
}
