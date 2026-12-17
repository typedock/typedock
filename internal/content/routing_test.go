package content

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupRoutingDB(t *testing.T) (*PostService, *CategoryService, *SiteService) {
	t.Helper()
	tmp := t.TempDir()
	cfg, err := core.LoadConfig(tmp, filepath.Join(tmp, "storage"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return NewPostService(database), NewCategoryService(database), NewSiteService(database)
}

func TestSlugifyPathAndReservedRootSlugs(t *testing.T) {
	if got := SlugifyPath(" /Company / About Us/ ", "page"); got != "company/about-us" {
		t.Fatalf("SlugifyPath unexpected: %q", got)
	}
	if got := SlugifyPath("legal/privacy", "page"); got != "legal/privacy" {
		t.Fatalf("SlugifyPath unexpected: %q", got)
	}
	if !IsReservedRootSlug("admin") || !IsReservedRootSlug("admin/sub") || !IsReservedRootSlug("/api/v1") || !IsReservedRootSlug("llms.txt") {
		t.Fatal("expected reserved root slugs to be detected")
	}
	if IsReservedRootSlug("guide") || IsReservedRootSlug("company/about") {
		t.Fatal("unexpected reserved match for normal slugs")
	}
}

func TestPostAndCategoryPublicPaths(t *testing.T) {
	postWithCat := &Post{
		PostType:   "post",
		Slug:       "install-go",
		Categories: []*Category{{Slug: "guide", Name: "Guide"}},
	}
	postNoCat := &Post{PostType: "post", Slug: "hello"}
	page := &Post{ID: "pg-1", PostType: "page", Slug: "company/about"}
	homePage := &Post{ID: "pg-home", PostType: "page", Slug: "home"}

	archiveInfo := SiteInfo{PostsArchiveSlug: "blog", PostPermalinkMode: PermalinkModeArchive}
	if got := PostPublicPath(postWithCat, archiveInfo); got != "/blog/install-go" {
		t.Fatalf("archive mode post URL = %q", got)
	}
	if got := CategoryPublicPath("guide", archiveInfo); got != "/category/guide" {
		t.Fatalf("archive mode cat URL = %q", got)
	}
	if got := PostPublicPath(page, archiveInfo); got != "/company/about" {
		t.Fatalf("page URL = %q", got)
	}
	if got := PostPublicPath(homePage, archiveInfo); got != "/home" {
		t.Fatalf("non-static-home page URL = %q", got)
	}

	homePageInfo := SiteInfo{PostsArchiveSlug: "blog", PostPermalinkMode: PermalinkModeArchive, HomeMode: "page", HomePageID: "pg-home"}
	if got := PostPublicPath(homePage, homePageInfo); got != "/" {
		t.Fatalf("static home page URL = %q, want /", got)
	}
	if got := PostPublicPath(page, homePageInfo); got != "/company/about" {
		t.Fatalf("non-home page URL in static home mode = %q", got)
	}

	catInfo := SiteInfo{PostsArchiveSlug: "blog", PostPermalinkMode: PermalinkModeCategory}
	if got := PostPublicPath(postWithCat, catInfo); got != "/guide/install-go" {
		t.Fatalf("category mode post URL = %q", got)
	}
	if got := PostPublicPath(postNoCat, catInfo); got != "/blog/hello" {
		t.Fatalf("category mode uncategorized fallback URL = %q", got)
	}
	if got := CategoryPublicPath("guide", catInfo); got != "/guide" {
		t.Fatalf("category mode cat URL = %q", got)
	}
}

func TestHybridPageHierarchyAndCascade(t *testing.T) {
	posts, cats, _ := setupRoutingDB(t)

	// Reserved root slug must fail for both categories and pages
	if _, err := cats.Create("Admin", "admin", "", "", 0); err == nil {
		t.Fatal("expected reserved category slug error")
	}
	if _, err := posts.Create(PostInput{Title: "Bad", Slug: "admin/secret", PostType: "page", Status: "published"}); err == nil {
		t.Fatal("expected reserved page slug error")
	}

	// Option C1: direct '/' slug without parent page
	privacy, err := posts.Create(PostInput{
		Title:    "Privacy Policy",
		Slug:     "legal/privacy",
		PostType: "page",
		Status:   "published",
	})
	if err != nil {
		t.Fatalf("create direct slash page: %v", err)
	}
	if privacy.Slug != "legal/privacy" || privacy.ParentID != "" {
		t.Fatalf("unexpected direct slash page: slug=%q parent=%q", privacy.Slug, privacy.ParentID)
	}

	// Option C2: parent_id hierarchy + automatic prefixing + cascade rename
	company, err := posts.Create(PostInput{Title: "Company", Slug: "company", PostType: "page", Status: "published"})
	if err != nil {
		t.Fatalf("create parent page: %v", err)
	}
	about, err := posts.Create(PostInput{Title: "About", Slug: "about", PostType: "page", ParentID: company.ID, Status: "published"})
	if err != nil {
		t.Fatalf("create child page: %v", err)
	}
	if about.Slug != "company/about" {
		t.Fatalf("expected child slug company/about, got %q", about.Slug)
	}
	team, err := posts.Create(PostInput{Title: "Team", Slug: "team", PostType: "page", ParentID: about.ID, Status: "published"})
	if err != nil {
		t.Fatalf("create grandchild page: %v", err)
	}
	if team.Slug != "company/about/team" {
		t.Fatalf("expected grandchild slug company/about/team, got %q", team.Slug)
	}

	// Ancestor chain: [company, about]
	ancs := posts.PageAncestors(team)
	if len(ancs) != 2 || ancs[0].ID != company.ID || ancs[1].ID != about.ID {
		t.Fatalf("unexpected ancestors: %+v", ancs)
	}

	// Cycle prevention: company cannot have team as parent
	if _, err := posts.Update(company.ID, PostInput{Title: "Company", Slug: "company", PostType: "page", ParentID: team.ID, Status: "published"}); err == nil || !strings.Contains(err.Error(), "descendant") {
		t.Fatalf("expected cycle error, got: %v", err)
	}

	// Rename parent company -> corporate and verify cascade to child & grandchild
	if _, err := posts.Update(company.ID, PostInput{Title: "Corporate", Slug: "corporate", PostType: "page", Status: "published"}); err != nil {
		t.Fatalf("rename parent page: %v", err)
	}
	aboutAfter, _ := posts.GetByID(about.ID)
	teamAfter, _ := posts.GetByID(team.ID)
	if aboutAfter.Slug != "corporate/about" {
		t.Fatalf("expected cascaded child slug corporate/about, got %q", aboutAfter.Slug)
	}
	if teamAfter.Slug != "corporate/about/team" {
		t.Fatalf("expected cascaded grandchild slug corporate/about/team, got %q", teamAfter.Slug)
	}
}
