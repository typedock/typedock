package plugin

import (
	"path/filepath"
	"testing"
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
