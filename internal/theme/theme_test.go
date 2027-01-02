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

	// 1. Discover bundled default theme
	themes, err := loader.List()
	if err != nil || len(themes) < 1 {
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

	// 3. Save custom accent color on default theme, verify --td-colors-accent CSS variable & home.html
	mDefault, err := loader.Activate("default", true)
	if err != nil {
		t.Fatalf("Activate(default): %v", err)
	}
	_ = settingsSvc.Save("default", map[string]map[string]any{
		"colors":   {"accent": "#114488; body{display:none}"},
		"advanced": {"custom_css": ".box > p { color: red; }</style><script>alert(1)</script>"},
	})
	merged := settingsSvc.All(mDefault)
	cssVars := RenderCSSVariables(mDefault, merged)
	if strings.Contains(cssVars, "display:none") || strings.Contains(cssVars, "--td-colors-accent:") {
		t.Errorf("malicious CSS value should be rejected:\n%s", cssVars)
	}
	_ = settingsSvc.Save("default", map[string]map[string]any{
		"colors":   {"accent": "#114488"},
		"advanced": {"custom_css": ".box > p { color: red; }</style><script>alert(1)</script>"},
	})
	merged = settingsSvc.All(mDefault)
	cssVars = RenderCSSVariables(mDefault, merged)
	if !strings.Contains(cssVars, "--td-colors-accent: #114488;") {
		t.Errorf("valid CSS variable output unexpected:\n%s", cssVars)
	}

	htmlHome, err := engine.RenderLayout("home.html", map[string]any{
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
		t.Fatalf("RenderLayout(default home): %v", err)
	}
	if !strings.Contains(htmlHome, "--td-colors-accent: #114488;") || !strings.Contains(htmlHome, "Latest stories") {
		t.Errorf("default home render unexpected:\n%s", htmlHome)
	}
	if strings.Contains(htmlHome, "<script>alert(1)") {
		t.Errorf("custom_css </style> breakout was not sanitized:\n%s", htmlHome)
	}

	searchHTML, err := engine.RenderLayout("search.html", map[string]any{
		"query": "<example>", "total_items": 2,
	}, compRenderer, &component.RenderContext{PageType: "search", Locale: "ja"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(searchHTML, `<html lang="ja" dir="ltr">`) ||
		!strings.Contains(searchHTML, "「&lt;example&gt;」の検索結果（2件）") ||
		!strings.Contains(searchHTML, `aria-label="検索"`) {
		t.Fatal("layout and included components did not render escaped Japanese translations")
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

func TestExcerptFilterAndKinariLedeBehavior(t *testing.T) {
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

	themesDir, err := filepath.Abs("../../themes")
	if err != nil {
		t.Fatalf("abs themes dir: %v", err)
	}
	siteSvc := content.NewSiteService(database)
	loader := NewLoader(themesDir, siteSvc, nil)
	if _, err := loader.Activate("default", false); err != nil {
		t.Fatalf("Activate(default): %v", err)
	}
	engine := NewEngine(loader, NewSettingsService(siteSvc), nil, siteSvc)

	bodyText := "これは本文の冒頭です。リード文が空の記事では単一記事ページに二重表示されず、一覧カードでは自動的に切り詰めて表示されます。"
	rc := &component.RenderContext{PageType: "post", PostsArchiveSlug: "posts"}

	// Single post without explicit excerpt: no .entry-lede, but <meta name="description"> falls back via seo.description.
	singleNoExcerpt, err := engine.RenderLayout("single.html", map[string]any{
		"seo": map[string]any{"description": content.TruncatePlainText(bodyText, 160)},
		"post": map[string]any{
			"title":         "No Excerpt",
			"excerpt":       "",
			"body_text":     bodyText,
			"rendered_body": "<p>" + bodyText + "</p>",
		},
	}, nil, rc)
	if err != nil {
		t.Fatalf("RenderLayout(single no excerpt): %v", err)
	}
	if strings.Contains(singleNoExcerpt, `class="entry-lede"`) {
		t.Fatalf("expected no .entry-lede when excerpt is empty:\n%s", singleNoExcerpt)
	}
	if !strings.Contains(singleNoExcerpt, `<meta name="description" content="`+bodyText+`">`) {
		t.Fatalf("expected meta description fallback from seo.Description:\n%s", singleNoExcerpt)
	}

	// Single post with explicit excerpt: .entry-lede is rendered.
	singleWithExcerpt, err := engine.RenderLayout("single.html", map[string]any{
		"post": map[string]any{
			"title":         "With Excerpt",
			"excerpt":       "著者が書いた導入リード文",
			"body_text":     bodyText,
			"rendered_body": "<p>" + bodyText + "</p>",
		},
	}, nil, rc)
	if err != nil {
		t.Fatalf("RenderLayout(single with excerpt): %v", err)
	}
	if !strings.Contains(singleWithExcerpt, `<p class="entry-lede">著者が書いた導入リード文</p>`) {
		t.Fatalf("expected .entry-lede when excerpt is explicitly set:\n%s", singleWithExcerpt)
	}

	// Archive card without explicit excerpt: falls back to body_text|excerpt:140.
	archiveHTML, err := engine.RenderLayout("archive.html", map[string]any{
		"posts": []map[string]any{
			{
				"title":     "No Excerpt",
				"excerpt":   "",
				"body_text": bodyText,
				"url":       "/posts/no-excerpt",
			},
		},
	}, nil, &component.RenderContext{PageType: "archive", PostsArchiveSlug: "posts"})
	if err != nil {
		t.Fatalf("RenderLayout(archive): %v", err)
	}
	if !strings.Contains(archiveHTML, `<p class="post-card-excerpt">`+bodyText+`</p>`) {
		t.Fatalf("expected archive card to fall back to body_text via excerpt filter:\n%s", archiveHTML)
	}

	// Verify |excerpt:140 truncates long body_text on archive cards.
	longBody := strings.Repeat("あ", 160)
	archiveLongHTML, err := engine.RenderLayout("archive.html", map[string]any{
		"posts": []map[string]any{
			{
				"title":     "Long Body",
				"excerpt":   "",
				"body_text": longBody,
				"url":       "/posts/long-body",
			},
		},
	}, nil, &component.RenderContext{PageType: "archive", PostsArchiveSlug: "posts"})
	if err != nil {
		t.Fatalf("RenderLayout(archive long): %v", err)
	}
	wantTrunc := `<p class="post-card-excerpt">` + strings.Repeat("あ", 140) + `...</p>`
	if !strings.Contains(archiveLongHTML, wantTrunc) {
		t.Fatalf("expected truncated excerpt %q in archive HTML:\n%s", wantTrunc, archiveLongHTML)
	}
}
