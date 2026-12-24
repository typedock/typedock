package pkgstore

import (
	"archive/zip"
	"bytes"
	"testing"
)

func makeSecurityTestZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestExtractSafeZipRejectsDotfilesAndDisallowedExtensions(t *testing.T) {
	disallowed := []struct {
		name string
		file string
	}{
		{"htaccess", ".htaccess"},
		{"nested_dotfile", "assets/.env"},
		{"php_script", "shell.php"},
		{"phtml_script", "assets/backdoor.phtml"},
		{"shell_script", "run.sh"},
		{"cgi_script", "index.cgi"},
	}
	for _, tc := range disallowed {
		t.Run(tc.name, func(t *testing.T) {
			raw := makeSecurityTestZip(t, map[string]string{
				"embed.json":    `{"slug":"bad","name":"Bad"}`,
				"template.html": `<p>ok</p>`,
				tc.file:         `evil`,
			})
			if _, _, err := ExtractSafeZip(bytes.NewReader(raw), int64(len(raw)), "embed.json"); err == nil {
				t.Fatalf("expected ExtractSafeZip to reject %q", tc.file)
			}
		})
	}

	// Legitimate files must continue to pass.
	good := makeSecurityTestZip(t, map[string]string{
		"embed.json":        `{"slug":"good","name":"Good"}`,
		"template.html":     `<p>ok</p>`,
		"assets/style.css":  `body{}`,
		"assets/app.js":     `console.log(1)`,
		"assets/icon.svg":   `<svg/>`,
		"assets/font.woff2": `woff2`,
		"LICENSE":           `MIT`,
	})
	files, _, err := ExtractSafeZip(bytes.NewReader(good), int64(len(good)), "embed.json")
	if err != nil {
		t.Fatalf("expected valid package zip to succeed, got %v", err)
	}
	if len(files) != 7 {
		t.Fatalf("extracted %d files, want 7", len(files))
	}
}
