package admin

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupTagPickerAdminHandler(t *testing.T) (*Handler, *auth.User, *auth.User) {
	t.Helper()
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	authSvc := auth.NewService(database, cfg.SessionSecret)
	adminUser, err := authSvc.CreateUser("admin@example.com", "Admin", "password1234", "admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	contribUser, err := authSvc.CreateUser("contrib@example.com", "Contributor", "password1234", "contributor", "contrib")
	if err != nil {
		t.Fatalf("CreateUser(contributor): %v", err)
	}

	h, err := NewHandler(Handler{
		Config:     cfg,
		DB:         database,
		Auth:       authSvc,
		Site:       content.NewSiteService(database),
		Posts:      content.NewPostService(database),
		Categories: content.NewCategoryService(database),
		Tags:       content.NewTagService(database),
		Components: component.NewRegistry(),
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h, adminUser, contribUser
}

func TestPostEditorRendersTagPickerAndManageLinksByRole(t *testing.T) {
	h, adminUser, contribUser := setupTagPickerAdminHandler(t)

	if _, err := h.Categories.Create("Tech", "tech", "", "", 0); err != nil {
		t.Fatalf("Categories.Create: %v", err)
	}
	if _, err := h.Tags.Create("GoLang", "golang"); err != nil {
		t.Fatalf("Tags.Create: %v", err)
	}

	// Admin sees tag picker with create enabled and target="_blank" manage links for categories & tags.
	reqAdmin := httptest.NewRequest(http.MethodGet, "/admin/posts/new", nil)
	reqAdmin = reqAdmin.WithContext(auth.WithUser(reqAdmin.Context(), adminUser))
	recAdmin := httptest.NewRecorder()
	h.handlePostNew(recAdmin, reqAdmin)
	if recAdmin.Code != http.StatusOK {
		t.Fatalf("admin handlePostNew status = %d", recAdmin.Code)
	}
	adminHTML := recAdmin.Body.String()
	for _, want := range []string{
		`id="td-tag-picker"`,
		`data-can-create="1"`,
		`id="td-tags-data"`,
		`"slug":"golang"`,
		`/admin/assets/js/tag-picker.js`,
		`href="/admin/categories" target="_blank" rel="noopener noreferrer"`,
		`href="/admin/tags" target="_blank" rel="noopener noreferrer"`,
	} {
		if !strings.Contains(adminHTML, want) {
			t.Errorf("admin editor HTML missing %q", want)
		}
	}

	// Contributor has posts:create but neither categories:manage nor tags:manage.
	reqContrib := httptest.NewRequest(http.MethodGet, "/admin/posts/new", nil)
	reqContrib = reqContrib.WithContext(auth.WithUser(reqContrib.Context(), contribUser))
	recContrib := httptest.NewRecorder()
	h.handlePostNew(recContrib, reqContrib)
	if recContrib.Code != http.StatusOK {
		t.Fatalf("contributor handlePostNew status = %d", recContrib.Code)
	}
	contribHTML := recContrib.Body.String()
	if !strings.Contains(contribHTML, `data-can-create="0"`) {
		t.Errorf("contributor editor HTML should set data-can-create=\"0\"")
	}
	if strings.Contains(contribHTML, `href="/admin/categories" target="_blank"`) {
		t.Errorf("contributor editor HTML should hide category management link")
	}
	if strings.Contains(contribHTML, `href="/admin/tags" target="_blank"`) {
		t.Errorf("contributor editor HTML should hide tag management link")
	}
}

func TestPostCreateAndUpdateInlineNewTagsWithRBAC(t *testing.T) {
	h, adminUser, contribUser := setupTagPickerAdminHandler(t)

	existingTag, err := h.Tags.Create("GoLang", "golang")
	if err != nil {
		t.Fatalf("Tags.Create: %v", err)
	}

	// 1. Admin creates a post with an existing tag_ids[] plus new_tags[] (including duplicate/case-variant/Japanese/blank).
	form := url.Values{
		"post_type":  {"post"},
		"title":      {"Post With Inline Tags"},
		"status":     {"published"},
		"body":       {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hello"}]}]}`},
		"tag_ids[]":  {existingTag.ID},
		"new_tags[]": {"#golang", "TypeScript", "typescript", "機械学習", "  ", "###"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/posts", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(auth.WithUser(req.Context(), adminUser))
	rec := httptest.NewRecorder()
	h.handlePostCreate(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("handlePostCreate status = %d, body = %s", rec.Code, rec.Body.String())
	}

	posts, total, err := h.Posts.List(content.PostFilter{PostType: "post", Limit: 10})
	if err != nil || total != 1 {
		t.Fatalf("Posts.List = (%d, %v), want 1", total, err)
	}
	post, err := h.Posts.GetByID(posts[0].ID)
	if err != nil || post == nil {
		t.Fatalf("Posts.GetByID: %v", err)
	}
	gotTagNames := map[string]string{}
	for _, tg := range post.Tags {
		gotTagNames[tg.Name] = tg.Slug
	}
	if len(gotTagNames) != 3 {
		t.Fatalf("expected 3 unique tags on post, got %+v", gotTagNames)
	}
	if gotTagNames["GoLang"] != "golang" || gotTagNames["TypeScript"] != "typescript" || gotTagNames["機械学習"] != "機械学習" {
		t.Fatalf("unexpected attached tags: %+v", gotTagNames)
	}

	// 2. Admin updates the post adding another inline new tag.
	updateForm := url.Values{
		"post_type":  {"post"},
		"title":      {"Post With Inline Tags Updated"},
		"status":     {"published"},
		"body":       {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Updated"}]}]}`},
		"tag_ids[]":  {existingTag.ID},
		"new_tags[]": {"SQLite"},
	}
	reqU := httptest.NewRequest(http.MethodPost, "/admin/posts/"+post.ID, strings.NewReader(updateForm.Encode()))
	reqU.SetPathValue("id", post.ID)
	reqU.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqU = reqU.WithContext(auth.WithUser(reqU.Context(), adminUser))
	recU := httptest.NewRecorder()
	h.handlePostUpdate(recU, reqU)
	if recU.Code != http.StatusFound {
		t.Fatalf("handlePostUpdate status = %d", recU.Code)
	}
	updated, err := h.Posts.GetByID(post.ID)
	if err != nil || updated == nil || len(updated.Tags) != 2 {
		t.Fatalf("expected 2 tags after update, got %+v (err=%v)", updated, err)
	}

	// 3. Contributor submitting new_tags[] must NOT create tags (tags:manage required), while existing tag_ids[] still attach.
	contribForm := url.Values{
		"post_type":  {"post"},
		"title":      {"Contributor Post"},
		"status":     {"draft"},
		"body":       {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Draft"}]}]}`},
		"tag_ids[]":  {existingTag.ID},
		"new_tags[]": {"UnauthorizedTag"},
	}
	reqC := httptest.NewRequest(http.MethodPost, "/admin/posts", strings.NewReader(contribForm.Encode()))
	reqC.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqC = reqC.WithContext(auth.WithUser(reqC.Context(), contribUser))
	recC := httptest.NewRecorder()
	h.handlePostCreate(recC, reqC)
	if recC.Code != http.StatusFound {
		t.Fatalf("contributor handlePostCreate status = %d", recC.Code)
	}

	unauthTag, err := h.Tags.GetBySlug("unauthorizedtag")
	if err != nil {
		t.Fatalf("Tags.GetBySlug: %v", err)
	}
	if unauthTag != nil {
		t.Fatalf("contributor should not be able to create tags via new_tags[]: found %+v", unauthTag)
	}

	allPosts, _, err := h.Posts.List(content.PostFilter{PostType: "post", Limit: 10})
	if err != nil {
		t.Fatalf("Posts.List: %v", err)
	}
	var contribPost *content.Post
	for _, p := range allPosts {
		if p.Title == "Contributor Post" {
			contribPost, _ = h.Posts.GetByID(p.ID)
		}
	}
	if contribPost == nil || len(contribPost.Tags) != 1 || contribPost.Tags[0].ID != existingTag.ID {
		t.Fatalf("expected contributor post to have only existing GoLang tag, got %+v", contribPost)
	}
}
