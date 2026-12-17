package seo

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
)

func TestLlmsTxt(t *testing.T) {
	svc, posts, site := setupSEOTest(t)

	// Add a noindex post (must be excluded) and a gated post (must not leak gated content).
	if _, err := posts.Create(content.PostInput{
		PostType: "post",
		Title:    "Hidden Noindex Post",
		Slug:     "hidden-noindex",
		Body:     `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Do not list me."}]}]}`,
		Status:   "published",
		Robots:   "noindex, follow",
	}); err != nil {
		t.Fatalf("create noindex post: %v", err)
	}
	if _, err := posts.Create(content.PostInput{
		PostType: "post",
		Title:    "Gated Article",
		Slug:     "gated-article",
		Body:     `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Public teaser paragraph."}]},{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"scopes":["plan:pro"]}}},{"type":"paragraph","content":[{"type":"text","text":"TOP_SECRET_SUBSCRIBER_ONLY"}]}]}`,
		Status:   "published",
	}); err != nil {
		t.Fatalf("create gated post: %v", err)
	}

	mux := http.NewServeMux()
	svc.Register(mux)
	handler := core.BasePathMiddleware("/sub")(mux)

	// 1. Default auto-generated /llms.txt
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/llms.txt", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sub/llms.txt status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"# TypeDock Blog",
		"> Fast Go CMS",
		"## Pages",
		"- [Privacy Policy](https://blog.example.com/sub/privacy)",
		"## Posts",
		"- [SEO in Go](https://blog.example.com/sub/posts/seo-in-go.md): Custom meta description",
		"- [Gated Article](https://blog.example.com/sub/posts/gated-article.md): Public teaser paragraph.",
		"## Optional",
		"- [Sitemap](https://blog.example.com/sub/sitemap.xml)",
		"- [RSS Feed](https://blog.example.com/sub/feed)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("llms.txt missing %q\nfull output:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Hidden Noindex Post") {
		t.Errorf("noindex post should not appear in llms.txt:\n%s", body)
	}
	if strings.Contains(body, "TOP_SECRET_SUBSCRIBER_ONLY") {
		t.Errorf("gated content leaked into llms.txt:\n%s", body)
	}

	// 2. Custom override via seo.llms_txt
	if err := site.Set("seo.llms_txt", "# Custom LLMs\n\n- [Docs](https://blog.example.com/sub/docs)", "seo"); err != nil {
		t.Fatalf("set custom llms_txt: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/llms.txt", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "# Custom LLMs\n\n- [Docs](https://blog.example.com/sub/docs)\n" {
		t.Fatalf("custom llms.txt unexpected: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// 3. Disallow-all omits page/post listings
	if err := site.Set("seo.robots_disallow_all", "1", "seo"); err != nil {
		t.Fatalf("set robots_disallow_all: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/llms.txt", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "## Posts") || strings.Contains(rec.Body.String(), "Custom LLMs") {
		t.Fatalf("disallow-all llms.txt unexpected: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "# TypeDock Blog") {
		t.Fatalf("disallow-all llms.txt should retain site heading: %q", rec.Body.String())
	}
}

func TestStaticHomePageExcludedFromPagesSitemap(t *testing.T) {
	svc, posts, site := setupSEOTest(t)

	homePage, err := posts.Create(content.PostInput{
		PostType: "page",
		Title:    "Welcome Home",
		Slug:     "home",
		Status:   "published",
	})
	if err != nil {
		t.Fatalf("create home page: %v", err)
	}
	if err := site.SetMany("general", []content.Option{
		{Key: "site.home_mode", Value: "page"},
		{Key: "site.home_page_id", Value: homePage.ID},
	}); err != nil {
		t.Fatalf("configure static home page: %v", err)
	}

	mux := http.NewServeMux()
	svc.Register(mux)
	handler := core.BasePathMiddleware("/sub")(mux)

	// 1. sitemap-pages.xml must contain /sub/ and /sub/privacy, but NOT /sub/home
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/sitemap-pages.xml", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sub/sitemap-pages.xml status=%d", rec.Code)
	}
	xmlBody := rec.Body.String()
	if !strings.Contains(xmlBody, "<loc>https://blog.example.com/sub/</loc>") {
		t.Errorf("expected root URL in sitemap-pages.xml:\n%s", xmlBody)
	}
	if !strings.Contains(xmlBody, "<loc>https://blog.example.com/sub/privacy</loc>") {
		t.Errorf("expected /privacy in sitemap-pages.xml:\n%s", xmlBody)
	}
	if strings.Contains(xmlBody, "/sub/home</loc>") {
		t.Errorf("static home page slug /sub/home must not appear in sitemap-pages.xml:\n%s", xmlBody)
	}

	// 2. llms.txt must link the home page to /sub/ rather than /sub/home
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/llms.txt", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sub/llms.txt status=%d", rec.Code)
	}
	llmsBody := rec.Body.String()
	if !strings.Contains(llmsBody, "- [Welcome Home](https://blog.example.com/sub/)") {
		t.Errorf("expected home page linked to root URL in llms.txt:\n%s", llmsBody)
	}
	if strings.Contains(llmsBody, "https://blog.example.com/sub/home") {
		t.Errorf("static home page slug must not appear in llms.txt:\n%s", llmsBody)
	}
}
