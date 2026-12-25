package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	// Partial PATCH of external_url alone must preserve external_source and external_id.
	urlPatch := apiReq(t, router, http.MethodPatch, "/api/v1/posts/"+created.Data.ID, token, map[string]any{
		"external_url": "https://notion.so/updated-page",
	})
	if urlPatch.Code != http.StatusOK {
		t.Fatalf("patch external_url status = %d, body=%s", urlPatch.Code, urlPatch.Body.String())
	}
	afterURLPatch, err := h.Posts.GetByExternalID("notion", "ext-2")
	if err != nil || afterURLPatch == nil || afterURLPatch.ID != created.Data.ID {
		t.Fatalf("external_source/external_id lost after external_url-only PATCH: got %+v, err=%v", afterURLPatch, err)
	}
}

func TestContributorCannotMutateLivePostViaAPIUpdateOrRevisionRestore(t *testing.T) {
	h, router, authSvc, _, _ := setupAPITestWithHandler(t)
	contrib, err := authSvc.CreateUser("contrib@example.com", "StrongPass123!", "Contributor", "Contributor", "contributor")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	contribToken, _, err := authSvc.CreateAPIKey(contrib.ID, "contrib-key", []string{"posts:edit_own", "posts:read"}, "")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	origBody := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"approved live text"}]}]}`
	post, err := h.Posts.Create(content.PostInput{
		Title:        "Live Post",
		Body:         origBody,
		Status:       "published",
		AuthorID:     contrib.ID,
		SaveRevision: true,
	})
	if err != nil {
		t.Fatalf("Create post: %v", err)
	}
	revs, err := h.Posts.ListRevisions(post.ID, 5)
	if err != nil || len(revs) == 0 {
		t.Fatalf("ListRevisions: %v, len=%d", err, len(revs))
	}

	// 1. Status-less PATCH on published post must be 403
	patchRec := apiReq(t, router, http.MethodPatch, "/api/v1/posts/"+post.ID, contribToken, map[string]any{
		"title": "Hijacked Live Title",
	})
	if patchRec.Code != http.StatusForbidden {
		t.Fatalf("contributor PATCH on live post status = %d, want 403; body=%s", patchRec.Code, patchRec.Body.String())
	}

	// 2. Revision restore on published post must be 403
	revRec := apiReq(t, router, http.MethodPost, "/api/v1/posts/"+post.ID+"/revisions/"+revs[0].ID+"/restore", contribToken, nil)
	if revRec.Code != http.StatusForbidden {
		t.Fatalf("contributor revision restore on live post status = %d, want 403; body=%s", revRec.Code, revRec.Body.String())
	}

	got, err := h.Posts.GetByID(post.ID)
	if err != nil || got == nil || got.Title != "Live Post" || got.Body != origBody {
		t.Fatalf("live post was modified by contributor: %+v", got)
	}
}

func TestAPIEmptyStringPlusMarkdownRejectedAndBodyClearsStaleMarkdown(t *testing.T) {
	h, router, _, _, token := setupAPITestWithHandler(t)

	createRec := apiReq(t, router, http.MethodPost, "/api/v1/posts", token, map[string]any{
		"title":         "MD Post",
		"body_markdown": "Initial markdown body",
		"status":        "draft",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body=%s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	// Sending empty body + non-empty body_markdown must return 422 and leave post untouched.
	ambig := apiReq(t, router, http.MethodPatch, "/api/v1/posts/"+created.Data.ID, token, map[string]any{
		"body":          "",
		"body_markdown": "New markdown body",
	})
	if ambig.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ambiguous empty+markdown PATCH status = %d, want 422; body=%s", ambig.Code, ambig.Body.String())
	}
	afterAmbig, err := h.Posts.GetByID(created.Data.ID)
	if err != nil || afterAmbig == nil || afterAmbig.BodyMarkdown != "Initial markdown body" {
		t.Fatalf("post body_markdown changed after 422: %+v, err=%v", afterAmbig, err)
	}

	// Sending body: "" alone must clear both body and stale body_markdown.
	clearRec := apiReq(t, router, http.MethodPatch, "/api/v1/posts/"+created.Data.ID, token, map[string]any{
		"body": "",
	})
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear body PATCH status = %d, body=%s", clearRec.Code, clearRec.Body.String())
	}
	afterClear, err := h.Posts.GetByID(created.Data.ID)
	if err != nil || afterClear == nil {
		t.Fatalf("GetByID after clear: %v", err)
	}
	if afterClear.Body != "" || afterClear.BodyMarkdown != "" {
		t.Fatalf("expected both body and body_markdown cleared, got body=%q md=%q", afterClear.Body, afterClear.BodyMarkdown)
	}
}

func TestRevisionRestoreRejectsStaleExpectedVersion(t *testing.T) {
	h, _, _, u, _ := setupAPITestWithHandler(t)
	post, err := h.Posts.Create(content.PostInput{
		Title:        "Draft Title",
		Body:         `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"draft"}]}]}`,
		Status:       "draft",
		AuthorID:     u.ID,
		SaveRevision: true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	revs, err := h.Posts.ListRevisions(post.ID, 5)
	if err != nil || len(revs) == 0 {
		t.Fatalf("ListRevisions: %v, len=%d", err, len(revs))
	}
	authorizedVersion := post.Version

	// Simulate another editor publishing the draft before restore executes.
	if _, err := h.Posts.Update(post.ID, content.PostInput{
		Title:    "Published Title",
		Body:     `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"published live"}]}]}`,
		Status:   "published",
		AuthorID: u.ID,
	}); err != nil {
		t.Fatalf("publish update: %v", err)
	}

	if _, err := h.Posts.RestoreRevisionExpectedVersionContext(context.Background(), post.ID, revs[0].ID, u.ID, authorizedVersion, nil); !errors.Is(err, content.ErrVersionConflict) {
		t.Fatalf("RestoreRevisionExpectedVersionContext err = %v, want ErrVersionConflict", err)
	}

	stillLive, err := h.Posts.GetByID(post.ID)
	if err != nil || stillLive == nil || stillLive.Title != "Published Title" {
		t.Fatalf("published post was clobbered by stale revision restore: %+v", stillLive)
	}
}

func TestRESTv1ResponsesUseSnakeCaseAndOmitInternalFields(t *testing.T) {
	_, router, _, _, token := setupAPITestWithHandler(t)

	rec := apiReq(t, router, http.MethodPost, "/api/v1/posts", token, map[string]any{
		"title":  "Snake Case Check",
		"status": "published",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create post status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var postEnv struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &postEnv); err != nil {
		t.Fatalf("decode post envelope: %v", err)
	}
	for _, wantKey := range []string{"id", "slug", "title", "post_type", "status", "author_id", "locale", "translation_group_id", "created_at", "updated_at", "has_reader_gate", "version"} {
		if _, ok := postEnv.Data[wantKey]; !ok {
			t.Errorf("post response missing snake_case key %q; keys=%v", wantKey, postEnv.Data)
		}
	}
	for _, forbiddenKey := range []string{"ID", "TranslationGroupID", "AuthorID", "PostType", "public_text", "PublicText"} {
		if _, ok := postEnv.Data[forbiddenKey]; ok {
			t.Errorf("post response leaked internal or PascalCase key %q", forbiddenKey)
		}
	}

	// Categories list must include unified meta and snake_case keys.
	catCreate := apiReq(t, router, http.MethodPost, "/api/v1/categories", token, map[string]any{
		"name": "News",
	})
	if catCreate.Code != http.StatusCreated {
		t.Fatalf("create category status = %d, body=%s", catCreate.Code, catCreate.Body.String())
	}
	catList := apiReq(t, router, http.MethodGet, "/api/v1/categories", token, nil)
	if catList.Code != http.StatusOK {
		t.Fatalf("list categories status = %d", catList.Code)
	}
	var catListEnv struct {
		Data []map[string]any `json:"data"`
		Meta map[string]any   `json:"meta"`
	}
	if err := json.Unmarshal(catList.Body.Bytes(), &catListEnv); err != nil {
		t.Fatalf("decode category list: %v", err)
	}
	if catListEnv.Meta == nil || catListEnv.Meta["total"] == nil {
		t.Fatalf("category list missing meta envelope: %s", catList.Body.String())
	}
	if len(catListEnv.Data) == 0 || catListEnv.Data[0]["id"] == nil || catListEnv.Data[0]["created_at"] == nil {
		t.Fatalf("category item missing snake_case keys: %+v", catListEnv.Data)
	}
	if _, leaked := catListEnv.Data[0]["ID"]; leaked {
		t.Fatalf("category item leaked PascalCase key ID")
	}

	if len(KnownErrorCodes()) < 15 {
		t.Fatalf("expected canonical error code catalog, got %d codes", len(KnownErrorCodes()))
	}
}
