package state_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/cli"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
	"github.com/typedock/typedock/internal/state"
	"github.com/typedock/typedock/internal/theme"
)

func newTestEngine(t *testing.T, env map[string]string) (*state.Engine, string) {
	t.Helper()
	rootDir := t.TempDir()
	dataDir := filepath.Join(rootDir, "data")
	themesDir := filepath.Join(rootDir, "themes")
	pluginsDir := filepath.Join(rootDir, "plugins")

	// Create two minimal themes ("default" and "kinari")
	for _, slug := range []string{"default", "kinari"} {
		dir := filepath.Join(themesDir, slug)
		if err := os.MkdirAll(filepath.Join(dir, "layouts"), 0o755); err != nil {
			t.Fatal(err)
		}
		manifest := `{
  "slug": "` + slug + `",
  "name": "` + slug + `",
  "version": "1.0.0",
  "slots": {"sidebar": {"label": "Sidebar"}},
  "settings": {
    "colors": {
      "label": "Colors",
      "fields": {
        "accent": {"type": "color", "label": "Accent", "default": "#111111"}
      }
    }
  }
}`
		if err := os.WriteFile(filepath.Join(dir, "theme.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	demoPlugDir := filepath.Join(pluginsDir, "demo-plugin")
	if err := os.MkdirAll(demoPlugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(demoPlugDir, "plugin.json"), []byte(`{"slug":"demo-plugin","name":"Demo Plugin","version":"1.0.0","entry":"plugin.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(demoPlugDir, "plugin.js"), []byte(`function boot(ctx) {}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &core.Config{
		RootDir:        rootDir,
		DataDir:        dataDir,
		ThemesDir:      themesDir,
		PluginsDir:     pluginsDir,
		DBDriver:       "sqlite",
		DBSQLitePath:   filepath.Join(dataDir, "test.db"),
		AppKey:         "test-app-key-32-bytes-0123456789",
		SessionSecret:  "test-session-secret-0123456789ab",
		UploadMaxBytes: 10 << 20,
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	catSvc := content.NewCategoryService(database)
	tagSvc := content.NewTagService(database)
	menuSvc := content.NewMenuService(database, siteSvc)
	slotSvc := component.NewSlotService(database)
	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	themeLoader := theme.NewLoader(themesDir, siteSvc, slotSvc)
	themeSettings := theme.NewSettingsService(siteSvc)
	extSvc := external.NewService(database, cfg.AppKey)
	compReg := component.NewRegistry()
	pluginMgr := plugin.NewManager(cfg, database, siteSvc, postSvc, catSvc, tagSvc, mediaSvc, compReg, slog.Default())
	pluginMgr.BindExternalService(extSvc)
	native.RegisterAll(pluginMgr)
	pluginMgr.BootAll()

	eng := &state.Engine{
		DB:            database,
		Config:        cfg,
		Site:          siteSvc,
		Posts:         postSvc,
		Categories:    catSvc,
		Tags:          tagSvc,
		Menus:         menuSvc,
		Slots:         slotSvc,
		ThemeLoader:   themeLoader,
		ThemeSettings: themeSettings,
		Plugins:       pluginMgr,
		External:      extSvc,
		LookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
	}
	return eng, rootDir
}

func TestApplyIdempotentDryRunPruneAndExportRoundTrip(t *testing.T) {
	env := map[string]string{
		"TYPEDOCK_SECRET_EXT_API_TOKEN": "super-secret-token-value",
		"TYPEDOCK_SECRET_WEBHOOK_SEC":   "whsec-1234567890",
		"TYPEDOCK_SECRET_PLUGIN_SECRET": "plugin-secret-value",
	}
	eng, workDir := newTestEngine(t, env)

	// Write external markdown file relative to state JSON.
	contentDir := filepath.Join(workDir, "content")
	if err := os.MkdirAll(contentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contentDir, "home.md"), []byte("# Welcome\n\nHello from Markdown!"), 0o644); err != nil {
		t.Fatal(err)
	}

	stateJSON := `{
  "apiVersion": "typedock/v1",
  "site": {
    "name": "Example Studio",
    "description": "Declarative TypeDock site",
    "language": "en",
    "home_mode": "page",
    "home_page_slug": "home",
    "posts_archive_slug": "blog",
    "posts_per_page": 12,
    "embed_allowed_hosts": ["speakerdeck.com", "www.docswell.com"],
    "seo": {
      "default_robots": "index, follow",
      "robots_disallow_all": false,
      "twitter_handle": "@example"
    }
  },
  "theme": {
    "slug": "kinari",
    "settings": {
      "colors": { "accent": "#0f766e" }
    }
  },
  "plugins": {
    "demo-plugin": {
      "enabled": true,
      "settings": {
        "retention_days": 14,
        "webhook_secret": "${env:TYPEDOCK_SECRET_PLUGIN_SECRET}"
      }
    }
  },
  "taxonomies": {
    "categories": [
      { "name": "Updates", "slug": "updates", "parent_slug": "news" },
      { "name": "News", "slug": "news", "description": "Company news" }
    ],
    "tags": [
      { "name": "Release", "slug": "release" }
    ]
  },
  "pages": {
    "items": [
      { "external_id": "docs-intro", "slug": "intro", "parent_slug": "docs", "title": "Intro", "status": "published", "body_markdown": "Intro guide" },
      { "external_id": "docs", "slug": "docs", "title": "Docs", "status": "published", "body_markdown": "Docs root" },
      { "external_id": "home", "slug": "home", "title": "Home", "status": "published", "body_markdown_file": "./content/home.md" }
    ]
  },
  "posts": {
    "items": [
      {
        "external_id": "launch-post",
        "slug": "launch",
        "title": "Launch Announcement",
        "status": "published",
        "body_markdown": "We launched!",
        "categories": ["news", "updates"],
        "tags": ["release"]
      }
    ]
  },
  "menus": {
    "header": {
      "name": "Main Nav",
      "items": [
        { "label": "Home", "page": "home" },
        { "label": "Docs", "page": "docs" },
        { "label": "Blog", "url": "/blog" }
      ]
    }
  },
  "slots": {
    "sidebar": {
      "items": [
        { "component": "search_form" },
        { "component": "latest_posts", "params": { "count": 5 } }
      ]
    }
  },
  "external_sources": {
    "items": [
      {
        "slug": "catalog",
        "name": "Product Catalog",
        "provider": "generic_json",
        "status": "active",
        "mount_path": "/catalog",
        "cache_ttl_seconds": 300,
        "config": { "url": "https://api.example.com/items" },
        "credentials": { "api_token": "${env:TYPEDOCK_SECRET_EXT_API_TOKEN}" },
        "revalidate_secret": "${env:TYPEDOCK_SECRET_WEBHOOK_SEC}"
      }
    ]
  }
}`

	statePath := filepath.Join(workDir, "site.json")
	if err := os.WriteFile(statePath, []byte(stateJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run on empty DB should succeed with exit code 2 (changes planned) and zero DB mutations.
	var dryOut, dryErr bytes.Buffer
	err := cli.RunApply([]string{"-file", statePath, "-dry-run", "-json"}, eng, &dryOut, &dryErr)
	if code := cli.ExitCode(err); code != 2 {
		t.Fatalf("dry-run exit code = %d (err=%v), want 2; stdout=%s stderr=%s", code, err, dryOut.String(), dryErr.String())
	}
	if strings.Contains(dryOut.String(), "super-secret-token-value") || strings.Contains(dryOut.String(), "plugin-secret-value") {
		t.Fatalf("dry-run leaked secret value: %s", dryOut.String())
	}
	if eng.Site.Info().Name == "Example Studio" {
		t.Fatal("dry-run mutated site.name in DB")
	}

	// 2. Apply to empty DB should succeed (exit code 0) and create the entire site.
	var applyOut, applyErr bytes.Buffer
	err = cli.RunApply([]string{"-file", statePath, "-json"}, eng, &applyOut, &applyErr)
	if err != nil {
		t.Fatalf("apply failed: %v; stdout=%s stderr=%s", err, applyOut.String(), applyErr.String())
	}

	// Verify DB state was actually applied.
	info := eng.Site.Info()
	if info.Name != "Example Studio" || info.ActiveTheme != "kinari" || info.HomeMode != "page" || info.HomePageID == "" {
		t.Fatalf("unexpected site info after apply: %+v", info)
	}
	homePage, err := eng.Posts.GetByID(info.HomePageID)
	if err != nil || homePage == nil || homePage.Slug != "home" || !strings.Contains(homePage.BodyMarkdown, "Hello from Markdown!") {
		t.Fatalf("unexpected home page: %+v, err=%v", homePage, err)
	}
	introPage, err := eng.Posts.GetBySlug("docs/intro", "page", false)
	if err != nil || introPage == nil || introPage.ParentID == "" {
		t.Fatalf("expected hierarchical page docs/intro, got %+v err=%v", introPage, err)
	}
	if !eng.Plugins.IsEnabled("demo-plugin") {
		t.Fatal("expected demo-plugin to be enabled")
	}
	if got := eng.Site.GetString("plugin.demo-plugin.webhook_secret", ""); got != "plugin-secret-value" {
		t.Fatalf("expected plugin secret stored, got %q", got)
	}

	// 3. Re-applying the identical file must be 100% noop (has_changes == false, exit code 0 even with -dry-run).
	var reDryOut, reDryErr bytes.Buffer
	err = cli.RunApply([]string{"-file", statePath, "-dry-run", "-json"}, eng, &reDryOut, &reDryErr)
	if err != nil {
		t.Fatalf("second dry-run expected exit 0 (all noop), got code=%d err=%v; stdout=%s", cli.ExitCode(err), err, reDryOut.String())
	}
	var reRes state.Result
	if err := json.Unmarshal(reDryOut.Bytes(), &reRes); err != nil {
		t.Fatalf("parse re-apply result: %v", err)
	}
	if reRes.HasChanges || reRes.Summary.Created != 0 || reRes.Summary.Updated != 0 || reRes.Summary.Deleted != 0 {
		t.Fatalf("expected all noop on second dry-run, got %+v", reRes)
	}

	// 4. Changing 1 field should report only that single diff in dry-run (exit code 2).
	modified := strings.Replace(stateJSON, `"Example Studio"`, `"Renamed Studio"`, 1)
	if err := os.WriteFile(statePath, []byte(modified), 0o644); err != nil {
		t.Fatal(err)
	}
	var oneDiffOut, oneDiffErr bytes.Buffer
	err = cli.RunApply([]string{"-file", statePath, "-dry-run", "-json"}, eng, &oneDiffOut, &oneDiffErr)
	if code := cli.ExitCode(err); code != 2 {
		t.Fatalf("expected exit 2 on single-field diff, got %d (%v)", code, err)
	}
	var oneRes state.Result
	if err := json.Unmarshal(oneDiffOut.Bytes(), &oneRes); err != nil {
		t.Fatal(err)
	}
	if oneRes.Summary.Updated != 1 || oneRes.Summary.Created != 0 || oneRes.Summary.Deleted != 0 {
		t.Fatalf("expected exactly 1 update, got %+v", oneRes.Summary)
	}

	// 5. Export state must mask secrets and round-trip with 0 changes!
	var exportOut, exportErr bytes.Buffer
	if err := cli.RunExportState([]string{"-json"}, eng, &exportOut, &exportErr); err != nil {
		t.Fatalf("export-state failed: %v", err)
	}
	exportedRaw := exportOut.String()
	for _, secret := range []string{"super-secret-token-value", "whsec-1234567890", "plugin-secret-value"} {
		if strings.Contains(exportedRaw, secret) {
			t.Fatalf("export-state leaked secret %q!", secret)
		}
	}
	if !strings.Contains(exportedRaw, state.RedactedPlaceholder) {
		t.Fatalf("expected redacted placeholder for plugin webhook_secret in export:\n%s", exportedRaw)
	}
	exportPath := filepath.Join(workDir, "exported.json")
	if err := os.WriteFile(exportPath, exportOut.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	var rtOut, rtErr bytes.Buffer
	err = cli.RunApply([]string{"-file", exportPath, "-dry-run", "-json"}, eng, &rtOut, &rtErr)
	if err != nil {
		t.Fatalf("round-trip dry-run of exported state expected 0 diff, got code=%d err=%v; stdout=%s", cli.ExitCode(err), err, rtOut.String())
	}

	// 6. Prune safety: without prune=true, extra tag is kept; with prune=true, extra tag is deleted.
	if _, err := eng.Tags.Create("Extra Tag", "extra-tag"); err != nil {
		t.Fatal(err)
	}
	noPruneDoc, err := state.ParseDocument([]byte(`{
		"apiVersion": "typedock/v1",
		"taxonomies": { "tags": [{ "name": "Release", "slug": "release" }] }
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng.Apply(noPruneDoc, workDir, false); err != nil || res.Summary.Deleted != 0 {
		t.Fatalf("without prune, expected 0 deleted, got res=%+v err=%v", res, err)
	}
	if extra, err := eng.Tags.GetBySlug("extra-tag"); err != nil || extra == nil {
		t.Fatalf("extra-tag should be preserved when prune=false")
	}

	pruneDoc, err := state.ParseDocument([]byte(`{
		"apiVersion": "typedock/v1",
		"taxonomies": { "prune": true, "tags": [{ "name": "Release", "slug": "release" }] }
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng.Apply(pruneDoc, workDir, false); err != nil || res.Summary.Deleted != 1 {
		t.Fatalf("with prune=true, expected 1 deleted, got res=%+v err=%v", res, err)
	}
	if extra, err := eng.Tags.GetBySlug("extra-tag"); err != nil || extra != nil {
		t.Fatalf("extra-tag should be deleted when prune=true")
	}
}

func TestApplyRejectsPlaintextSecretsAndPathTraversal(t *testing.T) {
	eng, workDir := newTestEngine(t, map[string]string{})

	// Plaintext credential in external_sources must be rejected.
	doc, err := state.ParseDocument([]byte(`{
		"apiVersion": "typedock/v1",
		"external_sources": {
			"items": [{
				"slug": "bad",
				"name": "Bad Source",
				"provider": "generic_json",
				"credentials": { "api_token": "hardcoded-secret" }
			}]
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Apply(doc, workDir, true)
	if err == nil || !res.HasErrors {
		t.Fatalf("expected error for plaintext credential, got res=%+v err=%v", res, err)
	}

	// Path traversal in body_markdown_file must be rejected.
	doc2, err := state.ParseDocument([]byte(`{
		"apiVersion": "typedock/v1",
		"pages": {
			"items": [{
				"external_id": "evil",
				"title": "Evil",
				"body_markdown_file": "../../etc/passwd"
			}]
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	res2, err := eng.Apply(doc2, workDir, true)
	if err == nil || !res2.HasErrors {
		t.Fatalf("expected error for path traversal, got res=%+v err=%v", res2, err)
	}
}

func TestStateLocaleGuardsAndExportWarning(t *testing.T) {
	engine, dir := newTestEngine(t, nil)
	original, err := engine.Posts.Create(content.PostInput{Title: "Keep English", Status: "published"})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Site.SetPublicLocale("ja", "日本語", true); err != nil {
		t.Fatal(err)
	}
	translated, err := engine.Posts.Create(content.PostInput{
		Title: "Keep Japanese", Locale: "ja", ExternalSource: "import", ExternalID: "translated",
	})
	if err != nil {
		t.Fatal(err)
	}
	collection := &state.ContentCollectionSpec{Prune: true, Items: []state.ContentItemSpec{
		{Title: "Unexpected write", ExternalSource: "import", ExternalID: "new"},
	}}
	doc := &state.Document{APIVersion: state.APIVersion, Posts: collection}
	ja := "ja"
	doc.Site = &state.SiteSpec{Language: &ja}
	if result, err := engine.Apply(doc, dir, false); err == nil || !result.HasErrors || len(result.Changes) != 1 {
		t.Fatalf("apply with different default language: %+v, %v", result, err)
	}
	if post, err := engine.Posts.GetByExternalID("import", "new"); err != nil || post != nil {
		t.Fatalf("rejected apply created content: %+v, %v", post, err)
	}

	doc.Site = nil
	collection.Items[0].ExternalID = "translated"
	if result, err := engine.Apply(doc, dir, false); err == nil || !result.HasErrors {
		t.Fatalf("apply matching a translated record: %+v, %v", result, err)
	}
	for _, want := range []*content.Post{original, translated} {
		post, err := engine.Posts.GetByID(want.ID)
		if err != nil || post == nil || post.Title != want.Title {
			t.Fatalf("apply changed existing content: %+v, %v", post, err)
		}
	}
	if err := engine.Site.SetPublicLocale("ja", "日本語", false); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := cli.RunExportState(nil, engine, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "only the default public language") ||
		!json.Valid(stdout.Bytes()) || strings.Contains(stdout.String(), "Keep Japanese") {
		t.Fatalf("export warning or JSON is incorrect: stderr=%s stdout=%s", &stderr, &stdout)
	}
}

func TestC08CoreModulesStateExportApplyCompatibility(t *testing.T) {
	env := map[string]string{
		"TYPEDOCK_SECRET_R2_ACCESS_KEY": "ak-demo-secret",
		"TYPEDOCK_SECRET_R2_KEY":        "r2-super-secret-value",
	}
	eng, workDir := newTestEngine(t, env)

	stateJSON := `{
  "apiVersion": "typedock/v1",
  "plugins": {
    "cloud-storage": {
      "enabled": true,
      "settings": {
        "endpoint": "https://acct.r2.cloudflarestorage.com",
        "region": "auto",
        "bucket": "typedock-media",
        "access_key": "${env:TYPEDOCK_SECRET_R2_ACCESS_KEY}",
        "secret_key": "${env:TYPEDOCK_SECRET_R2_KEY}",
        "path_style": "1"
      }
    },
    "image-optimizer": {
      "enabled": true,
      "settings": {
        "max_width": 1600,
        "jpeg_quality": 85
      }
    }
  }
}`
	statePath := filepath.Join(workDir, "core-modules.json")
	if err := os.WriteFile(statePath, []byte(stateJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	var applyOut, applyErr bytes.Buffer
	if err := cli.RunApply([]string{"-file", statePath, "-json"}, eng, &applyOut, &applyErr); err != nil {
		t.Fatalf("apply core module keys failed: %v; stdout=%s stderr=%s", err, applyOut.String(), applyErr.String())
	}

	if got := eng.Site.GetString("plugin.cloud-storage.bucket", ""); got != "typedock-media" {
		t.Fatalf("cloud-storage bucket = %q, want typedock-media", got)
	}
	if got := eng.Site.GetString("plugin.cloud-storage.secret_key", ""); got != "r2-super-secret-value" {
		t.Fatalf("cloud-storage secret_key = %q, want r2-super-secret-value", got)
	}
	if !native.IsImageOptimizerEnabled(eng.Site) {
		t.Fatal("expected image-optimizer enabled via legacy plugins.image-optimizer.enabled")
	}
	if got := eng.Site.GetInt("plugin.image-optimizer.max_width", 0); got != 1600 {
		t.Fatalf("image-optimizer max_width = %d, want 1600", got)
	}

	// Re-applying identical state file must be a 0-diff noop.
	var reDryOut, reDryErr bytes.Buffer
	if err := cli.RunApply([]string{"-file", statePath, "-dry-run", "-json"}, eng, &reDryOut, &reDryErr); err != nil {
		t.Fatalf("re-apply dry-run expected 0 diff, got err=%v stdout=%s", err, reDryOut.String())
	}

	// Export must include plugin.cloud-storage.* and plugin.image-optimizer.*, mask secret_key, and round-trip cleanly.
	var exportOut, exportErr bytes.Buffer
	if err := cli.RunExportState([]string{"-json"}, eng, &exportOut, &exportErr); err != nil {
		t.Fatalf("export-state failed: %v", err)
	}
	exported := exportOut.String()
	if strings.Contains(exported, "r2-super-secret-value") {
		t.Fatalf("export-state leaked cloud-storage secret_key:\n%s", exported)
	}
	if !strings.Contains(exported, `"cloud-storage"`) || !strings.Contains(exported, `"image-optimizer"`) || !strings.Contains(exported, state.RedactedPlaceholder) {
		t.Fatalf("expected cloud-storage & image-optimizer settings with redacted secret in export:\n%s", exported)
	}
	exportPath := filepath.Join(workDir, "exported-core.json")
	if err := os.WriteFile(exportPath, exportOut.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	var rtOut, rtErr bytes.Buffer
	if err := cli.RunApply([]string{"-file", exportPath, "-dry-run", "-json"}, eng, &rtOut, &rtErr); err != nil {
		t.Fatalf("round-trip dry-run of exported core module settings expected 0 diff, got err=%v stdout=%s", err, rtOut.String())
	}
}

func TestLegacyEnabledCoreModulesExportAndApplyToFreshDB(t *testing.T) {
	// 1. Legacy database where image-optimizer & cloud-storage were enabled exclusively via plugins.enabled
	//    with no explicit plugin.<slug>.enabled or other prefixed options.
	legacyEng, legacyDir := newTestEngine(t, nil)
	if err := legacyEng.Site.Set("plugins.enabled", []string{"image-optimizer", "cloud-storage"}, "plugins"); err != nil {
		t.Fatal(err)
	}
	if !native.IsImageOptimizerEnabled(legacyEng.Site) || !native.IsCloudStorageEnabled(legacyEng.Site) {
		t.Fatal("expected legacy plugins.enabled to activate both image-optimizer and cloud-storage")
	}

	// 2. Export state from legacy DB.
	var exportOut, exportErr bytes.Buffer
	if err := cli.RunExportState([]string{"-json"}, legacyEng, &exportOut, &exportErr); err != nil {
		t.Fatalf("export-state from legacy DB failed: %v", err)
	}
	exported := exportOut.String()
	if !strings.Contains(exported, `"image-optimizer"`) || !strings.Contains(exported, `"cloud-storage"`) {
		t.Fatalf("expected exported state to preserve effective enabled state for image-optimizer & cloud-storage:\n%s", exported)
	}
	exportPath := filepath.Join(legacyDir, "legacy-export.json")
	if err := os.WriteFile(exportPath, exportOut.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	// Dry-run back against the same legacy DB must report 0 changes.
	var sameDryOut, sameDryErr bytes.Buffer
	if err := cli.RunApply([]string{"-file", exportPath, "-dry-run", "-json"}, legacyEng, &sameDryOut, &sameDryErr); err != nil {
		t.Fatalf("same-DB dry-run expected 0 diff, got err=%v stdout=%s", err, sameDryOut.String())
	}

	// 3. Apply exported state to a clean fresh database.
	freshEng, _ := newTestEngine(t, nil)
	if !native.IsImageOptimizerEnabled(freshEng.Site) {
		t.Fatal("fresh DB must start with image-optimizer enabled by default")
	}
	if native.IsCloudStorageEnabled(freshEng.Site) {
		t.Fatal("fresh DB must start with cloud-storage disabled")
	}
	var applyOut, applyErr bytes.Buffer
	if err := cli.RunApply([]string{"-file", exportPath, "-json"}, freshEng, &applyOut, &applyErr); err != nil {
		t.Fatalf("apply exported legacy state to fresh DB failed: %v; stdout=%s stderr=%s", err, applyOut.String(), applyErr.String())
	}

	// 4. Verify effective activation states are preserved in the clean database.
	freshEng.Site.InvalidateCache()
	if !native.IsImageOptimizerEnabled(freshEng.Site) {
		t.Fatal("expected image-optimizer to remain enabled after applying exported legacy state to fresh DB")
	}
	if !native.IsCloudStorageEnabled(freshEng.Site) {
		t.Fatal("expected cloud-storage to remain enabled after applying exported legacy state to fresh DB")
	}

	// 5. Explicitly disabling image-optimizer via state apply turns it OFF on a fresh DB.
	disabledEng, disabledDir := newTestEngine(t, nil)
	disablePath := filepath.Join(disabledDir, "disable-optimizer.json")
	if err := os.WriteFile(disablePath, []byte(`{"apiVersion":"typedock/v1","plugins":{"image-optimizer":{"settings":{"enabled":"0"}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var disOut, disErr bytes.Buffer
	if err := cli.RunApply([]string{"-file", disablePath, "-json"}, disabledEng, &disOut, &disErr); err != nil {
		t.Fatalf("apply explicit image-optimizer disable failed: %v; stdout=%s stderr=%s", err, disOut.String(), disErr.String())
	}
	disabledEng.Site.InvalidateCache()
	if native.IsImageOptimizerEnabled(disabledEng.Site) {
		t.Fatal("expected explicit enabled=0 in state apply to disable image-optimizer")
	}
}
