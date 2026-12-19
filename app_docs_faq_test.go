package main

import (
	"encoding/json"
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

func TestKnowledgeBaseDocsTemplatesFAQAndPageSearchE2E(t *testing.T) {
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
		SiteName:      "KB Site",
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
	base := srv.URL + "/sub"

	// 1. Login to admin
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

	// 2. Enable advanced-blocks plugin
	resp, err = client.PostForm(base+"/admin/plugins/advanced-blocks/enable", url.Values{
		"_csrf_token": {csrf},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("enable advanced-blocks: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 3. Verify /admin/pages/new offers page-docs template
	resp, err = client.Get(base + "/admin/pages/new")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/pages/new: %v %d", err, resp.StatusCode)
	}
	newPageHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(newPageHTML), `name="template"`) || !strings.Contains(string(newPageHTML), `value="page-docs"`) {
		t.Fatalf("expected page-docs template option in /admin/pages/new")
	}
	csrf = extractCSRF(t, string(newPageHTML))

	// 4. Create root /docs page via admin form with template=page-docs, child_pages block, and faq_item blocks (schema default, true, false)
	docsBodyJSON, _ := json.Marshal(map[string]any{
		"type": "doc",
		"content": []any{
			map[string]any{
				"type":    "paragraph",
				"content": []any{map[string]any{"type": "text", "text": "Welcome to the TypeDock Knowledge Base Guide."}},
			},
			map[string]any{
				"type": "componentBlock",
				"attrs": map[string]any{
					"component": "child_pages",
					"params":    map[string]any{"title": "Topics", "layout": "cards", "show_excerpt": true},
				},
			},
			map[string]any{
				"type": "componentBlock",
				"attrs": map[string]any{
					"component": "faq_item",
					"params": map[string]any{
						"question": "Does TypeDock need CGO?",
						"answer":   "No, it builds with **CGO_ENABLED=0**.\n\n- Linux amd64\n- FreeBSD amd64\n- See [Install Guide](/sub/docs/install)",
						"open":     true,
					},
				},
			},
			map[string]any{
				"type": "componentBlock",
				"attrs": map[string]any{
					"component": "faq_item",
					"params": map[string]any{
						"question": "Can I use MySQL 8?",
						"answer":   "Yes, SQLite, **MySQL 8**, and Turso/libSQL are supported.",
						"open":     false,
						"schema":   true,
					},
				},
			},
			map[string]any{
				"type": "componentBlock",
				"attrs": map[string]any{
					"component": "faq_item",
					"params": map[string]any{
						"question": "Hidden from FAQ schema?",
						"answer":   "This accordion renders in HTML only.",
						"open":     false,
						"schema":   false,
					},
				},
			},
		},
	})
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"status":      {"published"},
		"title":       {"Docs"},
		"slug":        {"docs"},
		"template":    {"page-docs"},
		"body":        {string(docsBodyJSON)},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create /docs failed: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	postSvc := content.NewPostService(database)
	docsPage, err := postSvc.GetBySlug("docs", "page", true)
	if err != nil || docsPage == nil {
		t.Fatalf("docs page not found: %v", err)
	}
	if docsPage.Template != "page-docs" {
		t.Fatalf("expected docsPage.Template = page-docs, got %q", docsPage.Template)
	}

	// 5. Create child page /docs/install and grandchild /docs/install/bunny with EMPTY template (inherits page-docs!)
	installBodyJSON, _ := json.Marshal(map[string]any{
		"type": "doc",
		"content": []any{
			map[string]any{"type": "heading", "attrs": map[string]any{"level": 2}, "content": []any{map[string]any{"type": "text", "text": "Prerequisites"}}},
			map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "Installation guide overview."}}},
		},
	})
	installPage, err := postSvc.Create(content.PostInput{
		PostType: "page",
		Status:   "published",
		Title:    "Install Guide",
		Slug:     "install",
		ParentID: docsPage.ID,
		Excerpt:  "How to deploy TypeDock.",
		Body:     string(installBodyJSON),
	})
	if err != nil {
		t.Fatalf("create install page: %v", err)
	}

	bunnyBodyJSON, _ := json.Marshal(map[string]any{
		"type": "doc",
		"content": []any{
			map[string]any{"type": "heading", "attrs": map[string]any{"level": 2}, "content": []any{map[string]any{"type": "text", "text": "Bunny Database Setup"}}},
			map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "Configure BunnyDB libSQL endpoint here."}}},
		},
	})
	if _, err := postSvc.Create(content.PostInput{
		PostType: "page",
		Status:   "published",
		Title:    "Bunny Database Guide",
		Slug:     "bunny",
		ParentID: installPage.ID,
		Body:     string(bunnyBodyJSON),
	}); err != nil {
		t.Fatalf("create bunny page: %v", err)
	}

	// Standalone page without template (should use default page.html)
	if _, err := postSvc.Create(content.PostInput{
		PostType: "page",
		Status:   "published",
		Title:    "About",
		Slug:     "about",
		Body:     `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Plain about page."}]}]}`,
	}); err != nil {
		t.Fatalf("create about page: %v", err)
	}

	// Blog post containing "Guide" to test search across posts + pages
	if _, err := postSvc.Create(content.PostInput{
		PostType: "post",
		Status:   "published",
		Title:    "Release Guide Post",
		Slug:     "release-guide",
		Body:     `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Blog post release guide."}]}]}`,
	}); err != nil {
		t.Fatalf("create blog post: %v", err)
	}

	// 6. Verify root /sub/docs renders page-docs.html + child_pages + faq_item + page_tree + merged FAQPage JSON-LD
	resp, err = client.Get(base + "/docs")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/docs: %v %d", err, resp.StatusCode)
	}
	docsHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	docsHTML := string(docsHTMLBytes)
	for _, want := range []string{
		`td-docs-layout`,
		`td-c-page-tree`,
		`td-c-child-pages-card`,
		`/sub/docs/install`,
		`Install Guide`,
		`<details class="td-faq-item" open>`,
		`<strong>CGO_ENABLED=0</strong>`,
		`<li>FreeBSD amd64</li>`,
		`<a href="/sub/docs/install">Install Guide</a>`,
		`Hidden from FAQ schema?`,
	} {
		if !strings.Contains(docsHTML, want) {
			t.Errorf("GET /sub/docs missing %q", want)
		}
	}

	// Verify JSON-LD @graph contains exactly ONE merged FAQPage with only the 2 opted-in questions
	const ldPrefix = `<script type="application/ld+json">`
	ldStart := strings.Index(docsHTML, ldPrefix)
	if ldStart < 0 {
		t.Fatalf("GET /sub/docs missing JSON-LD script")
	}
	ldRest := docsHTML[ldStart+len(ldPrefix):]
	ldEnd := strings.Index(ldRest, `</script>`)
	if ldEnd < 0 {
		t.Fatalf("GET /sub/docs unterminated JSON-LD script")
	}
	var ldDoc struct {
		Graph []map[string]any `json:"@graph"`
	}
	if err := json.Unmarshal([]byte(ldRest[:ldEnd]), &ldDoc); err != nil {
		t.Fatalf("unmarshal /sub/docs JSON-LD: %v", err)
	}
	faqNodes := 0
	var gotQuestions []string
	for _, node := range ldDoc.Graph {
		if node["@type"] == "FAQPage" {
			faqNodes++
			if items, ok := node["mainEntity"].([]any); ok {
				for _, it := range items {
					if qm, ok := it.(map[string]any); ok {
						if name, ok := qm["name"].(string); ok {
							gotQuestions = append(gotQuestions, name)
						}
					}
				}
			}
		}
	}
	if faqNodes != 1 {
		t.Fatalf("expected exactly 1 FAQPage in /sub/docs JSON-LD @graph, got %d (%#v)", faqNodes, ldDoc.Graph)
	}
	if len(gotQuestions) != 2 || gotQuestions[0] != "Does TypeDock need CGO?" || gotQuestions[1] != "Can I use MySQL 8?" {
		t.Fatalf("expected 2 opted-in FAQ questions in JSON-LD, got %#v", gotQuestions)
	}

	// 7. Verify grandchild /sub/docs/install/bunny inherits page-docs.html + highlights current item in page_tree + renders TOC
	resp, err = client.Get(base + "/docs/install/bunny")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/docs/install/bunny: %v %d", err, resp.StatusCode)
	}
	bunnyHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	bunnyHTML := string(bunnyHTMLBytes)
	for _, want := range []string{
		`td-docs-layout`,
		`td-c-page-tree`,
		`aria-current="page"`,
		`Bunny Database Guide`,
		`td-c-toc`,
		`Bunny Database Setup`,
	} {
		if !strings.Contains(bunnyHTML, want) {
			t.Errorf("GET /sub/docs/install/bunny missing %q", want)
		}
	}
	if strings.Contains(bunnyHTML, `"@type":"FAQPage"`) {
		t.Errorf("expected /sub/docs/install/bunny (no FAQ blocks) not to emit FAQPage JSON-LD")
	}

	// 8. Verify /sub/about uses default page.html (no td-docs-layout)
	resp, err = client.Get(base + "/about")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/about: %v %d", err, resp.StatusCode)
	}
	aboutHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(aboutHTMLBytes), "td-docs-layout") {
		t.Errorf("expected /sub/about to use default page.html, not page-docs.html")
	}

	// 9. Verify /sub/search returns both posts and pages, and ?type=post / ?type=page filter properly
	resp, err = client.Get(base + "/search?q=Guide")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/search?q=Guide: %v %d", err, resp.StatusCode)
	}
	searchAllBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	searchAll := string(searchAllBytes)
	if !strings.Contains(searchAll, "Release Guide Post") || !strings.Contains(searchAll, "Bunny Database Guide") {
		t.Errorf("expected /search?q=Guide to include both post and page results:\n%s", searchAll)
	}

	resp, err = client.Get(base + "/search?q=Guide&type=page")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/search?q=Guide&type=page: %v %d", err, resp.StatusCode)
	}
	searchPageBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	searchPages := string(searchPageBytes)
	if !strings.Contains(searchPages, "Bunny Database Guide") || strings.Contains(searchPages, "Release Guide Post") {
		t.Errorf("expected /search?q=Guide&type=page to return only pages")
	}

	resp, err = client.Get(base + "/search?q=Guide&type=post")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/search?q=Guide&type=post: %v %d", err, resp.StatusCode)
	}
	searchPostBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	searchPosts := string(searchPostBytes)
	if !strings.Contains(searchPosts, "Release Guide Post") || strings.Contains(searchPosts, "Bunny Database Guide") {
		t.Errorf("expected /search?q=Guide&type=post to return only posts")
	}

	// 9b. Public Markdown export includes advanced-blocks component content (e.g. FAQ items)
	faqPostBody, _ := json.Marshal(map[string]any{
		"type": "doc",
		"content": []any{
			map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "Intro paragraph."}}},
			map[string]any{
				"type": "componentBlock",
				"attrs": map[string]any{
					"component": "faq_item",
					"params": map[string]any{
						"question": "Does Markdown include FAQ?",
						"answer":   "Yes, with **bold** and [links](/sub/docs).",
					},
				},
			},
		},
	})
	if _, err := postSvc.Create(content.PostInput{
		PostType: "post",
		Status:   "published",
		Title:    "FAQ Markdown Post",
		Slug:     "faq-markdown",
		Body:     string(faqPostBody),
	}); err != nil {
		t.Fatalf("create FAQ markdown post: %v", err)
	}
	resp, err = client.Get(base + "/posts/faq-markdown.md")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/posts/faq-markdown.md: %v %d", err, resp.StatusCode)
	}
	faqMDBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	faqMD := string(faqMDBytes)
	for _, want := range []string{
		"### Does Markdown include FAQ?",
		"Yes, with **bold** and [links](/sub/docs).",
	} {
		if !strings.Contains(faqMD, want) {
			t.Errorf("GET /sub/posts/faq-markdown.md missing %q:\n%s", want, faqMD)
		}
	}

	// 10. Switch to kinari theme and verify page-docs.html renders cleanly
	siteSvc := content.NewSiteService(database)
	if err := siteSvc.Set("theme.active", "kinari", "theme"); err != nil {
		t.Fatalf("activate kinari: %v", err)
	}
	resp, err = client.Get(base + "/docs/install/bunny")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/docs/install/bunny on kinari: %v %d", err, resp.StatusCode)
	}
	kinariBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(kinariBytes), "td-docs-layout") || !strings.Contains(string(kinariBytes), "entry-content") {
		t.Errorf("expected kinari page-docs.html to render cleanly")
	}
}
