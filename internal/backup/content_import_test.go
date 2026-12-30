package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
)

type recordingRemoteStorage struct {
	mu          sync.Mutex
	objects     map[string][]byte
	deleteCalls []string
}

func (s *recordingRemoteStorage) Put(relPath, _ string, data []byte) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.objects == nil {
		s.objects = map[string][]byte{}
	}
	url := "https://cdn.example.com/" + strings.TrimLeft(relPath, "/")
	cp := make([]byte, len(data))
	copy(cp, data)
	s.objects[url] = cp
	return url, nil
}

func (s *recordingRemoteStorage) Delete(storedPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteCalls = append(s.deleteCalls, storedPath)
	delete(s.objects, storedPath)
	return nil
}

func makeContentImportTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.SetRGBA(0, 0, color.RGBA{R: 12, G: 120, B: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestImportContentFromArchiveRejectsZipSlip(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = filepath.Join(tmp, "dst.db")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("close db: %v", closeErr)
		}
	}()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	zipPath := filepath.Join(tmp, "zipslip.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(`{"format_version":1,"created_at":"2026-12-30T00:00:00Z","components":["uploads"],"files":[]}`)); err != nil {
		t.Fatal(err)
	}
	w2, err := zw.Create("uploads/../../escape.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w2.Write([]byte("evil")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	_, err = ImportContentFromArchive(context.Background(), cfg, database, mediaSvc, zipPath, ContentImportOptions{})
	if err == nil || !strings.Contains(err.Error(), "verify backup archive") {
		t.Fatalf("expected VerifyArchive rejection for Zip Slip, got %v", err)
	}
}

func TestImportContentFromArchivePreservesUsersAndEnvOptions(t *testing.T) {
	srcTmp := t.TempDir()
	srcCfg := core.DefaultConfig(srcTmp)
	srcCfg.DBSQLitePath = filepath.Join(srcTmp, "src.db")
	if err := srcCfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	srcDB, err := db.Open(srcCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcDB.Close() }()
	if _, err := srcDB.Migrate(); err != nil {
		t.Fatal(err)
	}
	srcUser, err := srcDB.SeedInitial(db.SeedOptions{
		SiteName:      "Source Site",
		AdminName:     "Src Admin",
		AdminEmail:    "src@example.com",
		AdminPassword: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	srcSite := content.NewSiteService(srcDB)
	if err := srcSite.Set("mail.smtp_host", "smtp.src.local", "mail"); err != nil {
		t.Fatal(err)
	}
	if err := srcSite.Set("plugin.cloud-storage.bucket", "src-bucket", "plugin:cloud-storage"); err != nil {
		t.Fatal(err)
	}

	zipPath := filepath.Join(srcTmp, "src.zip")
	if _, err := Create(context.Background(), srcCfg, srcDB, CreateOptions{
		Components: []Component{ComponentContent, ComponentSettings, ComponentUsers, ComponentMail},
		OutputPath: zipPath,
	}); err != nil {
		t.Fatalf("Create backup: %v", err)
	}
	_ = srcUser

	dstTmp := t.TempDir()
	dstCfg := core.DefaultConfig(dstTmp)
	dstCfg.DBSQLitePath = filepath.Join(dstTmp, "dst.db")
	if err := dstCfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	dstDB, err := db.Open(dstCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstDB.Close() }()
	if _, err := dstDB.Migrate(); err != nil {
		t.Fatal(err)
	}
	dstUser, err := dstDB.SeedInitial(db.SeedOptions{
		SiteName:      "Destination Site",
		AdminName:     "Dst Admin",
		AdminEmail:    "dst@example.com",
		AdminPassword: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	dstSite := content.NewSiteService(dstDB)
	if err := dstSite.Set("mail.smtp_host", "smtp.dst.local", "mail"); err != nil {
		t.Fatal(err)
	}
	if err := dstSite.Set("plugin.cloud-storage.bucket", "dst-bucket", "plugin:cloud-storage"); err != nil {
		t.Fatal(err)
	}

	dstMedia := media.NewService(dstDB, dstCfg.UploadsDir(), dstCfg.UploadMaxBytes)
	res, err := ImportContentFromArchive(context.Background(), dstCfg, dstDB, dstMedia, zipPath, ContentImportOptions{
		DefaultAuthorID: dstUser,
	})
	if err != nil {
		t.Fatalf("ImportContentFromArchive: %v", err)
	}
	if res.SettingsImported == 0 || len(res.SkippedItems) == 0 {
		t.Fatalf("unexpected import result: %+v", res)
	}

	dstSite.InvalidateCache()
	if got := dstSite.Info().Name; got != "Source Site" {
		t.Fatalf("site.name = %q, want Source Site", got)
	}
	if got := dstSite.GetString("mail.smtp_host", ""); got != "smtp.dst.local" {
		t.Fatalf("mail.smtp_host was overwritten: %q", got)
	}
	if got := dstSite.GetString("plugin.cloud-storage.bucket", ""); got != "dst-bucket" {
		t.Fatalf("plugin.cloud-storage.bucket was overwritten: %q", got)
	}
	var dstEmails int
	if err := dstDB.QueryRow(`SELECT COUNT(*) FROM users WHERE email = 'dst@example.com'`).Scan(&dstEmails); err != nil {
		t.Fatal(err)
	}
	if dstEmails != 1 {
		t.Fatalf("expected destination admin preserved, got %d", dstEmails)
	}
}

func TestImportContentFromArchivePreservesSameBucketRemoteMedia(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = filepath.Join(tmp, "site.db")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	adminID, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Remote Media Site",
		AdminName:     "Admin",
		AdminEmail:    "admin@example.com",
		AdminPassword: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}

	drv := &recordingRemoteStorage{}
	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	mediaSvc.SetStorageDriver(drv)

	item, err := mediaSvc.Upload("hero.png", bytes.NewReader(makeContentImportTestPNG(t)), adminID, "")
	if err != nil {
		t.Fatalf("upload remote media: %v", err)
	}
	if !strings.HasPrefix(item.Path, "https://cdn.example.com/") {
		t.Fatalf("expected offloaded remote URL, got %q", item.Path)
	}

	postSvc := content.NewPostService(database)
	if _, err := postSvc.Create(content.PostInput{
		PostType:  "post",
		Title:     "Remote Hero Post",
		Slug:      "remote-hero",
		Status:    "published",
		AuthorID:  adminID,
		OGImageID: item.ID,
		Body:      `{"type":"doc","content":[{"type":"image","attrs":{"src":"` + item.URL + `"}}]}`,
	}); err != nil {
		t.Fatalf("create post: %v", err)
	}

	// Default cloud-storage backup includes content, settings, media_meta (no local uploads).
	zipPath := filepath.Join(tmp, "same-site.zip")
	if _, err := Create(context.Background(), cfg, database, CreateOptions{
		Components: []Component{ComponentContent, ComponentSettings, ComponentMediaMeta},
		OutputPath: zipPath,
	}); err != nil {
		t.Fatalf("create backup: %v", err)
	}

	// Import back into the same site sharing the same remote bucket.
	res, err := ImportContentFromArchive(context.Background(), cfg, database, mediaSvc, zipPath, ContentImportOptions{
		DefaultAuthorID: adminID,
	})
	if err != nil {
		t.Fatalf("ImportContentFromArchive: %v", err)
	}
	if res.PostsImported != 1 {
		t.Fatalf("expected 1 post imported, got %+v", res)
	}

	drv.mu.Lock()
	delCount := len(drv.deleteCalls)
	_, objStillPresent := drv.objects[item.Path]
	drv.mu.Unlock()
	if delCount != 0 {
		t.Fatalf("same-bucket restore must not delete remote objects; got %d delete call(s)", delCount)
	}
	if !objStillPresent {
		t.Fatalf("referenced remote object %q was deleted from bucket", item.Path)
	}

	restoredPost, err := postSvc.GetBySlug("remote-hero", "post", false)
	if err != nil || restoredPost == nil || restoredPost.OGImageID != item.ID {
		t.Fatalf("expected restored post OGImageID=%q preserved, got %+v (err=%v)", item.ID, restoredPost, err)
	}
	if count := mediaSvc.Count(); count != 1 {
		t.Fatalf("expected reused remote media without duplicates, got %d media rows", count)
	}
}

func TestImportContentFromArchiveMetadataOnlyPreservesLocalUploads(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = filepath.Join(tmp, "site.db")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	adminID, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Local Media Site",
		AdminName:     "Admin",
		AdminEmail:    "admin@example.com",
		AdminPassword: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}

	pngBytes := makeContentImportTestPNG(t)
	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	localItem, err := mediaSvc.Upload("keep-me.png", bytes.NewReader(pngBytes), adminID, "")
	if err != nil {
		t.Fatalf("upload local media: %v", err)
	}
	diskPath := filepath.Join(cfg.UploadsDir(), filepath.FromSlash(localItem.Path))
	if _, err := os.Stat(diskPath); err != nil {
		t.Fatalf("expected local file on disk before import: %v", err)
	}

	postSvc := content.NewPostService(database)
	if _, err := postSvc.Create(content.PostInput{
		PostType:  "post",
		Title:     "Local Image Post",
		Slug:      "local-image-post",
		Status:    "published",
		AuthorID:  adminID,
		OGImageID: localItem.ID,
		Body:      `{"type":"doc","content":[{"type":"image","attrs":{"src":"` + localItem.CanonicalURL + `"}}]}`,
	}); err != nil {
		t.Fatalf("create post: %v", err)
	}

	// Partial backup with media_meta but WITHOUT uploads/.
	zipPath := filepath.Join(tmp, "metadata-only.zip")
	if _, err := Create(context.Background(), cfg, database, CreateOptions{
		Components: []Component{ComponentContent, ComponentSettings, ComponentMediaMeta},
		OutputPath: zipPath,
	}); err != nil {
		t.Fatalf("create metadata-only backup: %v", err)
	}

	res, err := ImportContentFromArchive(context.Background(), cfg, database, mediaSvc, zipPath, ContentImportOptions{
		DefaultAuthorID: adminID,
	})
	if err != nil {
		t.Fatalf("ImportContentFromArchive: %v", err)
	}
	if res.MediaSkipped != 0 {
		t.Fatalf("expected existing local media to be reused without skipping, got %+v", res)
	}

	// Physical file and DB media record must remain intact.
	afterBytes, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("metadata-only import wiped local upload file %s: %v", diskPath, err)
	}
	if !bytes.Equal(afterBytes, pngBytes) {
		t.Fatal("local upload file contents changed unexpectedly")
	}
	gotMedia, err := mediaSvc.GetByID(localItem.ID, "")
	if err != nil || gotMedia == nil {
		t.Fatalf("existing local media record %q was deleted: err=%v", localItem.ID, err)
	}
	restoredPost, err := postSvc.GetBySlug("local-image-post", "post", false)
	if err != nil || restoredPost == nil || restoredPost.OGImageID != localItem.ID {
		t.Fatalf("expected OGImageID=%q preserved after metadata-only import, got %+v (err=%v)", localItem.ID, restoredPost, err)
	}
}
