package api

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
)

func TestAPIUpdatePreservesPageFieldsAndSupportsScopedKeys(t *testing.T) {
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
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	authSvc := auth.NewService(database, cfg.SessionSecret)
	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	catSvc := content.NewCategoryService(database)
	tagSvc := content.NewTagService(database)
	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	comps := component.NewRegistry()

	adminUser, err := authSvc.CreateUser("admin@example.com", "Admin", "password123", "admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	authorUser, err := authSvc.CreateUser("author@example.com", "Author", "password123", "author", "author")
	if err != nil {
		t.Fatal(err)
	}

	h := &Handler{
		Auth:       authSvc,
		Site:       siteSvc,
		Posts:      postSvc,
		Categories: catSvc,
		Tags:       tagSvc,
		Media:      mediaSvc,
		Components: comps,
	}
	mux := http.NewServeMux()
	h.Register(mux)

	// 1. Create parent & child page with Markdown, Template, Layout, CanonicalURL, Robots.
	parent, err := postSvc.Create(content.PostInput{
		PostType: "page",
		Title:    "Docs",
		Slug:     "docs",
		Status:   "published",
		AuthorID: adminUser.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	child, err := postSvc.Create(content.PostInput{
		PostType:     "page",
		Title:        "Install Guide",
		Slug:         "install",
		ParentID:     parent.ID,
		Body:         `{"type":"doc","content":[]}`,
		BodyMarkdown: "# Install\nRun binary.",
		Template:     "docs",
		Layout:       "wide",
		CanonicalURL: "https://example.com/docs/install",
		Robots:       "noindex, follow",
		Status:       "published",
		AuthorID:     adminUser.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Write-only scoped API key (no pages:read!) should still be allowed to PATCH live pages when granted pages:publish.
	editOnlyKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "Edit Pages Only", []string{"pages:edit_any", "pages:publish"}, "")
	if err != nil {
		t.Fatal(err)
	}

	patchBody := `{"title":"Install Guide v2"}`
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/pages/"+child.ID, bytes.NewBufferString(patchBody))
	req.Header.Set("Authorization", "Bearer "+editOnlyKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on write-only PATCH, got %d: %s", rec.Code, rec.Body.String())
	}

	reloaded, err := postSvc.GetByID(child.ID)
	if err != nil || reloaded == nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	if reloaded.Title != "Install Guide v2" {
		t.Errorf("title = %q, want Install Guide v2", reloaded.Title)
	}
	if reloaded.ParentID != parent.ID {
		t.Errorf("parent_id wiped! got %q, want %q", reloaded.ParentID, parent.ID)
	}
	if reloaded.BodyMarkdown != "# Install\nRun binary." {
		t.Errorf("body_markdown wiped! got %q", reloaded.BodyMarkdown)
	}
	if reloaded.Template != "docs" || reloaded.Layout != "wide" {
		t.Errorf("template/layout wiped! got %q / %q", reloaded.Template, reloaded.Layout)
	}
	if reloaded.CanonicalURL != "https://example.com/docs/install" || reloaded.Robots != "noindex, follow" {
		t.Errorf("canonical/robots wiped! got %q / %q", reloaded.CanonicalURL, reloaded.Robots)
	}

	// 2. Scoped API key on media delete: admin key with ONLY media:delete_own must NOT delete author's media.
	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{0, 128, 255, 255})
	_ = png.Encode(&pngBuf, img)
	authorMedia, err := mediaSvc.Upload("author.png", bytes.NewReader(pngBuf.Bytes()), authorUser.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	ownOnlyKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "Own Media Delete Only", []string{"media:delete_own"}, "")
	if err != nil {
		t.Fatal(err)
	}
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/media/"+authorMedia.ID, nil)
	delReq.Header.Set("Authorization", "Bearer "+ownOnlyKey)
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when admin key lacks media:manage_any, got %d: %s", delRec.Code, delRec.Body.String())
	}

	// Admin key with media:manage_any (even without media:delete_own) CAN delete author's media.
	manageAnyKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "Manage Any Media", []string{"media:manage_any"}, "")
	if err != nil {
		t.Fatal(err)
	}
	delReq2 := httptest.NewRequest(http.MethodDelete, "/api/v1/media/"+authorMedia.ID, nil)
	delReq2.Header.Set("Authorization", "Bearer "+manageAnyKey)
	delRec2 := httptest.NewRecorder()
	mux.ServeHTTP(delRec2, delReq2)
	if delRec2.Code != http.StatusOK {
		t.Fatalf("expected 200 with media:manage_any key, got %d: %s", delRec2.Code, delRec2.Body.String())
	}

	// 3. Delete-only scoped key (without posts:read) can DELETE own post.
	authorPost, err := postSvc.Create(content.PostInput{
		PostType: "post",
		Title:    "Temp Post",
		Status:   "draft",
		AuthorID: authorUser.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	delOnlyKey, _, err := authSvc.CreateAPIKey(authorUser.ID, "Delete Own Post Only", []string{"posts:delete_own"}, "")
	if err != nil {
		t.Fatal(err)
	}
	delPostReq := httptest.NewRequest(http.MethodDelete, "/api/v1/posts/"+authorPost.ID, nil)
	delPostReq.Header.Set("Authorization", "Bearer "+delOnlyKey)
	delPostRec := httptest.NewRecorder()
	mux.ServeHTTP(delPostRec, delPostReq)
	if delPostRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on delete-only scoped key, got %d: %s", delPostRec.Code, delPostRec.Body.String())
	}
	var delResp map[string]any
	_ = json.Unmarshal(delPostRec.Body.Bytes(), &delResp)
	if delResp["deleted"] != true {
		t.Errorf("expected deleted=true, got %+v", delResp)
	}
}
