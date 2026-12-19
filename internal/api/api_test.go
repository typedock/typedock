package api

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
)

func setupAPITestWithHandler(t *testing.T) (*Handler, http.Handler, *auth.Service, *auth.User, string) {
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
	comps.Register(&component.Definition{Type: "custom_html", Label: "Custom HTML", RequiresCapability: "content:unfiltered_html"})
	comps.Register(&component.Definition{
		Type:  "callout",
		Label: "Callout",
		Params: []component.ParamSpec{
			{Name: "variant", Label: "Variant", Type: "select", Default: "info"},
			{Name: "body", Label: "Body", Type: "textarea"},
		},
	})

	adminUser, err := authSvc.CreateUser("admin@example.com", "Admin", "password123", "admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	plainKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "Test Key", nil, "")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	h := &Handler{
		Config:     cfg,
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
	return h, mux, authSvc, adminUser, plainKey
}

func setupAPITest(t *testing.T) (http.Handler, *auth.Service, *auth.User, string) {
	_, mux, authSvc, adminUser, plainKey := setupAPITestWithHandler(t)
	return mux, authSvc, adminUser, plainKey
}

func TestRESTAPIv1PostsPagesMediaCRUD(t *testing.T) {
	handler, authSvc, _, adminKey := setupAPITest(t)

	// 1. Root has no runtime version; Manifest requires authentication
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"runtime"`) {
		t.Fatalf("api root should not expose runtime version: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/manifest", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/v1/manifest, got %d %s", rec.Code, rec.Body.String())
	}

	manifestReq := httptest.NewRequest(http.MethodGet, "/api/v1/manifest", nil)
	manifestReq.Header.Set("Authorization", "Bearer "+adminKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, manifestReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"TypeDock"`) {
		t.Fatalf("authenticated manifest failed: %d %s", rec.Code, rec.Body.String())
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

func TestRESTAPIv1SecurityHardening(t *testing.T) {
	_, handler, authSvc, adminUser, adminKey := setupAPITestWithHandler(t)

	doJSON := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Scoped admin API key without content:unfiltered_html must still strip custom_html
	scopedAdminKey, _, err := authSvc.CreateAPIKey(adminUser.ID, "Scoped", []string{"posts:create", "posts:read"}, "")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	rec := doJSON(http.MethodPost, "/api/v1/posts", scopedAdminKey, `{
		"title": "Scoped Admin Post",
		"body": "{\"type\":\"doc\",\"content\":[{\"type\":\"componentBlock\",\"attrs\":{\"component\":\"custom_html\",\"params\":{\"html\":\"<script>alert(1)</script>\"}}}]}",
		"status": "draft"
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("scoped create failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "custom_html") {
		t.Fatalf("scoped API key without content:unfiltered_html should strip custom_html: %s", rec.Body.String())
	}

	// 2. Non-editor cannot read another user's draft
	rec = doJSON(http.MethodPost, "/api/v1/posts", adminKey, `{"title":"Secret Admin Draft","status":"draft"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin draft create failed: %d %s", rec.Code, rec.Body.String())
	}
	var adminDraft struct {
		Data content.Post `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &adminDraft)

	contrib, _ := authSvc.CreateUser("sec-contrib@example.com", "SecContrib", "password123", "contributor", "seccontrib")
	contribKey, _, _ := authSvc.CreateAPIKey(contrib.ID, "SecContrib Key", nil, "")
	rec = doJSON(http.MethodGet, "/api/v1/posts/"+adminDraft.Data.ID, contribKey, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when contributor fetches admin's draft, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(http.MethodGet, "/api/v1/posts?status=draft", contribKey, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Secret Admin Draft") {
		t.Fatalf("contributor draft list must not leak other users' drafts: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Contributor cannot trash their own post via PATCH status="trash" (lacks posts:delete)
	rec = doJSON(http.MethodPost, "/api/v1/posts", contribKey, `{"title":"Own Draft","status":"draft"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("contrib draft create failed: %d %s", rec.Code, rec.Body.String())
	}
	var ownDraft struct {
		Data content.Post `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ownDraft)
	rec = doJSON(http.MethodPatch, "/api/v1/posts/"+ownDraft.Data.ID, contribKey, `{"status":"trash"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when contributor patches status=trash, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRESTAPIv1MigrationTaxonomiesUpsertBodyHTMLMediaImportAndManifest(t *testing.T) {
	h, handler, authSvc, _, adminKey := setupAPITestWithHandler(t)
	_ = h.Site.Set("content.embed_allowed_hosts", "www.docswell.com\nexample.org", "general")

	doJSON := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Rich manifest requires auth and includes component_schemas, embed_allowed_hosts, and new endpoints.
	rec := doJSON(http.MethodGet, "/api/v1/manifest", adminKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status = %d: %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{
		`"component_schemas"`,
		`"requires_capability":"content:unfiltered_html"`,
		`"embed_allowed_hosts":["www.docswell.com","example.org"]`,
		`"/api/v1/categories"`,
		`"/api/v1/tags"`,
		`"/api/v1/media/import"`,
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("manifest missing %s:\n%s", want, rec.Body.String())
		}
	}

	// 2. Categories & Tags CRUD + idempotent POST
	rec = doJSON(http.MethodPost, "/api/v1/categories", adminKey, `{"name":"Docswell","slug":"docswell","sort_order":10}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create category failed: %d %s", rec.Code, rec.Body.String())
	}
	var catResp struct {
		Data     content.Category `json:"data"`
		Existing bool             `json:"existing"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &catResp)
	if catResp.Data.ID == "" || catResp.Data.Slug != "docswell" {
		t.Fatalf("unexpected category: %+v", catResp)
	}
	// Repeat POST returns 200 existing=true
	rec = doJSON(http.MethodPost, "/api/v1/categories", adminKey, `{"name":"Docswell","slug":"docswell"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"existing":true`) {
		t.Fatalf("expected idempotent category 200 existing=true, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(http.MethodGet, "/api/v1/categories?slug=docswell", adminKey, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), catResp.Data.ID) {
		t.Fatalf("get category by slug failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(http.MethodDelete, "/api/v1/categories/"+catResp.Data.ID, adminKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete category failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = doJSON(http.MethodPost, "/api/v1/tags", adminKey, `{"name":"FAQ","slug":"faq"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create tag failed: %d %s", rec.Code, rec.Body.String())
	}
	var tagResp struct {
		Data content.Tag `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tagResp)
	rec = doJSON(http.MethodPost, "/api/v1/tags", adminKey, `{"name":"FAQ","slug":"faq"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"existing":true`) {
		t.Fatalf("expected idempotent tag 200 existing=true, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(http.MethodDelete, "/api/v1/tags/"+tagResp.Data.ID, adminKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete tag failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Pages with parent_slug, sort_order, body_html (including data-td-component), and idempotent upsert
	rec = doJSON(http.MethodPost, "/api/v1/pages", adminKey, `{
		"title": "Docs",
		"slug": "docs",
		"sort_order": 1,
		"status": "published",
		"external_source": "wordpress",
		"external_id": "kb-1"
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create docs parent failed: %d %s", rec.Code, rec.Body.String())
	}
	var parentResp struct {
		Data content.Post `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &parentResp)

	rec = doJSON(http.MethodPost, "/api/v1/pages", adminKey, `{
		"title": "資料アップロード",
		"slug": "upload",
		"parent_slug": "docs",
		"sort_order": 10,
		"template": "page-docs",
		"status": "published",
		"body_html": "<h2>手順</h2><p>ファイルを選びます。</p><div data-td-component=\"callout\" data-td-params='{\"variant\":\"tip\",\"body\":\"PDF推奨\"}'></div>",
		"external_source": "wordpress",
		"external_id": "doc-101",
		"external_url": "https://support.example.com/docs/upload/"
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create child page failed: %d %s", rec.Code, rec.Body.String())
	}
	var childResp struct {
		Data     content.Post `json:"data"`
		Upserted bool         `json:"upserted"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &childResp)
	if childResp.Data.Slug != "docs/upload" || childResp.Data.ParentID != parentResp.Data.ID || childResp.Data.SortOrder != 10 {
		t.Fatalf("unexpected child page: %+v", childResp.Data)
	}
	if !strings.Contains(childResp.Data.Body, `"component":"callout"`) || !strings.Contains(childResp.Data.Body, `"PDF推奨"`) {
		t.Fatalf("expected body_html converted to Tiptap componentBlock, got: %s", childResp.Data.Body)
	}

	// Re-POST same (external_source, external_id) -> 200 OK upserted=true, same ID, updated title & sort_order
	rec = doJSON(http.MethodPost, "/api/v1/pages", adminKey, `{
		"title": "資料アップロード v2",
		"sort_order": 20,
		"external_source": "wordpress",
		"external_id": "doc-101"
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert page failed: %d %s", rec.Code, rec.Body.String())
	}
	var upsertedResp struct {
		Data     content.Post `json:"data"`
		Upserted bool         `json:"upserted"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &upsertedResp)
	if !upsertedResp.Upserted || upsertedResp.Data.ID != childResp.Data.ID || upsertedResp.Data.Title != "資料アップロード v2" || upsertedResp.Data.SortOrder != 20 || upsertedResp.Data.ParentID != parentResp.Data.ID {
		t.Fatalf("unexpected upsert result: %+v", upsertedResp)
	}

	// Lookup via ?external_source=&external_id= and ?slug=
	rec = doJSON(http.MethodGet, "/api/v1/pages?external_source=wordpress&external_id=doc-101", adminKey, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), childResp.Data.ID) {
		t.Fatalf("lookup by external_id failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(http.MethodGet, "/api/v1/pages?slug=docs/upload", adminKey, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), childResp.Data.ID) {
		t.Fatalf("lookup by slug failed: %d %s", rec.Code, rec.Body.String())
	}

	// Cross post_type conflict on same external_id
	rec = doJSON(http.MethodPost, "/api/v1/posts", adminKey, `{"title":"Wrong Type","external_source":"wordpress","external_id":"doc-101"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict for cross post_type external_id, got %d %s", rec.Code, rec.Body.String())
	}

	// Security: contributor body_html with data-td-component="custom_html" must be stripped!
	contrib, _ := authSvc.CreateUser("c2@example.com", "Contrib2", "password123", "contributor", "contrib2")
	contribKey, _, _ := authSvc.CreateAPIKey(contrib.ID, "Contrib2 Key", nil, "")
	rec = doJSON(http.MethodPost, "/api/v1/posts", contribKey, `{
		"title": "HTML XSS Test",
		"body_html": "<p>Safe</p><div data-td-component=\"custom_html\" data-td-params='{\"html\":\"<script>alert(1)</script>\"}'></div>"
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("contrib body_html post failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "custom_html") {
		t.Fatalf("expected custom_html stripped from contributor body_html: %s", rec.Body.String())
	}
	// Security: contributor cannot create categories
	rec = doJSON(http.MethodPost, "/api/v1/categories", contribKey, `{"name":"Forbidden"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for contributor creating category, got %d", rec.Code)
	}

	// 4. POST /api/v1/media/import (SSRF guard + dedup)
	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 8, 6))
	img.Set(0, 0, color.RGBA{10, 200, 100, 255})
	_ = png.Encode(&pngBuf, img)
	pngBytes := pngBuf.Bytes()

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer imgSrv.Close()

	// Default SSRF guard blocks loopback URL
	rec = doJSON(http.MethodPost, "/api/v1/media/import", adminKey, `{"source_url":"`+imgSrv.URL+`/pic.png"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 SSRF block for loopback media import, got %d %s", rec.Code, rec.Body.String())
	}

	// With test HTTP client injected, first import returns 201, second returns 200 deduplicated=true
	h.MediaImportHTTPClient = imgSrv.Client()
	rec = doJSON(http.MethodPost, "/api/v1/media/import", adminKey, `{
		"source_url": "`+imgSrv.URL+`/pic.png",
		"alt_text": "Screenshot",
		"external_source": "wordpress",
		"external_id": "att-99"
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("media import first call failed: %d %s", rec.Code, rec.Body.String())
	}
	var mImport1 struct {
		Data         media.Item `json:"data"`
		Deduplicated bool       `json:"deduplicated"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &mImport1)
	if mImport1.Deduplicated || mImport1.Data.ID == "" || mImport1.Data.Width != 8 {
		t.Fatalf("unexpected media import 1: %+v", mImport1)
	}

	rec = doJSON(http.MethodPost, "/api/v1/media/import", adminKey, `{"source_url":"`+imgSrv.URL+`/pic.png"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("media import second call should return 200, got %d %s", rec.Code, rec.Body.String())
	}
	var mImport2 struct {
		Data         media.Item `json:"data"`
		Deduplicated bool       `json:"deduplicated"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &mImport2)
	if !mImport2.Deduplicated || mImport2.Data.ID != mImport1.Data.ID {
		t.Fatalf("expected deduplicated media import returning same ID: %+v", mImport2)
	}
}

func TestRESTAPIv1ConcurrentExternalIDUpsertNoDuplicates(t *testing.T) {
	h, handler, _, _, adminKey := setupAPITestWithHandler(t)

	const workers = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	statuses := make([]int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodPost, "/api/v1/pages", strings.NewReader(`{
				"title": "Concurrent Page",
				"slug": "concurrent-page",
				"status": "published",
				"external_source": "wordpress",
				"external_id": "race-9001"
			}`))
			req.Header.Set("Authorization", "Bearer "+adminKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			statuses[idx] = rec.Code
		}(i)
	}
	close(start)
	wg.Wait()

	createdCount := 0
	for _, code := range statuses {
		if code == http.StatusCreated {
			createdCount++
		} else if code != http.StatusOK {
			t.Errorf("unexpected status code in concurrent upsert: %d (all=%v)", code, statuses)
		}
	}
	if createdCount != 1 {
		t.Fatalf("expected exactly 1 HTTP 201 across concurrent POSTs, got %d (statuses=%v)", createdCount, statuses)
	}

	pages, total, err := h.Posts.List(content.PostFilter{PostType: "page"})
	if err != nil || total != 1 || len(pages) != 1 {
		t.Fatalf("expected exactly 1 page in DB after concurrent POSTs, got total=%d err=%v", total, err)
	}
}

func TestRESTV1TranslationLocaleAndConflict(t *testing.T) {
	h, mux, _, _, key := setupAPITestWithHandler(t)
	if err := h.Site.SetPublicLocale("ja", "日本語", true); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, res.Code, status, res.Body.String())
		}
		return res
	}
	readPost := func(res *httptest.ResponseRecorder) content.Post {
		t.Helper()
		var decoded struct{ Data content.Post }
		if err := json.Unmarshal(res.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded.Data
	}
	original := readPost(request(http.MethodPost, "/api/v1/posts", `{"title":"Original","slug":"hello"}`, http.StatusCreated))
	source := `{"title":"Translation","slug":"hello","locale":"ja","translation_group_id":"` + original.TranslationGroupID + `"}`
	translated := readPost(request(http.MethodPost, "/api/v1/posts", source, http.StatusCreated))
	if translated.Slug != "hello" || translated.Locale != "ja" || translated.TranslationGroupID != original.TranslationGroupID {
		t.Fatalf("unexpected translation: slug=%s locale=%s group=%s", translated.Slug, translated.Locale, translated.TranslationGroupID)
	}
	patched := readPost(request(http.MethodPatch, "/api/v1/posts/"+translated.ID, `{"title":"Revised translation"}`, http.StatusOK))
	if patched.Locale != "ja" || patched.TranslationGroupID != original.TranslationGroupID {
		t.Fatal("update without locale or group changed the translation")
	}
	conflict := request(http.MethodPost, "/api/v1/posts", strings.Replace(source, `"hello"`, `"another"`, 1), http.StatusConflict)
	var response APIError
	if err := json.Unmarshal(conflict.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Code != "content.translation_language_in_use" || response.ExistingID != translated.ID {
		t.Fatalf("unexpected translation conflict: %+v", response)
	}
	for _, tc := range []struct{ body, code string }{
		{source, "content.slug_in_use"},
		{strings.Replace(source, `"hello"`, `"another"`, 1), "content.translation_language_in_use"},
	} {
		for _, query := range []string{"", "?validate_only=1"} {
			got := request(http.MethodPost, "/api/v1/posts"+query, tc.body, http.StatusConflict)
			if !strings.Contains(got.Body.String(), tc.code) {
				t.Fatalf("expected %s, got %s", tc.code, got.Body.String())
			}
		}
	}
	category, err := h.Categories.Create("English", "english", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPost, "/api/v1/posts", `{"title":"Wrong Category","locale":"ja","category_ids":["`+category.ID+`"]}`, http.StatusBadRequest)
	withCategory := readPost(request(http.MethodPost, "/api/v1/posts", `{"title":"Assigned Category","category_ids":["`+category.ID+`"]}`, http.StatusCreated))
	request(http.MethodPatch, "/api/v1/posts/"+withCategory.ID, `{"locale":"ja"}`, http.StatusBadRequest)
	cleared := readPost(request(http.MethodPatch, "/api/v1/posts/"+withCategory.ID, `{"locale":"ja","category_ids":[]}`, http.StatusOK))
	if cleared.Locale != "ja" || len(cleared.Categories) != 0 {
		t.Fatalf("moving and clearing a category: %+v", cleared)
	}
	request(http.MethodPost, "/api/v1/pages", source, http.StatusConflict)
	list := request(http.MethodGet, "/api/v1/posts?locale=ja&slug=hello", "", http.StatusOK)
	if !strings.Contains(list.Body.String(), translated.ID) || strings.Contains(list.Body.String(), original.ID+`","Slug"`) {
		t.Fatal("locale-scoped slug lookup did not return the Japanese translation")
	}
}
