package content

import (
	"errors"
	"strings"
	"testing"
)

func TestReaderGateLeadingBlockDoesNotFallbackToBodyMarkdown(t *testing.T) {
	body := `{"type":"doc","content":[{"type":"componentBlock","attrs":{"component":"reader_gate","params":{}}},{"type":"paragraph","content":[{"type":"text","text":"SECRET_PAID_TEXT"}]}]}`
	md := "SECRET_PAID_TEXT in markdown"

	if got := PlainTextFromPost(body, md); got != "" {
		t.Fatalf("PlainTextFromPost leaked markdown fallback: got %q, want empty", got)
	}
	mdOut := RenderPostMarkdown(&Post{Title: "Gated", Slug: "gated", Body: body, BodyMarkdown: md})
	if strings.Contains(mdOut, "SECRET_PAID_TEXT") {
		t.Fatalf("RenderPostMarkdown leaked gated text: %s", mdOut)
	}
}

func TestNestedReaderGateRejectedOnSaveAndTruncatesAllPublicOutputs(t *testing.T) {
	nested := `{"type":"doc","content":[` +
		`{"type":"paragraph","content":[{"type":"text","text":"PUBLIC_INTRO"}]},` +
		`{"type":"blockquote","content":[` +
		`{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"passcode":"topsecret"}}},` +
		`{"type":"paragraph","content":[{"type":"text","text":"SECRET_INSIDE_QUOTE"}]}` +
		`]},` +
		`{"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"SECRET_HEADING"}]},` +
		`{"type":"paragraph","content":[{"type":"text","text":"SECRET_AFTER_QUOTE"}]}` +
		`]}`

	if !HasReaderGate(nested) {
		t.Fatalf("HasReaderGate must detect nested reader_gate")
	}
	if _, _, err := PrepareBodyForSave(nested, ""); !errors.Is(err, ErrNestedReaderGate) {
		t.Fatalf("PrepareBodyForSave error = %v, want ErrNestedReaderGate", err)
	}

	// Even for legacy already-stored nested gates, every public renderer must stop at the gate.
	htmlOut := NewTiptapRenderer(nil).Render(nested)
	for _, secret := range []string{"SECRET_INSIDE_QUOTE", "SECRET_HEADING", "SECRET_AFTER_QUOTE"} {
		if strings.Contains(htmlOut, secret) {
			t.Fatalf("HTML leaked %s: %s", secret, htmlOut)
		}
	}
	if !strings.Contains(htmlOut, "PUBLIC_INTRO") {
		t.Fatalf("HTML missing PUBLIC_INTRO: %s", htmlOut)
	}

	plainOut := PlainTextFromPost(nested, "SECRET_FALLBACK")
	for _, secret := range []string{"SECRET_INSIDE_QUOTE", "SECRET_HEADING", "SECRET_AFTER_QUOTE", "SECRET_FALLBACK"} {
		if strings.Contains(plainOut, secret) {
			t.Fatalf("PlainTextFromPost leaked %s: %s", secret, plainOut)
		}
	}

	mdOut := TiptapToMarkdown(nested)
	for _, secret := range []string{"SECRET_INSIDE_QUOTE", "SECRET_HEADING", "SECRET_AFTER_QUOTE"} {
		if strings.Contains(mdOut, secret) {
			t.Fatalf("TiptapToMarkdown leaked %s: %s", secret, mdOut)
		}
	}

	for _, h := range ExtractHeadingsWithOptions(nested, false) {
		if strings.Contains(h.Text, "SECRET_HEADING") {
			t.Fatalf("ExtractHeadings leaked gated heading: %+v", h)
		}
	}
}
