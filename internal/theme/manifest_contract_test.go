package theme

import (
	"archive/zip"
	"bytes"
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

func TestThemeInstallZipRejectsIncompatibleBeforeReplacingActive(t *testing.T) {
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.9.0"

	themesDir := t.TempDir()
	buildZip := func(themeJSON string) []byte {
		t.Helper()
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		files := map[string]string{
			"mytheme/theme.json":          themeJSON,
			"mytheme/templates/base.html": "<html>{% block content %}{% endblock %}</html>",
			"mytheme/templates/home.html": "{% extends 'base.html' %}{% block content %}ok{% endblock %}",
			"mytheme/templates/post.html": "{% extends 'base.html' %}{% block content %}post{% endblock %}",
			"mytheme/templates/page.html": "{% extends 'base.html' %}{% block content %}page{% endblock %}",
		}
		for name, body := range files {
			w, err := zw.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	loader := NewLoader(themesDir, nil, nil)
	v1Zip := buildZip(`{"name":"My Theme","version":"1.0.0","api_version":1}`)
	if _, _, err := loader.InstallZip(v1Zip, "mytheme", false, "test"); err != nil {
		t.Fatalf("install valid v1 theme: %v", err)
	}

	// Attempt to replace with unsupported api_version -> must fail and preserve v1.0.0.
	badAPIZip := buildZip(`{"name":"My Theme","version":"2.0.0","api_version":99}`)
	if _, _, err := loader.InstallZip(badAPIZip, "mytheme", true, "test"); err == nil {
		t.Fatalf("expected incompatible api_version zip to fail")
	}
	loaded, err := loader.Load("mytheme")
	if err != nil || loaded.Version != "1.0.0" {
		t.Fatalf("existing theme was clobbered after incompatible api_version update: loaded=%+v err=%v", loaded, err)
	}

	// Attempt to replace with newer requires_typedock -> must fail and preserve v1.0.0.
	futureZip := buildZip(`{"name":"My Theme","version":"2.1.0","api_version":1,"requires_typedock":">=9.0.0"}`)
	if _, _, err := loader.InstallZip(futureZip, "mytheme", true, "test"); err == nil {
		t.Fatalf("expected incompatible requires_typedock zip to fail")
	}
	loaded, err = loader.Load("mytheme")
	if err != nil || loaded.Version != "1.0.0" {
		t.Fatalf("existing theme was clobbered after incompatible requires_typedock update: loaded=%+v err=%v", loaded, err)
	}
}
