package admin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestAdminAssetCacheBusting(t *testing.T) {
	tmp := t.TempDir()
	pubDir := filepath.Join(tmp, "public")
	for _, rel := range []string{
		"admin/assets/css/admin.css",
		"admin/assets/js/admin.js",
		"admin/dist/editor.bundle.css",
		"admin/dist/editor.bundle.js",
	} {
		full := filepath.Join(pubDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("/* v1 */"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := core.DefaultConfig(tmp)
	cfg.PublicDir = pubDir
	cfg.DBSQLitePath = ":memory:"

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	h, err := NewHandler(Handler{
		Config: cfg,
		DB:     database,
		Site:   content.NewSiteService(database),
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	renderEdit := func() string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/admin/posts/new", nil)
		req = req.WithContext(core.WithBasePath(req.Context(), "/sub"))
		rec := httptest.NewRecorder()
		h.render(rec, req, "posts_edit.html", "posts", map[string]any{
			"post_type":           "post",
			"form_action":         "/sub/admin/posts",
			"component_defs_json": "[]",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("render status = %d, body = %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	bundlePath := filepath.Join(pubDir, "admin", "dist", "editor.bundle.js")
	cssPath := filepath.Join(pubDir, "admin", "assets", "css", "admin.css")
	v1Bundle := core.AssetVersion(bundlePath)
	v1CSS := core.AssetVersion(cssPath)

	html1 := renderEdit()
	if want := `/sub/admin/dist/editor.bundle.js?v=` + v1Bundle; !strings.Contains(html1, want) {
		t.Errorf("expected %q in rendered HTML", want)
	}
	if want := `/sub/admin/assets/css/admin.css?v=` + v1CSS; !strings.Contains(html1, want) {
		t.Errorf("expected %q in rendered HTML", want)
	}
	// Missing file (media-picker.js not created in tmp) falls back to core.Version.
	if want := `/sub/admin/assets/js/media-picker.js?v=` + core.Version; !strings.Contains(html1, want) {
		t.Errorf("expected fallback %q in rendered HTML", want)
	}

	// Update editor.bundle.js and verify the cache-busting query token changes automatically.
	if err := os.WriteFile(bundlePath, []byte("/* v2 updated bundle */"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(bundlePath, future, future); err != nil {
		t.Fatal(err)
	}
	v2Bundle := core.AssetVersion(bundlePath)
	if v2Bundle == v1Bundle {
		t.Fatalf("expected updated bundle version token to differ: %q", v2Bundle)
	}

	html2 := renderEdit()
	if want := `/sub/admin/dist/editor.bundle.js?v=` + v2Bundle; !strings.Contains(html2, want) {
		t.Errorf("expected updated %q in rendered HTML", want)
	}
}

func TestUsersIndexLongSlugOverflowAndWrapping(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("database.Close: %v", closeErr)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	h, err := NewHandler(Handler{
		Config: cfg,
		DB:     database,
		Site:   content.NewSiteService(database),
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	longSlug := "%E3%82%A4%E3%83%AB%E3%82%B7%E3%83%AB%E7%B7%A8%E9%9B%86%E9%83%A8"
	rows := []adminUserRow{
		{User: &auth.User{ID: "u1", Name: "Admin One", Email: "one@example.com", Role: "admin", Slug: "admin-one"}},
		{User: &auth.User{ID: "u2", Name: "Admin Two", Email: "two@example.com", Role: "admin", Slug: longSlug}},
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/users", nil)
	rec := httptest.NewRecorder()
	h.render(rec, req, "users_index.html", "users", map[string]any{
		"users": rows,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("render status = %d, body = %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	for _, want := range []string{
		"grid-template-columns:minmax(0,1fr) minmax(0,2fr)",
		"padding:0;overflow-x:auto;min-width:0",
		"overflow-wrap:anywhere",
		"/admin/users/u2/edit",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("expected %q in rendered users_index.html", want)
		}
	}
	if strings.Contains(html, "padding:0;overflow:hidden") {
		t.Errorf("users table card must not clip horizontal overflow with overflow:hidden")
	}
}
