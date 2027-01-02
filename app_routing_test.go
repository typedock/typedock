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

	"github.com/typedock/typedock/internal/content"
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

func readAndCloseBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if closeErr != nil {
		t.Fatalf("close response body: %v", closeErr)
	}
	return string(b)
}

func TestStaticHomePageRedirectAndSitemapE2E(t *testing.T) {
	wd, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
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
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("database.Close: %v", err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		AdminEmail:    "admin@example.com",
		AdminPassword: "supersecret123",
		AdminName:     "Admin",
		SiteName:      "Static Home Site",
		WithDemo:      false,
	}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}
	if err := database.UpsertSiteOption("theme.active", "default", "theme"); err != nil {
		t.Fatalf("UpsertSiteOption theme.active: %v", err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	adminClient := &http.Client{Jar: jar}
	adminNoRedirect := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	anonNoRedirect := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	base := srv.URL + "/sub"

	// Login as admin
	resp, err := adminClient.Get(base + "/admin/login")
	if err != nil {
		t.Fatalf("GET login: %v", err)
	}
	csrf := extractCSRF(t, readAndCloseBody(t, resp))

	resp, err = adminClient.PostForm(base+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: err=%v status=%d", err, resp.StatusCode)
	}
	csrf = extractCSRF(t, readAndCloseBody(t, resp))

	// Create published "home" static page
	resp, err = adminClient.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"title":       {"Welcome Home"},
		"slug":        {"home"},
		"status":      {"published"},
		"body":        {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Static Home Content Body"}]}]}`},
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("create home page: err=%v status=%d", err, resp.StatusCode)
	}
	readAndCloseBody(t, resp)

	var homeID string
	if err := database.QueryRow(`SELECT id FROM posts WHERE post_type = 'page' AND slug = 'home'`).Scan(&homeID); err != nil {
		t.Fatalf("lookup home page id: %v", err)
	}

	// Create published child page under "home" -> /sub/home/details
	resp, err = adminClient.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"parent_id":   {homeID},
		"title":       {"Home Details"},
		"slug":        {"details"},
		"status":      {"published"},
		"body":        {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Child Page Under Home"}]}]}`},
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("create child page: err=%v status=%d", err, resp.StatusCode)
	}
	readAndCloseBody(t, resp)

	// Configure General Settings to use the "home" page as the static homepage
	resp, err = adminClient.PostForm(base+"/admin/settings/general", url.Values{
		"_csrf_token":         {csrf},
		"site_name":           {"Static Home Site"},
		"site_description":    {"Desc"},
		"site_language":       {"ja"},
		"admin_locale":        {"en"},
		"site_timezone":       {"Asia/Tokyo"},
		"home_mode":           {"page"},
		"home_page_id":        {homeID},
		"posts_archive_slug":  {"posts"},
		"posts_archive_label": {"Posts"},
		"post_permalink_mode": {"archive"},
		"posts_per_page":      {"10"},
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("save general settings: err=%v status=%d", err, resp.StatusCode)
	}
	readAndCloseBody(t, resp)

	// 1. Anonymous GET /sub/home -> 301 redirect to /sub/
	resp, err = anonNoRedirect.Get(base + "/home")
	if err != nil {
		t.Fatalf("GET /sub/home: %v", err)
	}
	readAndCloseBody(t, resp)
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/sub/" {
		t.Fatalf("anonymous GET /sub/home: got status %d location %q, want 301 -> /sub/", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 2. Anonymous GET /sub/home?preview=1 -> still 301 redirect to /sub/
	resp, err = anonNoRedirect.Get(base + "/home?preview=1")
	if err != nil {
		t.Fatalf("GET /sub/home?preview=1 (anon): %v", err)
	}
	readAndCloseBody(t, resp)
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/sub/" {
		t.Fatalf("anonymous GET /sub/home?preview=1: got status %d location %q, want 301 -> /sub/", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 3. Public GET /sub/ -> 200 with home.html layout (hero--home + body_class "home page")
	resp, err = anonNoRedirect.Get(base + "/")
	if err != nil {
		t.Fatalf("GET /sub/: %v", err)
	}
	homeHTML := readAndCloseBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sub/ status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(homeHTML, "Static Home Content Body") || !strings.Contains(homeHTML, "hero--home") || !strings.Contains(homeHTML, `class="home page `) {
		t.Fatalf("expected default home.html layout on /sub/, got:\n%s", homeHTML)
	}

	// 4. Logged-in admin GET /sub/home?preview=1 -> 200 with home.html + preview banner (no redirect)
	resp, err = adminNoRedirect.Get(base + "/home?preview=1")
	if err != nil {
		t.Fatalf("GET /sub/home?preview=1 (admin): %v", err)
	}
	previewHTML := readAndCloseBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin GET /sub/home?preview=1 status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(previewHTML, "td-preview-banner") || !strings.Contains(previewHTML, "hero--home") || !strings.Contains(previewHTML, "Static Home Content Body") {
		t.Fatalf("expected home.html preview on /sub/home?preview=1, got:\n%s", previewHTML)
	}

	// 5. Child page /sub/home/details remains accessible with 200 and does not duplicate Home breadcrumb
	resp, err = anonNoRedirect.Get(base + "/home/details")
	if err != nil {
		t.Fatalf("GET /sub/home/details: %v", err)
	}
	childHTML := readAndCloseBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sub/home/details status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(childHTML, "Child Page Under Home") {
		t.Fatalf("expected child page body on /sub/home/details")
	}
	if strings.Contains(childHTML, `/sub/home"`) {
		t.Fatalf("expected child page breadcrumbs not to link to /sub/home, got:\n%s", childHTML)
	}

	// 6. sitemap-pages.xml contains /sub/ and /sub/home/details, but omits /sub/home
	resp, err = anonNoRedirect.Get(base + "/sitemap-pages.xml")
	if err != nil {
		t.Fatalf("GET /sub/sitemap-pages.xml: %v", err)
	}
	sitemapXML := readAndCloseBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sub/sitemap-pages.xml status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(sitemapXML, "/sub/</loc>") {
		t.Fatalf("expected /sub/ in sitemap-pages.xml, got:\n%s", sitemapXML)
	}
	if !strings.Contains(sitemapXML, "/sub/home/details</loc>") {
		t.Fatalf("expected /sub/home/details in sitemap-pages.xml, got:\n%s", sitemapXML)
	}
	if strings.Contains(sitemapXML, "/sub/home</loc>") {
		t.Fatalf("expected /sub/home to be excluded from sitemap-pages.xml, got:\n%s", sitemapXML)
	}

	// 7. llms.txt points the home page to /sub/ rather than /sub/home
	resp, err = anonNoRedirect.Get(base + "/llms.txt")
	if err != nil {
		t.Fatalf("GET /sub/llms.txt: %v", err)
	}
	llmsTxt := readAndCloseBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sub/llms.txt status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(llmsTxt, "/sub/)") {
		t.Fatalf("expected /sub/ link in llms.txt, got:\n%s", llmsTxt)
	}
	if strings.Contains(llmsTxt, "/sub/home)") {
		t.Fatalf("expected /sub/home not to appear in llms.txt, got:\n%s", llmsTxt)
	}

	// 8. Admin edit screen for the static home page links "View Live" to /sub/
	resp, err = adminClient.Get(base + "/admin/posts/" + homeID + "/edit")
	if err != nil {
		t.Fatalf("GET admin edit home page: %v", err)
	}
	editHTML := readAndCloseBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET admin edit home page status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(editHTML, `href="/sub/"`) {
		t.Fatalf("expected admin edit page live link to point to /sub/")
	}
	if strings.Contains(editHTML, `href="/sub/home"`) {
		t.Fatalf("expected admin edit page live link not to point to /sub/home")
	}
}

func TestPublicTranslationsE2E(t *testing.T) {
	cfg := core.DefaultConfig(".")
	cfg.DataDir = t.TempDir()
	cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "locale.db")
	cfg.AppBasePath = "/blog"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	adminID, err := database.SeedInitial(db.SeedOptions{
		AdminEmail: "admin@example.test", AdminPassword: "publish-test-password", SiteLanguage: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	site := content.NewSiteService(database)
	categories := content.NewCategoryService(database)
	collision, err := categories.Create("Japanese", "ja", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := site.Set("site.post_permalink_mode", "category", "general"); err != nil {
		t.Fatal(err)
	}
	if err := site.SetPublicLocale("ja", "日本語", true); err == nil {
		t.Fatal("enabled a language that conflicts with a category permalink")
	}
	if err := categories.Delete(collision.ID); err != nil {
		t.Fatal(err)
	}
	if err := site.SetPublicLocale("ja", "日本語", true); err != nil {
		t.Fatal(err)
	}
	if err := site.Set("site.language", "ja", "general"); err == nil {
		t.Fatal("changed the configured default after setup")
	}
	posts := content.NewPostService(database)
	original, err := posts.Create(content.PostInput{Title: "English locale fixture", BodyMarkdown: "English body", Slug: "hello", AuthorID: adminID, Status: "published"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := posts.Create(content.PostInput{
		Title: "Japanese locale fixture", BodyMarkdown: "Japanese body", Slug: "hello", AuthorID: adminID,
		Status: "published", Locale: "ja", TranslationGroupID: original.TranslationGroupID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := posts.Create(content.PostInput{Title: "Untranslated locale fixture", Slug: "untranslated", AuthorID: adminID, Status: "published"}); err != nil {
		t.Fatal(err)
	}

	handler, _, _, err := buildApp(cfg, database, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path         string
		status       int
		want, absent string
	}{
		{"/blog/posts/hello", 200, "English locale fixture", "Japanese locale fixture"},
		{"/blog/ja/posts/hello", 200, "Japanese locale fixture", "English locale fixture"},
		{"/blog/ja/posts/hello", 200, `hreflang="en" href="http://example.com/blog/posts/hello"`, ""},
		{"/blog/ja/search?q=locale", 200, `action="/blog/ja/search"`, "English locale fixture"},
		{"/blog/ja/posts/hello.md", 200, "Japanese body", "English body"},
		{"/blog/ja/feed.xml", 200, "/blog/ja/posts/hello", "English locale fixture"},
		{"/blog/ja/llms.txt", 200, "/blog/ja/posts/hello.md", "English locale fixture"},
		{"/blog/ja/posts/untranslated", 404, `href="/blog/posts/untranslated"`, "Untranslated locale fixture"},
		{"/blog/ja/posts/untranslated.md", 404, "", "Untranslated locale fixture"},
		{"/blog/ja//admin/dashboard", 404, "", "Dashboard"},
		{"/blog/sitemap-posts.xml", 200, `<xhtml:link rel="alternate" hreflang="ja" href="http://example.com/blog/ja/posts/hello"`, ""},
	} {
		t.Run(tc.path+" "+tc.want, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.com"+tc.path, nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) || (tc.absent != "" && strings.Contains(w.Body.String(), tc.absent)) {
				t.Fatalf("GET %s returned %d, want %d and body containing %q without %q", tc.path, w.Code, tc.status, tc.want, tc.absent)
			}
		})
	}
}

func TestUntranslatedContentFallbackE2E(t *testing.T) {
	cfg := core.DefaultConfig(".")
	cfg.DataDir = t.TempDir()
	cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "fallback.db")
	cfg.AppBasePath = "/blog"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	adminID, err := database.SeedInitial(db.SeedOptions{
		AdminEmail: "admin@example.test", AdminPassword: "fallback-test-password", SiteLanguage: "en", ActiveTheme: "default",
	})
	if err != nil {
		t.Fatal(err)
	}
	site := content.NewSiteService(database)
	if err := site.SetPublicLocale("ja", "日本語", true); err != nil {
		t.Fatal(err)
	}
	if err := site.Set("site.post_permalink_mode", "category", "general"); err != nil {
		t.Fatal(err)
	}
	cat, err := content.NewCategoryService(database).Create("Docs", "docs", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}

	posts := content.NewPostService(database)
	create := func(in content.PostInput) *content.Post {
		t.Helper()
		in.AuthorID = adminID
		post, err := posts.Create(in)
		if err != nil {
			t.Fatal(err)
		}
		return post
	}
	gated := create(content.PostInput{
		Title: "Original language article", Slug: "entry", PostType: "post", Status: "published",
		Body:         makeGatedPostBody("Original teaser", map[string]any{"passcode": "fallback-pass"}, "", "FALLBACK_LOCKED_BODY", false),
		CanonicalURL: "https://canonical.example.test/override", CategoryIDs: []string{cat.ID},
	})
	create(content.PostInput{Title: "English page", Slug: "about", BodyMarkdown: "Original page body", PostType: "page", Status: "published"})
	create(content.PostInput{Title: "Draft article", Slug: "draft", PostType: "post", Status: "draft"})
	home := create(content.PostInput{Title: "English homepage", Slug: "front", PostType: "page", Status: "published"})
	create(content.PostInput{
		Title: "Shadowed article", Slug: "shadowed", PostType: "post", Status: "published",
		CategoryIDs: []string{cat.ID},
	})
	create(content.PostInput{
		Title: "Page owning the default path", Slug: "docs/shadowed", PostType: "page", Status: "published",
	})
	other := create(content.PostInput{Title: "English guide", Slug: "guide", PostType: "post", Status: "published"})
	create(content.PostInput{
		Title: "Japanese guide", Slug: "guide-japanese", PostType: "post", Status: "published",
		Locale: "ja", TranslationGroupID: other.TranslationGroupID,
	})
	if err := site.SetMany("general", []content.Option{
		{Key: "site.home_mode", Value: "page"},
		{Key: "site.home_page_id", Value: home.ID},
	}); err != nil {
		t.Fatal(err)
	}
	handler, _, authSvc, err := buildApp(cfg, database, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path string, form url.Values, cookies []*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://example.com"+path, strings.NewReader(form.Encode()))
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}
	const articlePath = "/blog/ja/docs/entry"
	if res := send(http.MethodGet, articlePath, nil, nil); res.Code != http.StatusNotFound {
		t.Fatalf("strict mode status = %d", res.Code)
	}
	session := httptest.NewRecorder()
	sessionReq := httptest.NewRequest(http.MethodGet, "/blog/admin/settings/general", nil)
	sessionReq = sessionReq.WithContext(core.WithBasePath(sessionReq.Context(), "/blog"))
	if _, err := authSvc.CreateSession(session, sessionReq, adminID); err != nil {
		t.Fatal(err)
	}
	sessionResult := session.Result()
	defer func() {
		if err := sessionResult.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	const settingsPath = "/blog/admin/settings/general"
	settings := send(http.MethodGet, settingsPath, nil, sessionResult.Cookies())
	if settings.Code != http.StatusOK || !strings.Contains(settings.Body.String(), `value="404" selected`) {
		t.Fatal("general settings should display 404 as the default")
	}
	settingsResult := settings.Result()
	defer func() {
		if err := settingsResult.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	settingCookies := append(sessionResult.Cookies(), settingsResult.Cookies()...)
	saved := send(http.MethodPost, settingsPath, url.Values{
		"_csrf_token":              {extractCSRF(t, settings.Body.String())},
		"missing_translation_mode": {"fallback"}, "site_name": {"TypeDock"},
		"home_mode": {"page"}, "home_page_id": {home.ID},
		"post_permalink_mode": {"category"}, "posts_archive_slug": {"posts"},
		"posts_per_page": {"10"}, "posts_archive_label": {"Posts"},
	}, settingCookies)
	if saved.Code != http.StatusFound || saved.Header().Get("Location") != settingsPath {
		t.Fatalf("saving fallback settings returned HTTP %d", saved.Code)
	}
	if res := send(http.MethodGet, settingsPath, nil, settingCookies); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `value="fallback" selected`) {
		t.Fatal("general settings should display the saved fallback mode")
	}

	for _, tc := range []struct {
		path, canonical, want string
		status                int
	}{
		{articlePath, "http://example.com/blog/docs/entry", "Original teaser", http.StatusOK},
		{"/blog/ja/about", "http://example.com/blog/about", "Original page body", http.StatusOK},
		{"/blog/ja/", "http://example.com/blog/", "English homepage", http.StatusOK},
		{"/blog/ja/posts/draft", "", "", http.StatusNotFound},
		{"/blog/ja/posts/guide", "", "/blog/ja/posts/guide-japanese", http.StatusNotFound},
		{"/blog/ja/wrong/entry", "", "", http.StatusNotFound},
		{"/blog/ja/docs/shadowed", "http://example.com/blog/docs/shadowed", "Page owning the default path", http.StatusOK},
		{articlePath + "?preview=1", "", "", http.StatusNotFound},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res := send(http.MethodGet, tc.path, nil, nil)
			body := res.Body.String()
			if res.Code != tc.status || !strings.Contains(body, tc.want) {
				t.Fatalf("got HTTP %d, expected %d and %q in body", res.Code, tc.status, tc.want)
			}
			if tc.canonical != "" && (!strings.Contains(body, `<link rel="canonical" href="`+tc.canonical+`">`) ||
				strings.Contains(body, `rel="alternate" hreflang=`) || !strings.Contains(body, `class="translation-fallback container"`)) {
				t.Fatal("fallback HTML is missing its original canonical or language notice, or advertises hreflang")
			}
			if strings.Contains(body, "FALLBACK_LOCKED_BODY") {
				t.Fatal("fallback exposed gated content to a visitor")
			}
		})
	}

	res := send(http.MethodGet, articlePath, nil, nil)
	if res.Header().Get("Cache-Control") != "private, no-store" || !strings.Contains(res.Header().Get("Vary"), "Cookie") ||
		!strings.Contains(res.Body.String(), `name="return_to" value="`+articlePath+`"`) {
		t.Fatal("HTML fallback failed to preserve the reader gate cache policy or localized return URL")
	}
	md := send(http.MethodGet, articlePath+".md", nil, nil)
	if md.Code != http.StatusOK || md.Header().Get("Content-Language") != "en" ||
		md.Header().Get("Link") != `<http://example.com/blog/docs/entry.md>; rel="canonical"` ||
		md.Header().Get("Cache-Control") != "private, no-store" || !strings.Contains(md.Body.String(), "Original teaser") ||
		strings.Contains(md.Body.String(), "FALLBACK_LOCKED_BODY") {
		t.Fatal("Markdown did not render a locked, canonical fallback")
	}

	unlock := send(http.MethodPost, "/blog/_reader/unlock", url.Values{
		"post_id": {gated.ID}, "passcode": {"fallback-pass"}, "return_to": {articlePath},
	}, nil)
	if unlock.Code != http.StatusSeeOther || unlock.Header().Get("Location") != articlePath {
		t.Fatalf("reader unlock returned %d and Location %q", unlock.Code, unlock.Header().Get("Location"))
	}
	unlockResponse := unlock.Result()
	defer func() {
		if err := unlockResponse.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, path := range []string{articlePath, articlePath + ".md"} {
		res := send(http.MethodGet, path, nil, unlockResponse.Cookies())
		if res.Code != http.StatusOK || res.Header().Get("Cache-Control") != "private, no-store" ||
			!strings.Contains(res.Body.String(), "FALLBACK_LOCKED_BODY") {
			t.Fatalf("unlocked fallback at %s did not preserve gated content and cache policy", path)
		}
	}

	for _, path := range []string{"/blog/ja/feed.xml", "/blog/sitemap-posts.xml", "/blog/ja/llms.txt"} {
		res := send(http.MethodGet, path, nil, nil)
		if res.Code != http.StatusOK || strings.Contains(res.Body.String(), articlePath) {
			t.Fatalf("fallback leaked into public discovery output at %s", path)
		}
	}
}
