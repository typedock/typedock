package main

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestCategoryPermalinkModeHubPagesAndPageHierarchyE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	cfg.AppBasePath = "/sub"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		AdminEmail:    "admin@example.com",
		AdminPassword: "supersecret123",
		AdminName:     "Admin",
		SiteName:      "Routing Site",
		WithDemo:      false,
	}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	noRedirect := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	base := srv.URL + "/sub"

	// Login
	resp, err := client.Get(base + "/admin/login")
	if err != nil {
		t.Fatalf("GET login: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(body))

	resp, err = client.PostForm(base+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("login failed: %v %d", err, resp.StatusCode)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf = extractCSRF(t, string(body))

	// 1. Switch General Settings to Category Permalink Mode
	resp, err = client.PostForm(base+"/admin/settings/general", url.Values{
		"_csrf_token":         {csrf},
		"site_name":           {"Routing Site"},
		"site_description":    {"Desc"},
		"site_language":       {"ja"},
		"admin_locale":        {"en"},
		"site_timezone":       {"Asia/Tokyo"},
		"home_mode":           {"archive"},
		"posts_archive_slug":  {"posts"},
		"posts_archive_label": {"Posts"},
		"post_permalink_mode": {"category"},
		"posts_per_page":      {"10"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("save general settings: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 2. Create category "guide" and then edit its Description
	resp, err = client.PostForm(base+"/admin/categories", url.Values{
		"_csrf_token": {csrf},
		"name":        {"Guide"},
		"slug":        {"guide"},
		"description": {"Initial desc"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create category: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	var catID string
	if err := database.QueryRow(`SELECT id FROM categories WHERE slug = 'guide'`).Scan(&catID); err != nil {
		t.Fatalf("lookup guide category: %v", err)
	}

	resp, err = client.PostForm(base+"/admin/categories/"+catID, url.Values{
		"_csrf_token": {csrf},
		"name":        {"Setup Guide"},
		"slug":        {"guide"},
		"description": {"Edited SEO guide introduction text."},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("update category: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 3. Create published post "install-go" in category "guide"
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token":    {csrf},
		"post_type":      {"post"},
		"title":          {"Deploy TypeDock on Shared Hosting"},
		"slug":           {"install-go"},
		"status":         {"published"},
		"category_ids[]": {catID},
		"body":           {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Fast static deployment."}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create post: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Verify /{category}/{slug} renders 200
	resp, err = http.Get(base + "/guide/install-go")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/guide/install-go: %v %d", err, resp.StatusCode)
	}
	postHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(postHTML), "Deploy TypeDock on Shared Hosting") || !strings.Contains(string(postHTML), "Setup Guide") {
		t.Fatalf("unexpected /sub/guide/install-go content")
	}

	// Verify /{category}/{slug}.md works
	resp, err = http.Get(base + "/guide/install-go.md")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/guide/install-go.md: %v %d", err, resp.StatusCode)
	}
	mdBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(mdBytes), "Deploy TypeDock on Shared Hosting") {
		t.Fatalf("unexpected markdown response: %s", string(mdBytes))
	}

	// Verify legacy /posts/install-go 301-redirects to /sub/guide/install-go
	resp, err = noRedirect.Get(base + "/posts/install-go")
	if err != nil {
		t.Fatalf("GET legacy /sub/posts/install-go: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/sub/guide/install-go" {
		t.Fatalf("expected 301 -> /sub/guide/install-go, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Verify /sub/guide renders automatic category archive with edited Description
	resp, err = http.Get(base + "/guide")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/guide: %v %d", err, resp.StatusCode)
	}
	catHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(catHTML), "Edited SEO guide introduction text.") || !strings.Contains(string(catHTML), "/sub/guide/install-go") {
		t.Fatalf("expected edited category description and post link on /sub/guide")
	}

	// Verify XML sitemaps use category permalink URLs
	resp, _ = http.Get(base + "/sitemap-posts.xml")
	smPosts, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(smPosts), "/sub/guide/install-go") {
		t.Fatalf("expected /sub/guide/install-go in sitemap-posts.xml, got: %s", string(smPosts))
	}

	// 4. Create a static Hub Page with slug "guide" + latest_posts(category="guide") block -> overrides /sub/guide!
	hubBody := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Custom SEO Hub Intro!"}]},{"type":"componentBlock","attrs":{"component":"latest_posts","params":{"title":"Guide Articles","count":5,"category":"guide"}}}]}`
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"title":       {"Complete Setup Hub"},
		"slug":        {"guide"},
		"status":      {"published"},
		"body":        {hubBody},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create hub page: %v %d", err, resp.StatusCode)
	}
	hubEditHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(hubEditHTML), "Hub Page override") {
		t.Fatalf("expected Hub Page override routing notice on hub page editor")
	}

	// /sub/guide now renders the static Hub Page AND embeds the category-filtered post list!
	resp, err = http.Get(base + "/guide")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET hub page /sub/guide: %v %d", err, resp.StatusCode)
	}
	hubPublicHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(hubPublicHTML), "Custom SEO Hub Intro!") || !strings.Contains(string(hubPublicHTML), "/sub/guide/install-go") {
		t.Fatalf("expected Hub Page content + filtered latest_posts link on /sub/guide")
	}

	// /sub/guide/install-go STILL serves the post cleanly!
	resp, err = http.Get(base + "/guide/install-go")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/guide/install-go after hub page: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 5. Hybrid Page Hierarchy: parent/child + direct '/' slug
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"title":       {"Company"},
		"slug":        {"company"},
		"status":      {"published"},
		"body":        {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Company Root"}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create company page: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	var companyID string
	if err := database.QueryRow(`SELECT id FROM posts WHERE post_type = 'page' AND slug = 'company'`).Scan(&companyID); err != nil {
		t.Fatalf("lookup company page: %v", err)
	}

	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"parent_id":   {companyID},
		"title":       {"About Us"},
		"slug":        {"about"},
		"status":      {"published"},
		"body":        {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"About Company Child"}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create child page: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"title":       {"Privacy Policy"},
		"slug":        {"legal/privacy"},
		"status":      {"published"},
		"body":        {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Direct Slash Legal Page"}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create direct slash page: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Verify /sub/company/about serves 200 with parent breadcrumb
	resp, err = http.Get(base + "/company/about")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/company/about: %v %d", err, resp.StatusCode)
	}
	childHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(childHTML), "About Company Child") || !strings.Contains(string(childHTML), "/sub/company") {
		t.Fatalf("expected child page content & parent breadcrumb on /sub/company/about")
	}

	// Verify /sub/legal/privacy serves 200
	resp, err = http.Get(base + "/legal/privacy")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/legal/privacy: %v %d", err, resp.StatusCode)
	}
	legalHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(legalHTML), "Direct Slash Legal Page") {
		t.Fatalf("expected direct slash page content on /sub/legal/privacy")
	}

	// 6. Verify collision warning when a static page path collides with a category post
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"title":       {"Shadow Page"},
		"slug":        {"guide/install-go"},
		"status":      {"draft"},
		"body":        {`{"type":"doc","content":[]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create colliding page: %v %d", err, resp.StatusCode)
	}
	collideHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(collideHTML), "URL collision:") {
		t.Fatalf("expected URL collision warning on page colliding with /guide/install-go")
	}
}
