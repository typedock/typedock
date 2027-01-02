package plugin

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/mail"
)

func setupRealPluginsTestEnv(t *testing.T) *Manager {
	t.Helper()
	tmp := t.TempDir()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs repoRoot: %v", err)
	}
	cfg, err := core.LoadConfig(repoRoot, filepath.Join(tmp, "storage"))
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
	site := content.NewSiteService(database)
	comps := component.NewRegistry()
	return NewManager(cfg, database, site, nil, nil, nil, nil, comps, nil)
}

func postForm(target string, vals url.Values) *http.Request {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(vals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

func TestAllSixBuiltinJSPlugins(t *testing.T) {
	mgr := setupRealPluginsTestEnv(t)

	slugs := []string{"social", "redirect", "form", "advanced-blocks", "turnstile-captcha", "simple-ai-writing"}
	for _, slug := range slugs {
		if err := mgr.Enable(slug); err != nil {
			t.Fatalf("Enable(%q) failed: %v", slug, err)
		}
	}

	if len(mgr.AdminMenu()) != 6 {
		t.Fatalf("expected 6 admin menu items, got %d: %#v", len(mgr.AdminMenu()), mgr.AdminMenu())
	}

	renderer := component.NewRenderer(mgr.Components, nil, nil)

	// 1. social: save option + render social_share & social_follow
	rec := httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/social/_frame/save", url.Values{
		"github":         {"https://github.com/typedock"},
		"enable_share_x": {"1"},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("social save status: %d", rec.Code)
	}
	shareHTML, err := renderer.Render("social_share", map[string]any{"title": "Go CMS", "url": "/posts/go"}, &component.RenderContext{})
	if err != nil || !strings.Contains(shareHTML, "twitter.com/intent/tweet") {
		t.Fatalf("social_share render failed: %v %s", err, shareHTML)
	}
	absShare, err := renderer.Render("social_share", nil, &component.RenderContext{
		Origin:           "https://example.com",
		BasePath:         "/sub",
		PostsArchiveSlug: "posts",
		Post:             &content.Post{Title: "Hello", Slug: "hello-world", PostType: "post"},
	})
	if err != nil || !strings.Contains(absShare, "https%3A%2F%2Fexample.com%2Fsub%2Fposts%2Fhello-world") {
		t.Fatalf("expected absolute post URL in social_share, got: %v %s", err, absShare)
	}
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/social/_frame/slots/add", url.Values{
		"component": {"social_share"},
		"slot":      {"after_content"},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("social slots/add status: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/social/_frame/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "social_follow") || !strings.Contains(rec.Body.String(), "after_content") {
		t.Fatalf("social admin page missing component headers or active slot pill: %d %s", rec.Code, rec.Body.String())
	}
	followHTML, err := renderer.Render("social_follow", nil, &component.RenderContext{})
	if err != nil || !strings.Contains(followHTML, "https://github.com/typedock") {
		t.Fatalf("social_follow render failed: %v %s", err, followHTML)
	}

	// 2. redirect: create exact + regex rule, verify RedirectMiddleware + hit increment
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/redirect/_frame/create", url.Values{
		"source_path": {"/legacy"},
		"target_url":  {"/posts/modern"},
		"status_code": {"301"},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("redirect create exact: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/redirect/_frame/create", url.Values{
		"source_path": {"^/blog/(.*)$"},
		"target_url":  {"/posts/$1"},
		"status_code": {"302"},
		"is_regex":    {"1"},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("redirect create regex: %d", rec.Code)
	}

	mw := mgr.RedirectMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec = httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/legacy", nil))
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/posts/modern" {
		t.Fatalf("exact redirect failed: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/blog/hello-world", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/posts/hello-world" {
		t.Fatalf("regex redirect failed: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// 3. form: render component, reject honeypot, accept valid JSON submission, verify in admin inbox
	formHTML, err := renderer.Render("form", map[string]any{"slug": "contact"}, &component.RenderContext{BasePath: "/sub"})
	if err != nil || !strings.Contains(formHTML, "/sub/plugins/form/submit") || !strings.Contains(formHTML, "_hp_website") {
		t.Fatalf("form component render failed: %v %s", err, formHTML)
	}
	// Honeypot spam rejected
	spamReq := postForm("/plugins/form/submit", url.Values{
		"form_slug":   {"contact"},
		"_hp_website": {"http://spam.example"},
		"name":        {"Bot"},
	})
	rec = httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, spamReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for honeypot spam, got %d", rec.Code)
	}
	// Valid submission stored (turnstile secret_key not yet set -> skipped)
	validReq := postForm("/plugins/form/submit", url.Values{
		"form_slug": {"contact"},
		"name":      {"Alice"},
		"email":     {"alice@example.com"},
		"message":   {"Hello TypeDock!"},
	})
	validReq.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, validReq)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("valid form submit failed: %d %s", rec.Code, rec.Body.String())
	}
	// Check admin inbox shows Alice
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/form/_frame/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Alice") {
		t.Fatalf("form admin inbox missing submission: %d %s", rec.Code, rec.Body.String())
	}

	// 4. advanced-blocks: speech_bubble, callout, cta_button
	sbHTML, err := renderer.Render("speech_bubble", map[string]any{"speaker": "Taro", "text": "Hi there!"}, &component.RenderContext{})
	if err != nil || !strings.Contains(sbHTML, "td-speech-bubble") || !strings.Contains(sbHTML, "Taro") {
		t.Fatalf("speech_bubble failed: %v %s", err, sbHTML)
	}
	coHTML, err := renderer.Render("callout", map[string]any{"variant": "tip", "title": "Pro Tip", "body": "Use Go."}, &component.RenderContext{})
	if err != nil || !strings.Contains(coHTML, "td-callout-tip") || !strings.Contains(coHTML, "Pro Tip") {
		t.Fatalf("callout failed: %v %s", err, coHTML)
	}
	ctaHTML, err := renderer.Render("cta_button", map[string]any{"label": "Download", "href": "javascript:alert(1)"}, &component.RenderContext{})
	if err != nil || strings.Contains(ctaHTML, "javascript:") || !strings.Contains(ctaHTML, `href="#"`) {
		t.Fatalf("cta_button XSS sanitization failed: %v %s", err, ctaHTML)
	}

	// 5. turnstile-captcha: provides captcha + saves site_key + renders widget
	man := mgr.ManifestBySlug("turnstile-captcha")
	if man == nil || len(man.Provides) != 1 || man.Provides[0] != "captcha" {
		t.Fatalf("turnstile manifest provides mismatch: %#v", man)
	}
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/turnstile-captcha/_frame/save", url.Values{
		"site_key":   {"0x4AAA_TEST_KEY"},
		"secret_key": {"0x4AAA_SECRET"},
		"theme":      {"dark"},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("turnstile save status: %d", rec.Code)
	}
	tsHTML, err := renderer.Render("turnstile_widget", nil, &component.RenderContext{})
	if err != nil || !strings.Contains(tsHTML, "0x4AAA_TEST_KEY") || !strings.Contains(tsHTML, `data-theme="dark"`) {
		t.Fatalf("turnstile_widget render failed: %v %s", err, tsHTML)
	}

	// 6. simple-ai-writing: admin page & settings save
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/simple-ai-writing/_frame/save", url.Values{
		"endpoint": {"https://api.openai.com/v1/chat/completions"},
		"model":    {"gpt-4o-mini"},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("ai writing save status: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/simple-ai-writing/_frame/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Draft / Rewrite Assistant") {
		t.Fatalf("ai writing admin page failed: %d", rec.Code)
	}
}

func TestFormTurnstileCapabilityIntegration(t *testing.T) {
	mgr := setupRealPluginsTestEnv(t)
	renderer := component.NewRenderer(mgr.Components, nil, nil)

	if err := mgr.Enable("form"); err != nil {
		t.Fatalf("Enable form: %v", err)
	}
	if err := mgr.Enable("turnstile-captcha"); err != nil {
		t.Fatalf("Enable turnstile-captcha: %v", err)
	}
	if !mgr.HasCapability("captcha") {
		t.Fatal("expected captcha capability to be registered")
	}

	// Configure Turnstile keys
	rec := httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/turnstile-captcha/_frame/save", url.Values{
		"site_key":   {"0x4AAA_CAP_TEST"},
		"secret_key": {"0x4AAA_CAP_SECRET"},
		"theme":      {"light"},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("turnstile save status: %d", rec.Code)
	}

	// 1. Form component automatically embeds Turnstile widget
	formHTML, err := renderer.Render("form", map[string]any{"slug": "contact"}, &component.RenderContext{})
	if err != nil {
		t.Fatalf("render form: %v", err)
	}
	if !strings.Contains(formHTML, `class="cf-turnstile"`) || !strings.Contains(formHTML, "0x4AAA_CAP_TEST") {
		t.Fatalf("expected Turnstile widget embedded in form HTML, got: %s", formHTML)
	}

	// 2. Form submission without captcha token is rejected with 403
	missingTokReq := postForm("/plugins/form/submit", url.Values{
		"form_slug": {"contact"},
		"name":      {"Bob"},
		"email":     {"bob@example.com"},
		"message":   {"No token"},
	})
	missingTokReq.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, missingTokReq)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "captcha") {
		t.Fatalf("expected 403 captcha rejection, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Disable turnstile-captcha -> capability removed, widget disappears, submission succeeds
	if err := mgr.Disable("turnstile-captcha"); err != nil {
		t.Fatalf("Disable turnstile-captcha: %v", err)
	}
	if mgr.HasCapability("captcha") {
		t.Fatal("expected captcha capability removed after disable")
	}
	formHTML2, err := renderer.Render("form", map[string]any{"slug": "contact"}, &component.RenderContext{})
	if err != nil {
		t.Fatalf("render form after disable: %v", err)
	}
	if strings.Contains(formHTML2, "cf-turnstile") {
		t.Fatalf("expected no Turnstile widget after disable, got: %s", formHTML2)
	}
	okReq := postForm("/plugins/form/submit", url.Values{
		"form_slug": {"contact"},
		"name":      {"Bob"},
		"email":     {"bob@example.com"},
		"message":   {"Works without captcha"},
	})
	okReq.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, okReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 after disabling captcha, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestFormBlockMailRedirectAndCSV(t *testing.T) {
	mgr := setupRealPluginsTestEnv(t)
	mailSvc := mail.NewService(mgr.Site, "test-mail-key")
	if err := mailSvc.SaveSettings(mail.Settings{
		Driver:      mail.DriverSMTP,
		FromEmail:   "noreply@example.com",
		FromName:    "TypeDock Test",
		NotifyEmail: "owner@example.com",
		SMTPHost:    "smtp.example.com",
		SMTPPort:    587,
	}, "secret", false); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	var sent []mail.Message
	mailSvc.SendFunc = func(_ mail.Settings, msg mail.Message) error {
		sent = append(sent, msg)
		return nil
	}
	mgr.Mail = mailSvc

	if err := mgr.Enable("form"); err != nil {
		t.Fatalf("Enable form: %v", err)
	}

	// Update contact form with Thanks page redirect + custom notify email
	rec := httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/form/_frame/forms/update", url.Values{
		"name":            {"contact"},
		"title":           {"Contact Us"},
		"success_message": {"Received!"},
		"redirect_url":    {"/thanks"},
		"notify_email":    {"support@example.com"},
		"fields_json":     {`[{"name":"name","label":"お名前","type":"text","required":true},{"name":"email","label":"メール","type":"email","required":true},{"name":"message","label":"本文","type":"textarea","required":true}]`},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("form update status: %d", rec.Code)
	}

	// 1. JSON (AJAX) submission -> sends email + returns redirect_url with basePath
	ajaxReq := postForm("/plugins/form/submit", url.Values{
		"form_name": {"contact"},
		"name":      {"山田太郎"},
		"email":     {"taro@example.org"},
		"message":   {"こんにちは、\"問い合わせ\"です。"},
	})
	ajaxReq = ajaxReq.WithContext(core.WithBasePath(ajaxReq.Context(), "/sub"))
	ajaxReq.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, ajaxReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for AJAX submit, got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"/sub/thanks"`) || !strings.Contains(rec.Body.String(), `"mail_status":"sent"`) {
		t.Fatalf("unexpected AJAX submit JSON: %s", rec.Body.String())
	}
	if len(sent) != 1 || sent[0].To[0] != "support@example.com" || sent[0].ReplyTo != "taro@example.org" || !strings.Contains(sent[0].Body, "お名前: 山田太郎") {
		t.Fatalf("unexpected sent mail: %+v", sent)
	}

	// 2. Classic non-JS submission -> 303 redirect to /sub/thanks
	classicReq := postForm("/plugins/form/submit", url.Values{
		"form_name": {"contact"},
		"name":      {"Hanako"},
		"email":     {"hanako@example.org"},
		"message":   {"Classic submit"},
	})
	classicReq = classicReq.WithContext(core.WithBasePath(classicReq.Context(), "/sub"))
	rec = httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, classicReq)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/sub/thanks" {
		t.Fatalf("expected 303 -> /sub/thanks, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// 3. Formatted admin inbox shows human-readable labels & mail Sent badge
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/form/_frame/?form=contact", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `<dl class="sub-dl">`) || !strings.Contains(body, "お名前") || !strings.Contains(body, "Sent") {
		t.Fatalf("unexpected formatted inbox HTML: %d %s", rec.Code, body)
	}

	// 4. Per-form CSV download includes UTF-8 BOM, headers, and escaped Japanese content
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/form/_frame/submissions/export.csv?name=contact", nil))
	csvBody := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/csv") ||
		!strings.Contains(rec.Header().Get("Content-Disposition"), "form-contact-submissions.csv") ||
		!strings.HasPrefix(csvBody, "\uFEFF") ||
		!strings.Contains(csvBody, "お名前,メール,本文") ||
		!strings.Contains(csvBody, "山田太郎") {
		t.Fatalf("unexpected CSV export: code=%d ct=%q cd=%q body=%q",
			rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Content-Disposition"), csvBody)
	}
}

func TestLegacyFormAndRedirectDataMigratesToKVOnUpgrade(t *testing.T) {
	tmp := t.TempDir()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs repoRoot: %v", err)
	}
	cfg, err := core.LoadConfig(repoRoot, filepath.Join(tmp, "storage"))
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

	// Create legacy plugin SQL tables before running Migrate()
	for _, ddl := range []string{
		`CREATE TABLE plugin_redirect_rules (id TEXT PRIMARY KEY, source_path TEXT NOT NULL, target_url TEXT NOT NULL, status_code INTEGER NOT NULL DEFAULT 301, is_regex INTEGER NOT NULL DEFAULT 0, hits INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL)`,
		`CREATE TABLE plugin_form_forms (id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, title TEXT NOT NULL, fields_json TEXT NOT NULL, success_message TEXT NOT NULL, redirect_url TEXT NOT NULL DEFAULT '', notify_email TEXT NOT NULL DEFAULT '', webhook_url TEXT NOT NULL DEFAULT '', webhook_mode TEXT NOT NULL DEFAULT 'sync', created_at TEXT NOT NULL)`,
		`CREATE TABLE plugin_form_submissions (id TEXT PRIMARY KEY, form_slug TEXT NOT NULL, payload_json TEXT NOT NULL, ip TEXT NOT NULL, mail_status TEXT NOT NULL DEFAULT '', webhook_status TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
	} {
		if _, err := database.Exec(ddl); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}
	}
	_, err = database.Exec(`INSERT INTO plugin_redirect_rules (id, source_path, target_url, status_code, is_regex, hits, created_at) VALUES ('legacy-r1', '/old-promo', '/new-promo', 301, 0, 5, '2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.Exec(`INSERT INTO plugin_form_forms (id, slug, title, fields_json, success_message, redirect_url, notify_email, webhook_url, webhook_mode, created_at) VALUES ('legacy-f1', 'sales', 'Sales Inquiry', '[{"name":"company","label":"Company","type":"text","required":true}]', 'Thanks Sales!', '', '', '', 'sync', '2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.Exec(`INSERT INTO plugin_form_submissions (id, form_slug, payload_json, ip, mail_status, webhook_status, created_at) VALUES ('legacy-s1', 'sales', '{"company":"Acme Corp"}', '203.0.113.5', 'sent', 'skipped', '2026-01-02T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}

	// Run core migrations -> copies legacy plugin tables into plugin_kv once
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	site := content.NewSiteService(database)
	comps := component.NewRegistry()
	mgr := NewManager(cfg, database, site, nil, nil, nil, nil, comps, nil)

	if err := mgr.Enable("redirect"); err != nil {
		t.Fatalf("Enable redirect: %v", err)
	}
	if err := mgr.Enable("form"); err != nil {
		t.Fatalf("Enable form: %v", err)
	}

	// 1. Migrated redirect rule works and increments hits from 5 -> 6
	mw := mgr.RedirectMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/old-promo", nil))
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/new-promo" {
		t.Fatalf("migrated redirect failed: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/redirect/_frame/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/old-promo") || !strings.Contains(rec.Body.String(), "<td>6</td>") {
		t.Fatalf("expected migrated redirect rule with hit count 6 in admin UI: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Migrated form definition & submission appear in admin UI
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/form/_frame/?form=sales", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Sales Inquiry") || !strings.Contains(rec.Body.String(), "Acme Corp") {
		t.Fatalf("expected migrated form and submission in admin UI: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRedirectPluginCSVImportAndExport(t *testing.T) {
	mgr := setupRealPluginsTestEnv(t)
	if err := mgr.Enable("redirect"); err != nil {
		t.Fatalf("Enable redirect: %v", err)
	}

	// 1. Multipart CSV file upload with UTF-8 BOM, header, valid + invalid/unsafe rows
	csvContent := "\uFEFFsource_path,target_url,status_code,is_regex\r\n" +
		"# comment line\r\n" +
		"/promo-2025,/campaigns/2026,301,0\r\n" +
		"old-no-slash,https://example.com/target,302,false\r\n" +
		"^/news/([0-9]+)$,/articles/$1,307,1\r\n" +
		"/evil-js,javascript:alert(1),301,0\r\n" +
		"/evil-proto,//evil.example/phish,301,0\r\n" +
		"[unclosed-regex,/broken,301,1\r\n"

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("csv_file", "redirects.csv")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte(csvContent))
	_ = mw.WriteField("duplicate_mode", "skip")
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/admin/plugins/redirect/_frame/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("import status = %d, want 302: %s", rec.Code, rec.Body.String())
	}
	loc, _ := url.QueryUnescape(rec.Header().Get("Location"))
	if !strings.Contains(loc, "3 added, 0 updated, 3 skipped") {
		t.Fatalf("unexpected import summary redirect: %q", loc)
	}

	// 2. Verify imported rules work via RedirectMiddleware (and unsafe ones were not stored)
	handler := mgr.RedirectMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, tc := range []struct {
		path   string
		status int
		target string
	}{
		{"/promo-2025", http.StatusMovedPermanently, "/campaigns/2026"},
		{"/old-no-slash", http.StatusFound, "https://example.com/target"},
		{"/news/42", http.StatusTemporaryRedirect, "/articles/42"},
		{"/evil-js", http.StatusOK, ""},
		{"/evil-proto", http.StatusOK, ""},
	} {
		r := httptest.NewRecorder()
		handler.ServeHTTP(r, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if r.Code != tc.status || r.Header().Get("Location") != tc.target {
			t.Errorf("GET %s => %d %q, want %d %q", tc.path, r.Code, r.Header().Get("Location"), tc.status, tc.target)
		}
	}

	// 3. Re-import via csv_text with duplicate_mode=overwrite updates existing rule while keeping hits
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/redirect/_frame/import", url.Values{
		"csv_text":       {"/promo-2025,/campaigns/2027,308,0\n/brand-new,/dest,301,0"},
		"duplicate_mode": {"overwrite"},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("overwrite import status = %d", rec.Code)
	}
	loc2, _ := url.QueryUnescape(rec.Header().Get("Location"))
	if !strings.Contains(loc2, "1 added, 1 updated, 0 skipped") {
		t.Fatalf("unexpected overwrite summary: %q", loc2)
	}
	rCheck := httptest.NewRecorder()
	handler.ServeHTTP(rCheck, httptest.NewRequest(http.MethodGet, "/promo-2025", nil))
	if rCheck.Code != http.StatusPermanentRedirect || rCheck.Header().Get("Location") != "/campaigns/2027" {
		t.Fatalf("expected overwritten 308 -> /campaigns/2027, got %d %q", rCheck.Code, rCheck.Header().Get("Location"))
	}

	// 4. Verify CSV export returns UTF-8 BOM CSV with updated rules
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/redirect/_frame/export.csv", nil))
	exportBody := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.HasPrefix(exportBody, "\uFEFFsource_path,target_url,status_code,is_regex") || !strings.Contains(exportBody, "/promo-2025,/campaigns/2027,308,0") {
		t.Fatalf("unexpected export.csv: code=%d body=%q", rec.Code, exportBody)
	}
}

func TestRedirectPluginPreservesMoreThan500LegacyRules(t *testing.T) {
	mgr := setupRealPluginsTestEnv(t)
	if err := mgr.Enable("redirect"); err != nil {
		t.Fatalf("Enable redirect: %v", err)
	}

	// Seed 501 existing rules directly into plugin_kv (simulating legacy migration with >500 rules).
	kv := NewPluginKV(mgr.DB, "redirect")
	for i := 1; i <= 501; i++ {
		id := fmt.Sprintf("legacy-%04d", i)
		payload := fmt.Sprintf(
			`{"id":%q,"source_path":"/legacy-%04d","target_url":"/dest-%04d","status_code":301,"is_regex":false,"hits":0,"created_at":"2026-01-01T00:00:00Z"}`,
			id, i, i,
		)
		if err := kv.Set(context.Background(), "rule:"+id, payload); err != nil {
			t.Fatalf("seed rule %d: %v", i, err)
		}
	}

	handler := mgr.RedirectMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	for _, num := range []int{500, 501} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/legacy-%04d", num), nil))
		wantTarget := fmt.Sprintf("/dest-%04d", num)
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != wantTarget {
			t.Fatalf("rule %d: got status=%d loc=%q, want 301 %q", num, rec.Code, rec.Header().Get("Location"), wantTarget)
		}
	}

	// CSV export must include all 501 rules (1 header + 501 data rows).
	rec := httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/redirect/_frame/export.csv", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("export.csv status=%d body=%q", rec.Code, rec.Body.String())
	}
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\r\n")
	if len(lines) != 502 {
		t.Fatalf("export.csv lines = %d, want 502 (header + 501 rules)", len(lines))
	}

	// Creating a brand new rule beyond MAX_RULES is still blocked.
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/redirect/_frame/create", url.Values{
		"source_path": {"/extra-502"},
		"target_url":  {"/dest-502"},
		"status_code": {"301"},
	}))
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "limit") {
		t.Fatalf("expected create beyond 500 rules to be rejected with limit message, got %d %q", rec.Code, rec.Header().Get("Location"))
	}
}
