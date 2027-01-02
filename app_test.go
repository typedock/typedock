package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

var csrfInputRe = regexp.MustCompile(`name="_csrf_token" value="([^"]+)"`)

func extractCSRF(t *testing.T, body string) string {
	t.Helper()
	m := csrfInputRe.FindStringSubmatch(body)
	if len(m) < 2 {
		t.Fatalf("CSRF token not found in HTML:\n%s", body[:min(len(body), 500)])
	}
	return m[1]
}

func TestInstallPublishAndThemeSwitchE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()

	// Build an isolated themes directory containing the real bundled default theme
	// plus a minimal custom theme fixture so we exercise a genuine theme transition.
	themesDir := filepath.Join(tmp, "themes")
	if err := os.MkdirAll(themesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(wd, "themes", "default"), filepath.Join(themesDir, "default")); err != nil {
		t.Fatal(err)
	}
	customDir := filepath.Join(themesDir, "test-custom")
	if err := os.MkdirAll(filepath.Join(customDir, "assets", "css"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "theme.json"), []byte(`{
		"name": "Test Custom",
		"version": "1.0.0",
		"description": "Minimal E2E theme switch fixture",
		"settings": {
			"colors": {
				"label": "Colors",
				"fields": {
					"accent": { "type": "color", "label": "Accent", "default": "#225588" }
				}
			}
		}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "assets", "css", "style.css"), []byte("body { background: #fff; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.ThemesDir = themesDir
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	cfg.AppBasePath = "/sub"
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

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}

	ts := httptest.NewServer(handler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	base := ts.URL + "/sub"

	// 1. Fresh install via /sub/admin/install
	resp, err := client.Get(base + "/admin/install")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/install: status=%v err=%v", resp.StatusCode, err)
	}
	rawBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(rawBody))

	resp, err = client.PostForm(base+"/admin/install", url.Values{
		"_csrf_token":      {csrf},
		"site_name":        {"TypeDock Site"},
		"site_description": {"Single binary CMS"},
		"theme":            {"test-custom"},
		"admin_name":       {"Alice"},
		"admin_email":      {"alice@example.com"},
		"admin_password":   {"supersecret123"},
		"with_demo":        {"1"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/install: status=%v err=%v", resp.StatusCode, err)
	}
	dashBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(dashBody), "Dashboard") {
		t.Fatalf("expected redirect to dashboard, got:\n%s", string(dashBody)[:min(len(dashBody), 400)])
	}

	// 2. Public home (test-custom theme + demo post)
	resp, err = client.Get(base + "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /: status=%v err=%v", resp.StatusCode, err)
	}
	homeHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(homeHTML), "Welcome to TypeDock") ||
		!strings.Contains(string(homeHTML), "--td-colors-accent: #225588;") ||
		!strings.Contains(string(homeHTML), "/sub/themes/test-custom/assets/css/style.css?v=") {
		t.Fatalf("home HTML missing demo post, custom theme CSS vars, or custom stylesheet")
	}

	// 3. Single post + Markdown export
	resp, err = client.Get(base + "/posts/welcome-to-typedock")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET single post: status=%v err=%v", resp.StatusCode, err)
	}
	resp.Body.Close()

	resp, err = client.Get(base + "/posts/welcome-to-typedock.md")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET post .md: status=%v err=%v", resp.StatusCode, err)
	}
	mdBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(mdBytes), "# Welcome to TypeDock") || !strings.Contains(resp.Header.Get("Content-Type"), "text/markdown") {
		t.Fatalf("unexpected markdown response: ct=%q body=%s", resp.Header.Get("Content-Type"), string(mdBytes))
	}

	// 4. Category, Tag, Author, Search, Static Page, Theme CSS, Admin Bundle JS
	for _, route := range []string{
		"/category/news",
		"/tag/go",
		"/author/admin",
		"/search?q=TypeDock",
		"/about",
		"/themes/test-custom/assets/css/style.css",
		"/admin/dist/editor.bundle.js",
		"/admin/assets/css/admin.css",
	} {
		r, err := client.Get(base + route)
		if err != nil || r.StatusCode != 200 {
			t.Errorf("GET %s: status=%d err=%v", route, r.StatusCode, err)
		}
		if r != nil {
			r.Body.Close()
		}
	}

	// 5. Create a new post via admin form
	resp, _ = client.Get(base + "/admin/posts/new")
	newPostHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf = extractCSRF(t, string(newPostHTML))
	if !strings.Contains(string(newPostHTML), "/sub/admin/dist/editor.bundle.js?v=") || !strings.Contains(string(newPostHTML), "/sub/admin/assets/css/admin.css?v=") {
		t.Errorf("expected versioned admin assets in new post page")
	}

	tiptapDoc := `{"type":"doc","content":[{"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"Go CMS"}]},{"type":"paragraph","content":[{"type":"text","text":"Written via Tiptap 3!"}]}]}`
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"post"},
		"status":      {"published"},
		"title":       {"Hello From Go"},
		"slug":        {"hello-from-go"},
		"body":        {tiptapDoc},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/posts: status=%v err=%v", resp.StatusCode, err)
	}
	resp.Body.Close()

	// Verify created post renders publicly
	resp, _ = client.Get(base + "/posts/hello-from-go")
	postHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(postHTML), `<h2 id="go-cms">Go CMS</h2>`) {
		t.Fatalf("new post public render failed: status=%d", resp.StatusCode)
	}

	// 6. Media upload & delete API
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("_csrf_token", csrf)
	fw, _ := mw.CreateFormFile("file", "pixel.png")
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{0, 128, 255, 255})
	_ = png.Encode(fw, img)
	mw.Close()

	reqUp, _ := http.NewRequest(http.MethodPost, base+"/admin/api/media/upload", &mpBuf)
	reqUp.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err = client.Do(reqUp)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/api/media/upload: status=%v err=%v", resp.StatusCode, err)
	}
	var upResp struct {
		OK    bool `json:"ok"`
		Media struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"media"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&upResp)
	resp.Body.Close()
	if !upResp.OK || upResp.Media.ID == "" {
		t.Fatalf("upload API failed: %+v", upResp)
	}

	// Delete uploaded test image via admin to verify delete & clean up disk
	resp, err = client.PostForm(base+"/admin/media/"+upResp.Media.ID+"/delete", url.Values{"_csrf_token": {csrf}})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/media/{id}/delete: status=%v err=%v", resp.StatusCode, err)
	}
	resp.Body.Close()

	// 7. Switch theme to default via admin
	resp, err = client.PostForm(base+"/admin/themes/default/activate", url.Values{"_csrf_token": {csrf}})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("activate default theme failed: status=%v err=%v", resp.StatusCode, err)
	}
	resp.Body.Close()

	resp, _ = client.Get(base + "/")
	defaultHome, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(defaultHome), "/sub/themes/default/assets/css/style.css?v=") {
		t.Errorf("expected default theme CSS after activation")
	}
	if strings.Contains(string(defaultHome), "/sub/themes/test-custom/assets/css/style.css") {
		t.Errorf("previous test-custom theme CSS still rendered after switching to default")
	}
	if !strings.Contains(string(defaultHome), "<title>TypeDock Site</title>") {
		t.Errorf("expected default theme home <title> to be site name without Posts prefix, got:\n%s", string(defaultHome)[:min(len(defaultHome), 800)])
	}
	if !strings.Contains(string(defaultHome), `property="og:title" content="TypeDock Site"`) {
		t.Errorf("expected home og:title to be site name without Posts prefix")
	}

	// Posts archive still keeps archive label in <title>
	postsResp, err := client.Get(base + "/posts")
	if err != nil || postsResp.StatusCode != 200 {
		t.Fatalf("GET /posts: status=%v err=%v", postsResp.StatusCode, err)
	}
	postsArchiveHTML, err := io.ReadAll(postsResp.Body)
	if closeErr := postsResp.Body.Close(); closeErr != nil {
		t.Fatalf("close /posts body: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("read /posts body: %v", err)
	}
	if !strings.Contains(string(postsArchiveHTML), "<title>Posts - TypeDock Site</title>") {
		t.Errorf("expected /posts archive <title> to include Posts label")
	}

	// llms.txt auto-generated & custom override via SEO settings
	llmsResp, err := client.Get(base + "/llms.txt")
	if err != nil || llmsResp.StatusCode != 200 {
		t.Fatalf("GET /llms.txt: status=%v err=%v", llmsResp.StatusCode, err)
	}
	llmsBody, err := io.ReadAll(llmsResp.Body)
	if closeErr := llmsResp.Body.Close(); closeErr != nil {
		t.Fatalf("close /llms.txt body: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("read /llms.txt body: %v", err)
	}
	if !strings.Contains(string(llmsBody), "# TypeDock Site") || !strings.Contains(string(llmsBody), "/sub/posts/hello-from-go.md") {
		t.Errorf("unexpected auto-generated /llms.txt:\n%s", string(llmsBody))
	}

	seoPageResp, err := client.Get(base + "/admin/settings/seo")
	if err != nil || seoPageResp.StatusCode != 200 {
		t.Fatalf("GET /admin/settings/seo: status=%v err=%v", seoPageResp.StatusCode, err)
	}
	seoPageHTML, err := io.ReadAll(seoPageResp.Body)
	if closeErr := seoPageResp.Body.Close(); closeErr != nil {
		t.Fatalf("close /admin/settings/seo body: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("read /admin/settings/seo body: %v", err)
	}
	if !strings.Contains(string(seoPageHTML), "/sub/llms.txt") {
		t.Errorf("expected /llms.txt link on SEO settings page")
	}
	seoCSRF := extractCSRF(t, string(seoPageHTML))
	seoSaveResp, err := client.PostForm(base+"/admin/settings/seo", url.Values{
		"_csrf_token":    {seoCSRF},
		"default_robots": {"index, follow"},
		"llms_txt":       {"# Custom E2E LLMs"},
	})
	if err != nil || seoSaveResp.StatusCode != 200 {
		t.Fatalf("POST /admin/settings/seo: status=%v err=%v", seoSaveResp.StatusCode, err)
	}
	if closeErr := seoSaveResp.Body.Close(); closeErr != nil {
		t.Fatalf("close SEO save body: %v", closeErr)
	}
	llmsCustomResp, err := client.Get(base + "/llms.txt")
	if err != nil || llmsCustomResp.StatusCode != 200 {
		t.Fatalf("GET custom /llms.txt: status=%v err=%v", llmsCustomResp.StatusCode, err)
	}
	llmsCustomBody, err := io.ReadAll(llmsCustomResp.Body)
	if closeErr := llmsCustomResp.Body.Close(); closeErr != nil {
		t.Fatalf("close custom /llms.txt body: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("read custom /llms.txt body: %v", err)
	}
	if string(llmsCustomBody) != "# Custom E2E LLMs\n" {
		t.Errorf("expected custom /llms.txt override, got %q", string(llmsCustomBody))
	}

	// 8. oEmbed API (YouTube)
	resp, err = client.Get(base + "/admin/api/oembed?url=" + url.QueryEscape("https://www.youtube.com/watch?v=dQw4w9WgXcQ"))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("oembed failed: %v", err)
	}
	oembedBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(oembedBytes), "youtube-nocookie.com/embed/dQw4w9WgXcQ") {
		t.Errorf("unexpected oembed output: %s", string(oembedBytes))
	}
}
