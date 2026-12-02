package theme

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestRenderDefaultAndKinariThemes(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "TypeDock Demo",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "password123456",
		WithDemo:      true,
	}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}

	themesDir, err := filepath.Abs("../../themes")
	if err != nil {
		t.Fatalf("abs themes dir: %v", err)
	}

	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	catSvc := content.NewCategoryService(database)
	tagSvc := content.NewTagService(database)
	menuSvc := content.NewMenuService(database, siteSvc)
	userSvc := auth.NewService(database, "secret")
	slotSvc := component.NewSlotService(database)

	loader := NewLoader(themesDir, siteSvc, slotSvc)
	settingsSvc := NewSettingsService(siteSvc)
	engine := NewEngine(loader, settingsSvc, menuSvc, siteSvc)

	reg := component.NewRegistry()
	component.RegisterCoreComponents(reg, component.ProviderDeps{
		Posts:      postSvc,
		Categories: catSvc,
		Tags:       tagSvc,
		Menus:      menuSvc,
		Users:      userSvc,
		Site:       siteSvc,
	})
	compRenderer := component.NewRenderer(reg, slotSvc, engine)

	// 1. Discover both themes
	themes, err := loader.List()
	if err != nil || len(themes) < 2 {
		t.Fatalf("List() = %d themes, err=%v", len(themes), err)
	}

	// 2. Render default archive layout
	rc := &component.RenderContext{PageType: "archive", PostsArchiveSlug: "posts", BasePath: "/blog"}
	posts, _, _ := postSvc.List(content.PostFilter{PostType: "post", Status: "published", Limit: 10})
	if len(posts) == 0 {
		t.Fatal("expected seeded demo post")
	}

	htmlDefault, err := engine.RenderLayout("archive.html", map[string]any{
		"archive_title": "Posts",
		"posts": []map[string]any{
			{
				"title":        posts[0].Title,
				"excerpt":      posts[0].Excerpt,
				"url":          rc.URL("/posts/" + posts[0].Slug),
				"published_at": posts[0].PublishedAt,
				"date":         posts[0].PublishedAt[:10],
			},
		},
	}, compRenderer, rc)
	if err != nil {
		t.Fatalf("RenderLayout(default archive): %v", err)
	}
	if !strings.Contains(htmlDefault, "TypeDock Demo") || !strings.Contains(htmlDefault, "/blog/themes/default/assets/css/style.css?v=") {
		t.Errorf("default theme render unexpected:\n%s", htmlDefault)
	}
	if !strings.Contains(htmlDefault, "widget-latest-posts") || !strings.Contains(htmlDefault, "widget-categories") {
		t.Errorf("default sidebar slot missing core components:\n%s", htmlDefault)
	}

	// 3. Activate kinari, save custom accent color, verify --td-colors-accent CSS variable & home.html
	mKinari, err := loader.Activate("kinari", true)
	if err != nil {
		t.Fatalf("Activate(kinari): %v", err)
	}
	_ = settingsSvc.Save("kinari", map[string]map[string]any{
		"colors": {"accent": "#114488; body{display:none}"},
	})
	merged := settingsSvc.All(mKinari)
	cssVars := RenderCSSVariables(mKinari, merged)
	if !strings.Contains(cssVars, "--td-colors-accent: #114488  body display:none;") {
		t.Errorf("CSS sanitization/variable output unexpected:\n%s", cssVars)
	}

	htmlKinari, err := engine.RenderLayout("home.html", map[string]any{
		"posts": []map[string]any{
			{
				"title":       posts[0].Title,
				"excerpt":     posts[0].Excerpt,
				"url":         rc.URL("/posts/" + posts[0].Slug),
				"author_name": "Admin",
				"date":        posts[0].PublishedAt[:10],
			},
		},
	}, compRenderer, &component.RenderContext{PageType: "home", PostsArchiveSlug: "posts"})
	if err != nil {
		t.Fatalf("RenderLayout(kinari home): %v", err)
	}
	if !strings.Contains(htmlKinari, "--td-colors-accent:") || !strings.Contains(htmlKinari, "Latest stories") {
		t.Errorf("kinari home render unexpected:\n%s", htmlKinari)
	}
}

func TestEngineMtimeAutoReload(t *testing.T) {
	tmp := t.TempDir()
	defDir := filepath.Join(tmp, "default", "layouts")
	if err := os.MkdirAll(defDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(tmp, "default", "theme.json"), []byte(`{"name":"Test"}`), 0o644)
	tplPath := filepath.Join(defDir, "page.html")
	_ = os.WriteFile(tplPath, []byte(`<h1>V1</h1>`), 0o644)

	loader := NewLoader(tmp, nil, nil)
	engine := NewEngine(loader, NewSettingsService(nil), nil, nil)

	out1, err := engine.RenderLayout("page.html", nil, nil, nil)
	if err != nil || out1 != "<h1>V1</h1>" {
		t.Fatalf("first render = %q, err=%v", out1, err)
	}

	// Update template with bumped mtime
	_ = os.WriteFile(tplPath, []byte(`<h1>V2</h1>`), 0o644)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(tplPath, future, future)

	out2, err := engine.RenderLayout("page.html", nil, nil, nil)
	if err != nil || out2 != "<h1>V2</h1>" {
		t.Fatalf("reloaded render = %q, err=%v (want <h1>V2</h1>)", out2, err)
	}
}

func TestThemeAssetCacheBusting(t *testing.T) {
	tmp := t.TempDir()
	layoutsDir := filepath.Join(tmp, "default", "layouts")
	assetsDir := filepath.Join(tmp, "default", "assets", "css")
	if err := os.MkdirAll(layoutsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(tmp, "default", "theme.json"), []byte(`{"name":"Test"}`), 0o644)
	_ = os.WriteFile(filepath.Join(layoutsDir, "page.html"), []byte(`<link href="{{ asset('css/style.css') }}">`), 0o644)

	cssPath := filepath.Join(assetsDir, "style.css")
	_ = os.WriteFile(cssPath, []byte(`body{color:#111}`), 0o644)
	v1 := core.AssetVersion(cssPath)

	loader := NewLoader(tmp, nil, nil)
	engine := NewEngine(loader, NewSettingsService(nil), nil, nil)

	out1, err := engine.RenderLayout("page.html", nil, nil, &component.RenderContext{BasePath: "/blog"})
	if err != nil {
		t.Fatalf("first render: %v", err)
	}
	if want := `/blog/themes/default/assets/css/style.css?v=` + v1; !strings.Contains(out1, want) {
		t.Fatalf("first render = %q, want substring %q", out1, want)
	}

	_ = os.WriteFile(cssPath, []byte(`body{color:#222;background:#fff}`), 0o644)
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(cssPath, future, future)
	v2 := core.AssetVersion(cssPath)
	if v2 == v1 {
		t.Fatalf("expected updated asset version token to differ: %q", v2)
	}

	out2, err := engine.RenderLayout("page.html", nil, nil, &component.RenderContext{BasePath: "/blog"})
	if err != nil {
		t.Fatalf("second render: %v", err)
	}
	if want := `/blog/themes/default/assets/css/style.css?v=` + v2; !strings.Contains(out2, want) {
		t.Fatalf("second render = %q, want substring %q", out2, want)
	}
}
