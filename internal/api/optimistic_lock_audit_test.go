package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/typedock/typedock/internal/api"
	"github.com/typedock/typedock/internal/audit"
	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupLockingAuditAPI(t *testing.T) (*http.ServeMux, *content.PostService, *audit.Service, string, string) {
	t.Helper()
	database, err := db.Open(&core.Config{DBDriver: "sqlite", DBSQLitePath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	authSvc := auth.NewService(database, "test-session-secret")
	adminUser, err := authSvc.CreateUser("admin@example.com", "Admin", "SecretPass123!", "admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	fullKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "full", []string{"*"}, "")
	if err != nil {
		t.Fatal(err)
	}
	limitedKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "writer", []string{"posts:read", "posts:create", "posts:edit_own"}, "")
	if err != nil {
		t.Fatal(err)
	}

	postSvc := content.NewPostService(database)
	auditSvc := audit.NewService(database)
	h := &api.Handler{
		Config:     &core.Config{},
		Auth:       authSvc,
		Site:       content.NewSiteService(database),
		Posts:      postSvc,
		Categories: content.NewCategoryService(database),
		Tags:       content.NewTagService(database),
		Audit:      auditSvc,
	}
	mux := http.NewServeMux()
	h.Register(mux)
	return mux, postSvc, auditSvc, fullKey, limitedKey
}

func TestOptimisticLockingValidateOnlyAndAuditLog(t *testing.T) {
	mux, postSvc, _, fullKey, limitedKey := setupLockingAuditAPI(t)

	// 1. POST ?validate_only=1 validates without creating a post.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/posts?validate_only=1", bytes.NewBufferString(`{"title":"Dry Post","body_markdown":"hello"}`))
	req.Header.Set("Authorization", "Bearer "+fullKey)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("validate_only create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var valResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &valResp); err != nil {
		t.Fatal(err)
	}
	if valResp["valid"] != true || valResp["operation"] != "create" {
		t.Fatalf("unexpected validate_only response: %+v", valResp)
	}
	if _, total, err := postSvc.List(content.PostFilter{PostType: "post"}); err != nil || total != 0 {
		t.Fatalf("validate_only should not create post, got total=%d err=%v", total, err)
	}

	// 2. Real POST creates post with Version=1 and ETag: "v1".
	req = httptest.NewRequest(http.MethodPost, "/api/v1/posts", bytes.NewBufferString(`{"title":"Real Post","body_markdown":"v1"}`))
	req.Header.Set("Authorization", "Bearer "+fullKey)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("ETag"); got != `"v1"` {
		t.Fatalf("create ETag = %q, want \"v1\"", got)
	}
	var createdEnv struct {
		Data struct {
			ID      string `json:"ID"`
			Version int    `json:"Version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createdEnv); err != nil {
		t.Fatal(err)
	}
	postID := createdEnv.Data.ID
	if createdEnv.Data.Version != 1 {
		t.Fatalf("created Version = %d, want 1", createdEnv.Data.Version)
	}

	// 3. GET returns ETag: "v1".
	req = httptest.NewRequest(http.MethodGet, "/api/v1/posts/"+postID, nil)
	req.Header.Set("Authorization", "Bearer "+fullKey)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"v1"` {
		t.Fatalf("GET status=%d ETag=%q", rec.Code, rec.Header().Get("ETag"))
	}

	// 4. PATCH with wrong If-Match returns 412 Precondition Failed with current_version.
	req = httptest.NewRequest(http.MethodPatch, "/api/v1/posts/"+postID, bytes.NewBufferString(`{"title":"Stale Update"}`))
	req.Header.Set("Authorization", "Bearer "+fullKey)
	req.Header.Set("If-Match", `"v99"`)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale PATCH status = %d, want 412; body=%s", rec.Code, rec.Body.String())
	}
	var errEnv map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil {
		t.Fatal(err)
	}
	if errEnv["code"] != "resource.precondition_failed" || errEnv["current_version"] != float64(1) {
		t.Fatalf("unexpected 412 payload: %+v", errEnv)
	}

	// 5. PATCH ?validate_only=1 with matching If-Match validates without bumping version.
	req = httptest.NewRequest(http.MethodPatch, "/api/v1/posts/"+postID+"?validate_only=1", bytes.NewBufferString(`{"title":"Validated Update"}`))
	req.Header.Set("Authorization", "Bearer "+fullKey)
	req.Header.Set("If-Match", `"v1"`)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("validate_only PATCH status = %d, body = %s", rec.Code, rec.Body.String())
	}
	stillV1, err := postSvc.GetByID(postID)
	if err != nil || stillV1.Version != 1 || stillV1.Title != "Real Post" {
		t.Fatalf("validate_only PATCH mutated post: %+v", stillV1)
	}

	// 6. PATCH with matching If-Match succeeds and bumps ETag to "v2".
	req = httptest.NewRequest(http.MethodPatch, "/api/v1/posts/"+postID, bytes.NewBufferString(`{"title":"Updated Post"}`))
	req.Header.Set("Authorization", "Bearer "+fullKey)
	req.Header.Set("If-Match", `"v1"`)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"v2"` {
		t.Fatalf("PATCH status=%d ETag=%q body=%s", rec.Code, rec.Header().Get("ETag"), rec.Body.String())
	}

	// 7. GET /api/v1/audit requires settings:manage scope.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/audit", nil)
	req.Header.Set("Authorization", "Bearer "+limitedKey)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("limited key GET /api/v1/audit status = %d, want 403", rec.Code)
	}

	// 8. Admin key GET /api/v1/audit returns recorded create + update entries.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/audit?target_type=post", nil)
	req.Header.Set("Authorization", "Bearer "+fullKey)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin GET /api/v1/audit status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var auditResp struct {
		Data []audit.Entry `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &auditResp); err != nil {
		t.Fatal(err)
	}
	if auditResp.Meta.Total < 2 || len(auditResp.Data) < 2 {
		t.Fatalf("expected at least 2 audit entries (create + update), got %+v", auditResp)
	}
	if auditResp.Data[0].Action != "update" || auditResp.Data[0].TargetID != postID {
		t.Fatalf("expected newest audit entry to be post update, got %+v", auditResp.Data[0])
	}
}
