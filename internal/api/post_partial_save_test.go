package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
)

func TestAPIPartialSaveReturnsResourceAndWarnings(t *testing.T) {
	handler, _, _, key := setupAPITest(t)
	var savedID string
	for _, operation := range []struct {
		method, payload string
		status          int
	}{
		{http.MethodPost, `{"title":"Partly saved","status":"published","tag_ids":["deleted-tag"]}`, http.StatusCreated},
		{http.MethodPatch, `{"title":"Updated","category_ids":["deleted-category"]}`, http.StatusOK},
	} {
		path := "/api/v1/posts"
		if savedID != "" {
			path += "/" + savedID
		}
		req := httptest.NewRequest(operation.method, path, strings.NewReader(operation.payload))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var result struct {
			Data     content.Post `json:"data"`
			SavedID  string       `json:"saved_id"`
			Warnings []string     `json:"warnings"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if rec.Code != operation.status || result.Data.ID == "" || result.SavedID != result.Data.ID || len(result.Warnings) == 0 {
			t.Fatalf("%s: %d %s", operation.method, rec.Code, rec.Body.String())
		}
		if savedID != "" && result.SavedID != savedID {
			t.Fatalf("updated post changed ID: %s -> %s", savedID, result.SavedID)
		}
		savedID = result.SavedID
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/posts", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":1`) || !strings.Contains(rec.Body.String(), "Updated") {
		t.Fatalf("list after partial update: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAPIPartialSaveKeepsIDWithoutReloadedData(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Handler{}).writePostSaveResponse(rec, http.StatusCreated, nil, &content.PartialPostSaveError{
		PostID: "saved-post", Err: errors.New("reload failed"),
	})
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"saved_id":"saved-post"`) || !strings.Contains(rec.Body.String(), `"warnings"`) {
		t.Fatalf("partial save response: %d %s", rec.Code, rec.Body.String())
	}
}
