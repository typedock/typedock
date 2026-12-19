package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestTranslationProgressE2E(t *testing.T) {
	cfg := core.DefaultConfig(".")
	cfg.DataDir = t.TempDir()
	cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "translations.db")
	cfg.PluginsDir = filepath.Join(cfg.DataDir, "plugins")
	cfg.AppBasePath = "/blog"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(cfg.PluginsDir, "translation-progress"), os.DirFS("plugins/translation-progress")); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(cfg.PluginsDir, "fallback-probe")
	if err := os.MkdirAll(probe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(probe, "plugin.json"), []byte(`{"slug":"fallback-probe","name":"Fallback Probe","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(probe, "plugin.js"), []byte(`
ctx.registerComponent("fallback_probe", "Fallback Probe", function (params, rc) {
  return '<p id="fallback-probe">' + [rc.isFallback, rc.fallbackFrom, rc.locale].join(':') + '</p>';
});
ctx.registerRoute("GET", "/check", function () {
  try { ctx.emit(" post.deleted ", {}); } catch (error) { return { status: 403 }; }
  return { status: 200 };
});
`), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	adminID, err := database.SeedInitial(db.SeedOptions{
		AdminEmail: "admin@example.test", AdminPassword: "progress-test-password", SiteLanguage: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	site := content.NewSiteService(database)
	if err := site.SetPublicLocale("ja", "日本語", true); err != nil {
		t.Fatal(err)
	}
	if err := site.Set("plugins.enabled", []string{"translation-progress", "fallback-probe"}, "plugins"); err != nil {
		t.Fatal(err)
	}
	if err := site.Set(content.MissingTranslationModeOption, content.MissingTranslationFallback, "i18n"); err != nil {
		t.Fatal(err)
	}
	if _, err := component.NewSlotService(database).Add("translation_fallback", "fallback_probe", nil, 0, component.SlotConditions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := content.NewPostService(database).Create(content.PostInput{
		Title: "Protected original", Slug: "protected-original", Status: "published",
		Body: makeGatedPostBody("Protected teaser", map[string]any{"passcode": "translation-pass"}, "", "Protected body", false),
	}); err != nil {
		t.Fatal(err)
	}
	handler, jobs, authSvc, err := buildApp(cfg, database, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	session := httptest.NewRecorder()
	sessionReq := httptest.NewRequest(http.MethodGet, "/blog/admin/posts/new", nil)
	sessionReq = sessionReq.WithContext(core.WithBasePath(sessionReq.Context(), "/blog"))
	if _, err := authSvc.CreateSession(session, sessionReq, adminID); err != nil {
		t.Fatal(err)
	}
	token, _, err := authSvc.CreateAPIKey(adminID, "Progress tests", []string{"*"}, "")
	if err != nil {
		t.Fatal(err)
	}

	var cookies []*http.Cookie
	addCookies := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		res := rec.Result()
		cookies = append(cookies, res.Cookies()...)
		if err := res.Body.Close(); err != nil {
			t.Fatal(err)
		}
	}
	addCookies(session)
	send := func(method, path, contentType string, body io.Reader, authenticated bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://example.com/blog"+path, body)
		req.Header.Set("Content-Type", contentType)
		if strings.HasPrefix(path, "/api/") {
			req.Header.Set("Authorization", "Bearer "+token)
		} else if authenticated {
			for _, cookie := range cookies {
				req.AddCookie(cookie)
			}
		}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}

	formPage := send(http.MethodGet, "/admin/posts/new", "", nil, true)
	addCookies(formPage)
	if formPage.Code != http.StatusOK {
		t.Fatalf("post form returned %d", formPage.Code)
	}
	form := url.Values{"_csrf_token": {extractCSRF(t, formPage.Body.String())}, "title": {"Admin draft"}, "status": {"draft"}}
	if res := send(http.MethodPost, "/admin/posts", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), true); res.Code != http.StatusFound {
		t.Fatalf("admin save returned %d", res.Code)
	}

	apiBody := `{"title":"Scheduled from API","slug":"scheduled-from-api","status":"scheduled","scheduled_at":"2000-01-01T00:00:00Z"}`
	res := send(http.MethodPost, "/api/v1/posts", "application/json", strings.NewReader(apiBody), false)
	var created struct{ Data content.Post }
	if res.Code != http.StatusCreated {
		t.Fatalf("REST create returned %d: %s", res.Code, res.Body)
	}
	if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil || created.Data.ID == "" {
		t.Fatalf("invalid REST response: %v", err)
	}

	const dashboard = "/admin/plugins/translation-progress/_frame/"
	if res := send(http.MethodGet, dashboard, "", nil, false); res.Code == http.StatusOK {
		t.Fatal("anonymous visitor reached the dashboard")
	}
	checkDashboard := func(required ...string) string {
		t.Helper()
		out := send(http.MethodGet, dashboard, "", nil, true)
		if out.Code != http.StatusOK || out.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("dashboard returned %d with cache policy %q", out.Code, out.Header().Get("Cache-Control"))
		}
		html := out.Body.String()
		for _, want := range required {
			if !strings.Contains(html, want) {
				t.Errorf("dashboard missing %q: %s", want, html)
			}
		}
		return html
	}
	checkDashboard("admin-draft", "scheduled-from-api", ">Scheduled</td>", created.Data.TranslationGroupID)
	if result, err := jobs.Tick(t.Context(), 1); err != nil || result.PublishedScheduled != 1 {
		t.Fatalf("scheduled publish = %+v, %v", result, err)
	}
	checkDashboard("scheduled-from-api", ">Published</td>")
	if res := send(http.MethodGet, "/plugins/fallback-probe/check", "", nil, false); res.Code != http.StatusForbidden {
		t.Fatalf("plugin could emit a host event: %d", res.Code)
	}

	const fallbackMarker = `id="fallback-probe">true:en:ja`
	for _, theme := range []string{"default", "kinari"} {
		if err := site.Set("theme.active", theme, "theme"); err != nil {
			t.Fatal(err)
		}
		if res := send(http.MethodGet, "/ja/posts/scheduled-from-api", "", nil, false); res.Code != http.StatusOK ||
			!strings.Contains(res.Body.String(), "/themes/"+theme+"/assets/css/style.css") ||
			!strings.Contains(res.Body.String(), fallbackMarker) {
			t.Fatalf("%s fallback returned %d without the plugin slot", theme, res.Code)
		}
		if res := send(http.MethodGet, "/posts/scheduled-from-api", "", nil, false); res.Code != http.StatusOK || strings.Contains(res.Body.String(), "fallback-probe") {
			t.Fatalf("%s ordinary page returned %d or rendered the fallback slot", theme, res.Code)
		}
		if res := send(http.MethodGet, "/ja/posts/protected-original", "", nil, false); res.Code != http.StatusOK ||
			!strings.Contains(res.Body.String(), "Protected teaser") || strings.Contains(res.Body.String(), "Protected body") ||
			strings.Contains(res.Body.String(), "fallback-probe") {
			t.Fatalf("%s gated page returned %d or ran the translation slot before unlock", theme, res.Code)
		}
	}

	res = send(http.MethodDelete, "/api/v1/posts/"+created.Data.ID+"?force=1", "", nil, false)
	if res.Code != http.StatusOK || strings.Contains(checkDashboard("admin-draft"), "scheduled-from-api") {
		t.Fatalf("REST deletion returned %d or left deleted content on the dashboard", res.Code)
	}
}
