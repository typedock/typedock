package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/search"
)

func TestSearchExportCLI(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "search.db")
	cfg.AppBasePath = "/sub"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	postSvc := content.NewPostService(database)
	published, err := postSvc.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Published Post", Slug: "published",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Visible public body."}]}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	gated, err := postSvc.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Gated Post", Slug: "gated",
		Body: `{"type":"doc","content":[` +
			`{"type":"paragraph","content":[{"type":"text","text":"Public teaser only."}]},` +
			`{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"scopes":["plan:pro"]}}},` +
			`{"type":"paragraph","content":[{"type":"text","text":"CLI_SECRET_PAYLOAD"}]}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := postSvc.Create(content.PostInput{
		PostType: "page", Status: "published", Title: "Docs Parent", Slug: "docs",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Parent page."}]}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := postSvc.Create(content.PostInput{
		PostType: "page", Status: "published", Title: "Docs Child", Slug: "child", ParentID: parent.ID,
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Child page."}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE posts SET updated_at = ? WHERE id = ?`, "2020-01-01T00:00:00Z", published.ID); err != nil {
		t.Fatal(err)
	}
	siteSvc := content.NewSiteService(database)
	if err := siteSvc.SetPublicLocale("ja", "Japanese", true); err != nil {
		t.Fatal(err)
	}
	if _, err := postSvc.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Japanese Disabled Locale Post", Slug: "jp-disabled", Locale: "ja",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"excluded locale body"}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := siteSvc.SetPublicLocale("ja", "Japanese", false); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if err := RunSearch([]string{"export", "--type=post"}, cfg, database, &out, &errOut); err != nil {
		t.Fatalf("RunSearch export: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON docs, got %d:\n%s", len(lines), out.String())
	}
	foundPublished, foundGated := false, false
	for _, line := range lines {
		var doc search.Document
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			t.Fatalf("decode NDJSON: %v", err)
		}
		if doc.Type != "post" {
			t.Fatalf("expected post doc, got %+v", doc)
		}
		if doc.Title == "Japanese Disabled Locale Post" {
			t.Fatalf("inactive public locale leaked into search export: %+v", doc)
		}
		if doc.ID == published.ID {
			foundPublished = true
			if doc.URL != "/sub/posts/published" || !strings.Contains(doc.PublicText, "Visible public body.") {
				t.Fatalf("unexpected published doc: %+v", doc)
			}
		}
		if doc.ID == gated.ID {
			foundGated = true
			if strings.Contains(doc.PublicText, "CLI_SECRET_PAYLOAD") || !strings.Contains(doc.PublicText, "Public teaser only.") {
				t.Fatalf("gated export leaked secret or omitted public text: %+v", doc)
			}
		}
	}
	if !foundPublished || !foundGated {
		t.Fatalf("missing exported docs: published=%v gated=%v", foundPublished, foundGated)
	}

	// JSON array format + --updated-since filter.
	out.Reset()
	if err := RunSearch([]string{"export", "--format=json", "--type=post", "--updated-since=2021-01-01T00:00:00Z"}, cfg, database, &out, &errOut); err != nil {
		t.Fatalf("RunSearch updated-since: %v", err)
	}
	var docs []search.Document
	if err := json.Unmarshal(out.Bytes(), &docs); err != nil {
		t.Fatalf("decode JSON array: %v", err)
	}
	if len(docs) != 1 || docs[0].ID != gated.ID {
		t.Fatalf("expected only gated doc updated after cutoff, got %+v", docs)
	}

	// Page type filter includes parent_slug for child pages.
	out.Reset()
	if err := RunSearch([]string{"export", "--type=page"}, cfg, database, &out, &errOut); err != nil {
		t.Fatalf("RunSearch pages: %v", err)
	}
	pageLines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(pageLines) != 2 {
		t.Fatalf("expected 2 page docs, got %d", len(pageLines))
	}
	childFound := false
	for _, line := range pageLines {
		var doc search.Document
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Type != "page" {
			t.Fatalf("expected page doc, got %+v", doc)
		}
		if doc.Title == "Docs Child" {
			childFound = true
			if doc.ParentSlug != "docs" {
				t.Fatalf("expected parent_slug=docs, got %+v", doc)
			}
		}
	}
	if !childFound {
		t.Fatalf("child page missing from export")
	}
}
