package theme

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestThemeManifestAPIVersionAndRequiresTypeDock(t *testing.T) {
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.9.0"

	themesDir := t.TempDir()
	writeTheme := func(slug, body string) {
		t.Helper()
		dir := filepath.Join(themesDir, slug)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "theme.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeTheme("default-v", `{"name":"Default V","version":"1.0.0"}`)
	writeTheme("explicit-v1", `{"name":"Explicit V1","version":"1.0.0","api_version":1,"requires_typedock":">=0.9.0"}`)
	writeTheme("bad-api", `{"name":"Bad API","version":"1.0.0","api_version":2}`)
	writeTheme("future-td", `{"name":"Future TD","version":"1.0.0","requires_typedock":">=2.0.0"}`)

	loader := NewLoader(themesDir, nil, nil)
	m, err := loader.Load("default-v")
	if err != nil || m.APIVersion != 1 {
		t.Fatalf("default-v load: m=%+v err=%v", m, err)
	}
	if _, err := loader.Load("explicit-v1"); err != nil {
		t.Fatalf("explicit-v1 load failed: %v", err)
	}
	if _, err := loader.Load("bad-api"); err == nil {
		t.Fatalf("expected bad-api theme to fail")
	}
	if _, err := loader.Load("future-td"); err == nil {
		t.Fatalf("expected future-td theme to fail")
	}
}
