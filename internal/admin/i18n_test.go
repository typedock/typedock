package admin

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestDetectLocaleFromAcceptLanguage(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"", "en"},
		{"en-US,en;q=0.9", "en"},
		{"ja-JP,ja;q=0.9,en-US;q=0.8,en;q=0.7", "ja"},
		{"fr-FR,fr;q=0.9,de;q=0.8", "en"},
		{"fr-FR,fr;q=0.9,ja;q=0.5", "ja"},
		{"en;q=0.7,ja;q=0.9", "ja"},
		{"ja;q=0,en;q=0.5", "en"},
		{"*", "en"},
	}

	for _, tc := range cases {
		if got := detectLocaleFromAcceptLanguage(tc.header, (&adminCatalog{}).languages()); got != tc.want {
			t.Errorf("detectLocaleFromAcceptLanguage(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
}

func TestResolveAdminLocalePrecedence(t *testing.T) {
	supported := (&adminCatalog{}).languages()
	req := httptest.NewRequest(http.MethodGet, "/admin/install", nil)
	req.Header.Set("Accept-Language", "ja-JP,ja;q=0.9")
	if got := resolveAdminLocale(req, "en", supported); got != "en" {
		t.Fatalf("expected inherited site default, got %q", got)
	}
	req.AddCookie(&http.Cookie{Name: "td_admin_locale", Value: "ja"})
	if got := resolveAdminLocale(req, "en", supported); got != "ja" {
		t.Fatalf("expected guest cookie preference, got %q", got)
	}
	user := &auth.User{AdminLocale: "en"}
	req = req.WithContext(auth.WithUser(req.Context(), user))
	if got := resolveAdminLocale(req, "ja", supported); got != "en" {
		t.Fatalf("expected saved account preference, got %q", got)
	}
	user.AdminLocale = ""
	if got := resolveAdminLocale(req, "en", supported); got != "en" {
		t.Fatalf("expected authenticated user to inherit the site default, got %q", got)
	}
	user.AdminLocale = "auto"
	if got := resolveAdminLocale(req, "en", supported); got != "ja" {
		t.Fatalf("expected browser language for explicit auto, got %q", got)
	}
	req.URL.RawQuery = "lang=en"
	if got := resolveAdminLocale(req, "ja", supported); got != "en" {
		t.Fatalf("expected request-only override, got %q", got)
	}
}

func TestInstallTranslationsComplete(t *testing.T) {
	for _, code := range []string{"en", "ja"} {
		dict := bundledAdmin[code]
		if len(dict) == 0 {
			t.Fatalf("missing bundled dictionary %q", code)
		}
		for key := range bundledAdmin["en"] {
			if _, exists := dict[key]; !exists {
				t.Errorf("locale %q missing translation key %q", code, key)
			}
		}
	}
}

func TestImportAndSaveAccountLocale(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	cfg.SessionSecret = "admin-locale-test-secret"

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
	if _, err := database.SeedInitial(db.SeedOptions{SiteLanguage: "en"}); err != nil {
		t.Fatal(err)
	}

	svc := auth.NewService(database, cfg.SessionSecret)
	manager, err := svc.CreateUser("admin@example.test", "Admin", "password123", "admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	editor, err := svc.CreateUser("editor@example.test", "Editor", "password123", "editor", "editor")
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(Handler{
		Config: cfg, DB: database, Auth: svc,
		Site: content.NewSiteService(database), Posts: content.NewPostService(database),
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	router := core.BasePathMiddleware("/blog")(mux)

	session := func(userID string) []*http.Cookie {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/blog/admin/settings/general", nil)
		req = req.WithContext(core.WithBasePath(req.Context(), "/blog"))
		rec := httptest.NewRecorder()
		if _, err := svc.CreateSession(rec, req, userID); err != nil {
			t.Fatal(err)
		}
		return rec.Result().Cookies()
	}
	send := func(req *http.Request, cookies []*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	cookies := session(manager.ID)
	settingsPath := "/blog/admin/settings/general"
	res := send(httptest.NewRequest(http.MethodGet, settingsPath, nil), cookies)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `action="/blog/admin/settings/translations"`) {
		t.Fatalf("general settings status = %d, missing translation form", res.Code)
	}
	cookies = append(cookies, res.Result().Cookies()...)
	var csrf string
	for _, cookie := range cookies {
		if cookie.Name == auth.CSRFCookieName {
			csrf = cookie.Value
		}
	}
	if csrf == "" {
		t.Fatal("general settings did not issue a CSRF token")
	}

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for key, value := range map[string]string{"_csrf_token": csrf, "locale": "fr"} {
		if err := form.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := form.CreateFormFile("dictionary", "fr.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, `{"_meta.label":"Français","nav.dashboard":"Tableau de bord"}`); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/blog/admin/settings/translations", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	if res := send(req, cookies); res.Code != http.StatusFound {
		t.Fatalf("import status = %d: %s", res.Code, res.Body.String())
	}

	values := url.Values{"_csrf_token": {csrf}, "locale": {"fr"}, "redirect": {settingsPath + "?lang=en"}}
	req = httptest.NewRequest(http.MethodPost, "/blog/admin/locale", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res := send(req, cookies); res.Code != http.StatusFound || res.Header().Get("Location") != settingsPath {
		t.Fatalf("language save status = %d, location = %q", res.Code, res.Header().Get("Location"))
	}

	res = send(httptest.NewRequest(http.MethodGet, settingsPath, nil), session(manager.ID))
	html := res.Body.String()
	if res.Code != http.StatusOK || !strings.Contains(html, `<html lang="fr"`) ||
		!strings.Contains(html, "Tableau de bord") || !strings.Contains(html, `value="fr" selected>Français`) {
		t.Fatalf("new session did not use the persisted account translation: status = %d", res.Code)
	}
	if h.Site.Info().Language != "en" {
		t.Fatalf("admin translation changed the default public language to %q", h.Site.Info().Language)
	}
	_, langList, found := strings.Cut(html, `class="lang-list"`)
	if !found {
		t.Fatal("public languages list is missing")
	}
	langList, _, _ = strings.Cut(langList, `class="settings-subsection"`)
	if strings.Contains(langList, `<code>fr</code>`) {
		t.Fatalf("admin translation leaked into configured public languages list: %s", langList)
	}
	savedEditor, err := svc.GetUserByID(editor.ID)
	if err != nil || savedEditor.AdminLocale != "" {
		t.Fatalf("other account locale changed: user=%v, err=%v", savedEditor != nil, err)
	}
}

func TestGeneralSettingsLanguageUI(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	cfg.SessionSecret = "settings-language-ui-secret"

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
	if _, err := database.SeedInitial(db.SeedOptions{SiteLanguage: "en"}); err != nil {
		t.Fatal(err)
	}

	svc := auth.NewService(database, cfg.SessionSecret)
	manager, err := svc.CreateUser("admin@example.test", "Admin", "password123", "admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	postSvc := content.NewPostService(database)
	article, err := postSvc.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Initial Post", Slug: "initial-post",
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(Handler{
		Config: cfg, DB: database, Auth: svc,
		Site: content.NewSiteService(database), Posts: postSvc,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux)

	req := httptest.NewRequest(http.MethodGet, "/admin/settings/general", nil)
	rec := httptest.NewRecorder()
	if _, err := svc.CreateSession(rec, req, manager.ID); err != nil {
		t.Fatal(err)
	}
	cookies := rec.Result().Cookies()

	send := func(req *http.Request) *httptest.ResponseRecorder {
		t.Helper()
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	// Single-language state: interactive default language dropdown with curated
	// presets + custom option, preset picker for adding languages, and styled inputs.
	res := send(httptest.NewRequest(http.MethodGet, "/admin/settings/general", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings/general status = %d", res.Code)
	}
	cookies = append(cookies, res.Result().Cookies()...)
	var csrf string
	for _, cookie := range cookies {
		if cookie.Name == auth.CSRFCookieName {
			csrf = cookie.Value
		}
	}
	html := res.Body.String()
	for _, want := range []string{
		`<select id="public-language" name="site_language">`,
		`<option value="ja" >日本語 (ja)</option>`,
		`<option value="fr" >Français (fr)</option>`,
		`<option value="zh-cn" >简体中文 (zh-cn)</option>`,
		`<option value="__custom__">`,
		`<select id="public-language-preset">`,
		`<fieldset class="settings-group">`,
		`<details class="card settings-collapsible" id="admin-translations-section">`,
		`Single language`,
		`type="text" id="public-language-code"`,
		`type="text" id="public-language-name"`,
		`type="text" id="translation-code"`,
		`type="file" id="translation-file"`,
		`class="file-input"`,
		`class="btn btn-secondary btn-sm"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("expected single-language general settings HTML to contain %q", want)
		}
	}

	// Attempting to change language alongside an unpublished homepage must fail
	// validation BEFORE migrating the default public language or existing posts.
	draftPage, err := postSvc.Create(content.PostInput{
		PostType: "page", Status: "draft", Title: "Draft Home", Slug: "draft-home",
	})
	if err != nil {
		t.Fatal(err)
	}
	invalidForm := url.Values{
		"_csrf_token":         {csrf},
		"site_name":           {"My Site"},
		"site_description":    {"Desc"},
		"site_language":       {"ja"},
		"site_timezone":       {"UTC"},
		"home_mode":           {"page"},
		"home_page_id":        {draftPage.ID},
		"posts_archive_slug":  {"posts"},
		"posts_archive_label": {"Posts"},
		"post_permalink_mode": {"archive"},
		"posts_per_page":      {"10"},
	}
	postReq := httptest.NewRequest(http.MethodPost, "/admin/settings/general", strings.NewReader(invalidForm.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if postRes := send(postReq); postRes.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /admin/settings/general (invalid homepage) status = %d", postRes.Code)
	}
	if got := h.Site.Info().Language; got != "en" {
		t.Fatalf("default public language changed despite invalid homepage: got %q, want en", got)
	}
	unchangedArticle, err := postSvc.GetByID(article.ID)
	if err != nil || unchangedArticle == nil || unchangedArticle.Locale != "en" {
		t.Fatalf("article locale changed despite invalid homepage: %+v, err = %v", unchangedArticle, err)
	}

	// Switch default public language from en -> ja via General Settings while single-language.
	generalForm := url.Values{
		"_csrf_token":         {csrf},
		"site_name":           {"My Site"},
		"site_description":    {"Desc"},
		"site_language":       {"ja"},
		"site_timezone":       {"UTC"},
		"home_mode":           {"archive"},
		"posts_archive_slug":  {"posts"},
		"posts_archive_label": {"Posts"},
		"post_permalink_mode": {"archive"},
		"posts_per_page":      {"10"},
	}
	postReq = httptest.NewRequest(http.MethodPost, "/admin/settings/general", strings.NewReader(generalForm.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if postRes := send(postReq); postRes.Code != http.StatusFound {
		t.Fatalf("POST /admin/settings/general (switch to ja) status = %d", postRes.Code)
	}
	if got := h.Site.Info().Language; got != "ja" {
		t.Fatalf("default public language = %q, want ja", got)
	}
	gotArticle, err := postSvc.GetByID(article.ID)
	if err != nil || gotArticle == nil || gotArticle.Locale != "ja" {
		t.Fatalf("article after default language switch = %+v, err = %v", gotArticle, err)
	}

	// Switch default public language to a custom BCP 47 code (ca / Català).
	generalForm.Set("site_language", "__custom__")
	generalForm.Set("site_language_custom", "ca")
	generalForm.Set("site_language_custom_name", "Català")
	postReq = httptest.NewRequest(http.MethodPost, "/admin/settings/general", strings.NewReader(generalForm.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if postRes := send(postReq); postRes.Code != http.StatusFound {
		t.Fatalf("POST /admin/settings/general (switch to custom ca) status = %d", postRes.Code)
	}
	if got := h.Site.Info().Language; got != "ca" {
		t.Fatalf("default public language = %q, want ca", got)
	}
	res = send(httptest.NewRequest(http.MethodGet, "/admin/settings/general", nil))
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `<option value="ca" selected>Català (ca)</option>`) {
		t.Fatalf("expected custom default locale option in general settings")
	}

	// Enable Japanese as a second language: default language becomes locked (read-only display).
	langForm := url.Values{
		"_csrf_token": {csrf},
		"locale":      {"ja"},
		"name":        {"日本語"},
		"action":      {"enable"},
	}
	postReq = httptest.NewRequest(http.MethodPost, "/admin/settings/languages", strings.NewReader(langForm.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if postRes := send(postReq); postRes.Code != http.StatusFound {
		t.Fatalf("POST /admin/settings/languages (enable) status = %d", postRes.Code)
	}

	res = send(httptest.NewRequest(http.MethodGet, "/admin/settings/general", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings/general after enable status = %d", res.Code)
	}
	html = res.Body.String()
	if strings.Contains(html, `<select id="public-language"`) {
		t.Fatal("default public language should render as read-only when multilingual")
	}
	for _, want := range []string{
		`class="readonly-field" id="public-language"`,
		`data-default-locale="ca"`,
		`Multilingual (2 active)`,
		`日本語`,
		`<code>/ja/</code>`,
		`name="action" value="disable"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("expected multilingual general settings HTML to contain %q", want)
		}
	}

	// Attempting to change default language while multilingual must be rejected.
	generalForm.Set("site_language", "en")
	generalForm.Del("site_language_custom")
	generalForm.Del("site_language_custom_name")
	postReq = httptest.NewRequest(http.MethodPost, "/admin/settings/general", strings.NewReader(generalForm.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if postRes := send(postReq); postRes.Code != http.StatusFound {
		t.Fatalf("POST /admin/settings/general while multilingual status = %d", postRes.Code)
	}
	if got := h.Site.Info().Language; got != "ca" {
		t.Fatalf("default public language changed while multilingual: got %q, want ca", got)
	}

	// Disable Japanese (with no Japanese content): single-language mode returns and selector unlocks.
	langForm.Set("action", "disable")
	postReq = httptest.NewRequest(http.MethodPost, "/admin/settings/languages", strings.NewReader(langForm.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if postRes := send(postReq); postRes.Code != http.StatusFound {
		t.Fatalf("POST /admin/settings/languages (disable) status = %d", postRes.Code)
	}

	res = send(httptest.NewRequest(http.MethodGet, "/admin/settings/general", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings/general after disable status = %d", res.Code)
	}
	html = res.Body.String()
	for _, want := range []string{
		`<select id="public-language" name="site_language">`,
		`Single language`,
		`class="lang-row is-inactive"`,
		`Disabled`,
		`name="action" value="enable"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("expected post-disable general settings HTML to contain %q", want)
		}
	}
}
