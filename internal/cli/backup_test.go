package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupCLIBackupEnv(t *testing.T) (*core.Config, *db.DB) {
	t.Helper()
	tmp := t.TempDir()
	cfg, err := core.LoadConfig(tmp, filepath.Join(tmp, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	return cfg, database
}

func TestRunBackupCreateVerifyRestoreAndS3(t *testing.T) {
	var mu sync.Mutex
	s3Store := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/bkt/")
		switch {
		case r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			s3Store[key] = b
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			var buf bytes.Buffer
			buf.WriteString(`<ListBucketResult><IsTruncated>false</IsTruncated>`)
			for k, v := range s3Store {
				buf.WriteString(`<Contents><Key>` + k + `</Key><Size>`)
				buf.WriteString(strings.TrimSpace(string([]byte{byte('0' + len(v)%9)})))
				buf.WriteString(`</Size><LastModified>2026-12-22T12:00:00Z</LastModified><ETag>"e"</ETag></Contents>`)
			}
			buf.WriteString(`</ListBucketResult>`)
			_, _ = w.Write(buf.Bytes())
		case r.Method == http.MethodGet:
			b, ok := s3Store[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		}
	}))
	defer srv.Close()

	prevClient := BackupHTTPClient
	BackupHTTPClient = srv.Client()
	t.Cleanup(func() { BackupHTTPClient = prevClient })

	// Source instance
	srcCfg, srcDB := setupCLIBackupEnv(t)
	srcSite := content.NewSiteService(srcDB)
	_ = srcSite.Set("site_name", "CLI Source Blog", "general")
	if err := srcDB.AddTranslationGroup("tg-1", "post"); err != nil {
		t.Fatal(err)
	}
	now := core.NowUTC()
	if _, err := srcDB.Exec(`INSERT INTO posts (id, title, slug, post_type, status, body, translation_group_id, created_at, updated_at) VALUES ('p1', 'CLI Post', 'cli-post', 'post', 'published', '<p>hello</p>', 'tg-1', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}

	// 1. Create backup and upload to S3
	var out, errBuf bytes.Buffer
	err := RunBackup([]string{
		"create",
		"-components", "content,settings",
		"-note", "cli test",
		"-upload-s3",
		"-s3-endpoint", srv.URL,
		"-s3-bucket", "bkt",
		"-s3-access-key", "AK",
		"-s3-secret-key", "SK",
		"-s3-prefix", "backups/20261222-abcdef123456",
		"-json",
	}, srcCfg, srcDB, &out, &errBuf)
	if err != nil {
		t.Fatalf("backup create failed: %v stderr=%s", err, errBuf.String())
	}
	var created struct {
		Path  string `json:"path"`
		S3Key string `json:"s3_key"`
	}
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("parse create JSON: %v raw=%s", err, out.String())
	}
	if created.Path == "" || !strings.HasPrefix(created.S3Key, "backups/20261222-abcdef123456/") {
		t.Fatalf("unexpected create output: %+v", created)
	}

	// 2. Verify archive
	out.Reset()
	errBuf.Reset()
	if err := RunBackup([]string{"verify", created.Path}, srcCfg, srcDB, &out, &errBuf); err != nil {
		t.Fatalf("backup verify failed: %v", err)
	}
	if !strings.Contains(out.String(), "Verified OK") {
		t.Fatalf("unexpected verify output: %s", out.String())
	}

	// 3. Restore directly from S3 onto a brand-new instance
	dstCfg, dstDB := setupCLIBackupEnv(t)
	dstAuth := auth.NewService(dstDB, dstCfg.SessionSecret)
	adminUser, err := dstAuth.CreateUser("admin@new.example.com", "Admin", "pass123456!", "admin", "admin")
	if err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	err = RunBackup([]string{
		"restore",
		"-from-s3", created.S3Key,
		"-without-users",
		"-default-author", adminUser.ID,
		"-s3-endpoint", srv.URL,
		"-s3-bucket", "bkt",
		"-s3-access-key", "AK",
		"-s3-secret-key", "SK",
	}, dstCfg, dstDB, &out, &errBuf)
	if err != nil {
		t.Fatalf("backup restore from S3 failed: %v stderr=%s", err, errBuf.String())
	}

	dstSite := content.NewSiteService(dstDB)
	if got := dstSite.GetString("site_name", ""); got != "CLI Source Blog" {
		t.Fatalf("expected restored site_name, got %q", got)
	}
	var title, authorID string
	if err := dstDB.QueryRow(`SELECT title, author_id FROM posts WHERE id = 'p1'`).Scan(&title, &authorID); err != nil {
		t.Fatal(err)
	}
	if title != "CLI Post" || authorID != adminUser.ID {
		t.Fatalf("unexpected restored post: title=%q author=%q", title, authorID)
	}

	// Clean up generated local archive check
	if _, err := os.Stat(created.Path); err != nil {
		t.Fatalf("expected local archive at %s: %v", created.Path, err)
	}

	// 4. Explicit exclusion that empties the component set must fail and NOT restore users
	usersOnlyCfg, usersOnlyDB := setupCLIBackupEnv(t)
	uAuth := auth.NewService(usersOnlyDB, usersOnlyCfg.SessionSecret)
	if _, err := uAuth.CreateUser("only@example.com", "Only", "pass123456!", "admin", "only"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if err := RunBackup([]string{"create", "-components", "users", "-json"}, usersOnlyCfg, usersOnlyDB, &out, &errBuf); err != nil {
		t.Fatalf("create users-only backup: %v", err)
	}
	var usersOnlyCreated struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(out.Bytes(), &usersOnlyCreated); err != nil {
		t.Fatal(err)
	}
	emptyDstCfg, emptyDstDB := setupCLIBackupEnv(t)
	out.Reset()
	errBuf.Reset()
	if err := RunBackup([]string{"restore", "-without-users", usersOnlyCreated.Path}, emptyDstCfg, emptyDstDB, &out, &errBuf); err == nil {
		t.Fatal("expected restore -without-users on users-only archive to fail")
	}
	var userCount int
	if err := emptyDstDB.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&userCount); err != nil || userCount != 0 {
		t.Fatalf("expected zero users restored after rejected -without-users, got count=%d err=%v", userCount, err)
	}
}
