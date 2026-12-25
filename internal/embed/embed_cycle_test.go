package embed

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
)

func buildEmbedZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestEmbedInstallZipRejectsSelfAndMutualIncludeCycles(t *testing.T) {
	embedsDir := t.TempDir()
	loader := NewLoader(embedsDir)

	selfZip := buildEmbedZip(t, map[string]string{
		"embed.json":    `{"slug":"self-cycle","name":"Self Cycle","version":"1.0.0"}`,
		"template.html": `{% include "template.html" %}`,
	})
	if _, err := loader.InstallZip(selfZip, "self-cycle", false, "admin", nil); err == nil || !strings.Contains(err.Error(), "include") {
		t.Fatalf("expected self-include cycle error, got %v", err)
	}

	mutualZip := buildEmbedZip(t, map[string]string{
		"embed.json":    `{"slug":"mutual-cycle","name":"Mutual Cycle","version":"1.0.0"}`,
		"template.html": `{% include "b.html" %}`,
		"b.html":        `{% include "template.html" %}`,
	})
	if _, err := loader.InstallZip(mutualZip, "mutual-cycle", false, "admin", nil); err == nil || !strings.Contains(err.Error(), "include") {
		t.Fatalf("expected mutual-include cycle error, got %v", err)
	}
}

func TestEmbedRenderTemplateStopsOnCircularInclude(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "template.html"), []byte(`{% include "template.html" %}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Renderer{}
	_, err := r.renderTemplate(&Manifest{Slug: "loop", Dir: dir}, &Embed{Slug: "e1", Template: "loop"}, content.SiteInfo{Name: "Test"}, nil, "", "")
	if err == nil {
		t.Fatalf("expected circular include error, got nil")
	}
}
