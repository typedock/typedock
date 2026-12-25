package plugin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestLoadManifestAPIVersionAndRequiresTypeDock(t *testing.T) {
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.9.0"

	writeManifest := func(t *testing.T, body string) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "sample")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// Omitted api_version defaults to 1
	m, err := LoadManifest(writeManifest(t, `{"slug":"sample","name":"Sample","version":"1.0.0"}`))
	if err != nil {
		t.Fatalf("omitted api_version failed: %v", err)
	}
	if m.APIVersion != 1 {
		t.Fatalf("APIVersion = %d, want 1", m.APIVersion)
	}

	// Explicit api_version=1 and compatible requires_typedock pass
	if _, err := LoadManifest(writeManifest(t, `{"slug":"sample","name":"Sample","version":"1.0.0","api_version":1,"requires_typedock":">=0.9.0"}`)); err != nil {
		t.Fatalf("valid api_version and requires_typedock failed: %v", err)
	}

	// Unsupported api_version fails
	if _, err := LoadManifest(writeManifest(t, `{"slug":"sample","name":"Sample","version":"1.0.0","api_version":2}`)); err == nil {
		t.Fatalf("expected api_version=2 to fail")
	}

	// Unmet requires_typedock fails
	if _, err := LoadManifest(writeManifest(t, `{"slug":"sample","name":"Sample","version":"1.0.0","requires_typedock":">=2.0.0"}`)); err == nil {
		t.Fatalf("expected requires_typedock>=2.0.0 to fail on v0.9.0")
	}

	// seo.* site options must be readable by plugins (B51)
	for _, key := range []string{"seo.default_robots", "seo.default_og_image", "seo.twitter_handle", "seo.robots_disallow_all"} {
		if !isPluginAllowedSiteOption("sample", key) {
			t.Fatalf("expected %q to be allowed for plugins", key)
		}
	}
}
