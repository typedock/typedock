package admin

import (
	"encoding/json"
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

func TestAdminPostSaveAutosaveAndRevisionRestoreRespectConfiguredEmbedHosts(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	if err := h.Site.Set("content.embed_allowed_hosts", "www.docswell.com", "content"); err != nil {
		t.Fatalf("configure embed.allowed_hosts: %v", err)
	}
	h.Site.InvalidateCache()

	embedBody := `{"type":"doc","content":[{"type":"embed","attrs":{"url":"https://www.docswell.com/s/test","html":"<iframe src=\"https://www.docswell.com/slide/123/embed?page=1&mode=full\"></iframe>"}}]}`

	// 1. Admin post create preserves configured embed host iframe
	form := url.Values{
		"title":  {"Docswell Post"},
		"body":   {embedBody},
		"status": {"draft"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/posts", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handlePostCreate(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("handlePostCreate status = %d", rec.Code)
	}
	posts, _, err := h.Posts.List(content.PostFilter{Limit: 10})
	if err != nil || len(posts) != 1 {
		t.Fatalf("list posts: len=%d err=%v", len(posts), err)
	}
	postID := posts[0].ID
	renderer := content.NewTiptapRenderer(nil)
	renderer.ExtraEmbedHosts = []string{"www.docswell.com"}
	checkEmbed := func(label, body string) {
		t.Helper()
		rendered := renderer.Render(body)
		if !strings.Contains(rendered, `src="https://www.docswell.com/slide/123/embed?page=1&amp;mode=full"`) || strings.Contains(rendered, "&amp;amp;") {
			t.Fatalf("%s stripped or double-escaped configured embed iframe: body=%s rendered=%s", label, body, rendered)
		}
	}
	checkEmbed("post create", posts[0].Body)

	// 2. Admin autosave preserves configured embed host iframe
	autosaveBytes, err := json.Marshal(map[string]any{
		"title":   "Docswell Post",
		"body":    embedBody,
		"excerpt": "",
	})
	if err != nil {
		t.Fatal(err)
	}
	asReq := httptest.NewRequest(http.MethodPost, "/admin/api/posts/"+postID+"/autosave", strings.NewReader(string(autosaveBytes)))
	asReq.Header.Set("Content-Type", "application/json")
	asReq.SetPathValue("id", postID)
	asReq = asReq.WithContext(auth.WithUser(asReq.Context(), user))
	asRec := httptest.NewRecorder()
	h.handleAPIAutosave(asRec, asReq)
	if asRec.Code != http.StatusOK {
		t.Fatalf("handleAPIAutosave status = %d body=%s", asRec.Code, asRec.Body.String())
	}
	autosavedPost, err := h.Posts.GetByID(postID)
	if err != nil || autosavedPost == nil {
		t.Fatalf("GetByID after autosave: post=%v err=%v", autosavedPost, err)
	}
	checkEmbed("autosave", autosavedPost.Body)

	// 3. Revision restore preserves configured embed host iframe
	form.Set("body", `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"updated"}]}]}`)
	updReq := httptest.NewRequest(http.MethodPost, "/admin/posts/"+postID, strings.NewReader(form.Encode()))
	updReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	updReq.SetPathValue("id", postID)
	updReq = updReq.WithContext(auth.WithUser(updReq.Context(), user))
	updRec := httptest.NewRecorder()
	h.handlePostUpdate(updRec, updReq)

	revs, err := h.Posts.ListRevisions(postID, 20)
	if err != nil || len(revs) == 0 {
		t.Fatalf("ListRevisions: len=%d err=%v", len(revs), err)
	}
	var docswellRevID string
	for _, rv := range revs {
		if strings.Contains(rv.Body, "www.docswell.com/slide/123/embed") {
			docswellRevID = rv.ID
			break
		}
	}
	if docswellRevID == "" {
		t.Fatalf("expected revision containing docswell iframe, got %+v", revs)
	}
	restReq := httptest.NewRequest(http.MethodPost, "/admin/posts/"+postID+"/revisions/"+docswellRevID+"/restore", nil)
	restReq.SetPathValue("id", postID)
	restReq.SetPathValue("rev_id", docswellRevID)
	restReq = restReq.WithContext(auth.WithUser(restReq.Context(), user))
	restRec := httptest.NewRecorder()
	h.handlePostRevisionRestore(restRec, restReq)
	if restRec.Code != http.StatusFound {
		t.Fatalf("handlePostRevisionRestore status = %d", restRec.Code)
	}
	restored, err := h.Posts.GetByID(postID)
	if err != nil || restored == nil {
		t.Fatalf("GetByID after restore: %v", err)
	}
	checkEmbed("revision restore", restored.Body)
}

func TestAdminAutosaveRejectsNonDraftPosts(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	origBody := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"published body"}]}]}`
	p, err := h.Posts.Create(content.PostInput{
		Title:    "Live Post",
		Body:     origBody,
		Status:   "published",
		AuthorID: user.ID,
	})
	if err != nil {
		t.Fatalf("create post: %v", err)
	}

	payload, err := json.Marshal(map[string]any{
		"title":   "Work in progress",
		"body":    `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"unfinished"}]}]}`,
		"excerpt": "unfinished excerpt",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/api/posts/"+p.ID+"/autosave", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", p.ID)
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handleAPIAutosave(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusConflict, rec.Body.String())
	}

	got, err := h.Posts.GetByID(p.ID)
	if err != nil || got == nil {
		t.Fatalf("GetByID: %v, %v", got, err)
	}
	if got.Title != "Live Post" || got.Body != origBody {
		t.Fatalf("published post was modified by autosave: title=%q body=%q", got.Title, got.Body)
	}
}

func TestAdminEditConvertsMarkdownOnlyPostToTiptap(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	p, err := h.Posts.Create(content.PostInput{
		Title:        "MD Only",
		BodyMarkdown: "## Hello\n\nThis is **bold** text.",
		Status:       "draft",
		AuthorID:     user.ID,
	})
	if err != nil {
		t.Fatalf("create markdown-only post: %v", err)
	}
	if p.Body != "" {
		t.Fatalf("expected empty initial Body, got %q", p.Body)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/posts/"+p.ID+"/edit", nil)
	req.SetPathValue("id", p.ID)
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handlePostEdit(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handlePostEdit status = %d", rec.Code)
	}
	htmlBody := rec.Body.String()
	if !strings.Contains(htmlBody, "This is ") || !strings.Contains(htmlBody, "bold") {
		t.Fatalf("expected converted markdown content in editor form, got:\n%s", htmlBody)
	}
}
