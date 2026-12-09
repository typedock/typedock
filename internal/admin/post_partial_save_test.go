package admin

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
)

func TestPostPartialSaveRedirectsToExistingEditor(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	changes := 0
	h.Posts.OnChange = func() { changes++ }
	form := url.Values{
		"title": {"Partly saved"}, "body": {"Saved body"}, "status": {"published"},
		"tag_ids[]": {"deleted-tag"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/posts", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handlePostCreate(rec, req)
	posts, total, err := h.Posts.List(content.PostFilter{Limit: 10})
	if err != nil || total != 1 || changes != 1 {
		t.Fatalf("saved posts: total=%d changes=%d err=%v", total, changes, err)
	}
	postID := posts[0].ID
	wantLocation := "/admin/posts/" + postID + "/edit"
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != wantLocation {
		t.Fatalf("redirect: %d %s, want %s", rec.Code, rec.Header().Get("Location"), wantLocation)
	}
	flashReq := httptest.NewRequest(http.MethodGet, wantLocation, nil)
	for _, cookie := range rec.Result().Cookies() {
		flashReq.AddCookie(cookie)
	}
	_, warning := popFlash(httptest.NewRecorder(), flashReq)
	if !strings.Contains(warning, "Content saved") || !strings.Contains(warning, "save tags") {
		t.Fatalf("missing partial-save notification: %q", warning)
	}

	// Correct the tag selection and resubmit the existing post, not a new one.
	form.Del("tag_ids[]")
	form.Set("title", "Completed")
	req = httptest.NewRequest(http.MethodPost, "/admin/posts/"+postID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", postID)
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec = httptest.NewRecorder()
	h.handlePostUpdate(rec, req)
	posts, total, err = h.Posts.List(content.PostFilter{Limit: 10})
	if err != nil || total != 1 || posts[0].ID != postID || posts[0].Title != "Completed" || changes != 2 {
		t.Fatalf("resubmit changed identity or skipped notification: posts=%+v total=%d changes=%d err=%v", posts, total, changes, err)
	}
}
