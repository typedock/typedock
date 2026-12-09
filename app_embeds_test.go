package main

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestEmbedsEndToEndWorkflow(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	cfg.AppBasePath = "/blog"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	// Copy default theme into a temp themes dir so we can also test optional assets/embeds.css inheritance.
	tmpThemes := filepath.Join(tmp, "themes")
	if err := os.MkdirAll(filepath.Join(tmpThemes, "default", "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	rawManifest, err := os.ReadFile(filepath.Join(wd, "themes", "default", "theme.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpThemes, "default", "theme.json"), rawManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpThemes, "default", "assets", "embeds.css"), []byte(".theme-embed-hook { letter-spacing: 0.02em; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.ThemesDir = tmpThemes

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	// Seed admin, author, category, posts, and child pages.
	authSvc := auth.NewService(database, cfg.SessionSecret)
	adminUser, err := authSvc.CreateUser("admin@example.com", "Admin", "supersecret123", "admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authSvc.CreateUser("author@example.com", "Author", "supersecret123", "author", "author"); err != nil {
		t.Fatal(err)
	}
	siteSvc := content.NewSiteService(database)
	_ = siteSvc.Set("site.name", "SaaS Blog", "general")
	_ = siteSvc.Set("theme.active", "default", "theme")

	catSvc := content.NewCategoryService(database)
	newsCat, err := catSvc.Create("News", "news", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	engCat, err := catSvc.Create("Engineering", "engineering", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}

	postSvc := content.NewPostService(database)
	if _, err := postSvc.Create(content.PostInput{
		Title:       "Launch Announcement",
		Slug:        "launch-announcement",
		Body:        "<p>We launched TypeDock Embeds!</p>",
		Excerpt:     "Short launch summary.",
		PostType:    "post",
		Status:      "published",
		AuthorID:    adminUser.ID,
		CategoryIDs: []string{newsCat.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := postSvc.Create(content.PostInput{
		Title:       "Internal Architecture Deep Dive",
		Slug:        "arch-deep-dive",
		Body:        "<p>Engineering post.</p>",
		PostType:    "post",
		Status:      "published",
		AuthorID:    adminUser.ID,
		CategoryIDs: []string{engCat.ID},
	}); err != nil {
		t.Fatal(err)
	}
	parentPage, err := postSvc.Create(content.PostInput{
		Title:    "Guides",
		Slug:     "guides",
		PostType: "page",
		Status:   "published",
		AuthorID: adminUser.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := postSvc.Create(content.PostInput{
		Title:    "Quickstart Guide",
		Slug:     "quickstart",
		PostType: "page",
		Status:   "published",
		AuthorID: adminUser.ID,
		ParentID: parentPage.ID,
	}); err != nil {
		t.Fatal(err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()
	base := ts.URL + "/blog"

	// 1. Public typedock-embed.js serves with CORS/CORP + ETag + 304 support
	jsResp, err := http.Get(base + "/embeds/typedock-embed.js")
	if err != nil || jsResp.StatusCode != 200 {
		t.Fatalf("GET typedock-embed.js: status=%v err=%v", jsResp.StatusCode, err)
	}
	jsBody, _ := io.ReadAll(jsResp.Body)
	jsResp.Body.Close()
	if !strings.Contains(jsResp.Header.Get("Content-Type"), "application/javascript") {
		t.Fatalf("unexpected js Content-Type: %q", jsResp.Header.Get("Content-Type"))
	}
	if jsResp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("expected ACAO *, got %q", jsResp.Header.Get("Access-Control-Allow-Origin"))
	}
	if jsResp.Header.Get("Cross-Origin-Resource-Policy") != "cross-origin" {
		t.Fatalf("expected CORP cross-origin, got %q", jsResp.Header.Get("Cross-Origin-Resource-Policy"))
	}
	if !strings.Contains(string(jsBody), "data-typedock-embed") || !strings.Contains(string(jsBody), "typedock:embed:resize") {
		t.Fatalf("embed script missing expected hooks")
	}
	jsETag := jsResp.Header.Get("ETag")
	req304, _ := http.NewRequest(http.MethodGet, base+"/embeds/typedock-embed.js", nil)
	req304.Header.Set("If-None-Match", jsETag)
	resp304, err := http.DefaultClient.Do(req304)
	if err != nil || resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 for matching script ETag, got %v err=%v", resp304.StatusCode, err)
	}
	resp304.Body.Close()

	// Helper to log in as a user
	loginClient := func(email, password string) *http.Client {
		jar, _ := cookiejar.New(nil)
		c := &http.Client{Jar: jar}
		r, err := c.Get(base + "/admin/login")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		csrf := extractCSRF(t, string(b))
		r, err = c.PostForm(base+"/admin/login", url.Values{
			"_csrf_token": {csrf},
			"email":       {email},
			"password":    {password},
		})
		if err != nil || r.StatusCode != 200 {
			t.Fatalf("login failed for %s: status=%v err=%v", email, r.StatusCode, err)
		}
		r.Body.Close()
		return c
	}

	// 2. Author role must receive 403 on /admin/embeds
	authorClient := loginClient("author@example.com", "supersecret123")
	resp, err := authorClient.Get(base + "/admin/embeds")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for author on /admin/embeds, got %d", resp.StatusCode)
	}

	// 3. Admin creates a text-list embed filtered to "news" category via Admin UI
	adminClient := loginClient("admin@example.com", "supersecret123")
	resp, err = adminClient.Get(base + "/admin/embeds/new")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/embeds/new: status=%v err=%v", resp.StatusCode, err)
	}
	newPageHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(newPageHTML))

	resp, err = adminClient.PostForm(base+"/admin/embeds", url.Values{
		"_csrf_token":       {csrf},
		"name":              {"Top Page News"},
		"slug":              {"top-news"},
		"status":            {"active"},
		"template":          {"text-list"},
		"source_type":       {"posts"},
		"count":             {"5"},
		"category_slug":     {"news"},
		"inherit_theme_css": {"1"},
		"show_date":         {"1"},
		"show_category":     {"1"},
		"accent_color":      {"#dc2626"},
		"custom_css":        {".custom-embed-rule { opacity: 0.99; }</style><script>alert(1)</script>"},
		"allowed_origins":   {"*"},
		"cache_ttl_seconds": {"3600"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/embeds: status=%v err=%v", resp.StatusCode, err)
	}
	editHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	editHTML := string(editHTMLBytes)
	if !strings.Contains(editHTML, `data-typedock-embed=&quot;top-news&quot;`) {
		t.Fatalf("expected embed snippet on edit page, got:\n%s", editHTML[:min(len(editHTML), 800)])
	}
	editIDRe := regexp.MustCompile(`/admin/embeds/([^/]+)/edit`)
	mID := editIDRe.FindStringSubmatch(resp.Request.URL.Path)
	if len(mID) < 2 {
		t.Fatalf("expected redirect to /admin/embeds/{id}/edit, got %s", resp.Request.URL.Path)
	}
	embedID := mID[1]

	// 4. Fetch public iframe endpoint: verify headers, content, links, CSS layers, and caching
	iframeURL := base + "/embeds/top-news/iframe?eid=td-1"
	iframeResp1, err := http.Get(iframeURL)
	if err != nil || iframeResp1.StatusCode != 200 {
		t.Fatalf("GET iframe #1: status=%v err=%v", iframeResp1.StatusCode, err)
	}
	iframeBody1, _ := io.ReadAll(iframeResp1.Body)
	iframeResp1.Body.Close()
	html1 := string(iframeBody1)

	if iframeResp1.Header.Get("X-Frame-Options") != "" {
		t.Fatalf("expected X-Frame-Options to be removed on embed iframe, got %q", iframeResp1.Header.Get("X-Frame-Options"))
	}
	csp := iframeResp1.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors *") {
		t.Fatalf("expected CSP frame-ancestors *, got %q", csp)
	}
	if iframeResp1.Header.Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("expected 60m Cache-Control, got %q", iframeResp1.Header.Get("Cache-Control"))
	}
	if iframeResp1.Header.Get("X-TypeDock-Embed-Cache") != "MISS" {
		t.Fatalf("expected first request cache MISS, got %q", iframeResp1.Header.Get("X-TypeDock-Embed-Cache"))
	}
	// Filtered to "news" category only
	if !strings.Contains(html1, "Launch Announcement") {
		t.Fatalf("expected Launch Announcement in iframe HTML")
	}
	if strings.Contains(html1, "Internal Architecture Deep Dive") {
		t.Fatalf("engineering post should be excluded by category filter")
	}
	// Absolute URL with base path + target="_blank"
	wantHref := `href="` + base + `/posts/launch-announcement" target="_blank" rel="noopener noreferrer"`
	if !strings.Contains(html1, wantHref) {
		t.Fatalf("expected absolute link with target=_blank (%s), got:\n%s", wantHref, html1)
	}
	// 4-layer CSS checks: template CSS, theme assets/embeds.css, override accent, sanitized custom CSS
	for _, want := range []string{".td-embed-text-list", ".theme-embed-hook", "--td-embed-accent: #dc2626;", ".custom-embed-rule"} {
		if !strings.Contains(html1, want) {
			t.Fatalf("iframe HTML missing CSS token %q", want)
		}
	}
	if strings.Contains(html1, "alert(1)") && strings.Contains(html1, "<script>alert(1)") {
		t.Fatalf("custom CSS breakout script tag was not stripped")
	}

	// Second request hits server cache + supports 304 ETag
	iframeResp2, err := http.Get(iframeURL)
	if err != nil || iframeResp2.StatusCode != 200 {
		t.Fatalf("GET iframe #2: status=%v err=%v", iframeResp2.StatusCode, err)
	}
	iframeResp2.Body.Close()
	if iframeResp2.Header.Get("X-TypeDock-Embed-Cache") != "HIT" {
		t.Fatalf("expected second request cache HIT, got %q", iframeResp2.Header.Get("X-TypeDock-Embed-Cache"))
	}
	etag := iframeResp2.Header.Get("ETag")
	reqCond, _ := http.NewRequest(http.MethodGet, iframeURL, nil)
	reqCond.Header.Set("If-None-Match", etag)
	respCond, err := http.DefaultClient.Do(reqCond)
	if err != nil || respCond.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 on matching iframe ETag, got %v err=%v", respCond.StatusCode, err)
	}
	respCond.Body.Close()

	// 5. Creating a new post through Admin UI automatically purges embed cache!
	postNewResp, err := adminClient.Get(base + "/admin/posts/new")
	if err != nil || postNewResp.StatusCode != 200 {
		t.Fatalf("GET /admin/posts/new: status=%v err=%v", postNewResp.StatusCode, err)
	}
	postNewBody, _ := io.ReadAll(postNewResp.Body)
	postNewResp.Body.Close()
	postCSRF := extractCSRF(t, string(postNewBody))

	createPostResp, err := adminClient.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token":    {postCSRF},
		"post_type":      {"post"},
		"title":          {"Fresh News After Cache"},
		"slug":           {"fresh-news-after-cache"},
		"status":         {"published"},
		"body":           {"<p>Fresh update</p>"},
		"category_ids[]": {newsCat.ID},
	})
	if err != nil || createPostResp.StatusCode != 200 {
		t.Fatalf("POST /admin/posts: status=%v err=%v", createPostResp.StatusCode, err)
	}
	createPostResp.Body.Close()

	iframeResp3, err := http.Get(iframeURL)
	if err != nil || iframeResp3.StatusCode != 200 {
		t.Fatalf("GET iframe #3 after post publish: status=%v err=%v", iframeResp3.StatusCode, err)
	}
	iframeBody3, _ := io.ReadAll(iframeResp3.Body)
	iframeResp3.Body.Close()
	if iframeResp3.Header.Get("X-TypeDock-Embed-Cache") != "MISS" {
		t.Fatalf("expected cache MISS after post publish auto-purge, got %q", iframeResp3.Header.Get("X-TypeDock-Embed-Cache"))
	}
	if !strings.Contains(string(iframeBody3), "Fresh News After Cache") {
		t.Fatalf("expected newly published post to appear immediately after auto-purge")
	}

	// 6. Update embed to card-grid + pages (parent filter) + restricted comma-separated origins + disabled
	editCSRF := extractCSRF(t, editHTML)
	updResp, err := adminClient.PostForm(base+"/admin/embeds/"+embedID, url.Values{
		"_csrf_token":       {editCSRF},
		"name":              {"Guide Cards"},
		"slug":              {"top-news"},
		"status":            {"active"},
		"template":          {"card-grid"},
		"source_type":       {"pages"},
		"count":             {"6"},
		"parent_id":         {parentPage.ID},
		"inherit_theme_css": {"0"},
		"show_date":         {"1"},
		"show_category":     {"0"},
		"show_excerpt":      {"1"},
		"allowed_origins":   {"https://saas.example.com, https://*.partner.example.com"},
		"cache_ttl_seconds": {"1800"},
	})
	if err != nil || updResp.StatusCode != 200 {
		t.Fatalf("POST /admin/embeds/{id}: status=%v err=%v", updResp.StatusCode, err)
	}
	updHTML, _ := io.ReadAll(updResp.Body)
	updResp.Body.Close()

	cardResp, err := http.Get(iframeURL)
	if err != nil || cardResp.StatusCode != 200 {
		t.Fatalf("GET card-grid iframe: status=%v err=%v", cardResp.StatusCode, err)
	}
	cardBody, _ := io.ReadAll(cardResp.Body)
	cardResp.Body.Close()
	cardHTML := string(cardBody)
	cardCSP := cardResp.Header.Get("Content-Security-Policy")
	if !strings.Contains(cardCSP, "frame-ancestors 'self' https://saas.example.com https://*.partner.example.com") {
		t.Fatalf("expected restricted frame-ancestors, got %q", cardCSP)
	}
	if !strings.Contains(cardHTML, "td-embed-card-grid") || !strings.Contains(cardHTML, "Quickstart Guide") {
		t.Fatalf("expected card-grid with child page Quickstart Guide, got:\n%s", cardHTML)
	}
	if strings.Contains(cardHTML, ".theme-embed-hook") {
		t.Fatalf("theme embeds.css should not be included when inherit_theme_css is disabled")
	}

	// 7. Disable embed: public returns 404, authenticated admin ?preview=1 returns 200 no-store
	updCSRF2 := extractCSRF(t, string(updHTML))
	disResp, err := adminClient.PostForm(base+"/admin/embeds/"+embedID, url.Values{
		"_csrf_token":       {updCSRF2},
		"name":              {"Guide Cards"},
		"slug":              {"top-news"},
		"status":            {"disabled"},
		"template":          {"card-grid"},
		"source_type":       {"pages"},
		"count":             {"6"},
		"allowed_origins":   {"*"},
		"cache_ttl_seconds": {"3600"},
	})
	if err != nil || disResp.StatusCode != 200 {
		t.Fatalf("disable embed failed: status=%v err=%v", disResp.StatusCode, err)
	}
	disResp.Body.Close()

	pub404, err := http.Get(iframeURL)
	if err != nil {
		t.Fatal(err)
	}
	pub404.Body.Close()
	if pub404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled embed on public request, got %d", pub404.StatusCode)
	}

	previewResp, err := adminClient.Get(base + "/embeds/top-news/iframe?preview=1")
	if err != nil {
		t.Fatal(err)
	}
	previewResp.Body.Close()
	if previewResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for authenticated admin preview of disabled embed, got %d", previewResp.StatusCode)
	}
	if previewResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store on preview, got %q", previewResp.Header.Get("Cache-Control"))
	}
}
