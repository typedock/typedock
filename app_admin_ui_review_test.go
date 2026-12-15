package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
)

func TestAdminUIReviewImprovementsE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	adminID, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "UI Review Test",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
		WithDemo:      true,
	})
	if err != nil {
		t.Fatal(err)
	}

	siteSvc := content.NewSiteService(database)
	if err := siteSvc.Set("site.admin_locale", "ja", "general"); err != nil {
		t.Fatal(err)
	}

	postSvc := content.NewPostService(database)
	parentPage, err := postSvc.Create(content.PostInput{
		PostType: "page",
		Title:    "FAQ Parent",
		Slug:     "faq-parent",
		Status:   "published",
		Body:     "Parent body",
		AuthorID: adminID,
	})
	if err != nil {
		t.Fatal(err)
	}
	childPage, err := postSvc.Create(content.PostInput{
		PostType: "page",
		Title:    "Child Question",
		Slug:     "faq-parent/child-q",
		ParentID: parentPage.ID,
		Status:   "published",
		Body:     "Child body",
		AuthorID: adminID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Upload two media files for search & display test
	mediaSvc := media.NewService(database, cfg.UploadsDir(), 5*1024*1024)
	makePNG := func() *bytes.Buffer {
		img := image.NewRGBA(image.Rect(0, 0, 16, 16))
		img.Set(0, 0, color.RGBA{R: 20, G: 180, B: 140, A: 255})
		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		return &buf
	}
	if _, err := mediaSvc.Upload("hero_banner_2026_12_14_final_version.png", makePNG(), adminID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := mediaSvc.Upload("other_photo.png", makePNG(), adminID, ""); err != nil {
		t.Fatal(err)
	}

	handler, _, _, err := buildApp(cfg, database, nil, nil, true)
	if err != nil {
		t.Fatalf("buildApp: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// Admin login
	resp, err := client.Get(ts.URL + "/admin/login")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/login: err=%v status=%d", err, resp.StatusCode)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(loginHTML))

	resp, err = client.PostForm(ts.URL+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/login: err=%v status=%d", err, resp.StatusCode)
	}
	resp.Body.Close()

	getHTML := func(path string) string {
		t.Helper()
		r, err := client.Get(ts.URL + path)
		if err != nil || r.StatusCode != 200 {
			t.Fatalf("GET %s: err=%v status=%d", path, err, r.StatusCode)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		return string(b)
	}

	// 1. A03 & A04: Editor has localized body placeholder, + button label, and "公開" (not "公開済み")
	newPostHTML := getHTML("/admin/posts/new")
	for _, want := range []string{
		`本文を入力。＋ または / で画像や見出しを追加`,
		`data-add-block-label="ブロックを追加"`,
		`>公開</option>`,
	} {
		if !strings.Contains(newPostHTML, want) {
			t.Errorf("new post HTML missing %q", want)
		}
	}
	if strings.Contains(newPostHTML, `>公開済み</option>`) {
		t.Errorf("new post HTML should use 公開 instead of 公開済み")
	}

	// 2. C07 & C08: Pages list shows parent before child with subtle indent, localized status, and View link
	pagesHTML := getHTML("/admin/pages")
	parentIdx := strings.Index(pagesHTML, "FAQ Parent")
	childIdx := strings.Index(pagesHTML, "Child Question")
	if parentIdx < 0 || childIdx < 0 || parentIdx >= childIdx {
		t.Fatalf("expected FAQ Parent before Child Question in tree view (parent=%d child=%d)", parentIdx, childIdx)
	}
	if !strings.Contains(pagesHTML, `padding-left:22px`) || !strings.Contains(pagesHTML, `└`) {
		t.Errorf("expected subtle tree indentation for child page")
	}
	if !strings.Contains(pagesHTML, `>公開</span>`) || !strings.Contains(pagesHTML, `>表示</a>`) {
		t.Errorf("expected localized status 公開 and 表示 action link in pages list")
	}
	// Searching for child shows subtle parent breadcrumb prefix
	searchPagesHTML := getHTML("/admin/pages?q=Child")
	if !strings.Contains(searchPagesHTML, "FAQ Parent / ") {
		t.Errorf("expected subtle parent prefix in filtered pages search")
	}

	// 3. C09: Media library supports search, human-readable size, Copy URL, and detail dialog
	mediaHTML := getHTML("/admin/media?q=hero_banner")
	if !strings.Contains(mediaHTML, "hero_banner") || strings.Contains(mediaHTML, "other_photo.png") {
		t.Errorf("expected media ?q= search to filter to hero_banner only")
	}
	for _, want := range []string{
		`id="media-detail-dialog"`,
		`URLをコピー`,
		`メディアライブラリ`,
	} {
		if !strings.Contains(mediaHTML, want) {
			t.Errorf("media HTML missing %q", want)
		}
	}

	// 4. C12: Categories & Tags use Japanese labels consistently
	catHTML := getHTML("/admin/categories")
	for _, want := range []string{"カテゴリーを追加", "スラッグ（省略可）", "空欄なら自動生成"} {
		if !strings.Contains(catHTML, want) {
			t.Errorf("categories HTML missing %q", want)
		}
	}
	tagHTML := getHTML("/admin/tags")
	if !strings.Contains(tagHTML, "タグを追加") {
		t.Errorf("tags HTML missing タグを追加")
	}

	// 5. B05: Create Menu with theme location selector and save Page-ID target + child sub-item
	menusHTML := getHTML("/admin/menus")
	if !strings.Contains(menusHTML, `name="location_select"`) {
		t.Errorf("expected theme location selector on /admin/menus")
	}
	csrf = extractCSRF(t, menusHTML)
	resp, err = client.PostForm(ts.URL+"/admin/menus", url.Values{
		"_csrf_token":     {csrf},
		"name":            {"Main Header"},
		"location_select": {"header"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/menus: err=%v status=%d", err, resp.StatusCode)
	}
	editMenuHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	editMenuHTML := string(editMenuHTMLBytes)
	csrf = extractCSRF(t, editMenuHTML)

	menuSvc := content.NewMenuService(database, siteSvc)
	createdMenu, err := menuSvc.GetByLocation("header")
	if err != nil || createdMenu == nil {
		t.Fatalf("expected created header menu, got err=%v menu=%v", err, createdMenu)
	}

	resp, err = client.PostForm(ts.URL+"/admin/menus/"+createdMenu.ID, url.Values{
		"_csrf_token":        {csrf},
		"name":               {"Main Header"},
		"location_select":    {"header"},
		"item_target_type[]": {"page", "page"},
		"item_target_id[]":   {parentPage.ID, childPage.ID},
		"item_url[]":         {"", ""},
		"item_label[]":       {"FAQ", "Child Q"},
		"item_depth[]":       {"0", "1"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/menus/%s: err=%v status=%d", createdMenu.ID, err, resp.StatusCode)
	}
	resp.Body.Close()

	resolvedMenu, err := menuSvc.GetByLocation("header")
	if err != nil || resolvedMenu == nil || len(resolvedMenu.Items) != 1 {
		t.Fatalf("expected 1 root menu item with nested child, got err=%v items=%#v", err, resolvedMenu)
	}
	root := resolvedMenu.Items[0]
	if root.TargetType != "page" || root.TargetID != parentPage.ID || root.URL != "/faq-parent" {
		t.Fatalf("unexpected resolved root menu item: %+v", root)
	}
	if len(root.Children) != 1 || root.Children[0].TargetID != childPage.ID || root.Children[0].URL != "/faq-parent/child-q" {
		t.Fatalf("unexpected resolved child menu item: %+v", root.Children)
	}

	// 6. Slots dynamic component form renders structured fields metadata + enriched menu locations
	slotsHTML := getHTML("/admin/slots")
	for _, want := range []string{
		`id="slot-params-fields"`,
		`id="slot-json-details"`,
		`Main Header (header)`,
		`"params":[`,
	} {
		if !strings.Contains(slotsHTML, want) {
			t.Errorf("slots HTML missing %q", want)
		}
	}
}
