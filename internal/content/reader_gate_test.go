package content

import (
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"golang.org/x/crypto/bcrypt"
)

func TestReaderGateFailSafeDefaults(t *testing.T) {
	doc := `{"type":"doc","content":[
		{"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"Public Intro"}]},
		{"type":"paragraph","content":[{"type":"text","text":"Teaser visible to everyone."}]},
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"scopes":["lead:whitepapers"]}}},
		{"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"Secret Chapter"}]},
		{"type":"paragraph","content":[{"type":"text","text":"TopSecretPayload123"}]}
	]}`

	if !HasReaderGate(doc) {
		t.Fatal("expected HasReaderGate = true")
	}

	// PlainText stops at reader_gate
	plain := PlainTextFromPost(doc, "")
	if !strings.Contains(plain, "Teaser visible") {
		t.Fatalf("expected teaser in plain text, got %q", plain)
	}
	if strings.Contains(plain, "TopSecretPayload123") || strings.Contains(plain, "Secret Chapter") {
		t.Fatalf("protected text leaked into PlainTextFromPost: %q", plain)
	}

	// ExtractHeadings default stops at reader_gate; allowGated=true includes all
	pubHeadings := ExtractHeadings(doc)
	if len(pubHeadings) != 1 || pubHeadings[0].Text != "Public Intro" {
		t.Fatalf("unexpected public headings: %+v", pubHeadings)
	}
	allHeadings := ExtractHeadingsWithOptions(doc, true)
	if len(allHeadings) != 2 || allHeadings[1].Text != "Secret Chapter" {
		t.Fatalf("unexpected gated headings: %+v", allHeadings)
	}

	// Markdown default stops at reader_gate; allowGated=true includes all
	pubMD := TiptapToMarkdown(doc)
	if strings.Contains(pubMD, "TopSecretPayload123") {
		t.Fatalf("protected text leaked into TiptapToMarkdown: %q", pubMD)
	}
	allMD := TiptapToMarkdownWithOptions(doc, true)
	if !strings.Contains(allMD, "TopSecretPayload123") {
		t.Fatalf("expected protected text when allowGated=true: %q", allMD)
	}

	// Component markdown renderers must not be invoked for blocks after an unauthorized reader_gate.
	called := map[string]bool{}
	componentDoc := `{"type":"doc","content":[
		{"type":"paragraph","content":[{"type":"text","text":"Public"}]},
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{}}},
		{"type":"componentBlock","attrs":{"component":"secret_block","params":{}}}
	]}`
	md := TiptapToMarkdownWithOptions(componentDoc, false, func(compType string, _ map[string]any) (string, error) {
		called[compType] = true
		return "SECRET_COMPONENT_MD", nil
	})
	if strings.Contains(md, "SECRET_COMPONENT_MD") || called["secret_block"] {
		t.Fatalf("protected component leaked into Markdown: %q", md)
	}

	// TiptapRenderer default (AllowGated=false) renders gate CTA and drops protected body
	rBlocked := NewTiptapRenderer(func(compType string, params map[string]any) (string, error) {
		if compType == ReaderGateComponentType {
			return `<section class="gate-cta">LOCKED</section>`, nil
		}
		return "", nil
	})
	blockedHTML := rBlocked.Render(doc)
	if !strings.Contains(blockedHTML, "LOCKED") || strings.Contains(blockedHTML, "TopSecretPayload123") {
		t.Fatalf("unexpected blocked HTML: %s", blockedHTML)
	}

	// TiptapRenderer with AllowGated=true wraps protected content in .typedock-paywall-content
	rAllowed := NewTiptapRenderer(nil)
	rAllowed.AllowGated = true
	allowedHTML := rAllowed.Render(doc)
	if !strings.Contains(allowedHTML, `<div class="typedock-paywall-content">`) || !strings.Contains(allowedHTML, "TopSecretPayload123") {
		t.Fatalf("unexpected allowed HTML: %s", allowedHTML)
	}
}

func TestPrepareBodyForSaveHashesAndPreservesPasscode(t *testing.T) {
	raw := `{"type":"doc","content":[
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"passcode":"sakura2026"}}}
	]}`
	saved, hasGate, err := PrepareBodyForSave(raw, "")
	if err != nil {
		t.Fatalf("PrepareBodyForSave: %v", err)
	}
	if !hasGate {
		t.Fatal("expected hasGate=true")
	}
	if strings.Contains(saved, "sakura2026") {
		t.Fatalf("plaintext passcode leaked into saved body: %s", saved)
	}
	params, ok := ExtractReaderGateParams(saved)
	if !ok {
		t.Fatal("expected reader_gate params")
	}
	hash, _ := params["passcode_hash"].(string)
	ver, _ := params["passcode_ver"].(string)
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte("sakura2026")); err != nil {
		t.Fatalf("bcrypt compare failed: %v", err)
	}
	if ver == "" {
		t.Fatal("expected non-empty passcode_ver")
	}

	// Re-saving with blank passcode preserves existing hash & version
	resavedRaw := `{"type":"doc","content":[
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"passcode":"","heading":"Custom"}}}
	]}`
	resaved, _, err := PrepareBodyForSave(resavedRaw, saved)
	if err != nil {
		t.Fatalf("resave PrepareBodyForSave: %v", err)
	}
	params2, _ := ExtractReaderGateParams(resaved)
	if params2["passcode_hash"] != hash || params2["passcode_ver"] != ver {
		t.Fatalf("expected existing passcode hash/ver to be preserved: %+v", params2)
	}

	// Repeated autosave with the SAME plaintext passcode must NOT rotate hash or version
	autosaveRaw := `{"type":"doc","content":[
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"passcode":"sakura2026","heading":"Autosaved"}}}
	]}`
	autosaved, _, err := PrepareBodyForSave(autosaveRaw, resaved)
	if err != nil {
		t.Fatalf("autosave PrepareBodyForSave: %v", err)
	}
	paramsAuto, _ := ExtractReaderGateParams(autosaved)
	if paramsAuto["passcode_hash"] != hash || paramsAuto["passcode_ver"] != ver {
		t.Fatalf("expected same plaintext passcode not to rotate hash/ver: got %+v want hash=%q ver=%q", paramsAuto, hash, ver)
	}

	// Changing to a DIFFERENT plaintext passcode rotates both hash and version
	rotatedRaw := `{"type":"doc","content":[
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"passcode":"summer2026"}}}
	]}`
	rotated, _, err := PrepareBodyForSave(rotatedRaw, autosaved)
	if err != nil {
		t.Fatalf("rotate PrepareBodyForSave: %v", err)
	}
	paramsRot, _ := ExtractReaderGateParams(rotated)
	newHash, _ := paramsRot["passcode_hash"].(string)
	newVer, _ := paramsRot["passcode_ver"].(string)
	if newHash == hash || newVer == "" || newVer == ver {
		t.Fatalf("expected different passcode to rotate hash/ver: old=(%q,%q) new=(%q,%q)", hash, ver, newHash, newVer)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(newHash), []byte("summer2026")); err != nil {
		t.Fatalf("rotated bcrypt compare failed: %v", err)
	}

	// Clearing passcode removes hash & version
	clearRaw := `{"type":"doc","content":[
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"clear_passcode":true}}}
	]}`
	cleared, _, err := PrepareBodyForSave(clearRaw, rotated)
	if err != nil {
		t.Fatalf("clear PrepareBodyForSave: %v", err)
	}
	params3, _ := ExtractReaderGateParams(cleared)
	if _, exists := params3["passcode_hash"]; exists {
		t.Fatalf("expected passcode_hash removed: %+v", params3)
	}
}

func TestPublicSearchExcludesGatedBody(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	posts := NewPostService(database)

	body := `{"type":"doc","content":[
		{"type":"paragraph","content":[{"type":"text","text":"PublicKeywordAlpha"}]},
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"scopes":["plan:pro"]}}},
		{"type":"paragraph","content":[{"type":"text","text":"HiddenSecretKeywordOmega"}]}
	]}`
	p, err := posts.Create(PostInput{
		Title:  "Gated Whitepaper",
		Slug:   "gated-wp",
		Body:   body,
		Status: "published",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !p.HasReaderGate {
		t.Fatal("expected HasReaderGate=true")
	}

	// Public search finds public keyword
	found, total, err := posts.List(PostFilter{Status: "published", Query: "PublicKeywordAlpha", PublicSearch: true})
	if err != nil || total != 1 || len(found) != 1 {
		t.Fatalf("expected public keyword match, got total=%d err=%v", total, err)
	}

	// Public search MUST NOT find hidden keyword behind reader_gate
	foundSecret, totalSecret, err := posts.List(PostFilter{Status: "published", Query: "HiddenSecretKeywordOmega", PublicSearch: true})
	if err != nil || totalSecret != 0 || len(foundSecret) != 0 {
		t.Fatalf("protected body matched public search! total=%d err=%v", totalSecret, err)
	}
}
