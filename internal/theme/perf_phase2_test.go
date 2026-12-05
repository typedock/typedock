package theme

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoaderManifestMtimeCacheAndOverrideDetection(t *testing.T) {
	tmp := t.TempDir()
	defLayouts := filepath.Join(tmp, "default", "layouts")
	customLayouts := filepath.Join(tmp, "custom", "layouts")
	if err := os.MkdirAll(defLayouts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(customLayouts, 0o755); err != nil {
		t.Fatal(err)
	}
	defManifest := filepath.Join(tmp, "default", "theme.json")
	customManifest := filepath.Join(tmp, "custom", "theme.json")
	_ = os.WriteFile(defManifest, []byte(`{"name":"Default V1"}`), 0o644)
	_ = os.WriteFile(customManifest, []byte(`{"name":"Custom V1"}`), 0o644)
	_ = os.WriteFile(filepath.Join(defLayouts, "page.html"), []byte(`<p>Default Page</p>`), 0o644)

	loader := NewLoader(tmp, nil, nil)
	m1, err := loader.Load("default")
	if err != nil || m1.Name != "Default V1" {
		t.Fatalf("Load V1 = %+v, err=%v", m1, err)
	}
	// Cached hit returns same pointer
	m1Cached, err := loader.Load("default")
	if err != nil || m1Cached != m1 {
		t.Fatalf("expected cached manifest pointer reuse")
	}

	// Updating theme.json with newer mtime invalidates cache immediately.
	_ = os.WriteFile(defManifest, []byte(`{"name":"Default V2"}`), 0o644)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(defManifest, future, future)
	m2, err := loader.Load("default")
	if err != nil || m2.Name != "Default V2" {
		t.Fatalf("Load V2 = %+v, err=%v", m2, err)
	}

	// Engine fallback to default + adding new active-theme override must immediately pick up override.
	eng := NewEngine(loader, NewSettingsService(nil), nil, nil)
	tpl1, err := eng.getTemplate("custom", "layouts/page.html")
	if err != nil {
		t.Fatalf("getTemplate fallback: %v", err)
	}
	out1, _ := tpl1.Execute(nil)
	if out1 != "<p>Default Page</p>" {
		t.Fatalf("out1 = %q, want <p>Default Page</p>", out1)
	}

	// Drop a new override file into custom/layouts/page.html
	_ = os.WriteFile(filepath.Join(customLayouts, "page.html"), []byte(`<p>Custom Override</p>`), 0o644)
	tpl2, err := eng.getTemplate("custom", "layouts/page.html")
	if err != nil {
		t.Fatalf("getTemplate override: %v", err)
	}
	out2, _ := tpl2.Execute(nil)
	if out2 != "<p>Custom Override</p>" {
		t.Fatalf("out2 = %q, want <p>Custom Override</p>", out2)
	}
}
