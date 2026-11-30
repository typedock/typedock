package plugin

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/mail"
	"github.com/typedock/typedock/internal/db"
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
