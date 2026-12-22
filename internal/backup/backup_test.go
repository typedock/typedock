package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/mail"
	"github.com/typedock/typedock/internal/s3client"
)

func setupTestInstance(t *testing.T, appURL string) (*core.Config, *db.DB) {
	t.Helper()
	tmp := t.TempDir()
	cfg, err := core.LoadConfig(tmp, filepath.Join(tmp, "storage"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.AppURL = appURL
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Close()
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return cfg, database
}

func TestPortableBackupAndRestoreFullWithSecretResealing(t *testing.T) {
	ctx := context.Background()
	srcCfg, srcDB := setupTestInstance(t, "https://old.example.com")
	srcSite := content.NewSiteService(srcDB)
	srcAuth := auth.NewService(srcDB, srcCfg.SessionSecret)
	srcAuth.SetEncryptionKey(srcCfg.AppKey)

	// Create source user + enable TOTP secret encrypted under srcCfg.AppKey
	srcUser, err := srcAuth.CreateUser("alice@example.com", "Alice", "strongpass123!", "admin", "alice")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	totpEnc, err := sealAESGCM(deriveScopedKey("typedock:totp:v1:", srcCfg.AppKey), totpEncPrefix, "JBSWY3DPEHPK3PXP")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.Exec(`UPDATE users SET two_factor_secret = ?, two_factor_enabled = 1 WHERE id = ?`, totpEnc, srcUser.ID); err != nil {
		t.Fatal(err)
	}

	// Create parent & child categories and posts (child inserted first in DB is tested via self-ref parent_id)
	now := core.NowUTC()
	if _, err := srcDB.Exec(`INSERT INTO categories (id, name, slug, parent_id, created_at) VALUES (?, ?, ?, NULL, ?)`, "cat-parent", "Docs", "docs", now); err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.Exec(`INSERT INTO categories (id, name, slug, parent_id, created_at) VALUES (?, ?, ?, ?, ?)`, "cat-child", "Guides", "guides", "cat-parent", now); err != nil {
		t.Fatal(err)
	}
	if err := srcDB.AddTranslationGroup("tg-parent", "page"); err != nil {
		t.Fatal(err)
	}
	if err := srcDB.AddTranslationGroup("tg-child", "page"); err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.Exec(`INSERT INTO posts (id, title, slug, post_type, status, body, excerpt, author_id, parent_id, translation_group_id, created_at, updated_at) VALUES (?, ?, ?, 'page', 'published', ?, ?, ?, NULL, ?, ?, ?)`,
		"post-parent", "Parent Page", "parent", `<p>Visit https://old.example.com/docs</p>`, "summary", srcUser.ID, "tg-parent", now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.Exec(`INSERT INTO posts (id, title, slug, post_type, status, body, excerpt, author_id, parent_id, translation_group_id, created_at, updated_at) VALUES (?, ?, ?, 'page', 'published', ?, ?, ?, ?, ?, ?, ?)`,
		"post-child", "Child Page", "child", `<p>Child body</p>`, "child", srcUser.ID, "post-parent", "tg-child", now, now); err != nil {
		t.Fatal(err)
	}

	// Create site options: regular setting, mail setting, encrypted SMTP password, secret cloud-storage key
	_ = srcSite.Set("site_name", "Old Journal", "general")
	_ = srcSite.Set("site_url", "https://old.example.com", "general")
	_ = srcSite.Set("plugin.cloud-storage.secret_key", "TOP_SECRET_S3_KEY", "plugin:cloud-storage")
	srcMail := mail.NewService(srcSite, srcCfg.AppKey)
	if err := srcMail.SaveSettings(mail.Settings{
		Driver:       mail.DriverSMTP,
		FromEmail:    "noreply@old.example.com",
		SMTPHost:     "smtp.old.example.com",
		SMTPPort:     587,
		SMTPUsername: "mailer",
	}, "my-smtp-secret-pass", false); err != nil {
		t.Fatalf("mail.SaveSettings: %v", err)
	}

	// Create external source + encrypted credentials under srcCfg.AppKey
	if _, err := srcDB.Exec(`INSERT INTO external_sources (id, slug, name, provider, status, config, created_at, updated_at) VALUES (?, ?, ?, ?, 'active', '{}', ?, ?)`,
		"ext-1", "github-repo", "GitHub Repo", "github", now, now); err != nil {
		t.Fatal(err)
	}
	encExtCred, err := external.EncryptCredentials(srcCfg.AppKey, map[string]string{"token": "ghp_secret123"})
	if err != nil {
		t.Fatalf("EncryptCredentials: %v", err)
	}
	if _, err := srcDB.Exec(`INSERT INTO external_source_credentials (source_id, payload, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		"ext-1", encExtCred, now, now); err != nil {
		t.Fatalf("insert external_source_credentials: %v", err)
	}

	// Create local upload, custom theme, and bundled theme
	if err := os.MkdirAll(filepath.Join(srcCfg.UploadsDir(), "2026"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcCfg.UploadsDir(), "2026", "photo.txt"), []byte("photo-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcCfg.ThemesDir, "my-brand"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcCfg.ThemesDir, "my-brand", "theme.json"), []byte(`{"name":"Brand"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcCfg.ThemesDir, "default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcCfg.ThemesDir, "default", "theme.json"), []byte(`{"name":"Default"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Create full backup INCLUDING secrets (and excluding bundled themes)
	allComps, err := ParseComponents("all")
	if err != nil {
		t.Fatal(err)
	}
	created, err := Create(ctx, srcCfg, srcDB, CreateOptions{
		Components:     allComps,
		Note:           "full migration test",
		ExcludeBundled: true,
	})
	if err != nil {
		t.Fatalf("Create backup: %v", err)
	}
	if !created.Manifest.IncludesSecrets {
		t.Fatal("expected IncludesSecrets=true")
	}

	// Verify archive integrity
	verified, err := VerifyArchive(created.Path)
	if err != nil {
		t.Fatalf("VerifyArchive: %v", err)
	}
	if verified.Note != "full migration test" {
		t.Fatalf("unexpected manifest note: %q", verified.Note)
	}

	// Ensure bundled "default" theme was skipped while "my-brand" was included
	hasBrand := false
	for _, f := range verified.Files {
		if strings.HasPrefix(f.Path, "themes/default/") {
			t.Fatalf("bundled theme should have been excluded: %s", f.Path)
		}
		if f.Path == "themes/my-brand/theme.json" {
			hasBrand = true
		}
	}
	if !hasBrand {
		t.Fatal("expected custom theme themes/my-brand/theme.json in backup")
	}

	// 2. Restore into a BRAND NEW instance with a DIFFERENT AppKey and NewURL
	dstCfg, dstDB := setupTestInstance(t, "https://new.example.com")
	if dstCfg.AppKey == srcCfg.AppKey {
		t.Fatal("test instances must have distinct AppKeys")
	}
	res, err := Restore(ctx, dstCfg, dstDB, created.Path, RestoreOptions{
		Components:  allComps,
		NewURL:      "https://new.example.com",
		RewriteURLs: true,
	})
	if err != nil {
		t.Fatalf("Restore full: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("unexpected warnings on full restore with secrets: %v", res.Warnings)
	}

	// Verify TOTP secret was transparently re-sealed under dstCfg.AppKey
	dstAuth := auth.NewService(dstDB, dstCfg.SessionSecret)
	dstAuth.SetEncryptionKey(dstCfg.AppKey)
	plainTOTP, totpEnabled, err := dstAuth.GetTOTPSecret(srcUser.ID)
	if err != nil || !totpEnabled || plainTOTP != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("re-sealed TOTP mismatch: plain=%q enabled=%v err=%v", plainTOTP, totpEnabled, err)
	}

	// Verify SMTP password was re-sealed under dstCfg.AppKey
	dstSite := content.NewSiteService(dstDB)
	dstMail := mail.NewService(dstSite, dstCfg.AppKey)
	loadedMail := dstMail.LoadSettings()
	if loadedMail.SMTPHost != "smtp.old.example.com" || loadedMail.SMTPPassword != "my-smtp-secret-pass" {
		t.Fatalf("re-sealed mail mismatch: host=%q pass=%q", loadedMail.SMTPHost, loadedMail.SMTPPassword)
	}
	if got := dstSite.GetString("plugin.cloud-storage.secret_key", ""); got != "TOP_SECRET_S3_KEY" {
		t.Fatalf("expected secret option restored, got %q", got)
	}

	// Verify External Source credentials were re-sealed under dstCfg.AppKey
	var resealedPayload string
	if err := dstDB.QueryRow(`SELECT payload FROM external_source_credentials WHERE source_id = 'ext-1'`).Scan(&resealedPayload); err != nil {
		t.Fatalf("query external_source_credentials: %v", err)
	}
	creds, err := external.DecryptCredentials(dstCfg.AppKey, resealedPayload)
	if err != nil || creds["token"] != "ghp_secret123" {
		t.Fatalf("re-sealed external creds mismatch: %#v err=%v", creds, err)
	}

	// Verify URL rewrite and parent/child hierarchy
	var body, parentID string
	if err := dstDB.QueryRow(`SELECT body FROM posts WHERE id = 'post-parent'`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "https://new.example.com/docs") {
		t.Fatalf("expected rewritten URL in post body, got %q", body)
	}
	if err := dstDB.QueryRow(`SELECT parent_id FROM posts WHERE id = 'post-child'`).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	if parentID != "post-parent" {
		t.Fatalf("expected parent_id='post-parent', got %q", parentID)
	}

	// Verify files extracted
	if b, err := os.ReadFile(filepath.Join(dstCfg.UploadsDir(), "2026", "photo.txt")); err != nil || string(b) != "photo-bytes" {
		t.Fatalf("upload file mismatch: %q err=%v", string(b), err)
	}
	if _, err := os.Stat(filepath.Join(dstCfg.ThemesDir, "my-brand", "theme.json")); err != nil {
		t.Fatalf("custom theme not restored: %v", err)
	}
}

func TestSelectiveRestoreWithoutUsersAndWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	srcCfg, srcDB := setupTestInstance(t, "https://src.example.com")
	srcSite := content.NewSiteService(srcDB)
	srcAuth := auth.NewService(srcDB, srcCfg.SessionSecret)
	srcAuth.SetEncryptionKey(srcCfg.AppKey)

	srcUser, err := srcAuth.CreateUser("owner@example.com", "Owner", "strongpass123!", "admin", "owner")
	if err != nil {
		t.Fatal(err)
	}
	totpEnc, err := sealAESGCM(deriveScopedKey("typedock:totp:v1:", srcCfg.AppKey), totpEncPrefix, "JBSWY3DPEHPK3PXP")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.Exec(`UPDATE users SET two_factor_secret = ?, two_factor_enabled = 1 WHERE id = ?`, totpEnc, srcUser.ID); err != nil {
		t.Fatal(err)
	}
	now := core.NowUTC()
	if err := srcDB.AddTranslationGroup("tg-p1", "post"); err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.Exec(`INSERT INTO posts (id, title, slug, post_type, status, body, author_id, translation_group_id, created_at, updated_at) VALUES (?, ?, ?, 'post', 'published', '<p>hi</p>', ?, ?, ?, ?)`,
		"p1", "Hello", "hello", srcUser.ID, "tg-p1", now, now); err != nil {
		t.Fatal(err)
	}
	_ = srcSite.Set("plugin.cloud-storage.secret_key", "MUST_NOT_LEAK", "plugin:cloud-storage")
	_ = srcSite.Set("site_name", "Safe Blog", "general")

	// Backup WITHOUT secrets (but WITH users)
	created, err := Create(ctx, srcCfg, srcDB, CreateOptions{
		Components: []Component{ComponentContent, ComponentSettings, ComponentUsers},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Ensure secret key did NOT enter site_options.jsonl
	zr, err := zip.OpenReader(created.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Name == SecretsFilename {
			t.Fatal("secrets.json must not exist when secrets component is excluded")
		}
		if f.Name == "db/site_options.jsonl" {
			b, rErr := readZipFileBytes(f)
			if rErr != nil {
				t.Fatal(rErr)
			}
			if strings.Contains(string(b), "MUST_NOT_LEAK") {
				t.Fatal("secret option leaked into non-secret backup!")
			}
		}
	}
	_ = zr.Close()

	// Case A: Restore WITHOUT users (Install Wizard flow with newly created admin)
	dstCfgA, dstDBA := setupTestInstance(t, "https://dst-a.example.com")
	dstAuthA := auth.NewService(dstDBA, dstCfgA.SessionSecret)
	newAdmin, err := dstAuthA.CreateUser("newadmin@example.com", "New Admin", "newpass123!", "admin", "new-admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dstCfgA, dstDBA, created.Path, RestoreOptions{
		Components:      []Component{ComponentContent, ComponentSettings},
		DefaultAuthorID: newAdmin.ID,
	}); err != nil {
		t.Fatalf("Restore without users: %v", err)
	}
	var gotAuthor string
	if err := dstDBA.QueryRow(`SELECT author_id FROM posts WHERE id = 'p1'`).Scan(&gotAuthor); err != nil {
		t.Fatal(err)
	}
	if gotAuthor != newAdmin.ID {
		t.Fatalf("expected author remapped to new admin %q, got %q", newAdmin.ID, gotAuthor)
	}

	// Case B: Restore WITH users (from archive that had secrets -> verify 2FA lockout protection when secrets NOT selected on restore)
	fullCreated, err := Create(ctx, srcCfg, srcDB, CreateOptions{
		Components: []Component{ComponentContent, ComponentUsers, ComponentSecrets},
	})
	if err != nil {
		t.Fatal(err)
	}
	dstCfgB, dstDBB := setupTestInstance(t, "https://dst-b.example.com")
	resB, err := Restore(ctx, dstCfgB, dstDBB, fullCreated.Path, RestoreOptions{
		Components: []Component{ComponentContent, ComponentUsers}, // intentionally omit ComponentSecrets
	})
	if err != nil {
		t.Fatalf("Restore users without secrets: %v", err)
	}
	var totpEnabled int
	if err := dstDBB.QueryRow(`SELECT two_factor_enabled FROM users WHERE id = ?`, srcUser.ID).Scan(&totpEnabled); err != nil {
		t.Fatal(err)
	}
	if totpEnabled != 0 {
		t.Fatal("expected 2FA disabled when restoring users without secrets")
	}
	if len(resB.Warnings) == 0 {
		t.Fatal("expected warning explaining 2FA reset")
	}
}

func TestVerifyArchiveRejectsTamperingAndZipSlip(t *testing.T) {
	ctx := context.Background()
	cfg, database := setupTestInstance(t, "https://sec.example.com")
	created, err := Create(ctx, cfg, database, CreateOptions{
		Components: []Component{ComponentContent, ComponentSettings},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Tamper with a file inside the ZIP -> SHA-256 verification must fail.
	tamperedPath := filepath.Join(t.TempDir(), "tampered.zip")
	if err := rewriteZipEntry(created.Path, tamperedPath, "db/posts.jsonl", []byte(`{"columns":["id"]}`+"\n"+`["tampered"]`+"\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyArchive(tamperedPath); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("expected checksum/size mismatch error, got %v", err)
	}

	// 2. Zip Slip entry -> must be rejected.
	slipPath := filepath.Join(t.TempDir(), "slip.zip")
	f, err := os.Create(slipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("manifest.json")
	_, _ = w.Write([]byte(`{"format_version":1,"created_at":"2026-12-22T00:00:00Z","components":["uploads"],"files":[]}`))
	w2, _ := zw.Create("../escape.txt")
	_, _ = w2.Write([]byte("evil"))
	_ = zw.Close()
	_ = f.Close()

	if _, err := VerifyArchive(slipPath); err == nil || !strings.Contains(err.Error(), "traversal") {
		t.Fatalf("expected path traversal rejection, got %v", err)
	}
}

func rewriteZipEntry(srcZip, dstZip, targetName string, newContent []byte) error {
	zr, err := zip.OpenReader(srcZip)
	if err != nil {
		return err
	}
	defer func() { _ = zr.Close() }()
	out, err := os.Create(dstZip)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(out)
	for _, f := range zr.File {
		w, err := zw.Create(f.Name)
		if err != nil {
			return err
		}
		if f.Name == targetName {
			if _, err := w.Write(newContent); err != nil {
				return err
			}
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(w, rc)
		_ = rc.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return out.Close()
}

func TestS3PrefixGenerationRetentionAndSchedule(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	prefix := GenerateS3BackupPrefix(now)
	re := regexp.MustCompile(`^backups/20261222-[0-9a-f]{12}$`)
	if !re.MatchString(prefix) {
		t.Fatalf("unexpected date-random prefix %q", prefix)
	}

	// Schedule checks
	rs := RemoteSettings{Schedule: "daily", ScheduleHourUTC: 3}
	if !IsScheduleDue(rs, now) {
		t.Fatal("expected daily schedule due at 04:00 UTC when never run")
	}
	rs.LastScheduledAt = time.Date(2026, 12, 22, 3, 5, 0, 0, time.UTC).Format(time.RFC3339)
	if IsScheduleDue(rs, now) {
		t.Fatal("expected daily schedule NOT due after already running today")
	}

	// Mock S3 server for upload + list + prune
	var mu sync.Mutex
	objs := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/bkt/")
		switch {
		case r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objs[key] = b
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			pfx := r.URL.Query().Get("prefix")
			keys := make([]string, 0, len(objs))
			for k := range objs {
				if strings.HasPrefix(k, pfx) {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			var buf bytes.Buffer
			buf.WriteString(`<ListBucketResult><IsTruncated>false</IsTruncated>`)
			for i, k := range keys {
				ts := time.Date(2026, 12, 20+i, 3, 0, 0, 0, time.UTC).Format(time.RFC3339)
				_ = xml.EscapeText(&buf, []byte(""))
				fmt.Fprintf(&buf, `<Contents><Key>%s</Key><Size>%d</Size><LastModified>%s</LastModified><ETag>"e"</ETag></Contents>`, k, len(objs[k]), ts)
			}
			buf.WriteString(`</ListBucketResult>`)
			_, _ = w.Write(buf.Bytes())
		case r.Method == http.MethodDelete:
			delete(objs, key)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	client := s3client.New(s3client.Config{
		Endpoint:  srv.URL,
		Bucket:    "bkt",
		AccessKey: "AK",
		SecretKey: "SK",
		PathStyle: true,
	})
	client.HTTPClient = srv.Client()

	tmp := t.TempDir()
	for i := 1; i <= 3; i++ {
		p := filepath.Join(tmp, fmt.Sprintf("typedock-backup-2026122%d-030000-0000000%d.zip", i, i))
		if err := os.WriteFile(p, []byte("zipdata"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := UploadToS3(context.Background(), client, prefix, p); err != nil {
			t.Fatalf("UploadToS3 %d: %v", i, err)
		}
	}

	deleted, err := PruneRemoteBackups(context.Background(), client, prefix, 2)
	if err != nil {
		t.Fatalf("PruneRemoteBackups: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 old backup pruned, got %d", deleted)
	}
	remaining, err := ListRemoteBackups(context.Background(), client, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 2 {
		t.Fatalf("expected 2 backups remaining, got %d", len(remaining))
	}
}
