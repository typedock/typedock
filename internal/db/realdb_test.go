package db_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/backup"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
	"github.com/typedock/typedock/internal/s3client"
)

// openRealDB opens the MySQL/PostgreSQL server named by TYPEDOCK_TEST_DB_DRIVER
// (plus TYPEDOCK_TEST_DB_HOST/PORT/NAME/USER/PASSWORD). CI starts them as GitHub Actions
// service containers; locally the tests are skipped unless the variables are set.
func openRealDB(t *testing.T) *db.DB {
	t.Helper()
	driver := os.Getenv("TYPEDOCK_TEST_DB_DRIVER")
	if driver == "" {
		t.Skip("TYPEDOCK_TEST_DB_DRIVER not set; real MySQL/PostgreSQL tests run in CI")
	}
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBDriver = driver
	cfg.DBHost = os.Getenv("TYPEDOCK_TEST_DB_HOST")
	cfg.DBPort, _ = strconv.Atoi(os.Getenv("TYPEDOCK_TEST_DB_PORT"))
	cfg.DBDatabase = os.Getenv("TYPEDOCK_TEST_DB_NAME")
	cfg.DBUsername = os.Getenv("TYPEDOCK_TEST_DB_USER")
	cfg.DBPassword = os.Getenv("TYPEDOCK_TEST_DB_PASSWORD")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open(%s): %v", driver, err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate on %s: %v", driver, err)
	}
	return database
}

// TestRealDBMigrateAndCoreWrites runs migrations and the SQLite-flavoured upserts/inserts that
// RebindForDriver rewrites, against a real server, so dialect bugs (MySQL 8 Error 1071,
// ON CONFLICT / INSERT OR IGNORE rewrites, tx rebinding) fail CI instead of production.
func TestRealDBMigrateAndCoreWrites(t *testing.T) {
	database := openRealDB(t)

	site := content.NewSiteService(database)
	if err := site.Set("site.name", "first", "general"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := site.SetMany("general", []content.Option{
		{Key: "site.name", Value: "second"},
		{Key: "site.description", Value: "d"},
	}); err != nil {
		t.Fatalf("SetMany (upsert in tx): %v", err)
	}
	site.InvalidateCache()
	if got := site.GetString("site.name", ""); got != "second" {
		t.Fatalf("site.name = %q, want %q", got, "second")
	}

	cats := content.NewCategoryService(database)
	cat, err := cats.Create("Cat "+t.Name(), "", "", "", 0)
	if err != nil {
		t.Fatalf("category Create: %v", err)
	}
	posts := content.NewPostService(database)
	p, err := posts.Create(content.PostInput{Title: "Real DB", Status: "draft", CategoryIDs: []string{cat.ID, cat.ID}})
	if err != nil {
		t.Fatalf("post Create with categories (INSERT OR IGNORE): %v", err)
	}
	if _, err := posts.Update(p.ID, content.PostInput{Title: "Real DB 2", Status: "draft", CategoryIDs: []string{cat.ID}}); err != nil {
		t.Fatalf("post Update: %v", err)
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM post_categories WHERE post_id = ?`, p.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("post_categories rows = %d, want 1", n)
	}
}

// TestRealDBPluginKVPrefixAndCursor exercises PluginKV prefix LIKE escaping and
// cursor pagination against live MySQL/PostgreSQL instances in CI.
func TestRealDBPluginKVPrefixAndCursor(t *testing.T) {
	database := openRealDB(t)
	ctx := context.Background()
	slug := "realdb-kv-" + core.NewID()
	kv := plugin.NewPluginKV(database, slug)

	keys := []struct{ k, v string }{
		{"rule:1", "v1"},
		{"rule:2", "v2"},
		{"rule:3", "v3"},
		{"wild%pct", "pct"},
		{"wild_under", "under"},
		{"wild!bang", "bang"},
		{"wild\\slash", "slash"},
	}
	for _, item := range keys {
		if err := kv.Set(ctx, item.k, item.v); err != nil {
			t.Fatalf("kv.Set(%q): %v", item.k, err)
		}
	}
	// Update existing key
	if err := kv.Set(ctx, "rule:2", "v2-updated"); err != nil {
		t.Fatalf("kv.Set update: %v", err)
	}
	if got, ok, err := kv.Get(ctx, "rule:2"); err != nil || !ok || got != "v2-updated" {
		t.Fatalf("kv.Get(rule:2) = (%q, %v, %v)", got, ok, err)
	}

	// Forward cursor pagination
	page1, err := kv.ListWithOptions(ctx, plugin.KVListOptions{Prefix: "rule:", Limit: 2})
	if err != nil {
		t.Fatalf("ListWithOptions page1: %v", err)
	}
	if len(page1) != 2 || page1[0].Key != "rule:1" || page1[1].Key != "rule:2" {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	page2, err := kv.ListWithOptions(ctx, plugin.KVListOptions{Prefix: "rule:", Limit: 2, Cursor: page1[1].Key})
	if err != nil {
		t.Fatalf("ListWithOptions page2: %v", err)
	}
	if len(page2) != 1 || page2[0].Key != "rule:3" {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// Reverse cursor pagination
	rev1, err := kv.ListWithOptions(ctx, plugin.KVListOptions{Prefix: "rule:", Limit: 2, Reverse: true})
	if err != nil {
		t.Fatalf("ListWithOptions rev1: %v", err)
	}
	if len(rev1) != 2 || rev1[0].Key != "rule:3" || rev1[1].Key != "rule:2" {
		t.Fatalf("unexpected rev1: %+v", rev1)
	}
	rev2, err := kv.ListWithOptions(ctx, plugin.KVListOptions{Prefix: "rule:", Limit: 2, Reverse: true, Cursor: rev1[1].Key})
	if err != nil {
		t.Fatalf("ListWithOptions rev2: %v", err)
	}
	if len(rev2) != 1 || rev2[0].Key != "rule:1" {
		t.Fatalf("unexpected rev2: %+v", rev2)
	}

	// Literal LIKE meta-characters (%, _, !, \) must not act as wildcards or break SQL
	for _, tc := range []struct {
		prefix string
		want   string
	}{
		{"wild%", "wild%pct"},
		{"wild_", "wild_under"},
		{"wild!", "wild!bang"},
		{"wild\\", "wild\\slash"},
	} {
		got, err := kv.List(ctx, tc.prefix, 10)
		if err != nil {
			t.Fatalf("kv.List(%q): %v", tc.prefix, err)
		}
		if len(got) != 1 || got[0].Key != tc.want {
			t.Fatalf("kv.List(%q) = %+v, want single key %q", tc.prefix, got, tc.want)
		}
	}
}

// TestRealDBBackupPluginCreateAndVerify validates portable backup creation and backups table
// insertion (including VARCHAR(20) kind column enforcement) against live MySQL/PostgreSQL in CI.
func TestRealDBBackupPluginCreateAndVerify(t *testing.T) {
	database := openRealDB(t)
	tmp := t.TempDir()
	cfg, err := core.LoadConfig(tmp, tmp)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	site := content.NewSiteService(database)
	posts := content.NewPostService(database)
	cats := content.NewCategoryService(database)
	tags := content.NewTagService(database)
	med := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	mgr := plugin.NewManager(cfg, database, site, posts, cats, tags, med, component.NewRegistry(), nil)
	bp := native.NewBackupPlugin()
	mgr.RegisterNative(bp)
	if err := mgr.Enable("backup"); err != nil {
		t.Fatalf("Enable backup: %v", err)
	}

	rec, err := bp.CreateBackup("realdb-" + database.Driver)
	if err != nil {
		t.Fatalf("CreateBackup on %s: %v", database.Driver, err)
	}
	if len(rec.Kind) > 20 {
		t.Fatalf("backups.kind %q exceeds VARCHAR(20)", rec.Kind)
	}
	zipPath := cfg.BackupsDir() + "/" + rec.Filename
	if _, err := backup.VerifyArchive(zipPath); err != nil {
		t.Fatalf("VerifyArchive on %s: %v", database.Driver, err)
	}
	if err := bp.DeleteBackup(rec.ID); err != nil {
		t.Fatalf("DeleteBackup on %s: %v", database.Driver, err)
	}
}

type realDBMemStorage struct {
	mu      sync.RWMutex
	objects map[string][]byte
	types   map[string]string
}

func newRealDBMemStorage() *realDBMemStorage {
	return &realDBMemStorage{
		objects: make(map[string][]byte),
		types:   make(map[string]string),
	}
}

func (m *realDBMemStorage) DriverName() string { return "mem" }

func (m *realDBMemStorage) PutObject(_ context.Context, relKey, contentType string, data []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := "realdb/" + strings.TrimLeft(relKey, "/")
	m.objects[key] = append([]byte(nil), data...)
	m.types[key] = contentType
	return key, nil
}

func (m *realDBMemStorage) OpenObject(_ context.Context, storageKey string, _ s3client.OpenOptions) (*s3client.ObjectStream, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectStream{
		StatusCode: http.StatusOK,
		Meta:       s3client.ObjectMeta{ContentType: m.types[storageKey], ContentLength: int64(len(data))},
		Body:       io.NopCloser(bytes.NewReader(data)),
	}, nil
}

func (m *realDBMemStorage) HeadObject(_ context.Context, storageKey string) (*s3client.ObjectMeta, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectMeta{ContentType: m.types[storageKey], ContentLength: int64(len(data))}, nil
}

func (m *realDBMemStorage) DeleteObject(_ context.Context, storageKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, storageKey)
	delete(m.types, storageKey)
	return nil
}

func (m *realDBMemStorage) TestConnection(_ context.Context) error { return nil }

func makeRealDBZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// TestRealDBPkgStorePublishNewAndConcurrentActivation runs against live MySQL 8.4 and PostgreSQL 16
// in CI to verify PublishNew (no MySQL ERROR 1093), duplicate rejection, and cross-store concurrency.
func TestRealDBPkgStorePublishNewAndConcurrentActivation(t *testing.T) {
	database := openRealDB(t)
	storage := newRealDBMemStorage()

	slug1 := "realdb-pnew-" + core.NewID()[:8]
	slugRace := "realdb-race-" + core.NewID()[:8]

	storeA := pkgstore.NewStore(database, storage, t.TempDir())
	storeB := pkgstore.NewStore(database, storage, t.TempDir())

	filesV1 := map[string][]byte{
		"plugin.json": []byte(`{"slug":"` + slug1 + `","name":"RealDB Plug","version":"1.0.0","entry":"plugin.js"}`),
		"plugin.js":   []byte(`function boot(ctx) {}`),
	}
	zipV1 := makeRealDBZip(t, map[string]string{
		"plugin.json": string(filesV1["plugin.json"]),
		"plugin.js":   string(filesV1["plugin.js"]),
	})

	// 1. Initial PublishNew on clean DB must succeed (fails on MySQL 8.4 if self-referencing UPDATE is used).
	rel, err := storeA.PublishNew(context.Background(), pkgstore.PublishInput{
		Kind: pkgstore.KindPlugin, Slug: slug1, Version: "1.0.0", SourceZip: zipV1, Files: filesV1,
	})
	if err != nil || rel == nil || rel.Status != pkgstore.StatusActive {
		t.Fatalf("initial PublishNew on %s failed: (%+v, %v)", database.Driver, rel, err)
	}

	// 2. Re-running PublishNew for the same slug must fail with ErrActiveReleaseExists.
	if _, err := storeB.PublishNew(context.Background(), pkgstore.PublishInput{
		Kind: pkgstore.KindPlugin, Slug: slug1, Version: "1.0.0", SourceZip: zipV1, Files: filesV1,
	}); !errors.Is(err, pkgstore.ErrActiveReleaseExists) {
		t.Fatalf("duplicate PublishNew on %s = %v, want ErrActiveReleaseExists", database.Driver, err)
	}

	var activeCnt int
	if err := database.QueryRow(`SELECT COUNT(*) FROM package_releases WHERE kind = 'plugin' AND slug = ? AND status = 'active'`, slug1).Scan(&activeCnt); err != nil {
		t.Fatalf("count active %s: %v", slug1, err)
	}
	if activeCnt != 1 {
		t.Fatalf("active count for %s = %d, want 1", slug1, activeCnt)
	}

	// 3. Concurrent PublishNew of two different versions (different content_hash) on independent Stores:
	// exactly one succeeds and exactly one active row exists.
	rFiles1 := map[string][]byte{
		"plugin.json": []byte(`{"slug":"` + slugRace + `","name":"Race","version":"1.0.0","entry":"plugin.js"}`),
		"plugin.js":   []byte(`function boot(ctx) { /* 1 */ }`),
	}
	rFiles2 := map[string][]byte{
		"plugin.json": []byte(`{"slug":"` + slugRace + `","name":"Race","version":"2.0.0","entry":"plugin.js"}`),
		"plugin.js":   []byte(`function boot(ctx) { /* 2 */ }`),
	}
	rZip1 := makeRealDBZip(t, map[string]string{"plugin.json": string(rFiles1["plugin.json"]), "plugin.js": string(rFiles1["plugin.js"])})
	rZip2 := makeRealDBZip(t, map[string]string{"plugin.json": string(rFiles2["plugin.json"]), "plugin.js": string(rFiles2["plugin.js"])})

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, pErr := storeA.PublishNew(context.Background(), pkgstore.PublishInput{
			Kind: pkgstore.KindPlugin, Slug: slugRace, Version: "1.0.0", SourceZip: rZip1, Files: rFiles1,
		})
		errs <- pErr
	}()
	go func() {
		defer wg.Done()
		_, pErr := storeB.PublishNew(context.Background(), pkgstore.PublishInput{
			Kind: pkgstore.KindPlugin, Slug: slugRace, Version: "2.0.0", SourceZip: rZip2, Files: rFiles2,
		})
		errs <- pErr
	}()
	wg.Wait()
	close(errs)

	var okCnt, dupCnt int
	for pErr := range errs {
		if pErr == nil {
			okCnt++
		} else if errors.Is(pErr, pkgstore.ErrActiveReleaseExists) {
			dupCnt++
		} else {
			t.Fatalf("unexpected concurrent PublishNew error on %s: %v", database.Driver, pErr)
		}
	}
	if okCnt != 1 || dupCnt != 1 {
		t.Fatalf("concurrent PublishNew on %s: ok=%d dup=%d, want 1 and 1", database.Driver, okCnt, dupCnt)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM package_releases WHERE kind = 'plugin' AND slug = ? AND status = 'active'`, slugRace).Scan(&activeCnt); err != nil {
		t.Fatalf("count active %s: %v", slugRace, err)
	}
	if activeCnt != 1 {
		t.Fatalf("active count for %s = %d, want 1", slugRace, activeCnt)
	}
}
