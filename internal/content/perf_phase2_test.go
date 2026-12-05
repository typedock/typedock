package content

import (
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func openPhase2TestDB(t *testing.T) *db.DB {
	t.Helper()
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return database
}

func TestSiteServiceCacheCoherence(t *testing.T) {
	database := openPhase2TestDB(t)
	svc1 := NewSiteService(database)
	svc2 := NewSiteService(database)

	if err := svc1.Set("site.name", "Initial Site", "site"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got := svc1.Info().Name; got != "Initial Site" {
		t.Fatalf("svc1.Info().Name = %q, want Initial Site", got)
	}
	if got := svc2.Info().Name; got != "Initial Site" {
		t.Fatalf("svc2.Info().Name = %q, want Initial Site", got)
	}

	// Mutating via svc2 must invalidate svc1's cache immediately via DB generation counter.
	if err := svc2.Set("site.name", "Updated Via Svc2", "site"); err != nil {
		t.Fatalf("svc2.Set: %v", err)
	}
	if got := svc1.Info().Name; got != "Updated Via Svc2" {
		t.Fatalf("svc1.Info().Name after svc2.Set = %q, want Updated Via Svc2", got)
	}

	// Mutating via database.UpsertSiteOption must also invalidate caches immediately.
	if err := database.UpsertSiteOption("theme.active", "kinari", "theme"); err != nil {
		t.Fatalf("UpsertSiteOption: %v", err)
	}
	if got := svc1.Info().ActiveTheme; got != "kinari" {
		t.Fatalf("svc1.Info().ActiveTheme = %q, want kinari", got)
	}
}

func TestMenuResolveTreeBatchPreload(t *testing.T) {
	database := openPhase2TestDB(t)
	siteSvc := NewSiteService(database)
	postSvc := NewPostService(database)
	catSvc := NewCategoryService(database)
	menuSvc := NewMenuService(database, siteSvc)

	cat, err := catSvc.Create("Guides", "guides", "", "", 0)
	if err != nil {
		t.Fatalf("Create category: %v", err)
	}
	post, err := postSvc.Create(PostInput{
		PostType:    "post",
		Title:       "Hello World",
		Slug:        "hello-world",
		Status:      "published",
		CategoryIDs: []string{cat.ID},
	})
	if err != nil {
		t.Fatalf("Create post: %v", err)
	}
	page, err := postSvc.Create(PostInput{
		PostType: "page",
		Title:    "About Us",
		Slug:     "about",
		Status:   "published",
	})
	if err != nil {
		t.Fatalf("Create page: %v", err)
	}

	m, err := menuSvc.Create("Header", "header")
	if err != nil {
		t.Fatalf("Create menu: %v", err)
	}
	parentID := core.NewID()
	if err := menuSvc.ReplaceItems(m.ID, []*MenuItem{
		{ID: parentID, Label: "About", TargetType: "page", TargetID: page.ID},
		{Label: "Post Link", ParentID: parentID, TargetType: "post", TargetID: post.ID},
		{Label: "Category Link", TargetType: "category", TargetID: cat.ID},
		{Label: "Custom", TargetType: "custom", URL: "https://example.com"},
	}); err != nil {
		t.Fatalf("ReplaceItems: %v", err)
	}

	// Archive permalink mode
	roots, err := menuSvc.ResolveTree(m.ID)
	if err != nil {
		t.Fatalf("ResolveTree(archive): %v", err)
	}
	if len(roots) != 3 {
		t.Fatalf("len(roots) = %d, want 3", len(roots))
	}
	if roots[0].URL != "/about" {
		t.Errorf("page item URL = %q, want /about", roots[0].URL)
	}
	if len(roots[0].Children) != 1 || roots[0].Children[0].URL != "/posts/hello-world" {
		t.Errorf("child post URL = %+v, want /posts/hello-world", roots[0].Children)
	}
	if roots[1].URL != "/category/guides" {
		t.Errorf("category item URL = %q, want /category/guides", roots[1].URL)
	}
	if roots[2].URL != "https://example.com" {
		t.Errorf("custom item URL = %q, want https://example.com", roots[2].URL)
	}

	// Category permalink mode
	if err := siteSvc.Set("site.post_permalink_mode", PermalinkModeCategory, "site"); err != nil {
		t.Fatalf("Set permalink mode: %v", err)
	}
	roots2, err := menuSvc.ResolveTree(m.ID)
	if err != nil {
		t.Fatalf("ResolveTree(category): %v", err)
	}
	if roots2[0].Children[0].URL != "/guides/hello-world" {
		t.Errorf("category-mode post URL = %q, want /guides/hello-world", roots2[0].Children[0].URL)
	}
	if roots2[1].URL != "/guides" {
		t.Errorf("category-mode category URL = %q, want /guides", roots2[1].URL)
	}
}
