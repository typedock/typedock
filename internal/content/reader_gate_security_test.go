package content

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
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

func TestReaderGateInsideTableCellStopsAllSubsequentOutput(t *testing.T) {
	tableDoc := `{"type":"doc","content":[` +
		`{"type":"paragraph","content":[{"type":"text","text":"PUBLIC_BEFORE_TABLE"}]},` +
		`{"type":"table","content":[` +
		`{"type":"tableRow","content":[` +
		`{"type":"tableCell","content":[{"type":"paragraph","content":[{"type":"text","text":"PUBLIC_CELL"}]},{"type":"componentBlock","attrs":{"component":"reader_gate","params":{}}},{"type":"paragraph","content":[{"type":"text","text":"SECRET_SAME_CELL"}]}]},` +
		`{"type":"tableCell","content":[{"type":"paragraph","content":[{"type":"text","text":"SECRET_NEXT_CELL"}]}]}` +
		`]},` +
		`{"type":"tableRow","content":[` +
		`{"type":"tableCell","content":[{"type":"paragraph","content":[{"type":"text","text":"SECRET_NEXT_ROW"}]}]}` +
		`]}` +
		`]},` +
		`{"type":"paragraph","content":[{"type":"text","text":"SECRET_AFTER_TABLE"}]}` +
		`]}`

	htmlOut := NewTiptapRenderer(nil).Render(tableDoc)
	if !strings.Contains(htmlOut, "PUBLIC_BEFORE_TABLE") || !strings.Contains(htmlOut, "PUBLIC_CELL") {
		t.Fatalf("expected public content before gate, got %s", htmlOut)
	}
	for _, secret := range []string{"SECRET_SAME_CELL", "SECRET_NEXT_CELL", "SECRET_NEXT_ROW", "SECRET_AFTER_TABLE"} {
		if strings.Contains(htmlOut, secret) {
			t.Fatalf("table HTML leaked %s: %s", secret, htmlOut)
		}
	}
}

func TestLegacyReaderGateDBRowIsProtectedAndRecomputed(t *testing.T) {
	database, err := db.Open(&core.Config{DBDriver: "sqlite", DBSQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() {
		if cErr := database.Close(); cErr != nil {
			t.Errorf("close db: %v", cErr)
		}
	}()
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	nested := `{"type":"doc","content":[` +
		`{"type":"paragraph","content":[{"type":"text","text":"PUBLIC_INTRO"}]},` +
		`{"type":"blockquote","content":[` +
		`{"type":"componentBlock","attrs":{"component":"reader_gate","params":{}}},` +
		`{"type":"paragraph","content":[{"type":"text","text":"LEGACY_SECRET_BODY"}]}` +
		`]}]}`

	svc := NewPostService(database)
	created, err := svc.Create(PostInput{
		Title:  "Legacy Gated",
		Slug:   "legacy-gated",
		Status: "published",
		Locale: "en",
	})
	if err != nil {
		t.Fatalf("create seed post: %v", err)
	}
	if _, err := database.Exec(`
		UPDATE posts SET body = ?, body_markdown = ?, has_reader_gate = 0, public_text = ? WHERE id = ?
	`, nested, "LEGACY_SECRET_BODY", "PUBLIC_INTRO LEGACY_SECRET_BODY", created.ID); err != nil {
		t.Fatalf("simulate legacy post: %v", err)
	}

	// Even before backfill runs, loading the post must detect HasReaderGate and sanitize PublicText.
	p, err := svc.GetByID(created.ID)
	if err != nil || p == nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	if !p.HasReaderGate {
		t.Fatalf("expected HasReaderGate=true for legacy nested gate row")
	}
	if strings.Contains(p.PublicText, "LEGACY_SECRET_BODY") {
		t.Fatalf("scanPost leaked gated text in PublicText: %q", p.PublicText)
	}

	// PublicSearch must never match the leaked gated keyword (neither items nor total) even before backfill.
	found, total, err := svc.List(PostFilter{Status: "published", Query: "LEGACY_SECRET_BODY", PublicSearch: true})
	if err != nil {
		t.Fatalf("List PublicSearch: %v", err)
	}
	if len(found) != 0 || total != 0 {
		t.Fatalf("PublicSearch matched legacy gated secret: got len=%d total=%d, want 0/0", len(found), total)
	}

	// RecomputeReaderGateMetadata fixes the DB columns permanently.
	if err := RecomputeReaderGateMetadata(context.Background(), database); err != nil {
		t.Fatalf("RecomputeReaderGateMetadata: %v", err)
	}
	var dbGate int
	var dbPublic string
	if err := database.QueryRow(`SELECT has_reader_gate, COALESCE(public_text, '') FROM posts WHERE id = ?`, created.ID).Scan(&dbGate, &dbPublic); err != nil {
		t.Fatalf("query recomputed row: %v", err)
	}
	if dbGate != 1 {
		t.Fatalf("db has_reader_gate = %d, want 1", dbGate)
	}
	if strings.Contains(dbPublic, "LEGACY_SECRET_BODY") {
		t.Fatalf("db public_text still leaked secret: %q", dbPublic)
	}
}
