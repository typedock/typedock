package media

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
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

	if err := svc.Delete(it.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(uploadsDir, filepath.FromSlash(it.Path))); !os.IsNotExist(err) {
		t.Error("expected file removed after Delete")
	}
}
