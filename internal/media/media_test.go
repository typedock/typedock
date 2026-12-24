package media

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestMediaUploadListDelete(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	uploadsDir := filepath.Join(tmp, "uploads")
	svc := NewService(database, uploadsDir, 1<<20)

	// Generate a 4x3 PNG in memory
	img := image.NewRGBA(image.Rect(0, 0, 4, 3))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}

	it, err := svc.Upload("hello.png", &buf, "", "/blog")
	if err != nil {
		t.Fatalf("Upload png: %v", err)
	}
	if it.MimeType != "image/png" || it.Width != 4 || it.Height != 3 {
		t.Fatalf("unexpected media metadata: %+v", it)
	}
	if _, err := os.Stat(filepath.Join(uploadsDir, filepath.FromSlash(it.Path))); err != nil {
		t.Fatalf("uploaded file missing on disk: %v", err)
	}

	// Upload a valid 32x32 ICO header + minimal payload
	icoData := make([]byte, 32)
	icoData[0], icoData[1] = 0x00, 0x00 // reserved
	icoData[2], icoData[3] = 0x01, 0x00 // type = ICO
	icoData[4], icoData[5] = 0x01, 0x00 // count = 1
	icoData[6], icoData[7] = 32, 32     // 32x32
	icoItem, err := svc.Upload("site.ico", bytes.NewReader(icoData), "", "/blog")
	if err != nil {
		t.Fatalf("Upload ico: %v", err)
	}
	if icoItem.MimeType != "image/x-icon" || icoItem.Width != 32 || icoItem.Height != 32 {
		t.Fatalf("unexpected ico metadata: %+v", icoItem)
	}
	if filepath.Ext(icoItem.Path) != ".ico" {
		t.Fatalf("expected .ico extension, got %q", icoItem.Path)
	}

	// Reject HTML/script and SVG uploads (XSS safety)
	if _, err := svc.Upload("xss.html", bytes.NewBufferString("<html><script>alert(1)</script></html>"), "", ""); err == nil {
		t.Error("expected HTML upload to be rejected")
	}
	if _, err := svc.Upload("xss.svg", bytes.NewBufferString(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), "", ""); err == nil {
		t.Error("expected SVG upload to be rejected")
	}

	items, total, err := svc.List("hello", "image", 10, 0, "/blog")
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("List() = %d/%d err=%v", len(items), total, err)
	}
	icoItems, icoTotal, err := svc.List("site.ico", "image", 10, 0, "/blog")
	if err != nil || icoTotal != 1 || len(icoItems) != 1 {
		t.Fatalf("List(site.ico, image) = %d/%d err=%v", len(icoItems), icoTotal, err)
	}

	if err := svc.AddTags(context.Background(), it, []string{"lang:ja", " screenshot ", "SCREENSHOT"}, TagSourceLocale); err != nil {
		t.Fatal(err)
	}
	if len(it.Tags) != 2 {
		t.Fatalf("tags after deduplication = %v", it.Tags)
	}
	japanese, jaTotal, err := svc.ListForLocale("", "image", "ja", 10, 0, "/blog")
	if err != nil || jaTotal != 2 || len(japanese) != 2 {
		t.Fatalf("Japanese picker should include tagged and shared uploads: %d/%d err=%v", len(japanese), jaTotal, err)
	}
	english, enTotal, err := svc.ListForLocale("", "image", "en", 10, 0, "/blog")
	if err != nil || enTotal != 1 || len(english) != 1 || english[0].ID != icoItem.ID {
		t.Fatalf("English picker should see only the shared upload: %d/%d err=%v", len(english), enTotal, err)
	}

	if err := svc.Delete(it.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(uploadsDir, filepath.FromSlash(it.Path))); !os.IsNotExist(err) {
		t.Error("expected file removed after Delete")
	}
}

func TestMediaImportFromURLDedupAndSSRF(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	uploadsDir := filepath.Join(tmp, "uploads")
	svc := NewService(database, uploadsDir, 1<<20)

	// Generate a 6x5 PNG in memory
	img := image.NewRGBA(image.Rect(0, 0, 6, 5))
	img.Set(1, 1, color.RGBA{0, 128, 255, 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/img/sample.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	// 1. Default HTTPClient (nil) MUST block loopback URLs (SSRF guard).
	if _, err := svc.ImportFromURL(context.Background(), ImportURLOptions{
		SourceURL: srv.URL + "/img/sample.png",
	}); err == nil {
		t.Fatal("expected SSRF protection to reject loopback URL when HTTPClient is nil")
	}

	// 2. With injected test HTTPClient, download succeeds and stores metadata.
	res1, err := svc.ImportFromURL(context.Background(), ImportURLOptions{
		SourceURL:      srv.URL + "/img/sample.png",
		AltText:        "Sample Diagram",
		Caption:        "Diagram caption",
		BasePath:       "/docs",
		ExternalSource: "wordpress",
		ExternalID:     "wp-att-42",
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("ImportFromURL first call: %v", err)
	}
	if res1.Deduplicated || res1.Item == nil {
		t.Fatalf("expected fresh import, got %+v", res1)
	}
	if res1.Item.Width != 6 || res1.Item.Height != 5 || res1.Item.AltText != "Sample Diagram" || !strings.HasPrefix(res1.Item.URL, "/docs/uploads/") {
		t.Fatalf("unexpected imported item: %+v", res1.Item)
	}
	if hits != 1 {
		t.Fatalf("expected 1 HTTP fetch, got %d", hits)
	}

	// 3. Second call with same source_url deduplicates without re-fetching.
	res2, err := svc.ImportFromURL(context.Background(), ImportURLOptions{
		SourceURL:  srv.URL + "/img/sample.png",
		BasePath:   "/docs",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("ImportFromURL dedup by URL: %v", err)
	}
	if !res2.Deduplicated || res2.Item.ID != res1.Item.ID || hits != 1 {
		t.Fatalf("expected deduplicated hit without refetch: res=%+v hits=%d", res2, hits)
	}

	// 4. Different URL but same (external_source, external_id) also deduplicates.
	res3, err := svc.ImportFromURL(context.Background(), ImportURLOptions{
		SourceURL:      srv.URL + "/img/other-url.png",
		ExternalSource: "wordpress",
		ExternalID:     "wp-att-42",
		BasePath:       "/docs",
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("ImportFromURL dedup by external_id: %v", err)
	}
	if !res3.Deduplicated || res3.Item.ID != res1.Item.ID || hits != 1 {
		t.Fatalf("expected deduplicated hit by external_id: res=%+v hits=%d", res3, hits)
	}
}

func TestCanonicalURLAndIndexedRelPathLookup(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	svc := NewService(database, filepath.Join(tmp, "uploads"), 10<<20)
	svc.SetMediaBaseURL("https://cdn-a.example.com/site")

	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	item, err := svc.Upload("hero.png", bytes.NewReader(pngBuf.Bytes()), "", "/blog")
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	wantURL := "https://cdn-a.example.com/site/uploads/" + item.Path
	wantCanonical := "/blog/uploads/" + item.Path
	if item.URL != wantURL {
		t.Fatalf("item.URL = %q, want %q", item.URL, wantURL)
	}
	if item.CanonicalURL != wantCanonical {
		t.Fatalf("item.CanonicalURL = %q, want %q", item.CanonicalURL, wantCanonical)
	}

	// Verify FindByRelPath resolves cleanly and rejects mismatched path with same ID.
	found, err := svc.FindByRelPath(item.Path, "")
	if err != nil || found == nil || found.ID != item.ID {
		t.Fatalf("FindByRelPath(%q) = (%+v, %v), want %s", item.Path, found, err, item.ID)
	}
	wrongPath := "1999/01/" + item.ID + ".png"
	if bad, err := svc.FindByRelPath(wrongPath, ""); err != nil || bad != nil {
		t.Fatalf("FindByRelPath(%q) = (%+v, %v), want (nil, nil)", wrongPath, bad, err)
	}

	// Verify the primary lookup query uses the primary-key index instead of scanning media.
	var id, parent, notused int
	var detail string
	if err := database.QueryRow(`EXPLAIN QUERY PLAN SELECT id FROM media WHERE id = ? LIMIT 1`, item.ID).Scan(&id, &parent, &notused, &detail); err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	if strings.Contains(strings.ToUpper(detail), "SCAN") {
		t.Fatalf("expected indexed PK lookup for media proxy, got plan: %s", detail)
	}
}
