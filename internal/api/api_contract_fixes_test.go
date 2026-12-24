package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
)

func apiReq(t *testing.T, handler http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestAPIMarkdownUpdateRebuildsTiptapBodyAndRejectsAmbiguousFormats(t *testing.T) {
	h, router, _, _, token := setupAPITestWithHandler(t)

	// 1. Reject specifying both body and body_markdown
	rec := apiReq(t, router, http.MethodPost, "/api/v1/posts", token, map[string]any{
		"title":         "Ambiguous",
		"body":          `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"json"}]}]}`,
		"body_markdown": "markdown",
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ambiguous create status = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}

	// 2. Create with Tiptap JSON body, then update via body_markdown
	rec = apiReq(t, router, http.MethodPost, "/api/v1/posts", token, map[string]any{
		"title":  "MD Sync",
		"status": "published",
		"body":   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"OLD_CONTENT"}]}]}`,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"ID"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	upd := apiReq(t, router, http.MethodPatch, "/api/v1/posts/"+created.Data.ID, token, map[string]any{
		"body_markdown": "NEW_MARKDOWN_CONTENT",
	})
	if upd.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body=%s", upd.Code, upd.Body.String())
	}

	got, err := h.Posts.GetByID(created.Data.ID)
	if err != nil || got == nil {
		t.Fatalf("GetByID: %v, %v", got, err)
	}
	rendered := content.NewTiptapRenderer(nil).Render(got.Body)
	if !strings.Contains(rendered, "NEW_MARKDOWN_CONTENT") || strings.Contains(rendered, "OLD_CONTENT") {
		t.Fatalf("rendered body was not updated from body_markdown: %s", rendered)
	}
}

func TestAPIScheduledTimestampNormalizesTimezoneOffsetsToUTC(t *testing.T) {
	h, router, _, _, token := setupAPITestWithHandler(t)

	rec := apiReq(t, router, http.MethodPost, "/api/v1/posts", token, map[string]any{
		"title":        "TZ Post",
		"status":       "scheduled",
		"scheduled_at": "2027-06-01T12:00:00+09:00",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"ID"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got, err := h.Posts.GetByID(created.Data.ID)
	if err != nil || got == nil {
		t.Fatalf("GetByID: %v, %v", got, err)
	}
	if got.ScheduledAt != "2027-06-01T03:00:00Z" {
		t.Fatalf("ScheduledAt = %q, want UTC %q", got.ScheduledAt, "2027-06-01T03:00:00Z")
	}
}

func TestAPIExternalIDConflictAcrossLocalesAndPatchPersistence(t *testing.T) {
	h, router, _, _, token := setupAPITestWithHandler(t)
	if err := h.Site.SetPublicLocale("ja", "Japanese", true); err != nil {
		t.Fatalf("SetPublicLocale: %v", err)
	}

	// Create English post with external_id
	rec := apiReq(t, router, http.MethodPost, "/api/v1/posts", token, map[string]any{
		"title":           "English Post",
		"locale":          "en",
		"external_source": "notion",
		"external_id":     "ext-1",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create en status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"ID"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Creating Japanese post with same external_id must return 409 and preserve English post
	dup := apiReq(t, router, http.MethodPost, "/api/v1/posts", token, map[string]any{
		"title":           "Japanese Post",
		"locale":          "ja",
		"external_source": "notion",
		"external_id":     "ext-1",
	})
	if dup.Code != http.StatusConflict {
		t.Fatalf("cross-locale duplicate external_id status = %d, want 409; body=%s", dup.Code, dup.Body.String())
	}
	orig, err := h.Posts.GetByID(created.Data.ID)
	if err != nil || orig == nil || orig.Locale != "en" || orig.Title != "English Post" {
		t.Fatalf("original English post was clobbered: %+v, err=%v", orig, err)
	}

	// Updating external_id via PATCH must persist
	patch := apiReq(t, router, http.MethodPatch, "/api/v1/posts/"+created.Data.ID, token, map[string]any{
		"external_source": "notion",
		"external_id":     "ext-2",
	})
	if patch.Code != http.StatusOK {
		t.Fatalf("patch external_id status = %d, body=%s", patch.Code, patch.Body.String())
	}
	found, err := h.Posts.GetByExternalID("notion", "ext-2")
	if err != nil || found == nil || found.ID != created.Data.ID {
		t.Fatalf("GetByExternalID after patch: got %+v, err=%v", found, err)
	}
}
