package content

import (
	"errors"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupContentDB(t *testing.T) *db.DB {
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

func TestTiptapRendererAndMarkdown(t *testing.T) {
	doc := `{
		"type":"doc",
		"content":[
			{"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"こんにちは Go"}]},
			{"type":"paragraph","content":[
				{"type":"text","text":"Hello "},
				{"type":"text","marks":[{"type":"bold"},{"type":"link","attrs":{"href":"https://example.com","target":"_blank"}}],"text":"TypeDock"},
				{"type":"text","marks":[{"type":"link","attrs":{"href":"javascript:alert(1)"}}],"text":"SafeText"}
			]},
			{"type":"codeBlock","attrs":{"language":"go"},"content":[{"type":"text","text":"fmt.Println(\"<script>\")"}]},
			{"type":"image","attrs":{"src":"/uploads/a.png","alt":"A","align":"center","caption":"Cap"}},
			{"type":"bookmark","attrs":{"url":"https://typedock.dev","title":"TypeDock","description":"Modern CMS"}},
			{"type":"componentBlock","attrs":{"component":"latest_posts","params":{"limit":3}}}
		]
	}`

	r := NewTiptapRenderer(func(comp string, params map[string]any) (string, error) {
		return "<ul><li>" + comp + "</li></ul>", nil
	})
	htmlOut := r.Render(doc)

	checks := []string{
		`<h2 id="こんにちは-go">こんにちは Go</h2>`,
		`<strong><a href="https://example.com" target="_blank" rel="noopener noreferrer">TypeDock</a></strong>`,
		`&lt;script&gt;`,
		`<figure class="block block-image align-center">`,
		`bookmark-card`,
		`td-component-block--latest_posts`,
	}
	for _, want := range checks {
		if !strings.Contains(htmlOut, want) {
			t.Errorf("HTML missing %q:\n%s", want, htmlOut)
		}
	}
	if strings.Contains(htmlOut, "javascript:") {
		t.Errorf("HTML should block javascript: URLs:\n%s", htmlOut)
	}

	headings := ExtractHeadings(doc)
	if len(headings) != 1 || headings[0].ID != "こんにちは-go" {
		t.Fatalf("ExtractHeadings = %+v", headings)
	}

	md := TiptapToMarkdown(doc)
	if !strings.Contains(md, "## こんにちは Go") || !strings.Contains(md, "```go") {
		t.Errorf("TiptapToMarkdown unexpected:\n%s", md)
	}

	mdWithComponents := TiptapToMarkdownWithOptions(doc, false, func(compType string, params map[string]any) (string, error) {
		if compType == "latest_posts" {
			return "Latest: " + compType, nil
		}
		return "", nil
	})
	if !strings.Contains(mdWithComponents, "Latest: latest_posts") {
		t.Errorf("TiptapToMarkdown component callback unexpected:\n%s", mdWithComponents)
	}
}

func TestTiptapRendererTableAndMarkdown(t *testing.T) {
	doc := `{
		"type":"doc",
		"content":[
			{
				"type":"table",
				"content":[
					{
						"type":"tableRow",
						"content":[
							{"type":"tableHeader","content":[{"type":"paragraph","content":[{"type":"text","text":"Plan"}]}]},
							{"type":"tableHeader","content":[{"type":"paragraph","content":[{"type":"text","text":"Notes"}]}]}
						]
					},
					{
						"type":"tableRow",
						"content":[
							{"type":"tableCell","attrs":{"rowspan":2},"content":[{"type":"paragraph","content":[{"type":"text","text":"Pro"}]}]},
							{"type":"tableCell","content":[
								{"type":"paragraph","content":[{"type":"text","text":"A | B"}]},
								{"type":"paragraph","content":[{"type":"text","text":"Line 2"}]}
							]}
						]
					},
					{
						"type":"tableRow",
						"content":[
							{"type":"tableCell","attrs":{"colspan":1},"content":[{"type":"paragraph"}]}
						]
					}
				]
			}
		]
	}`

	r := NewTiptapRenderer(nil)
	htmlOut := r.Render(doc)

	wantHTML := `<div class="table-wrapper"><table><thead><tr><th><p>Plan</p></th><th><p>Notes</p></th></tr></thead><tbody><tr><td rowspan="2"><p>Pro</p></td><td><p>A | B</p><p>Line 2</p></td></tr><tr><td></td></tr></tbody></table></div>`
	if htmlOut != wantHTML {
		t.Errorf("table HTML mismatch:\ngot:  %s\nwant: %s", htmlOut, wantHTML)
	}

	// Table without leading all-header row (header column only) should use <tbody> without <thead>.
	colHeaderDoc := `{"type":"doc","content":[{"type":"table","content":[{"type":"tableRow","content":[{"type":"tableHeader","content":[{"type":"paragraph","content":[{"type":"text","text":"Key"}]}]},{"type":"tableCell","content":[{"type":"paragraph","content":[{"type":"text","text":"Val"}]}]}]}]}]}`
	colHTML := r.Render(colHeaderDoc)
	if strings.Contains(colHTML, "<thead>") || !strings.Contains(colHTML, "<tbody><tr><th><p>Key</p></th><td><p>Val</p></td></tr></tbody>") {
		t.Errorf("header-column table HTML unexpected: %s", colHTML)
	}

	md := TiptapToMarkdown(doc)
	for _, want := range []string{
		"| Plan | Notes |",
		"| --- | --- |",
		`| Pro | A \| B<br>Line 2 |`,
	} {
		if !strings.Contains(md, want) {
			t.Errorf("table Markdown missing %q:\n%s", want, md)
		}
	}
}

func TestFilterUnsafeBlocks(t *testing.T) {
	doc := `{"type":"doc","content":[
		{"type":"paragraph","content":[{"type":"text","text":"ok"}]},
		{"type":"componentBlock","attrs":{"component":"custom_html","params":{"html":"<script>x</script>"}}},
		{"type":"componentBlock","attrs":{"component":"latest_posts","params":{"limit":5}}}
	]}`
	capFn := func(c string) string {
		if c == "custom_html" {
			return "content:unfiltered_html"
		}
		return ""
	}
	filtered, removed := FilterUnsafeBlocks(doc, capFn, func(cap string) bool { return false })
	if len(removed) != 1 || removed[0] != "custom_html" {
		t.Fatalf("removed = %v, want [custom_html]", removed)
	}
	if strings.Contains(filtered, "custom_html") {
		t.Errorf("custom_html should be stripped: %s", filtered)
	}
	if !strings.Contains(filtered, "latest_posts") {
		t.Errorf("latest_posts should remain: %s", filtered)
	}
}

func TestPostTaxonomyAndMenuServices(t *testing.T) {
	database := setupContentDB(t)
	siteSvc := NewSiteService(database)
	catSvc := NewCategoryService(database)
	tagSvc := NewTagService(database)
	postSvc := NewPostService(database)
	menuSvc := NewMenuService(database, siteSvc)

	_ = siteSvc.Set("site.name", "My Blog", "general")
	if got := siteSvc.Info().Name; got != "My Blog" {
		t.Fatalf("SiteInfo().Name = %q, want My Blog", got)
	}

	cat, err := catSvc.Create("技術", "", "Tech posts", "", 0)
	if err != nil {
		t.Fatalf("Create category: %v", err)
	}
	tag, err := tagSvc.Create("GoLang", "")
	if err != nil {
		t.Fatalf("Create tag: %v", err)
	}

	p, err := postSvc.Create(PostInput{
		Title:        "First Post",
		Body:         `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hello world from Go!"}]}]}`,
		PostType:     "post",
		Status:       "published",
		CategoryIDs:  []string{cat.ID},
		TagIDs:       []string{tag.ID},
		SaveRevision: true,
	})
	if err != nil {
		t.Fatalf("Create post: %v", err)
	}
	if p.Slug != "first-post" || len(p.Categories) != 1 || len(p.Tags) != 1 {
		t.Fatalf("unexpected post: %+v", p)
	}

	revs, err := postSvc.ListRevisions(p.ID, 10)
	if err != nil || len(revs) != 1 {
		t.Fatalf("ListRevisions = %d, err=%v", len(revs), err)
	}

	// Trash & restore
	if err := postSvc.Trash(p.ID); err != nil {
		t.Fatalf("Trash: %v", err)
	}
	list, total, _ := postSvc.List(PostFilter{PostType: "post"})
	if total != 0 || len(list) != 0 {
		t.Fatalf("trashed post should not appear in default list: total=%d", total)
	}
	if err := postSvc.Restore(p.ID); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// Menu tree resolution
	m, err := menuSvc.Create("Primary", "primary")
	if err != nil {
		t.Fatalf("Create menu: %v", err)
	}
	parentID := core.NewID()
	err = menuSvc.ReplaceItems(m.ID, []*MenuItem{
		{ID: parentID, Label: "Post Link", TargetType: "post", TargetID: p.ID},
		{Label: "Cat Child", ParentID: parentID, TargetType: "category", TargetID: cat.ID},
	})
	if err != nil {
		t.Fatalf("ReplaceItems: %v", err)
	}
	resolved, err := menuSvc.GetByLocation("primary")
	if err != nil || resolved == nil || len(resolved.Items) != 1 || len(resolved.Items[0].Children) != 1 {
		t.Fatalf("ResolveTree failed: %+v err=%v", resolved, err)
	}
	if resolved.Items[0].URL != "/posts/first-post" {
		t.Errorf("resolved post URL = %q", resolved.Items[0].URL)
	}
}

func TestTagFindOrCreateByName(t *testing.T) {
	database := setupContentDB(t)
	tagSvc := NewTagService(database)

	// Blank and hash-only inputs return nil without creating a tag.
	for _, blank := range []string{"", "   ", "#", "＃＃  "} {
		got, err := tagSvc.FindOrCreateByName(blank)
		if err != nil || got != nil {
			t.Fatalf("FindOrCreateByName(%q) = (%+v, %v), want (nil, nil)", blank, got, err)
		}
	}

	// Leading '#' and surrounding spaces are stripped; slug is auto-generated.
	goTag, err := tagSvc.FindOrCreateByName("  #GoLang  ")
	if err != nil || goTag == nil {
		t.Fatalf("FindOrCreateByName(#GoLang): (%+v, %v)", goTag, err)
	}
	if goTag.Name != "GoLang" || goTag.Slug != "golang" {
		t.Fatalf("got tag = %+v, want Name=GoLang Slug=golang", goTag)
	}

	// Case-insensitive match (including full-width '＃') reuses the existing tag.
	sameTag, err := tagSvc.FindOrCreateByName("＃golang")
	if err != nil || sameTag == nil || sameTag.ID != goTag.ID {
		t.Fatalf("expected existing tag ID %q, got (%+v, %v)", goTag.ID, sameTag, err)
	}

	// Japanese tag name preserves Unicode slug.
	jaTag, err := tagSvc.FindOrCreateByName("#設計パターン")
	if err != nil || jaTag == nil {
		t.Fatalf("FindOrCreateByName(Japanese): (%+v, %v)", jaTag, err)
	}
	if jaTag.Name != "設計パターン" || jaTag.Slug != "設計パターン" {
		t.Fatalf("got Japanese tag = %+v", jaTag)
	}

	// Distinct names that collapse to the same base slug get auto-suffixed (-2, -3).
	cppTag, err := tagSvc.FindOrCreateByName("C++")
	if err != nil || cppTag == nil {
		t.Fatalf("FindOrCreateByName(C++): (%+v, %v)", cppTag, err)
	}
	csTag, err := tagSvc.FindOrCreateByName("C#")
	if err != nil || csTag == nil {
		t.Fatalf("FindOrCreateByName(C#): (%+v, %v)", csTag, err)
	}
	if cppTag.Slug != "c" || csTag.Slug != "c-2" {
		t.Fatalf("expected slug collision suffixing: C++=%q, C#=%q", cppTag.Slug, csTag.Slug)
	}
}

func TestPostCreateKeepsEmptyExcerptAndPlainTextHelpers(t *testing.T) {
	database := setupContentDB(t)
	postSvc := NewPostService(database)

	body := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"本文の冒頭テキストです。これは抜粋が未入力のときに自動でDBに書き込まれてはいけません。"}]}]}`
	p, err := postSvc.Create(PostInput{
		Title:    "No Excerpt Post",
		Body:     body,
		PostType: "post",
		Status:   "published",
	})
	if err != nil {
		t.Fatalf("Create post: %v", err)
	}
	if p.Excerpt != "" {
		t.Fatalf("expected empty Excerpt when omitted on Create, got %q", p.Excerpt)
	}

	if got := PlainTextFromPost(p.Body, p.BodyMarkdown); !strings.HasPrefix(got, "本文の冒頭テキストです。") {
		t.Fatalf("PlainTextFromPost = %q", got)
	}
	if got := PlainTextFromPost("", "# Heading\n\nMarkdown **fallback** text."); got != "Heading Markdown fallback text." {
		t.Fatalf("PlainTextFromPost markdown fallback = %q", got)
	}
	if got := StripHTMLToPlainText("<p>あいうえお<strong>かきくけこ</strong></p>"); got != "あいうえおかきくけこ" {
		t.Fatalf("StripHTMLToPlainText = %q, want %q", got, "あいうえおかきくけこ")
	}
	if got := TruncatePlainText(StripHTMLToPlainText("<p>あいうえお<strong>かきくけこ</strong></p>"), 6); got != "あいうえおか..." {
		t.Fatalf("TruncatePlainText = %q, want %q", got, "あいうえおか...")
	}
	// Literal '<' and '>' in plain text must not be stripped as HTML.
	mathBody := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"条件は x < 10 です。また a < b and c > d も保持されます。"}]}]}`
	mathPlain := PlainTextFromPost(mathBody, "")
	if got := TruncatePlainText(mathPlain, 160); got != "条件は x < 10 です。また a < b and c > d も保持されます。" {
		t.Fatalf("TruncatePlainText dropped '<' text: got %q", got)
	}
	if got := StripHTMLToPlainText("<p>条件は x &lt; 10 です</p>"); got != "条件は x < 10 です" {
		t.Fatalf("StripHTMLToPlainText entity unescape = %q", got)
	}
	if got := StripHTMLToPlainText("条件は x < 10 です"); got != "条件は x < 10 です" {
		t.Fatalf("StripHTMLToPlainText bare '<' = %q", got)
	}

	mdNoDesc := RenderPostMarkdown(p)
	if strings.Contains(mdNoDesc, "description:") {
		t.Fatalf("expected RenderPostMarkdown to omit description when both MetaDescription and Excerpt are empty:\n%s", mdNoDesc)
	}
	p.MetaDescription = "SEO summary"
	p.Excerpt = "Author summary"
	mdWithMeta := RenderPostMarkdown(p)
	if !strings.Contains(mdWithMeta, `description: "SEO summary"`) {
		t.Fatalf("expected RenderPostMarkdown to prefer MetaDescription:\n%s", mdWithMeta)
	}
}

func TestPageSortOrderAndEmbedAllowedHosts(t *testing.T) {
	db := setupContentDB(t)
	posts := NewPostService(db)

	root, err := posts.Create(PostInput{
		Title:    "Docs",
		Slug:     "docs",
		PostType: "page",
		Status:   "published",
	})
	if err != nil {
		t.Fatalf("create root: %v", err)
	}

	// Create children with titles in reverse alphabetical order vs sort_order
	for _, tc := range []struct {
		title string
		slug  string
		order int
	}{
		{"Zebra First", "zebra", 10},
		{"Alpha Third", "alpha", 30},
		{"Middle Second", "middle", 20},
	} {
		if _, err := posts.Create(PostInput{
			Title:     tc.title,
			Slug:      tc.slug,
			PostType:  "page",
			Status:    "published",
			ParentID:  root.ID,
			SortOrder: tc.order,
		}); err != nil {
			t.Fatalf("create child %s: %v", tc.slug, err)
		}
	}

	children, err := posts.ListChildPages(root.ID, "sort_order")
	if err != nil {
		t.Fatalf("ListChildPages: %v", err)
	}
	if len(children) != 3 {
		t.Fatalf("expected 3 children, got %d", len(children))
	}
	if children[0].Title != "Zebra First" || children[1].Title != "Middle Second" || children[2].Title != "Alpha Third" {
		t.Fatalf("unexpected sort_order result: %q, %q, %q", children[0].Title, children[1].Title, children[2].Title)
	}

	// Update sort_order and verify persistence
	updated, err := posts.Update(children[2].ID, PostInput{
		Title:     children[2].Title,
		Slug:      "alpha",
		PostType:  "page",
		Status:    "published",
		ParentID:  root.ID,
		SortOrder: 1,
	})
	if err != nil {
		t.Fatalf("update child: %v", err)
	}
	if updated.SortOrder != 1 {
		t.Fatalf("expected SortOrder=1, got %d", updated.SortOrder)
	}
	children, err = posts.ListChildPages(root.ID, "sort_order")
	if err != nil || children[0].Title != "Alpha Third" {
		t.Fatalf("expected Alpha Third first after update, got %v (err=%v)", children[0].Title, err)
	}

	// ParseEmbedAllowedHosts normalization & validation
	hosts := ParseEmbedAllowedHosts(" https://www.Docswell.com/s/foo , docswell.com:443\ninvalid host\n*.evil.com\nwww.docswell.com ")
	if len(hosts) != 2 || hosts[0] != "www.docswell.com" || hosts[1] != "docswell.com" {
		t.Fatalf("ParseEmbedAllowedHosts = %#v", hosts)
	}

	embedDoc := `{"type":"doc","content":[{"type":"embed","attrs":{"url":"https://www.docswell.com/s/test","html":"<iframe src=\"https://www.docswell.com/slide/123/embed\"></iframe>"}}]}`
	defaultRenderer := NewTiptapRenderer(nil)
	if out := defaultRenderer.Render(embedDoc); strings.Contains(out, "<iframe") {
		t.Errorf("expected unconfigured host iframe to be blocked, got: %s", out)
	}
	customRenderer := NewTiptapRenderer(nil)
	customRenderer.ExtraEmbedHosts = hosts
	if out := customRenderer.Render(embedDoc); !strings.Contains(out, `<iframe src="https://www.docswell.com/slide/123/embed"`) {
		t.Errorf("expected configured host iframe to render, got: %s", out)
	}
}

func TestHTMLToTiptapRichNodesAndImageHelpers(t *testing.T) {
	rawHTML := `
	<figure class="wp-block-image aligncenter">
		<img src="https://old.example.com/uploads/hero.png" alt="Hero" width="480" />
		<figcaption>Figure caption</figcaption>
	</figure>
	<p>Text with <mark data-color="green">highlight</mark>, H<sub>2</sub>O, x<sup>2</sup>, and <a href="https://example.com" target="_blank">ext</a>.</p>
	<pre><code class="language-go">fmt.Println("hi")</code></pre>
	<figure class="wp-block-embed">
		<div class="wp-block-embed__wrapper">https://www.youtube.com/watch?v=dQw4w9WgXcQ</div>
	</figure>
	<div data-td-component="callout" data-td-params='{"variant":"tip","body":"Watch out"}'></div>`

	doc := HTMLToTiptapJSON(rawHTML)
	for _, want := range []string{
		`"type":"image"`,
		`"align":"center"`,
		`"width":480`,
		`"caption":"Figure caption"`,
		`"type":"highlight"`,
		`"color":"green"`,
		`"type":"subscript"`,
		`"type":"superscript"`,
		`"target":"_blank"`,
		`"type":"codeBlock"`,
		`"language":"go"`,
		`"type":"embed"`,
		`"url":"https://www.youtube.com/watch?v=dQw4w9WgXcQ"`,
		`"type":"componentBlock"`,
		`"component":"callout"`,
		`"variant":"tip"`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("HTMLToTiptapJSON missing %s:\n%s", want, doc)
		}
	}

	urls := CollectTiptapImageURLs(doc)
	if len(urls) != 1 || urls[0] != "https://old.example.com/uploads/hero.png" {
		t.Fatalf("CollectTiptapImageURLs = %#v", urls)
	}

	rewritten, count := RewriteTiptapImageURLs(doc, func(src string) string {
		if src == "https://old.example.com/uploads/hero.png" {
			return "/uploads/2026/hero.png"
		}
		return src
	})
	if count != 1 || !strings.Contains(rewritten, `"/uploads/2026/hero.png"`) || strings.Contains(rewritten, "old.example.com") {
		t.Fatalf("RewriteTiptapImageURLs count=%d doc=%s", count, rewritten)
	}
}

func TestHTMLToTiptapInlineImageWhitespaceAndVideoEmbeds(t *testing.T) {
	// 1. Whitespace between inline nodes must be preserved when splitting a paragraph around images.
	raw := `<p>Hello <strong>world</strong><img src="/uploads/a.png" alt="A" /> after <em>italic</em></p>`
	doc := HTMLToTiptapJSON(raw)
	rendered := NewTiptapRenderer(nil).Render(doc)
	for _, want := range []string{
		`<p>Hello <strong>world</strong></p>`,
		`<img src="/uploads/a.png" alt="A"`,
		`<p>after <em>italic</em></p>`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered HTML missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "Helloworld") || strings.Contains(rendered, "afteritalic") {
		t.Fatalf("inline whitespace was stripped:\n%s", rendered)
	}

	// 2. Gutenberg wp-block-embed preserves YouTube & Vimeo video players through TiptapRenderer.
	embedHTML := `
	<figure class="wp-block-embed">
		<div class="wp-block-embed__wrapper">https://www.youtube.com/watch?v=dQw4w9WgXcQ</div>
	</figure>
	<figure class="wp-block-embed">
		<div class="wp-block-embed__wrapper">https://vimeo.com/123456789</div>
	</figure>
	<figure class="wp-block-embed">
		<div class="wp-block-embed__wrapper">https://evil.example/?q=youtube.com/watch?v=dQw4w9WgXcQ</div>
	</figure>`
	embedDoc := HTMLToTiptapJSON(embedHTML)
	embedRendered := NewTiptapRenderer(nil).Render(embedDoc)
	if !strings.Contains(embedRendered, `<iframe src="https://www.youtube-nocookie.com/embed/dQw4w9WgXcQ"`) {
		t.Errorf("expected YouTube iframe player, got:\n%s", embedRendered)
	}
	if !strings.Contains(embedRendered, `<iframe src="https://player.vimeo.com/video/123456789"`) {
		t.Errorf("expected Vimeo iframe player, got:\n%s", embedRendered)
	}
	if strings.Contains(embedRendered, `<iframe src="https://evil.example`) {
		t.Errorf("spoofed embed URL must not render iframe:\n%s", embedRendered)
	}
}

func TestPostCreateAtomicExternalRefRejectsDuplicate(t *testing.T) {
	database := setupContentDB(t)
	posts := NewPostService(database)

	first, err := posts.Create(PostInput{
		Title:          "First",
		PostType:       "page",
		Status:         "published",
		ExternalSource: "wordpress",
		ExternalID:     "wp-777",
		ExternalURL:    "https://old.example/first",
	})
	if err != nil || first == nil {
		t.Fatalf("first Create: %v", err)
	}

	_, err = posts.Create(PostInput{
		Title:          "Second Duplicate",
		PostType:       "page",
		Status:         "published",
		ExternalSource: "wordpress",
		ExternalID:     "wp-777",
	})
	var dupErr *DuplicateExternalRefError
	if !errors.As(err, &dupErr) || dupErr.Existing == nil || dupErr.Existing.ID != first.ID {
		t.Fatalf("expected DuplicateExternalRefError pointing to %s, got %v", first.ID, err)
	}

	list, total, err := posts.List(PostFilter{PostType: "page"})
	if err != nil || total != 1 || len(list) != 1 {
		t.Fatalf("expected exactly 1 page in DB after duplicate Create, got total=%d err=%v", total, err)
	}
}

func TestEmbedIframeSanitizationIsIdempotent(t *testing.T) {
	initialDoc := `{"type":"doc","content":[{"type":"embed","attrs":{"url":"https://www.youtube.com/watch?v=abc","html":"<iframe src=\"https://www.youtube.com/embed/abc?start=5&end=20\" onload=\"alert(1)\"></iframe>"}}]}`
	renderer := NewTiptapRenderer(nil)

	doc := initialDoc
	for cycle := 1; cycle <= 3; cycle++ {
		var removed []string
		doc, removed = FilterUnsafeBlocksWithHosts(doc, nil, nil, nil)
		if len(removed) != 0 {
			t.Fatalf("cycle %d: unexpected removed blocks: %v", cycle, removed)
		}
		rendered := renderer.Render(doc)
		if strings.Contains(rendered, "&amp;amp;") {
			t.Fatalf("cycle %d: iframe query string was double-escaped: %s", cycle, rendered)
		}
		if !strings.Contains(rendered, `src="https://www.youtube.com/embed/abc?start=5&amp;end=20"`) {
			t.Fatalf("cycle %d: expected single-escaped iframe query string, got: %s", cycle, rendered)
		}
		if strings.Contains(rendered, "onload") {
			t.Fatalf("cycle %d: unsafe onload attribute survived: %s", cycle, rendered)
		}
	}
}
