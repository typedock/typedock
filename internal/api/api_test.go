package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
)

func setupAPITest(t *testing.T) (http.Handler, *auth.Service, *auth.User, string) {
	t.Helper()
	tmp := t.TempDir()
	cfg, err := core.LoadConfig(tmp, filepath.Join(tmp, "storage"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	authSvc := auth.NewService(database, cfg.SessionSecret)
	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	catSvc := content.NewCategoryService(database)
	tagSvc := content.NewTagService(database)
	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	comps := component.NewRegistry()
	comps.Register(&component.Definition{Type: "custom_html", RequiresCapability: "content:unfiltered_html"})

	adminUser, err := authSvc.CreateUser("admin@example.com", "Admin", "password123", "admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	plainKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "Test Key", nil, "")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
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
	return mux, authSvc, adminUser, plainKey
}

func TestRESTAPIv1PostsPagesMediaCRUD(t *testing.T) {
	handler, authSvc, _, adminKey := setupAPITest(t)

	// 1. Root & Manifest (public)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/manifest", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"TypeDock"`) {
		t.Fatalf("manifest failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Unauthorized without Bearer key
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/posts", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Bearer token, got %d", rec.Code)
	}

	// 3. Create Post
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/posts", strings.NewReader(`{
		"title": "API Created Post",
		"slug": "api-created-post",
		"body": "{\"type\":\"doc\",\"content\":[{\"type\":\"paragraph\",\"content\":[{\"type\":\"text\",\"text\":\"Hello API\"}]}]}",
		"status": "published"
	}`))
	createReq.Header.Set("Authorization", "Bearer "+adminKey)
	createReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, createReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create post failed: %d %s", rec.Code, rec.Body.String())
	}
	var createdEnv struct {
		Data content.Post `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createdEnv); err != nil || createdEnv.Data.ID == "" {
		t.Fatalf("decode created post: %v %s", err, rec.Body.String())
	}
	postID := createdEnv.Data.ID

	// 4. Patch Post
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/posts/"+postID, strings.NewReader(`{"title":"Updated API Post"}`))
	patchReq.Header.Set("Authorization", "Bearer "+adminKey)
	patchReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, patchReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Updated API Post") {
		t.Fatalf("patch post failed: %d %s", rec.Code, rec.Body.String())
	}

	// 5. List Posts
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/posts?limit=10", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, listReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":1`) {
		t.Fatalf("list posts failed: %d %s", rec.Code, rec.Body.String())
	}

	// 6. Contributor API key enforces UnsafeBlockFilter + cannot publish
	contrib, _ := authSvc.CreateUser("contrib@example.com", "Contrib", "password123", "contributor", "contrib")
	contribKey, _, _ := authSvc.CreateAPIKey(contrib.ID, "Contrib Key", nil, "")
	unsafeReq := httptest.NewRequest(http.MethodPost, "/api/v1/posts", strings.NewReader(`{
		"title": "Contrib Post",
		"body": "{\"type\":\"doc\",\"content\":[{\"type\":\"componentBlock\",\"attrs\":{\"component\":\"custom_html\",\"params\":{\"html\":\"<script>alert(1)</script>\"}}},{\"type\":\"paragraph\",\"content\":[{\"type\":\"text\",\"text\":\"Safe\"}]}]}",
		"status": "published"
	}`))
	unsafeReq.Header.Set("Authorization", "Bearer "+contribKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, unsafeReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("contrib create post failed: %d %s", rec.Code, rec.Body.String())
	}
	var contribEnv struct {
		Data content.Post `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &contribEnv)
	if contribEnv.Data.Status != "draft" {
		t.Fatalf("expected contributor status forced to draft, got %q", contribEnv.Data.Status)
	}
	if strings.Contains(contribEnv.Data.Body, "custom_html") {
		t.Fatalf("expected custom_html block stripped for contributor, got %s", contribEnv.Data.Body)
	}

	// 7. Create & Delete Page
	pageReq := httptest.NewRequest(http.MethodPost, "/api/v1/pages", strings.NewReader(`{"title":"API Page","status":"published"}`))
	pageReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, pageReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create page failed: %d %s", rec.Code, rec.Body.String())
	}
	var pageEnv struct {
		Data content.Post `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &pageEnv)

	delPageReq := httptest.NewRequest(http.MethodDelete, "/api/v1/pages/"+pageEnv.Data.ID+"?force=1", nil)
	delPageReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, delPageReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete page failed: %d %s", rec.Code, rec.Body.String())
	}

	// 8. Media Upload, Get & Delete via API
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, _ := mw.CreateFormFile("file", "note.txt")
	_, _ = fw.Write([]byte("hello api media"))
	_ = mw.Close()

	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/media", &mpBuf)
	upReq.Header.Set("Authorization", "Bearer "+adminKey)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, upReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("media upload failed: %d %s", rec.Code, rec.Body.String())
	}
	var medEnv struct {
		Data media.Item `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &medEnv)
	if medEnv.Data.ID == "" {
		t.Fatalf("expected media ID in response: %s", rec.Body.String())
	}

	delMedReq := httptest.NewRequest(http.MethodDelete, "/api/v1/media/"+medEnv.Data.ID, nil)
	delMedReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, delMedReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("media delete failed: %d %s", rec.Code, rec.Body.String())
	}
}
