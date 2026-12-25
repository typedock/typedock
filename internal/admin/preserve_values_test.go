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

func TestAdminPreserveTrashedParentPageOption(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	parent, err := h.Posts.Create(content.PostInput{
		Title:    "Parent Page",
		Slug:     "parent",
		PostType: "page",
		Status:   "published",
		AuthorID: user.ID,
	})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	child, err := h.Posts.Create(content.PostInput{
		Title:    "Child Page",
		Slug:     "parent/child",
		PostType: "page",
		ParentID: parent.ID,
		Status:   "published",
		AuthorID: user.ID,
	})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	if err := h.Posts.Trash(parent.ID); err != nil {
		t.Fatalf("trash parent: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/posts/"+child.ID+"/edit", nil)
	req.SetPathValue("id", child.ID)
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handlePostEdit(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `value="`+parent.ID+`"`) {
		t.Fatalf("expected trashed parent option %q to remain in edit form", parent.ID)
	}
}

func TestAdminPreserveUnlistedTimezoneOption(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	if err := h.Site.Set("site.timezone", "Europe/Paris", "general"); err != nil {
		t.Fatalf("set timezone: %v", err)
	}
	h.Site.InvalidateCache()

	req := httptest.NewRequest(http.MethodGet, "/admin/settings/general", nil)
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handleSettingsGeneralGet(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `value="Europe/Paris"`) {
		t.Fatalf("expected unlisted timezone Europe/Paris in general settings form")
	}
}

func TestAdminPreservePostLayoutAndCustomRobotsOnUpdate(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	p, err := h.Posts.Create(content.PostInput{
		Title:    "Custom Meta Post",
		Body:     `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"hello"}]}]}`,
		Layout:   "wide-hero",
		Robots:   "noindex, nofollow",
		Status:   "draft",
		AuthorID: user.ID,
	})
	if err != nil {
		t.Fatalf("create post: %v", err)
	}

	form := url.Values{
		"title":       {"Custom Meta Post"},
		"slug":        {p.Slug},
		"body":        {p.Body},
		"status":      {"draft"},
		"seo_noindex": {"1"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/posts/"+p.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", p.ID)
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handlePostUpdate(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d", rec.Code)
	}

	got, err := h.Posts.GetByID(p.ID)
	if err != nil || got == nil {
		t.Fatalf("GetByID: %v, %v", got, err)
	}
	if got.Layout != "wide-hero" {
		t.Fatalf("Layout = %q, want %q", got.Layout, "wide-hero")
	}
	if got.Robots != "noindex, nofollow" {
		t.Fatalf("Robots = %q, want %q", got.Robots, "noindex, nofollow")
	}
}

func TestAdminMenuUpdatePreservesCSSClassIconAndThirdLevel(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	h.Menus = content.NewMenuService(h.DB, h.Site)
	m, err := h.Menus.Create("Primary", "header")
	if err != nil {
		t.Fatalf("create menu: %v", err)
	}
	seed := []*content.MenuItem{
		{ID: "item-1", Label: "Docs", URL: "/docs", TargetType: "url", CSSClass: "nav-docs", Icon: "book"},
		{ID: "item-2", ParentID: "item-1", Label: "Guide", URL: "/docs/guide", TargetType: "url", CSSClass: "nav-guide", Icon: "file"},
		{ID: "item-3", ParentID: "item-2", Label: "Deep", URL: "/docs/guide/deep", TargetType: "url", CSSClass: "nav-deep", Icon: "star"},
	}
	if err := h.Menus.ReplaceItems(m.ID, seed); err != nil {
		t.Fatalf("seed menu items: %v", err)
	}

	form := url.Values{
		"name":               {"Primary"},
		"location":           {"header"},
		"item_id[]":          {"item-1", "item-2", "item-3"},
		"item_label[]":       {"Docs", "Guide", "Deep"},
		"item_url[]":         {"/docs", "/docs/guide", "/docs/guide/deep"},
		"item_target_type[]": {"url", "url", "url"},
		"item_target_id[]":   {"", "", ""},
		"item_depth[]":       {"0", "1", "1"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/menus/"+m.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", m.ID)
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handleMenuUpdate(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d", rec.Code)
	}

	got, err := h.Menus.GetByID(m.ID)
	if err != nil || got == nil {
		t.Fatalf("GetByID: %v, %v", got, err)
	}
	if len(got.Items) != 3 {
		t.Fatalf("items len = %d, want 3", len(got.Items))
	}
	byID := map[string]*content.MenuItem{}
	for _, it := range got.Items {
		byID[it.ID] = it
	}
	if byID["item-1"] == nil || byID["item-1"].CSSClass != "nav-docs" || byID["item-1"].Icon != "book" {
		t.Fatalf("item-1 lost metadata: %+v", byID["item-1"])
	}
	if byID["item-3"] == nil || byID["item-3"].ParentID != "item-2" || byID["item-3"].CSSClass != "nav-deep" || byID["item-3"].Icon != "star" {
		t.Fatalf("item-3 lost parent or metadata: %+v", byID["item-3"])
	}
}

func TestAdminPostCreatePreservesInputOnValidationError(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	body := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"important unsaved draft"}]}]}`
	form := url.Values{
		"post_type": {"page"},
		"title":     {"Reserved Slug Draft"},
		"slug":      {"admin"},
		"body":      {body},
		"status":    {"draft"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/posts", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handlePostCreate(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnprocessableEntity)
	}
	respHTML := rec.Body.String()
	if !strings.Contains(respHTML, "Reserved Slug Draft") || !strings.Contains(respHTML, "important unsaved draft") {
		t.Fatalf("expected submitted title and body to remain in rendered form on validation error")
	}
}

func TestAdminSettingsGeneralPreservesInputOnValidationError(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	form := url.Values{
		"site_name":          {"My Unsaved Site Name"},
		"site_description":   {"My Unsaved Description"},
		"home_mode":          {"page"},
		"home_page_id":       {""},
		"posts_archive_slug": {"posts"},
		"posts_per_page":     {"10"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/settings/general", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h.handleSettingsGeneralPost(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnprocessableEntity)
	}
	respHTML := rec.Body.String()
	if !strings.Contains(respHTML, "My Unsaved Site Name") || !strings.Contains(respHTML, "My Unsaved Description") {
		t.Fatalf("expected submitted site name and description to remain in rendered form")
	}
}

func TestAdminSettingsAPICreateRequiresExplicitScopes(t *testing.T) {
	h, user, _ := setupTagPickerAdminHandler(t)
	for _, rawPerm := range []string{"", "*"} {
		form := url.Values{"name": {"Bad Key"}, "permissions": {rawPerm}}
		req := httptest.NewRequest(http.MethodPost, "/admin/settings/api/create", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req = req.WithContext(auth.WithUser(req.Context(), user))
		rec := httptest.NewRecorder()
		h.handleSettingsAPICreate(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("permissions=%q status = %d, want redirect on error", rawPerm, rec.Code)
		}
	}
	keys, err := h.Auth.ListAPIKeys("")
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("expected 0 API keys created for empty/wildcard scopes, got %d", len(keys))
	}

	// Valid explicit scopes must succeed
	okForm := url.Values{"name": {"Good Key"}, "permissions": {"posts:read,posts:create"}, "expires_at": {"30d"}}
	okReq := httptest.NewRequest(http.MethodPost, "/admin/settings/api/create", strings.NewReader(okForm.Encode()))
	okReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	okReq = okReq.WithContext(auth.WithUser(okReq.Context(), user))
	okRec := httptest.NewRecorder()
	h.handleSettingsAPICreate(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid scoped API key status = %d, want 200", okRec.Code)
	}
	keys, err = h.Auth.ListAPIKeys("")
	if err != nil || len(keys) != 1 {
		t.Fatalf("expected 1 API key created, got %d (err=%v)", len(keys), err)
	}
}
