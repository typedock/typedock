package backup

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
)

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
