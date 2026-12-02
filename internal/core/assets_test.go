package core

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAssetVersion(t *testing.T) {
	tmp := t.TempDir()
	f := filepath.Join(tmp, "bundle.js")
	if err := os.WriteFile(f, []byte("console.log('v1');"), 0o644); err != nil {
		t.Fatal(err)
	}
	t1 := time.Unix(1700000000, 0)
	if err := os.Chtimes(f, t1, t1); err != nil {
		t.Fatal(err)
	}

	v1 := AssetVersion(f)
	if v1 == "" || v1 == Version {
		t.Fatalf("expected file-based version token, got %q", v1)
	}

	// Updating file size changes token
	if err := os.WriteFile(f, []byte("console.log('v2-longer');"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, t1, t1); err != nil {
		t.Fatal(err)
	}
	v2 := AssetVersion(f)
	if v2 == v1 {
		t.Fatalf("expected token to change when size changes: v1=%q v2=%q", v1, v2)
	}

	// Updating mtime changes token
	t2 := time.Unix(1700000010, 0)
	if err := os.Chtimes(f, t2, t2); err != nil {
		t.Fatal(err)
	}
	v3 := AssetVersion(f)
	if v3 == v2 {
		t.Fatalf("expected token to change when mtime changes: v2=%q v3=%q", v2, v3)
	}

	// Missing file and directories fall back to Version
	if got := AssetVersion(filepath.Join(tmp, "missing.js")); got != Version {
		t.Errorf("missing file version = %q, want %q", got, Version)
	}
	if got := AssetVersion(tmp); got != Version {
		t.Errorf("directory version = %q, want %q", got, Version)
	}
	if got := AssetVersion(""); got != Version {
		t.Errorf("empty path version = %q, want %q", got, Version)
	}
}

func TestSafeAssetVersion(t *testing.T) {
	tmp := t.TempDir()
	sub := filepath.Join(tmp, "admin", "dist")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(sub, "editor.bundle.js")
	if err := os.WriteFile(f, []byte("bundle"), 0o644); err != nil {
		t.Fatal(err)
	}

	want := AssetVersion(f)
	if got := SafeAssetVersion(tmp, "/admin/dist/editor.bundle.js"); got != want {
		t.Errorf("SafeAssetVersion = %q, want %q", got, want)
	}
	if got := SafeAssetVersion(tmp, "/admin/dist/editor.bundle.js?foo=1#bar"); got != want {
		t.Errorf("SafeAssetVersion with query/fragment = %q, want %q", got, want)
	}
	if got := SafeAssetVersion(tmp, "/../etc/passwd"); got != Version {
		t.Errorf("traversal should fallback to Version, got %q", got)
	}
	if got := SafeAssetVersion("", "/admin/dist/editor.bundle.js"); got != Version {
		t.Errorf("empty root should fallback to Version, got %q", got)
	}
}

func TestAppendVersionQuery(t *testing.T) {
	cases := []struct {
		rawURL string
		ver    string
		want   string
	}{
		{"/admin/dist/editor.bundle.js", "abc-10", "/admin/dist/editor.bundle.js?v=abc-10"},
		{"/admin/dist/editor.bundle.js?foo=1", "abc-10", "/admin/dist/editor.bundle.js?foo=1&v=abc-10"},
		{"/admin/assets/icons.svg#logo", "abc-10", "/admin/assets/icons.svg?v=abc-10#logo"},
		{"/admin/assets/icons.svg?a=1#logo", "abc-10", "/admin/assets/icons.svg?a=1&v=abc-10#logo"},
		{"/admin/dist/editor.bundle.js", "", "/admin/dist/editor.bundle.js"},
	}
	for _, tc := range cases {
		if got := AppendVersionQuery(tc.rawURL, tc.ver); got != tc.want {
			t.Errorf("AppendVersionQuery(%q, %q) = %q, want %q", tc.rawURL, tc.ver, got, tc.want)
		}
	}
}
