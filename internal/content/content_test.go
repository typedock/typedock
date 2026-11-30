package content

import (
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
