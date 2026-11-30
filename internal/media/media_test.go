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

	// Reject HTML/script uploads
	if _, err := svc.Upload("xss.html", bytes.NewBufferString("<html><script>alert(1)</script></html>"), "", ""); err == nil {
		t.Error("expected HTML upload to be rejected")
	}

	items, total, err := svc.List("hello", "image", 10, 0, "/blog")
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("List() = %d/%d err=%v", len(items), total, err)
	}

	if err := svc.Delete(it.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(uploadsDir, filepath.FromSlash(it.Path))); !os.IsNotExist(err) {
		t.Error("expected file removed after Delete")
	}
}
