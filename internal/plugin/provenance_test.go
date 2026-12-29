package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/pkgstore"
)

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestProvenanceUpdateRemoveAndTamperProtectionFilesystem(t *testing.T) {
	mgr, cfg, database := setupPluginTestEnv(t)
	mgr.RegisterNative(&stubNativePlugin{slug: "backup"})

	// Bundled plugin on disk without provenance record -> OriginBundled, protected from remove/update.
	writeJSPlugin(t, cfg.PluginsDir, "form", `{"slug":"form","name":"Form","version":"2.0.1","entry":"plugin.js"}`, `function boot(ctx) {}`)
	// Unknown plugin on disk without provenance record -> OriginUnknown, protected.
	writeJSPlugin(t, cfg.PluginsDir, "manual-drop", `{"slug":"manual-drop","name":"Manual Drop","version":"1.0.0","entry":"plugin.js"}`, `function boot(ctx) {}`)

	// Install a registry-managed plugin v1.0.0.
	v1Zip := makeTestZip(t, map[string]string{
		"note-block/plugin.json": `{"slug":"note-block","name":"Note Block","version":"1.0.0","entry":"plugin.js"}`,
		"note-block/plugin.js":   `function boot(ctx) { ctx.setOption("saved_key", "keep"); ctx.kv.set("k1", "v1"); }`,
	})
	v2Zip := makeTestZip(t, map[string]string{
		"note-block/plugin.json": `{"slug":"note-block","name":"Note Block","version":"1.1.0","entry":"plugin.js"}`,
		"note-block/plugin.js":   `function boot(ctx) { ctx.setOption("saved_key", "keep-v2"); }`,
	})

	// Mismatched expected slug / version / sha256 must fail before saving.
	if _, err := mgr.InstallVerifiedPlugin(context.Background(), InstallRequest{
		RawZip:       v1Zip,
		Mode:         InstallModeNew,
		Origin:       OriginRegistry,
		ExpectedSlug: "wrong-slug",
	}); err == nil || !strings.Contains(err.Error(), "does not match expected") {
		t.Fatalf("expected slug mismatch error, got %v", err)
	}
	if _, err := mgr.InstallVerifiedPlugin(context.Background(), InstallRequest{
		RawZip:          v1Zip,
		Mode:            InstallModeNew,
		Origin:          OriginRegistry,
		ExpectedVersion: "9.9.9",
	}); err == nil || !strings.Contains(err.Error(), "does not match expected") {
		t.Fatalf("expected version mismatch error, got %v", err)
	}
	if _, err := mgr.InstallVerifiedPlugin(context.Background(), InstallRequest{
		RawZip:            v1Zip,
		Mode:              InstallModeNew,
		Origin:            OriginRegistry,
		ExpectedZipSHA256: strings.Repeat("0", 64),
	}); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}

	res, err := mgr.InstallVerifiedPlugin(context.Background(), InstallRequest{
		RawZip:            v1Zip,
		Mode:              InstallModeNew,
		Origin:            OriginRegistry,
		RegistryID:        "typedock-official",
		CatalogGen:        3,
		ExpectedSlug:      "note-block",
		ExpectedVersion:   "1.0.0",
		ExpectedZipSHA256: sha256Hex(v1Zip),
		Disclosures:       &Disclosures{PersonalData: "none"},
	})
	if err != nil {
		t.Fatalf("registry install v1.0.0: %v", err)
	}
	if res.Storage != "filesystem" || res.Provenance.Origin != OriginRegistry {
		t.Fatalf("unexpected install result: %+v", res)
	}

	// Verify ListManaged reports accurate origins offline.
	listed, err := mgr.ListManaged()
	if err != nil {
		t.Fatalf("ListManaged: %v", err)
	}
	originBySlug := map[string]string{}
	for _, item := range listed {
		originBySlug[item.Slug] = item.Origin
	}
	if originBySlug["backup"] != OriginNative || originBySlug["form"] != OriginBundled ||
		originBySlug["manual-drop"] != OriginUnknown || originBySlug["note-block"] != OriginRegistry {
		t.Fatalf("unexpected origins: %+v", originBySlug)
	}

	// Enable plugin so it writes option + KV, then verify enabled plugin cannot be updated or removed.
	if err := mgr.Enable("note-block"); err != nil {
		t.Fatalf("Enable note-block: %v", err)
	}
	if _, err := mgr.InstallVerifiedPlugin(context.Background(), InstallRequest{
		RawZip: v2Zip, Mode: InstallModeUpdate, Origin: OriginRegistry,
	}); !errors.Is(err, ErrPluginEnabled) {
		t.Fatalf("update while enabled = %v, want ErrPluginEnabled", err)
	}
	if err := mgr.RemoveManagedPlugin(context.Background(), "note-block"); !errors.Is(err, ErrPluginEnabled) {
		t.Fatalf("remove while enabled = %v, want ErrPluginEnabled", err)
	}

	// Disable plugin, test downgrade rejection, then update cleanly to 1.1.0.
	if err := mgr.Disable("note-block"); err != nil {
		t.Fatalf("Disable note-block: %v", err)
	}
	if _, err := mgr.InstallVerifiedPlugin(context.Background(), InstallRequest{
		RawZip: v1Zip, Mode: InstallModeUpdate, Origin: OriginRegistry,
	}); !errors.Is(err, ErrPluginDowngrade) {
		t.Fatalf("same-version update = %v, want ErrPluginDowngrade", err)
	}
	updRes, err := mgr.InstallVerifiedPlugin(context.Background(), InstallRequest{
		RawZip:          v2Zip,
		Mode:            InstallModeUpdate,
		Origin:          OriginRegistry,
		RegistryID:      "typedock-official",
		CatalogGen:      4,
		ExpectedSlug:    "note-block",
		ExpectedVersion: "1.1.0",
	})
	if err != nil {
		t.Fatalf("registry update to 1.1.0: %v", err)
	}
	if updRes.Manifest.Version != "1.1.0" {
		t.Fatalf("updated version = %q, want 1.1.0", updRes.Manifest.Version)
	}

	// Tamper with a file on disk: InspectPluginOrigin must flag modified and block update/remove.
	jsPath := filepath.Join(cfg.PluginsDir, "note-block", "plugin.js")
	origJS, err := os.ReadFile(jsPath)
	if err != nil {
		t.Fatalf("read plugin.js: %v", err)
	}
	if err := os.WriteFile(jsPath, append(origJS, []byte("\n// edited\n")...), 0o644); err != nil {
		t.Fatalf("tamper plugin.js: %v", err)
	}
	origin, modified, _, err := mgr.InspectPluginOrigin("note-block")
	if err != nil || !modified || origin != OriginManual {
		t.Fatalf("expected modified/manual after hand edit, got (%q, %v, %v)", origin, modified, err)
	}
	if err := mgr.RemoveManagedPlugin(context.Background(), "note-block"); !errors.Is(err, ErrPluginModified) {
		t.Fatalf("remove tampered = %v, want ErrPluginModified", err)
	}

	// Restore exact original bytes -> recognized as registry again -> remove succeeds and preserves KV/options.
	if err := os.WriteFile(jsPath, origJS, 0o644); err != nil {
		t.Fatalf("restore plugin.js: %v", err)
	}
	if err := mgr.RemoveManagedPlugin(context.Background(), "note-block"); err != nil {
		t.Fatalf("RemoveManagedPlugin: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(cfg.PluginsDir, "note-block")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected note-block directory deleted, err=%v", err)
	}
	if val, ok, err := NewPluginKV(database, "note-block").Get(context.Background(), "k1"); err != nil || !ok || val != "v1" {
		t.Fatalf("KV must be preserved after remove, got (%q, %v, %v)", val, ok, err)
	}
	if got := mgr.Site.GetString("plugin.note-block.saved_key", ""); got != "keep" {
		t.Fatalf("plugin option must be preserved after remove, got %q", got)
	}

	// Native, bundled, and unknown plugins must never be removed.
	for _, protected := range []string{"backup", "form", "manual-drop"} {
		if err := mgr.RemoveManagedPlugin(context.Background(), protected); !errors.Is(err, ErrPluginNotManaged) {
			t.Fatalf("remove %q = %v, want ErrPluginNotManaged", protected, err)
		}
	}
}

func TestProvenanceStatelessRemovePostSaveErrorAndConcurrency(t *testing.T) {
	mgr, cfg, database := setupPluginTestEnv(t)
	cfg.Stateless = true
	cfg.WorkDir = filepath.Join(t.TempDir(), "work")
	if err := cfg.EnsureWorkDirs(); err != nil {
		t.Fatalf("EnsureWorkDirs: %v", err)
	}
	storage := newMemKeyedStorage()
	store := pkgstore.NewStore(database, storage, cfg.EffectiveWorkDir())
	store.SyncGenFunc = func() string { return mgr.Site.SyncGen("packages") }
	mgr.PkgStore = store

	plugZip := makeTestZip(t, map[string]string{
		"cloud-note/plugin.json": `{"slug":"cloud-note","name":"Cloud Note","version":"1.0.0","entry":"plugin.js"}`,
		"cloud-note/plugin.js":   `function boot(ctx) {}`,
	})

	// 1. Concurrent new installs of the same slug: exactly one succeeds and one gets ErrPluginConflict.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := mgr.InstallVerifiedPlugin(context.Background(), InstallRequest{
				RawZip: plugZip,
				Mode:   InstallModeNew,
				Origin: OriginRegistry,
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	var okCount, conflictCount int
	for err := range errs {
		if err == nil {
			okCount++
		} else if errors.Is(err, ErrPluginConflict) {
			conflictCount++
		} else {
			t.Fatalf("unexpected concurrent install error: %v", err)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected 1 success and 1 conflict, got ok=%d conflict=%d", okCount, conflictCount)
	}

	// 2. Remove managed stateless plugin: deactivates and purges objects + DB rows.
	rel, err := store.GetActive(context.Background(), pkgstore.KindPlugin, "cloud-note")
	if err != nil || rel == nil {
		t.Fatalf("expected active release before remove: (%+v, %v)", rel, err)
	}
	sourceKey := rel.SourceKey
	if err := mgr.RemoveManagedPlugin(context.Background(), "cloud-note"); err != nil {
		t.Fatalf("stateless RemoveManagedPlugin: %v", err)
	}
	if activeAfter, err := store.GetActive(context.Background(), pkgstore.KindPlugin, "cloud-note"); err != nil || activeAfter != nil {
		t.Fatalf("expected no active release after remove: (%+v, %v)", activeAfter, err)
	}
	if storage.HasKey(sourceKey) {
		t.Fatalf("expected source.zip %q purged from object storage", sourceKey)
	}

	// 3. Post-save provenance write failure reports PostSaveProvenanceError without deleting saved release.
	mgr.beforeSaveProvenanceHook = func(_ string) error {
		return errors.New("simulated db write error")
	}
	defer func() { mgr.beforeSaveProvenanceHook = nil }()

	_, err = mgr.InstallVerifiedPlugin(context.Background(), InstallRequest{
		RawZip: plugZip,
		Mode:   InstallModeNew,
		Origin: OriginRegistry,
	})
	var provErr *PostSaveProvenanceError
	if !errors.As(err, &provErr) {
		t.Fatalf("expected PostSaveProvenanceError, got %T: %v", err, err)
	}
	if active, getErr := store.GetActive(context.Background(), pkgstore.KindPlugin, "cloud-note"); getErr != nil || active == nil {
		t.Fatalf("saved release must remain intact on PostSaveProvenanceError: (%+v, %v)", active, getErr)
	}
}

func TestRenderContextExposesPostUpdatedAtForLastUpdatedBlock(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)
	writeJSPlugin(t, cfg.PluginsDir, "last-updated", `{
		"slug": "last-updated",
		"name": "Last Updated Badge",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
function boot(ctx) {
	ctx.registerComponent("last_updated", "Last Updated", function(params, renderCtx) {
		var label = (params && params.label) || "Last updated";
		var updated = (renderCtx && renderCtx.post && renderCtx.post.updated_at) || "";
		if (!updated) return "";
		return '<p class="td-last-updated">' + ctx.escapeHtml(label) + ': <time datetime="' + ctx.escapeHtml(updated) + '">' + ctx.escapeHtml(updated.slice(0, 10)) + '</time></p>';
	}, {
		markdown: function(params, renderCtx) {
			var updated = (renderCtx && renderCtx.post && renderCtx.post.updated_at) || "";
			return updated ? ("_Last updated: " + updated.slice(0, 10) + "_") : "";
		}
	});
}
`)
	if err := mgr.Enable("last-updated"); err != nil {
		t.Fatalf("Enable last-updated: %v", err)
	}
	renderer := component.NewRenderer(mgr.Components, nil, nil)
	rc := &component.RenderContext{
		Post: &content.Post{
			ID:          "p1",
			Title:       "Hello",
			Slug:        "hello",
			PostType:    "post",
			PublishedAt: "2026-12-01T00:00:00Z",
			UpdatedAt:   "2026-12-29T03:00:00Z",
		},
	}
	htmlOut, err := renderer.Render("last_updated", map[string]any{"label": "Updated"}, rc)
	if err != nil {
		t.Fatalf("render last_updated: %v", err)
	}
	if !strings.Contains(htmlOut, `datetime="2026-12-29T03:00:00Z"`) || !strings.Contains(htmlOut, "Updated: <time") {
		t.Fatalf("unexpected last_updated HTML: %s", htmlOut)
	}
	mdOut, err := renderer.RenderMarkdown("last_updated", nil, rc)
	if err != nil || !strings.Contains(mdOut, "2026-12-29") {
		t.Fatalf("unexpected last_updated Markdown: (%q, %v)", mdOut, err)
	}
}
