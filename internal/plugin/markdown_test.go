package plugin

import (
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
)

func TestRenderSafeMarkdown(t *testing.T) {
	md := "Use **bold**, *italic*, `code`, and [TypeDock](https://example.com/docs).\nLine two.\n\n- First item\n- Second item"
	got := RenderSafeMarkdown(md)

	for _, want := range []string{
		"<strong>bold</strong>",
		"<em>italic</em>",
		"<code>code</code>",
		`<a href="https://example.com/docs">TypeDock</a>`,
		"<br>",
		"<ul>",
		"<li>First item</li>",
		"<li>Second item</li>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("RenderSafeMarkdown missing %q in:\n%s", want, got)
		}
	}

	// Autolinks (angle-bracket URLs, emails, bare GFM URLs) must render without panicking
	auto := RenderSafeMarkdown("Visit <https://example.com/faq> or email <support@example.com> or https://example.org/docs and <javascript:alert(1)> tail.")
	for _, want := range []string{
		`<a href="https://example.com/faq">https://example.com/faq</a>`,
		`<a href="mailto:support@example.com">support@example.com</a>`,
		`<a href="https://example.org/docs">https://example.org/docs</a>`,
		"tail.",
	} {
		if !strings.Contains(auto, want) {
			t.Errorf("RenderSafeMarkdown autolink missing %q in:\n%s", want, auto)
		}
	}
	if strings.Contains(strings.ToLower(auto), "javascript:") {
		t.Errorf("RenderSafeMarkdown leaked unsafe autolink:\n%s", auto)
	}

	// Security: raw HTML and dangerous link schemes must be neutralized
	xss := `<script>alert(1)</script><img src=x onerror=alert(2)> [bad](javascript:alert(3)) [bad2](data:text/html,<script>) [bad3](//evil.example/x)`
	safe := RenderSafeMarkdown(xss)
	for _, forbidden := range []string{"<script", "onerror=", "javascript:", "data:text/html", "//evil.example", "raw HTML omitted"} {
		if strings.Contains(strings.ToLower(safe), strings.ToLower(forbidden)) {
			t.Errorf("RenderSafeMarkdown leaked forbidden token %q in:\n%s", forbidden, safe)
		}
	}
}

func TestAdvancedBlocksFAQItem(t *testing.T) {
	mgr := setupRealPluginsTestEnv(t)
	if err := mgr.Enable("advanced-blocks"); err != nil {
		t.Fatalf("Enable(advanced-blocks): %v", err)
	}

	def := mgr.Components.Get("faq_item")
	if def == nil {
		t.Fatal("expected faq_item component to be registered")
	}
	foundTextarea := false
	foundSchemaBool := false
	for _, p := range def.Params {
		if p.Name == "answer" && p.Type == "textarea" {
			foundTextarea = true
		}
		if p.Name == "schema" && p.Type == "boolean" && p.Default == true {
			foundSchemaBool = true
		}
	}
	if !foundTextarea {
		t.Fatalf("expected faq_item answer param to have type=textarea, got %#v", def.Params)
	}
	if !foundSchemaBool {
		t.Fatalf("expected faq_item schema param to have type=boolean default=true, got %#v", def.Params)
	}

	renderer := component.NewRenderer(mgr.Components, nil, nil)

	// Without rc.Post (e.g. archive context): HTML renders, but no FAQPage JSON-LD is recorded
	archiveRC := &component.RenderContext{PageType: "archive"}
	out, err := renderer.Render("faq_item", map[string]any{
		"question": "How do I <script>x</script> install?",
		"answer":   "Follow **these steps**:\n\n- Download binary\n- Visit [Docs](/docs) or <https://example.com/help>\n- Contact <help@example.com>\n- Bad [link](javascript:alert(1))",
		"open":     true,
	}, archiveRC)
	if err != nil {
		t.Fatalf("Render(faq_item): %v", err)
	}
	for _, want := range []string{
		`<details class="td-faq-item" open>`,
		`<summary class="td-faq-summary">How do I &lt;script&gt;x&lt;/script&gt; install?</summary>`,
		`<strong>these steps</strong>`,
		`<a href="/docs">Docs</a>`,
		`<a href="https://example.com/help">https://example.com/help</a>`,
		`<a href="mailto:help@example.com">help@example.com</a>`,
		`<li>Download binary</li>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("faq_item output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "javascript:") || strings.Contains(out, "<script>") {
		t.Errorf("faq_item output leaked unsafe markup:\n%s", out)
	}
	if len(archiveRC.JSONLD) != 0 {
		t.Errorf("expected no JSON-LD when rc.Post is nil, got %#v", archiveRC.JSONLD)
	}

	// With rc.Post: default (schema omitted) and schema=true record FAQPage JSON-LD; schema=false skips it
	pageRC := &component.RenderContext{
		PageType: "page",
		Post:     &content.Post{ID: "p1", Title: "FAQ Page", Slug: "faq", PostType: "page"},
	}
	if _, err := renderer.Render("faq_item", map[string]any{
		"question": "Default schema question?",
		"answer":   "Yes, **default ON**.",
	}, pageRC); err != nil {
		t.Fatalf("Render default schema: %v", err)
	}
	if _, err := renderer.Render("faq_item", map[string]any{
		"question": "Explicitly enabled question?",
		"answer":   "Included too.",
		"schema":   true,
	}, pageRC); err != nil {
		t.Fatalf("Render schema=true: %v", err)
	}
	if _, err := renderer.Render("faq_item", map[string]any{
		"question": "Opted out question?",
		"answer":   "Should stay out of JSON-LD.",
		"schema":   false,
	}, pageRC); err != nil {
		t.Fatalf("Render schema=false: %v", err)
	}
	if _, err := renderer.Render("faq_item", map[string]any{
		"question": "String false question?",
		"answer":   "Also opted out.",
		"schema":   "false",
	}, pageRC); err != nil {
		t.Fatalf("Render schema=string false: %v", err)
	}
	if len(pageRC.JSONLD) != 2 {
		t.Fatalf("expected 2 JSON-LD entries (default + true), got %d: %#v", len(pageRC.JSONLD), pageRC.JSONLD)
	}
	if pageRC.JSONLD[0]["@type"] != "FAQPage" || pageRC.JSONLD[1]["@type"] != "FAQPage" {
		t.Fatalf("expected FAQPage @type in JSON-LD entries, got %#v", pageRC.JSONLD)
	}

	// Markdown representation of advanced blocks included in public Markdown export
	mdRenderer := func(compType string, params map[string]any) (string, error) {
		return renderer.RenderMarkdown(compType, params, archiveRC)
	}
	doc := `{"type":"doc","content":[
		{"type":"paragraph","content":[{"type":"text","text":"Intro"}]},
		{"type":"componentBlock","attrs":{"component":"faq_item","params":{"question":"Does TypeDock need CGO?","answer":"No, it builds with **CGO_ENABLED=0**."}}},
		{"type":"componentBlock","attrs":{"component":"callout","params":{"title":"Note","body":"Read this."}}},
		{"type":"componentBlock","attrs":{"component":"cta_button","params":{"label":"Docs","href":"https://example.com/docs"}}},
		{"type":"componentBlock","attrs":{"component":"speech_bubble","params":{"speaker":"Support","text":"Hello!"}}}
	]}`
	md := content.TiptapToMarkdownWithOptions(doc, false, mdRenderer)
	for _, want := range []string{
		"### Does TypeDock need CGO?",
		"No, it builds with **CGO_ENABLED=0**.",
		"> **Note**",
		"> Read this.",
		"[Docs](https://example.com/docs)",
		"> **Support:** Hello!",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("component Markdown missing %q in:\n%s", want, md)
		}
	}
}

func TestCustomComponentMetaMarkdownCallback(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)
	writeJSPlugin(t, cfg.PluginsDir, "markdown-block", `{
		"slug": "markdown-block",
		"name": "Markdown Block",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
function boot(ctx) {
	ctx.registerBlock("md_blurb", "Markdown Blurb", function(params) {
		return "<div>" + ctx.escapeHtml(params.text || "") + "</div>";
	}, {
		icon: "M",
		markdown: function(params, renderCtx) {
			return "## " + (params.title || renderCtx.post.title);
		}
	});
}
`)
	if err := mgr.Enable("markdown-block"); err != nil {
		t.Fatalf("Enable(markdown-block): %v", err)
	}

	renderer := component.NewRenderer(mgr.Components, nil, nil)
	rc := &component.RenderContext{
		Locale: "en",
		Post:   &content.Post{ID: "p1", Title: "Post Title", Slug: "post", PostType: "post"},
	}
	got, err := renderer.RenderMarkdown("md_blurb", map[string]any{"title": "From Params"}, rc)
	if err != nil || got != "## From Params" {
		t.Fatalf("RenderMarkdown = %q, err=%v", got, err)
	}
	got, err = renderer.RenderMarkdown("md_blurb", map[string]any{}, rc)
	if err != nil || got != "## Post Title" {
		t.Fatalf("RenderMarkdown fallback = %q, err=%v", got, err)
	}
	missing, err := renderer.RenderMarkdown("unknown_component", nil, rc)
	if err != nil || missing != "" {
		t.Fatalf("unknown RenderMarkdown = %q, err=%v", missing, err)
	}
}
