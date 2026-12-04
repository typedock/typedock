package seo

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupSEOTest(t *testing.T) (*Service, *content.PostService, *content.SiteService) {
	t.Helper()
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	cfg.AppURL = "https://blog.example.com"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	site := content.NewSiteService(database)
	_ = site.Set("site.name", "TypeDock Blog", "general")
	_ = site.Set("site.description", "Fast Go CMS", "general")
	_ = site.Set("seo.twitter_handle", "typedock", "seo")

	posts := content.NewPostService(database)
	cats := content.NewCategoryService(database)
	tags := content.NewTagService(database)

	cat, _ := cats.Create("Engineering", "engineering", "", "", 0)
	_, _ = tags.Create("Go", "go")
	_, _ = posts.Create(content.PostInput{
		PostType:        "post",
		Title:           "SEO in Go",
		Slug:            "seo-in-go",
		Body:            `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Fast sitemaps and feeds."}]}]}`,
		Excerpt:         "Building fast SEO in Go",
		Status:          "published",
		CategoryIDs:     []string{cat.ID},
		SEOTitle:        "SEO in Go — Custom Title",
		MetaDescription: "Custom meta description",
	})
	_, _ = posts.Create(content.PostInput{
		PostType: "page",
		Title:    "Privacy Policy",
		Slug:     "privacy",
		Status:   "published",
	})

	return NewService(cfg, site, posts, cats, tags), posts, site
}

func TestSEOMetaAndJSONLD(t *testing.T) {
	svc, posts, _ := setupSEOTest(t)
	p, _ := posts.GetBySlug("seo-in-go", "post", true)

	req := httptest.NewRequest(http.MethodGet, "/posts/seo-in-go", nil)
	req = req.WithContext(core.WithBasePath(req.Context(), "/sub"))

	m := svc.BuildMeta(req, "post", p, "", "", []Breadcrumb{
		{Label: "Home", URL: "https://blog.example.com/sub/"},
		{Label: "SEO in Go", URL: "https://blog.example.com/sub/posts/seo-in-go"},
	})
	htmlOut := svc.RenderHeadHTML(m)

	for _, want := range []string{
		`rel="canonical" href="https://blog.example.com/sub/posts/seo-in-go"`,
		`property="og:type" content="article"`,
		`property="og:title" content="SEO in Go — Custom Title"`,
		`property="og:description" content="Custom meta description"`,
		`name="twitter:site" content="@typedock"`,
		`"@type":"BlogPosting"`,
		`"@type":"BreadcrumbList"`,
		`type="application/rss+xml"`,
	} {
		if !strings.Contains(htmlOut, want) {
			t.Errorf("expected head HTML to contain %q, got:\n%s", want, htmlOut)
		}
	}
}

func TestRenderHeadHTMLExtraGraphMergesFAQPage(t *testing.T) {
	svc, posts, _ := setupSEOTest(t)
	p, _ := posts.GetBySlug("privacy", "page", true)

	req := httptest.NewRequest(http.MethodGet, "/privacy", nil)
	m := svc.BuildMeta(req, "page", p, "", "", nil)
	m.ExtraGraph = []map[string]any{
		{
			"@context": "https://schema.org",
			"@type":    "FAQPage",
			"mainEntity": []any{
				map[string]any{
					"@type": "Question",
					"name":  "Question 1?",
					"acceptedAnswer": map[string]any{
						"@type": "Answer",
						"text":  "<p>Answer 1 with </script> escaped</p>",
					},
				},
			},
		},
		{
			"@type": "FAQPage",
			"mainEntity": []any{
				map[string]any{
					"@type": "Question",
					"name":  "Question 2?",
					"acceptedAnswer": map[string]any{
						"@type": "Answer",
						"text":  "<p>Answer 2</p>",
					},
				},
			},
		},
		{
			"@context": "https://schema.org",
			"@type":    "HowTo",
			"name":     "Custom Entity",
		},
	}

	htmlOut := svc.RenderHeadHTML(m)
	const prefix = `<script type="application/ld+json">`
	const suffix = `</script>`
	start := strings.Index(htmlOut, prefix)
	if start < 0 {
		t.Fatalf("missing JSON-LD script in:\n%s", htmlOut)
	}
	rest := htmlOut[start+len(prefix):]
	end := strings.Index(rest, suffix)
	if end < 0 {
		t.Fatalf("unterminated JSON-LD script in:\n%s", htmlOut)
	}
	rawJSON := rest[:end]
	if strings.Contains(rawJSON, "</script>") {
		t.Fatalf("expected </script> inside JSON-LD to be escaped, got:\n%s", rawJSON)
	}

	var doc struct {
		Context string           `json:"@context"`
		Graph   []map[string]any `json:"@graph"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &doc); err != nil {
		t.Fatalf("unmarshal JSON-LD: %v\nraw: %s", err, rawJSON)
	}

	faqCount := 0
	var faqMainEntity []any
	foundHowTo := false
	for _, node := range doc.Graph {
		if _, hasCtx := node["@context"]; hasCtx {
			t.Errorf("unexpected nested @context in graph node: %#v", node)
		}
		switch node["@type"] {
		case "FAQPage":
			faqCount++
			faqMainEntity, _ = node["mainEntity"].([]any)
		case "HowTo":
			foundHowTo = node["name"] == "Custom Entity"
		}
	}
	if faqCount != 1 {
		t.Fatalf("expected exactly 1 merged FAQPage in @graph, got %d (%#v)", faqCount, doc.Graph)
	}
	if len(faqMainEntity) != 2 {
		t.Fatalf("expected 2 merged Question items in FAQPage.mainEntity, got %d (%#v)", len(faqMainEntity), faqMainEntity)
	}
	if !foundHowTo {
		t.Fatalf("expected custom HowTo node to be preserved in @graph: %#v", doc.Graph)
	}
}

func TestSitemapsRSSAndRobots(t *testing.T) {
	svc, _, site := setupSEOTest(t)
	mux := http.NewServeMux()
	svc.Register(mux)
	handler := core.BasePathMiddleware("/sub")(mux)

	// 1. Sitemap Index
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/sitemap.xml", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://blog.example.com/sub/sitemap-posts.xml") {
		t.Fatalf("sitemap index failed: %d %s", rec.Code, rec.Body.String())
	}
	var idx xmlSitemapIndex
	if err := xml.Unmarshal(rec.Body.Bytes(), &idx); err != nil || len(idx.Sitemaps) != 3 {
		t.Fatalf("invalid sitemap index XML: %v %#v", err, idx)
	}

	// 2. Posts Sitemap
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/sitemap-posts.xml", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/sub/posts/seo-in-go") {
		t.Fatalf("posts sitemap failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Pages & Taxonomies Sitemaps
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/sitemap-pages.xml", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/sub/privacy") {
		t.Fatalf("pages sitemap failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/sitemap-taxonomies.xml", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/sub/category/engineering") {
		t.Fatalf("taxonomies sitemap failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4. RSS 2.0 Feed
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/feed", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<title>SEO in Go</title>") || !strings.Contains(rec.Body.String(), "Fast sitemaps and feeds.") {
		t.Fatalf("RSS feed failed: %d %s", rec.Code, rec.Body.String())
	}

	// 5. robots.txt default & disallow-all
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/robots.txt", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Sitemap: https://blog.example.com/sub/sitemap.xml") || !strings.Contains(rec.Body.String(), "Disallow: /sub/admin/") {
		t.Fatalf("robots.txt failed: %d %s", rec.Code, rec.Body.String())
	}

	_ = site.Set("seo.robots_disallow_all", "1", "seo")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/robots.txt", nil))
	if !strings.Contains(rec.Body.String(), "Disallow: /\n") {
		t.Fatalf("disallow-all robots.txt failed: %s", rec.Body.String())
	}
}

func TestSEOMetaDescriptionBodyFallback(t *testing.T) {
	svc, posts, _ := setupSEOTest(t)

	p, err := posts.Create(content.PostInput{
		PostType: "post",
		Title:    "Body Fallback Post",
		Slug:     "body-fallback",
		Body:     `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Opening paragraph used for SEO description when excerpt is empty."}]}]}`,
		Status:   "published",
	})
	if err != nil {
		t.Fatalf("Create post: %v", err)
	}
	if p.Excerpt != "" {
		t.Fatalf("expected empty excerpt, got %q", p.Excerpt)
	}

	req := httptest.NewRequest(http.MethodGet, "/posts/body-fallback", nil)
	m := svc.BuildMeta(req, "post", p, "", "", nil)
	if m.Description != "Opening paragraph used for SEO description when excerpt is empty." {
		t.Fatalf("BuildMeta Description = %q", m.Description)
	}
}
