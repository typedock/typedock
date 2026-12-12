package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestUpdaterBundledPluginsVersionGatedSyncAndRollback(t *testing.T) {
	newBinary := []byte("ELF-FAKE-TYPEDOCK-v0.2.5")
	archiveBytes := makeTestTarGz(t, map[string][]byte{
		"typedock":                           newBinary,
		"public/admin/dist/editor.bundle.js": []byte("console.log('v0.2.5');"),
		// 1. Newer bundled plugin (1.0.0 -> 1.1.0): MUST update.
		"plugins/advanced-blocks/plugin.json": []byte(`{"slug":"advanced-blocks","name":"Advanced Blocks","version":"1.1.0","entry":"plugin.js"}`),
		"plugins/advanced-blocks/plugin.js":   []byte(`// v1.1.0 with faq_item`),
		// 2. Newly introduced bundled plugin (missing locally): MUST install.
		"plugins/new-official/plugin.json": []byte(`{"slug":"new-official","name":"New Official","version":"1.0.0","entry":"plugin.js"}`),
		"plugins/new-official/plugin.js":   []byte(`// brand new bundled plugin`),
		// 3. Same version bundled plugin (1.0.0 == 1.0.0): MUST skip (preserve local file).
		"plugins/form/plugin.json": []byte(`{"slug":"form","name":"Form","version":"1.0.0","entry":"plugin.js"}`),
		"plugins/form/plugin.js":   []byte(`// archive form should NOT overwrite`),
		// 4. Older archive version than local fork (local 2.0.0 > archive 1.1.0): MUST skip.
		"plugins/social/plugin.json": []byte(`{"slug":"social","name":"Social","version":"1.1.0","entry":"plugin.js"}`),
		"plugins/social/plugin.js":   []byte(`// archive social should NOT overwrite`),
		// 5. Invalid slug / traversal attempt: MUST ignore.
		"plugins/../escape/plugin.json": []byte(`{"version":"9.9.9"}`),
	})
	sum := sha256.Sum256(archiveBytes)
	sumHex := hex.EncodeToString(sum[:])
	archiveName := "typedock_0.2.5_linux_amd64.tar.gz"

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.2.5",
				Assets: []githubAsset{
					{
						Name:               archiveName,
						BrowserDownloadURL: srv.URL + "/dl/" + archiveName,
						Digest:             "sha256:" + sumHex,
					},
				},
			})
		case "/dl/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	publicDir := filepath.Join(tmp, "public")
	pluginsDir := filepath.Join(tmp, "plugins")
	_ = os.MkdirAll(filepath.Join(publicDir, "admin", "dist"), 0o755)
	_ = os.WriteFile(filepath.Join(publicDir, "admin", "dist", "editor.bundle.js"), []byte("console.log('v0.2.4');"), 0o644)

	writePlugin := func(slug, version, js string) {
		dir := filepath.Join(pluginsDir, slug)
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(`{"slug":"`+slug+`","version":"`+version+`","entry":"plugin.js"}`), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "plugin.js"), []byte(js), 0o644)
	}
	writePlugin("advanced-blocks", "1.0.0", "// v1.0.0 old")
	writePlugin("form", "1.0.0", "// local form untouched")
	writePlugin("social", "2.0.0", "// local custom fork 2.0.0")
	writePlugin("my-third-party", "0.5.0", "// user third-party plugin")

	binPath := filepath.Join(tmp, "typedock")
	oldBinary := []byte("ELF-FAKE-TYPEDOCK-v0.2.4")
	_ = os.WriteFile(binPath, oldBinary, 0o755)

	cfg := &core.Config{
		RootDir:           tmp,
		DataDir:           filepath.Join(tmp, "storage"),
		PublicDir:         publicDir,
		PluginsDir:        pluginsDir,
		UpdateManifestURL: srv.URL + "/releases/latest",
	}

	upd := NewUpdater(cfg)
	upd.HTTPClient = srv.Client()
	upd.AllowInsecureHTTP = true
	upd.Platform = "linux/amd64"

	check, err := upd.CheckLatest(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}

	res, err := upd.Apply(context.Background(), check, "", binPath)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}

	wantUpdated := []string{"advanced-blocks", "new-official"}
	if !reflect.DeepEqual(res.PluginsUpdated, wantUpdated) {
		t.Fatalf("PluginsUpdated = %v, want %v", res.PluginsUpdated, wantUpdated)
	}

	// Verify updated & newly installed plugins.
	if got, _ := os.ReadFile(filepath.Join(pluginsDir, "advanced-blocks", "plugin.js")); string(got) != "// v1.1.0 with faq_item" {
		t.Fatalf("advanced-blocks not updated: got %q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(pluginsDir, "new-official", "plugin.js")); string(got) != "// brand new bundled plugin" {
		t.Fatalf("new-official not installed: got %q", string(got))
	}
	// Verify skipped & third-party plugins were NOT touched.
	if got, _ := os.ReadFile(filepath.Join(pluginsDir, "form", "plugin.js")); string(got) != "// local form untouched" {
		t.Fatalf("same-version form plugin was overwritten: got %q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(pluginsDir, "social", "plugin.js")); string(got) != "// local custom fork 2.0.0" {
		t.Fatalf("newer local fork social plugin was overwritten: got %q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(pluginsDir, "my-third-party", "plugin.js")); string(got) != "// user third-party plugin" {
		t.Fatalf("third-party plugin was modified: got %q", string(got))
	}

	// Rollback must restore advanced-blocks to v1.0.0, remove new-official, and keep all other plugins untouched.
	if err := upd.Rollback(binPath); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}
	if got, _ := os.ReadFile(binPath); !bytes.Equal(got, oldBinary) {
		t.Fatalf("binary not rolled back")
	}
	if got, _ := os.ReadFile(filepath.Join(pluginsDir, "advanced-blocks", "plugin.js")); string(got) != "// v1.0.0 old" {
		t.Fatalf("advanced-blocks not rolled back: got %q", string(got))
	}
	if _, err := os.Stat(filepath.Join(pluginsDir, "new-official")); !os.IsNotExist(err) {
		t.Fatalf("expected newly installed bundled plugin to be removed on rollback, err=%v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(pluginsDir, "my-third-party", "plugin.js")); string(got) != "// user third-party plugin" {
		t.Fatalf("third-party plugin affected by rollback: got %q", string(got))
	}
}

func TestUpdaterBundledPluginsZipAndFailurePreservesState(t *testing.T) {
	newBinary := []byte("ELF-FCGI-v0.2.5")
	zipBytes := makeTestZip(t, map[string][]byte{
		"app.fcgi":                            newBinary,
		"admin/dist/editor.bundle.js":         []byte("console.log('v0.2.5');"),
		"plugins/advanced-blocks/plugin.json": []byte(`{"slug":"advanced-blocks","version":"1.1.0","entry":"plugin.js"}`),
		"plugins/advanced-blocks/plugin.js":   []byte(`// zip v1.1.0`),
	})
	sum := sha256.Sum256(zipBytes)
	sumHex := hex.EncodeToString(sum[:])
	archiveName := "typedock-fcgi_0.2.5_linux_amd64.zip"

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.2.5",
				Assets: []githubAsset{
					{
						Name:               archiveName,
						BrowserDownloadURL: srv.URL + "/dl/" + archiveName,
						Digest:             "sha256:" + sumHex,
					},
				},
			})
		case "/dl/" + archiveName:
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	pluginsDir := filepath.Join(tmp, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)
	_ = os.MkdirAll(filepath.Join(tmp, "admin", "dist"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, "admin", "dist", "editor.bundle.js"), []byte("console.log('v0.2.4');"), 0o644)

	// Place a regular file at plugins/advanced-blocks so plugin inspection deterministically fails before any live mutation.
	blockerPath := filepath.Join(pluginsDir, "advanced-blocks")
	_ = os.WriteFile(blockerPath, []byte("not-a-dir"), 0o644)

	binPath := filepath.Join(tmp, "app.fcgi")
	curBinary := []byte("ELF-FCGI-v0.2.4")
	prevBinary := []byte("ELF-FCGI-v0.2.3")
	_ = os.WriteFile(binPath, curBinary, 0o755)
	_ = os.WriteFile(binPath+".prev", prevBinary, 0o755)

	cfg := &core.Config{
		RootDir:           tmp,
		DataDir:           filepath.Join(tmp, "storage"),
		PublicDir:         tmp,
		PluginsDir:        pluginsDir,
		UpdateManifestURL: srv.URL + "/releases/latest",
	}
	upd := NewUpdater(cfg)
	upd.HTTPClient = srv.Client()
	upd.AllowInsecureHTTP = true
	upd.Platform = "linux/amd64"

	check, err := upd.CheckLatest(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}

	if _, err := upd.Apply(context.Background(), check, "", binPath); err == nil {
		t.Fatalf("expected Apply to fail when plugin target path is a regular file")
	}
	// Binary, .prev, and admin assets must remain completely untouched.
	if got, _ := os.ReadFile(binPath); !bytes.Equal(got, curBinary) {
		t.Fatalf("live binary modified on plugin staging failure")
	}
	if got, _ := os.ReadFile(binPath + ".prev"); !bytes.Equal(got, prevBinary) {
		t.Fatalf("previous binary backup overwritten on plugin staging failure")
	}
	if got, _ := os.ReadFile(filepath.Join(tmp, "admin", "dist", "editor.bundle.js")); string(got) != "console.log('v0.2.4');" {
		t.Fatalf("admin bundle modified on plugin staging failure")
	}

	// Remove blocker and verify zip update succeeds cleanly.
	_ = os.Remove(blockerPath)
	res, err := upd.Apply(context.Background(), check, "", binPath)
	if err != nil {
		t.Fatalf("Apply zip after removing blocker failed: %v", err)
	}
	if !reflect.DeepEqual(res.PluginsUpdated, []string{"advanced-blocks"}) {
		t.Fatalf("PluginsUpdated = %v, want [advanced-blocks]", res.PluginsUpdated)
	}
	if got, _ := os.ReadFile(filepath.Join(pluginsDir, "advanced-blocks", "plugin.js")); string(got) != "// zip v1.1.0" {
		t.Fatalf("zip plugin not installed: got %q", string(got))
	}
}

func TestBundledFormAndRedirectUpgradeFromPreviousRelease(t *testing.T) {
	// Ensure the actual bundled form and redirect manifests in this repo are strictly newer
	// than the previous release's ctx.db()-based versions (form 1.1.0, redirect 1.0.0) so
	// self-updates automatically replace old plugin.js implementations.
	repoPluginsDir := filepath.Join("..", "..", "plugins")
	archivePlugins := make(map[string]map[string][]byte)
	for _, slug := range []string{"form", "redirect"} {
		manifestBytes, err := os.ReadFile(filepath.Join(repoPluginsDir, slug, "plugin.json"))
		if err != nil {
			t.Fatalf("read repo %s/plugin.json: %v", slug, err)
		}
		jsBytes, err := os.ReadFile(filepath.Join(repoPluginsDir, slug, "plugin.js"))
		if err != nil {
			t.Fatalf("read repo %s/plugin.js: %v", slug, err)
		}
		archivePlugins[slug] = map[string][]byte{
			"plugin.json": manifestBytes,
			"plugin.js":   jsBytes,
		}
	}

	localPluginsDir := filepath.Join(t.TempDir(), "plugins")
	seedOld := func(slug, version string) {
		dir := filepath.Join(localPluginsDir, slug)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(`{"slug":"`+slug+`","version":"`+version+`","entry":"plugin.js"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "plugin.js"), []byte(`function boot(ctx){ ctx.db(); }`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	seedOld("form", "1.1.0")
	seedOld("redirect", "1.0.0")

	selected, err := selectBundledPluginsToSync(localPluginsDir, archivePlugins)
	if err != nil {
		t.Fatalf("selectBundledPluginsToSync: %v", err)
	}
	want := []string{"form", "redirect"}
	if !reflect.DeepEqual(selected, want) {
		t.Fatalf("selectBundledPluginsToSync = %v, want %v (previous release plugins must be upgraded)", selected, want)
	}
}
