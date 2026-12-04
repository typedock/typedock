package plugin

import (
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/component"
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
	for _, p := range def.Params {
		if p.Name == "answer" && p.Type == "textarea" {
			foundTextarea = true
		}
	}
	if !foundTextarea {
		t.Fatalf("expected faq_item answer param to have type=textarea, got %#v", def.Params)
	}

	renderer := component.NewRenderer(mgr.Components, nil, nil)
	out, err := renderer.Render("faq_item", map[string]any{
		"question": "How do I <script>x</script> install?",
		"answer":   "Follow **these steps**:\n\n- Download binary\n- Visit [Docs](/docs)\n- Bad [link](javascript:alert(1))",
		"open":     true,
	}, &component.RenderContext{})
	if err != nil {
		t.Fatalf("Render(faq_item): %v", err)
	}
	for _, want := range []string{
		`<details class="td-faq-item" open>`,
		`<summary class="td-faq-summary">How do I &lt;script&gt;x&lt;/script&gt; install?</summary>`,
		`<strong>these steps</strong>`,
		`<a href="/docs">Docs</a>`,
		`<li>Download binary</li>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("faq_item output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "javascript:") || strings.Contains(out, "<script>") {
		t.Errorf("faq_item output leaked unsafe markup:\n%s", out)
	}
}
