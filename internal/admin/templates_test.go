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

func newTestAdminTemplateHandler(t *testing.T) *Handler {
	t.Helper()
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
	return h
}

func TestUsersIndexLongSlugOverflowAndWrapping(t *testing.T) {
	h := newTestAdminTemplateHandler(t)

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
		"container-type: inline-size",
		"grid-template-columns: minmax(260px, 1fr) minmax(0, 2fr)",
		"@container (max-width: 720px)",
		"grid-template-columns: minmax(0, 1fr)",
		"padding:0;overflow-x:auto;min-width:0",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("expected %q in rendered users_index.html", want)
		}
	}
	if strings.Contains(html, "padding:0;overflow:hidden") {
		t.Errorf("users table card must not clip horizontal overflow with overflow:hidden")
	}

	// Scope long-slug and wrapping assertions to the second user's row and name cell.
	rowIdx := strings.Index(html, "<strong>Admin Two</strong>")
	if rowIdx < 0 {
		t.Fatalf("expected second user row for Admin Two in rendered users_index.html")
	}
	rowStart := strings.LastIndex(html[:rowIdx], "<tr")
	rowEndRel := strings.Index(html[rowIdx:], "</tr>")
	if rowStart < 0 || rowEndRel < 0 {
		t.Fatalf("failed to isolate <tr> for Admin Two")
	}
	u2Row := html[rowStart : rowIdx+rowEndRel+len("</tr>")]

	tdStart := strings.Index(u2Row, "<td")
	tdEnd := strings.Index(u2Row, "</td>")
	if tdStart < 0 || tdEnd <= tdStart {
		t.Fatalf("failed to isolate name <td> in Admin Two row")
	}
	nameCell := u2Row[tdStart : tdEnd+len("</td>")]
	wantSlugTag := `<small style="color:#64748b;overflow-wrap:anywhere">(@` + longSlug + `)</small>`
	if !strings.Contains(nameCell, `<td style="overflow-wrap:anywhere">`) {
		t.Errorf("expected overflow-wrap:anywhere on Admin Two name cell, got: %s", nameCell)
	}
	if !strings.Contains(nameCell, wantSlugTag) {
		t.Errorf("expected wrapped long slug %q in Admin Two name cell, got: %s", wantSlugTag, nameCell)
	}
	for _, action := range []string{"/admin/users/u2/edit", "/admin/users/u2/delete"} {
		if !strings.Contains(u2Row, action) {
			t.Errorf("expected action %q in Admin Two row", action)
		}
	}
}

func TestAdminSidebarNavMatchesRolePermissions(t *testing.T) {
	h := newTestAdminTemplateHandler(t)

	tests := []struct {
		name     string
		role     string
		want     []string
		forbid   []string
		sections []string
		noSect   []string
	}{
		{
			name: "admin",
			role: "admin",
			want: []string{
				`href="/admin/dashboard"`,
				`href="/admin/posts"`,
				`href="/admin/pages"`,
				`href="/admin/media"`,
				`href="/admin/categories"`,
				`href="/admin/tags"`,
				`href="/admin/reader-scopes"`,
				`href="/admin/themes"`,
				`href="/admin/theme-settings"`,
				`href="/admin/embeds"`,
				`href="/admin/plugins"`,
				`href="/admin/external-sources"`,
				`href="/admin/users"`,
				`href="/admin/settings/general"`,
				`href="/admin/users#two-factor"`,
			},
			forbid: []string{
				`href="/admin/menus"`,
				`href="/admin/slots"`,
				`href="/admin/settings/security"`,
			},
			sections: []string{"Overview", "Content", "Appearance", "Site"},
		},
		{
			name: "editor",
			role: "editor",
			want: []string{
				`href="/admin/dashboard"`,
				`href="/admin/posts"`,
				`href="/admin/pages"`,
				`href="/admin/media"`,
				`href="/admin/categories"`,
				`href="/admin/tags"`,
				`href="/admin/reader-scopes"`,
				`href="/admin/menus"`,
				`href="/admin/embeds"`,
				`href="/admin/settings/security"`,
			},
			forbid: []string{
				`href="/admin/themes"`,
				`href="/admin/theme-settings"`,
				`href="/admin/plugins"`,
				`href="/admin/external-sources"`,
				`href="/admin/users"`,
				`href="/admin/settings/general"`,
			},
			sections: []string{"Overview", "Content", "Appearance"},
			noSect:   []string{"Site"},
		},
		{
			name: "author",
			role: "author",
			want: []string{
				`href="/admin/dashboard"`,
				`href="/admin/posts"`,
				`href="/admin/pages"`,
				`href="/admin/media"`,
				`href="/admin/tags"`,
				`href="/admin/settings/security"`,
			},
			forbid: []string{
				`href="/admin/categories"`,
				`href="/admin/reader-scopes"`,
				`href="/admin/menus"`,
				`href="/admin/slots"`,
				`href="/admin/themes"`,
				`href="/admin/theme-settings"`,
				`href="/admin/embeds"`,
				`href="/admin/plugins"`,
				`href="/admin/external-sources"`,
				`href="/admin/users"`,
				`href="/admin/settings/general"`,
			},
			sections: []string{"Overview", "Content"},
			noSect:   []string{"Appearance", "Site"},
		},
		{
			name: "contributor",
			role: "contributor",
			want: []string{
				`href="/admin/dashboard"`,
				`href="/admin/posts"`,
				`href="/admin/pages"`,
				`href="/admin/media"`,
				`href="/admin/settings/security"`,
			},
			forbid: []string{
				`href="/admin/categories"`,
				`href="/admin/tags"`,
				`href="/admin/reader-scopes"`,
				`href="/admin/menus"`,
				`href="/admin/slots"`,
				`href="/admin/themes"`,
				`href="/admin/theme-settings"`,
				`href="/admin/embeds"`,
				`href="/admin/plugins"`,
				`href="/admin/external-sources"`,
				`href="/admin/users"`,
				`href="/admin/settings/general"`,
			},
			sections: []string{"Overview", "Content"},
			noSect:   []string{"Appearance", "Site"},
		},
		{
			name: "empty_role_defaults_to_contributor",
			role: "",
			want: []string{
				`href="/admin/dashboard"`,
				`href="/admin/posts"`,
				`href="/admin/pages"`,
				`href="/admin/media"`,
				`href="/admin/settings/security"`,
			},
			forbid: []string{
				`href="/admin/categories"`,
				`href="/admin/tags"`,
				`href="/admin/menus"`,
				`href="/admin/embeds"`,
			},
			sections: []string{"Overview", "Content"},
			noSect:   []string{"Appearance", "Site"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
			req = req.WithContext(auth.WithUser(req.Context(), &auth.User{
				ID:    "u-" + tc.name,
				Name:  "Test User",
				Email: tc.name + "@example.com",
				Role:  tc.role,
			}))
			rec := httptest.NewRecorder()
			h.render(rec, req, "dashboard.html", "dashboard", map[string]any{
				"stats": map[string]any{
					"published_posts": 0,
					"draft_posts":     0,
					"pages":           0,
					"media":           0,
				},
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("render status = %d, body = %s", rec.Code, rec.Body.String())
			}

			body := rec.Body.String()
			start := strings.Index(body, `<nav class="admin-sidebar">`)
			end := strings.Index(body, `</nav>`)
			if start < 0 || end <= start {
				t.Fatalf("admin sidebar not found in rendered HTML")
			}
			sidebar := body[start:end]

			for _, want := range tc.want {
				if !strings.Contains(sidebar, want) {
					t.Errorf("role %q: expected %s in sidebar", tc.role, want)
				}
			}
			for _, forbid := range tc.forbid {
				if strings.Contains(sidebar, forbid) {
					t.Errorf("role %q: unexpected %s in sidebar", tc.role, forbid)
				}
			}
			for _, sec := range tc.sections {
				marker := `<div class="admin-menu-section">` + sec + `</div>`
				if !strings.Contains(sidebar, marker) {
					t.Errorf("role %q: expected section %q in sidebar", tc.role, sec)
				}
			}
			for _, sec := range tc.noSect {
				marker := `<div class="admin-menu-section">` + sec + `</div>`
				if strings.Contains(sidebar, marker) {
					t.Errorf("role %q: unexpected empty/forbidden section %q in sidebar", tc.role, sec)
				}
			}
		})
	}
}
