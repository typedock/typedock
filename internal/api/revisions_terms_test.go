package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
)

func TestRESTAPIv1CategoryAndTagPatch(t *testing.T) {
	handler, authSvc, adminUser, adminKey := setupAPITest(t)

	// Create parent category and target category
	req := httptest.NewRequest(http.MethodPost, "/api/v1/categories", strings.NewReader(`{"name":"Guides","slug":"guides","description":"Parent desc","sort_order":1}`))
	req.Header.Set("Authorization", "Bearer "+adminKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create parent category: %d %s", rec.Code, rec.Body.String())
	}
	var parentEnv struct {
		Data content.Category `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parentEnv); err != nil {
		t.Fatalf("decode parent category: %v", err)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/categories", strings.NewReader(`{"name":"News","slug":"news","description":"Initial desc","sort_order":5}`))
	req.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create category: %d %s", rec.Code, rec.Body.String())
	}
	var catEnv struct {
		Data content.Category `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &catEnv); err != nil {
		t.Fatalf("decode category: %v", err)
	}
	catID := catEnv.Data.ID

	// Partial PATCH: only rename + update sort_order, preserving slug and description
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/categories/"+catID, strings.NewReader(`{"name":"Announcements","sort_order":2}`))
	patchReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, patchReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH category: %d %s", rec.Code, rec.Body.String())
	}
	var updatedCat struct {
		Data content.Category `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updatedCat); err != nil {
		t.Fatalf("decode updated category: %v", err)
	}
	if updatedCat.Data.Name != "Announcements" || updatedCat.Data.Slug != "news" || updatedCat.Data.Description != "Initial desc" || updatedCat.Data.SortOrder != 2 {
		t.Fatalf("unexpected category after partial PATCH: %+v", updatedCat.Data)
	}

	// Self-parent rejected
	selfReq := httptest.NewRequest(http.MethodPatch, "/api/v1/categories/"+catID, strings.NewReader(`{"parent_id":"`+catID+`"}`))
	selfReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, selfReq)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for self-parent, got %d %s", rec.Code, rec.Body.String())
	}

	// Valid parent_id succeeds
	withParentReq := httptest.NewRequest(http.MethodPatch, "/api/v1/categories/"+catID, strings.NewReader(`{"parent_id":"`+parentEnv.Data.ID+`"}`))
	withParentReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, withParentReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH category parent_id: %d %s", rec.Code, rec.Body.String())
	}

	// Scope check: posts:read key cannot PATCH category
	readOnlyKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "Read Only", []string{"posts:read"}, "")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	forbidReq := httptest.NewRequest(http.MethodPatch, "/api/v1/categories/"+catID, strings.NewReader(`{"name":"Forbidden"}`))
	forbidReq.Header.Set("Authorization", "Bearer "+readOnlyKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, forbidReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only key patching category, got %d", rec.Code)
	}

	// Create and partially PATCH tag
	tagReq := httptest.NewRequest(http.MethodPost, "/api/v1/tags", strings.NewReader(`{"name":"GoLang","slug":"golang"}`))
	tagReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, tagReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create tag: %d %s", rec.Code, rec.Body.String())
	}
	var tagEnv struct {
		Data content.Tag `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tagEnv); err != nil {
		t.Fatalf("decode tag: %v", err)
	}
	tagID := tagEnv.Data.ID

	patchTagReq := httptest.NewRequest(http.MethodPatch, "/api/v1/tags/"+tagID, strings.NewReader(`{"name":"Go"}`))
	patchTagReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, patchTagReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH tag: %d %s", rec.Code, rec.Body.String())
	}
	var updatedTag struct {
		Data content.Tag `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updatedTag); err != nil {
		t.Fatalf("decode updated tag: %v", err)
	}
	if updatedTag.Data.Name != "Go" || updatedTag.Data.Slug != "golang" {
		t.Fatalf("unexpected tag after partial PATCH: %+v", updatedTag.Data)
	}
}

func TestRESTAPIv1PostAndPageRevisionsListAndRestore(t *testing.T) {
	handler, authSvc, adminUser, adminKey := setupAPITest(t)

	// Create a post (records initial revision)
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/posts", strings.NewReader(`{
		"title": "Revision V1",
		"slug": "rev-test",
		"body": "{\"type\":\"doc\",\"content\":[{\"type\":\"paragraph\",\"content\":[{\"type\":\"text\",\"text\":\"Body V1\"}]}]}",
		"status": "draft"
	}`))
	createReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, createReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create post: %d %s", rec.Code, rec.Body.String())
	}
	var postEnv struct {
		Data content.Post `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &postEnv); err != nil {
		t.Fatalf("decode post: %v", err)
	}
	postID := postEnv.Data.ID

	// Update post (records V2 revision)
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/posts/"+postID, strings.NewReader(`{
		"title": "Revision V2",
		"body": "{\"type\":\"doc\",\"content\":[{\"type\":\"paragraph\",\"content\":[{\"type\":\"text\",\"text\":\"Body V2\"}]}]}"
	}`))
	patchReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, patchReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch post: %d %s", rec.Code, rec.Body.String())
	}

	// List revisions for post
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/posts/"+postID+"/revisions", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, listReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("list revisions: %d %s", rec.Code, rec.Body.String())
	}
	var revsEnv struct {
		Data []*content.PostRevision `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &revsEnv); err != nil {
		t.Fatalf("decode revisions: %v", err)
	}
	if len(revsEnv.Data) < 2 {
		t.Fatalf("expected at least 2 revisions, got %d", len(revsEnv.Data))
	}

	var v1RevID string
	for _, rv := range revsEnv.Data {
		if rv.Title == "Revision V1" {
			v1RevID = rv.ID
			break
		}
	}
	if v1RevID == "" {
		t.Fatalf("could not find Revision V1 in revisions: %+v", revsEnv.Data)
	}

	// Cross-type access (/pages/{postID}/revisions) must return 404
	wrongTypeReq := httptest.NewRequest(http.MethodGet, "/api/v1/pages/"+postID+"/revisions", nil)
	wrongTypeReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, wrongTypeReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for post queried under /pages/revisions, got %d", rec.Code)
	}

	// Read-only key cannot restore revision
	readOnlyKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "Read Only Rev", []string{"posts:read"}, "")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	forbidReq := httptest.NewRequest(http.MethodPost, "/api/v1/posts/"+postID+"/revisions/"+v1RevID+"/restore", nil)
	forbidReq.Header.Set("Authorization", "Bearer "+readOnlyKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, forbidReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only key restoring revision, got %d", rec.Code)
	}

	// Missing revision returns 404
	missingRevReq := httptest.NewRequest(http.MethodPost, "/api/v1/posts/"+postID+"/revisions/nonexistent/restore", nil)
	missingRevReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, missingRevReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent revision, got %d", rec.Code)
	}

	// Restore V1 revision
	restoreReq := httptest.NewRequest(http.MethodPost, "/api/v1/posts/"+postID+"/revisions/"+v1RevID+"/restore", nil)
	restoreReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, restoreReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore revision: %d %s", rec.Code, rec.Body.String())
	}
	var restoredEnv struct {
		Data               content.Post `json:"data"`
		RestoredRevisionID string       `json:"restored_revision_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &restoredEnv); err != nil {
		t.Fatalf("decode restored post: %v", err)
	}
	if restoredEnv.Data.Title != "Revision V1" || !strings.Contains(restoredEnv.Data.Body, "Body V1") || restoredEnv.RestoredRevisionID != v1RevID {
		t.Fatalf("unexpected restored post: %+v", restoredEnv)
	}

	// Verify /api/v1/pages/{id}/revisions works for pages too
	pageReq := httptest.NewRequest(http.MethodPost, "/api/v1/pages", strings.NewReader(`{
		"title": "Page Rev V1",
		"slug": "page-rev-test",
		"body": "{\"type\":\"doc\",\"content\":[{\"type\":\"paragraph\",\"content\":[{\"type\":\"text\",\"text\":\"Page V1\"}]}]}",
		"status": "draft"
	}`))
	pageReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, pageReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create page: %d %s", rec.Code, rec.Body.String())
	}
	var pageEnv struct {
		Data content.Post `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pageEnv); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	pageRevList := httptest.NewRequest(http.MethodGet, "/api/v1/pages/"+pageEnv.Data.ID+"/revisions", nil)
	pageRevList.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, pageRevList)
	if rec.Code != http.StatusOK {
		t.Fatalf("list page revisions: %d %s", rec.Code, rec.Body.String())
	}
}
