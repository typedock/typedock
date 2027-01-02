package plugin

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestInspectBundledPluginCapabilities(t *testing.T) {
	pluginsRoot := filepath.Join("..", "..", "plugins")
	cases := []struct {
		slug          string
		wantSource    bool
		wantBlocks    bool
		wantRedirect  bool
		wantEventHook bool
		wantAdminUI   bool
		wantPublic    bool
	}{
		{"github-docs", true, false, false, false, false, false},
		{"turnstile-captcha", false, true, false, false, true, true},
		{"advanced-blocks", false, true, false, false, true, false},
		{"social", false, true, false, false, true, false},
		{"form", false, true, false, false, true, true},
		{"redirect", false, false, true, false, true, false},
		{"translation-progress", false, false, false, true, true, false},
		{"simple-ai-writing", false, false, false, false, true, false},
	}

	for _, tc := range cases {
		man, err := LoadManifest(filepath.Join(pluginsRoot, tc.slug))
		if err != nil {
			t.Fatalf("LoadManifest(%s): %v", tc.slug, err)
		}
		caps := InspectManifestCapabilities(man)
		if caps.HasSource != tc.wantSource || caps.HasBlocks != tc.wantBlocks || caps.HasRedirect != tc.wantRedirect ||
			caps.HasEventHooks != tc.wantEventHook || caps.HasAdminUI != tc.wantAdminUI || caps.HasPublicRoute != tc.wantPublic {
			t.Errorf("%s: unexpected capability flags: %+v", tc.slug, caps)
		}
	}

	// Verify github-docs extracts its provider key even before being enabled.
	ghMan, err := LoadManifest(filepath.Join(pluginsRoot, "github-docs"))
	if err != nil {
		t.Fatal(err)
	}
	ghCaps := InspectManifestCapabilities(ghMan)
	if len(ghCaps.SourceProviders) != 1 || ghCaps.SourceProviders[0] != "github_docs" {
		t.Fatalf("github-docs SourceProviders = %v, want [github_docs]", ghCaps.SourceProviders)
	}

	// Verify advanced-blocks extracts all 4 registered blocks.
	abMan, err := LoadManifest(filepath.Join(pluginsRoot, "advanced-blocks"))
	if err != nil {
		t.Fatal(err)
	}
	abCaps := InspectManifestCapabilities(abMan)
	if len(abCaps.Components) != 4 {
		t.Fatalf("advanced-blocks Components = %v, want 4 blocks", abCaps.Components)
	}
}

func TestManagerListPrefersLiveRegistrationsForBootedPlugin(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	cfg.PluginsDir = filepath.Join(tmp, "plugins")
	plugDir := filepath.Join(cfg.PluginsDir, "cond-blocks")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifestJSON := `{"slug":"cond-blocks","name":"Conditional Blocks","version":"1.0.0","entry":"plugin.js"}`
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.json"), []byte(manifestJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	pluginJS := `
function init(ctx) {
  ctx.registerBlock("basic", "Basic", function () { return "<p>basic</p>"; });
  // ctx.registerBlock("commented_out", "Commented", function () { return ""; });
  if (String(ctx.getOption("advanced_enabled", "0")) === "1") {
    ctx.registerBlock("advanced", "Advanced", function () { return "<p>adv</p>"; });
  }
}
`
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.js"), []byte(pluginJS), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	site := content.NewSiteService(database)
	comps := component.NewRegistry()
	mgr := NewManager(cfg, database, site, nil, nil, nil, nil, comps, nil)

	findItem := func() PluginInfo {
		t.Helper()
		for _, it := range mgr.List() {
			if it.Manifest != nil && it.Manifest.Slug == "cond-blocks" {
				return it
			}
		}
		t.Fatal("cond-blocks not found in List()")
		return PluginInfo{}
	}

	// 1. Enable with advanced_enabled=0 -> live runtime must report ONLY ["basic"] (not "advanced" or commented-out).
	if err := mgr.Enable("cond-blocks"); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	it1 := findItem()
	if !it1.Capabilities.HasBlocks || !slices.Equal(it1.Capabilities.Components, []string{"basic"}) {
		t.Fatalf("expected live Components=[basic] with advanced disabled, got %+v", it1.Capabilities)
	}

	// 2. Flip advanced_enabled=1 and reload -> live runtime must report ["advanced", "basic"].
	if err := site.Set("plugin.cond-blocks.advanced_enabled", "1", "plugin:cond-blocks"); err != nil {
		t.Fatal(err)
	}
	mgr.BootAll()
	it2 := findItem()
	if !it2.Capabilities.HasBlocks || !slices.Equal(it2.Capabilities.Components, []string{"advanced", "basic"}) {
		t.Fatalf("expected live Components=[advanced basic] after reload, got %+v", it2.Capabilities)
	}

	// 3. Disable -> falls back to static inspection outside the lock.
	if err := mgr.Disable("cond-blocks"); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	it3 := findItem()
	if !it3.Capabilities.HasBlocks || len(it3.Capabilities.Components) == 0 {
		t.Fatalf("expected static fallback when disabled, got %+v", it3.Capabilities)
	}
}
