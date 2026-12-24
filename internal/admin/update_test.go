package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
)

type updateTestEnv struct {
	t       *testing.T
	cfg     *core.Config
	db      *db.DB
	auth    *auth.Service
	handler *Handler
	router  http.Handler
	admin   *auth.User
	editor  *auth.User
}

func newUpdateTestEnv(t *testing.T, basePath string, fetcher *cache.HTTPFetcher, manifestURL string) *updateTestEnv {
	t.Helper()
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	cfg.SessionSecret = "update-test-secret"
	cfg.AppBasePath = basePath
	cfg.UpdateManifestURL = manifestURL

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{SiteLanguage: "en"}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}

	authSvc := auth.NewService(database, cfg.SessionSecret)
	adminUser, err := authSvc.CreateUser("admin@example.test", "Admin", "password123", "admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	editorUser, err := authSvc.CreateUser("editor@example.test", "Editor", "password123", "editor", "editor")
	if err != nil {
		t.Fatalf("CreateUser editor: %v", err)
	}

	h, err := NewHandler(Handler{
		Config:      cfg,
		DB:          database,
		Auth:        authSvc,
		Site:        content.NewSiteService(database),
		Posts:       content.NewPostService(database),
		Media:       media.NewService(database, tmp, 8<<20),
		HTTPFetcher: fetcher,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	var router http.Handler = mux
	if basePath != "" {
		router = core.BasePathMiddleware(basePath)(mux)
	}
	return &updateTestEnv{
		t:       t,
		cfg:     cfg,
		db:      database,
		auth:    authSvc,
		handler: h,
		router:  router,
		admin:   adminUser,
		editor:  editorUser,
	}
}

func (e *updateTestEnv) send(req *http.Request, cookies []*http.Cookie) *httptest.ResponseRecorder {
	e.t.Helper()
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func mergeCookies(existing, updates []*http.Cookie) []*http.Cookie {
	byName := make(map[string]*http.Cookie, len(existing)+len(updates))
	for _, c := range existing {
		byName[c.Name] = c
	}
	for _, c := range updates {
		if c.MaxAge < 0 {
			delete(byName, c.Name)
		} else {
			byName[c.Name] = c
		}
	}
	out := make([]*http.Cookie, 0, len(byName))
	for _, c := range byName {
		out = append(out, c)
	}
	return out
}

func cookieValue(cookies []*http.Cookie, name string) string {
	for _, c := range cookies {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func (e *updateTestEnv) login(email, password string) ([]*http.Cookie, *httptest.ResponseRecorder) {
	e.t.Helper()
	prefix := e.cfg.AppBasePath
	getRes := e.send(httptest.NewRequest(http.MethodGet, prefix+"/admin/login", nil), nil)
	if getRes.Code != http.StatusOK {
		e.t.Fatalf("GET /admin/login status = %d", getRes.Code)
	}
	cookies := getRes.Result().Cookies()
	csrf := cookieValue(cookies, auth.CSRFCookieName)
	form := url.Values{
		"_csrf_token": {csrf},
		"email":       {email},
		"password":    {password},
	}
	postReq := httptest.NewRequest(http.MethodPost, prefix+"/admin/login", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postRes := e.send(postReq, cookies)
	cookies = mergeCookies(cookies, postRes.Result().Cookies())
	return cookies, postRes
}

func testGitHubReleaseJSON(tag string, publishedAt time.Time) string {
	ver := strings.TrimPrefix(tag, "v")
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	assetName := fmt.Sprintf("typedock_%s_%s_%s%s", ver, runtime.GOOS, runtime.GOARCH, ext)
	return fmt.Sprintf(`{
		"tag_name": %q,
		"published_at": %q,
		"body": "Release notes for %s",
		"html_url": "https://github.com/typedock/typedock/releases/tag/%s",
		"assets": [
			{"name": %q, "browser_download_url": "https://github.com/typedock/typedock/releases/download/%s/%s"}
		]
	}`, tag, publishedAt.UTC().Format(time.RFC3339), tag, tag, assetName, tag, assetName)
}

func TestLoginTriggersDeferredUpdateCheckForAdminOnly(t *testing.T) {
	env := newUpdateTestEnv(t, "/blog", nil, "")

	// Admin login sets one-shot td_update_check cookie and redirects to dashboard.
	adminCookies, loginRes := env.login("admin@example.test", "password123")
	if loginRes.Code != http.StatusFound || loginRes.Header().Get("Location") != "/blog/admin/dashboard" {
		t.Fatalf("admin login status=%d loc=%q", loginRes.Code, loginRes.Header().Get("Location"))
	}
	if cookieValue(adminCookies, updateCheckPendingCookieName) != "1" {
		t.Fatalf("expected %s=1 cookie after admin login", updateCheckPendingCookieName)
	}

	// First dashboard load renders deferred banner hook with data-check-now="1" and clears the cookie.
	dash1 := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/dashboard", nil), adminCookies)
	if dash1.Code != http.StatusOK {
		t.Fatalf("GET dashboard status = %d", dash1.Code)
	}
	html1 := dash1.Body.String()
	if !strings.Contains(html1, `id="td-update-banner"`) ||
		!strings.Contains(html1, `data-endpoint="/blog/admin/api/update/status"`) ||
		!strings.Contains(html1, `data-update-url="/blog/admin/settings/update"`) ||
		!strings.Contains(html1, `data-check-now="1"`) {
		t.Fatalf("expected deferred update check attributes with data-check-now=1 on first dashboard load")
	}
	adminCookies = mergeCookies(adminCookies, dash1.Result().Cookies())
	if cookieValue(adminCookies, updateCheckPendingCookieName) != "" {
		t.Fatalf("expected %s cookie to be cleared after dashboard render", updateCheckPendingCookieName)
	}

	// Second dashboard load keeps banner hook with data-check-now="0".
	dash2 := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/dashboard", nil), adminCookies)
	if !strings.Contains(dash2.Body.String(), `data-check-now="0"`) {
		t.Fatalf("expected data-check-now=0 on subsequent dashboard load")
	}

	// Editor login does NOT set update-check cookie, does NOT render banner hook, and cannot call status API.
	editorCookies, edLoginRes := env.login("editor@example.test", "password123")
	if edLoginRes.Code != http.StatusFound {
		t.Fatalf("editor login status = %d", edLoginRes.Code)
	}
	if cookieValue(editorCookies, updateCheckPendingCookieName) != "" {
		t.Fatalf("did not expect %s cookie for editor login", updateCheckPendingCookieName)
	}
	edDash := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/dashboard", nil), editorCookies)
	if strings.Contains(edDash.Body.String(), `id="td-update-banner"`) {
		t.Fatalf("did not expect update banner for editor role")
	}
	edStatus := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/api/update/status", nil), editorCookies)
	if edStatus.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for editor calling /admin/api/update/status, got %d", edStatus.Code)
	}
}

func TestUpdateStatusCaching48hDelayAndETagRevalidation(t *testing.T) {
	origVer := core.Version
	core.Version = "0.7.1"
	t.Cleanup(func() { core.Version = origVer })

	now := time.Now().UTC().Truncate(time.Second)
	publishedAt := now.Add(-10 * time.Hour) // 10 hours ago (< 48h)
	etag := `"rel-v9.9.9"`

	var upstreamHits atomic.Int32
	var conditionalHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.Header.Get("If-None-Match") == etag {
			conditionalHits.Add(1)
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte(testGitHubReleaseJSON("v9.9.9", publishedAt)))
	}))
	defer srv.Close()

	store := cache.NewStore(t.TempDir())
	fetcher := cache.NewHTTPFetcher(store, srv.Client(), nil)
	env := newUpdateTestEnv(t, "", fetcher, srv.URL+"/releases/latest")
	currentNow := now
	env.handler.updateNowFunc = func() time.Time { return currentNow }

	adminCookies, _ := env.login("admin@example.test", "password123")

	// 1. First background status call hits upstream once and reports update_available=true, update_recommended=false (<48h).
	res1 := env.send(httptest.NewRequest(http.MethodGet, "/admin/api/update/status", nil), adminCookies)
	if res1.Code != http.StatusOK {
		t.Fatalf("status API code = %d body = %s", res1.Code, res1.Body.String())
	}
	if cc := res1.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", cc)
	}
	var payload1 struct {
		OK                bool   `json:"ok"`
		Checked           bool   `json:"checked"`
		CurrentVersion    string `json:"current_version"`
		LatestVersion     string `json:"latest_version"`
		UpdateAvailable   bool   `json:"update_available"`
		UpdateRecommended bool   `json:"update_recommended"`
		RecommendedAt     string `json:"recommended_at"`
		Cached            bool   `json:"cached"`
	}
	if err := json.Unmarshal(res1.Body.Bytes(), &payload1); err != nil {
		t.Fatalf("decode status JSON: %v", err)
	}
	if !payload1.OK || !payload1.Checked || payload1.LatestVersion != "v9.9.9" ||
		!payload1.UpdateAvailable || payload1.UpdateRecommended {
		t.Fatalf("unexpected payload1: %+v", payload1)
	}
	if want := publishedAt.Add(48 * time.Hour).Format(time.RFC3339); payload1.RecommendedAt != want {
		t.Fatalf("recommended_at = %q, want %q", payload1.RecommendedAt, want)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", upstreamHits.Load())
	}

	// 2. Repeat status calls MUST be served from L1/L2 cache with ZERO additional upstream hits.
	res2 := env.send(httptest.NewRequest(http.MethodGet, "/admin/api/update/status", nil), adminCookies)
	if res2.Code != http.StatusOK {
		t.Fatalf("second status API code = %d", res2.Code)
	}
	var payload2 struct {
		Cached            bool `json:"cached"`
		UpdateRecommended bool `json:"update_recommended"`
	}
	if err := json.Unmarshal(res2.Body.Bytes(), &payload2); err != nil {
		t.Fatalf("decode payload2: %v", err)
	}
	if !payload2.Cached || payload2.UpdateRecommended {
		t.Fatalf("expected cached=true, recommended=false, got %+v", payload2)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected still 1 upstream hit after cached call, got %d", upstreamHits.Load())
	}

	// 3. GET /admin/settings/update shows cached result and 48h delay notice without calling upstream.
	settingsPage := env.send(httptest.NewRequest(http.MethodGet, "/admin/settings/update", nil), adminCookies)
	if settingsPage.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings/update status = %d", settingsPage.Code)
	}
	settingsHTML := settingsPage.Body.String()
	if !strings.Contains(settingsHTML, "v9.9.9") || !strings.Contains(settingsHTML, "48 hours") {
		t.Fatalf("expected cached release and 48h delay notice on settings_update page")
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("GET /admin/settings/update should not hit upstream, got %d hits", upstreamHits.Load())
	}

	// 4. Advance clock past 48h since publishedAt: cached entry automatically flips to update_recommended=true with 0 upstream hits!
	currentNow = publishedAt.Add(49 * time.Hour)
	res3 := env.send(httptest.NewRequest(http.MethodGet, "/admin/api/update/status", nil), adminCookies)
	var payload3 struct {
		UpdateAvailable   bool `json:"update_available"`
		UpdateRecommended bool `json:"update_recommended"`
		Cached            bool `json:"cached"`
	}
	if err := json.Unmarshal(res3.Body.Bytes(), &payload3); err != nil {
		t.Fatalf("decode payload3: %v", err)
	}
	if !payload3.UpdateAvailable || !payload3.UpdateRecommended || !payload3.Cached {
		t.Fatalf("expected recommended=true from cache after 48h, got %+v", payload3)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected still 1 upstream hit when evaluating 48h threshold from cache, got %d", upstreamHits.Load())
	}

	// 5. Manual check (POST /admin/settings/update/check) sends If-None-Match ETag and accepts 304 Not Modified.
	csrf := cookieValue(adminCookies, auth.CSRFCookieName)
	checkForm := url.Values{"_csrf_token": {csrf}}
	checkReq := httptest.NewRequest(http.MethodPost, "/admin/settings/update/check", strings.NewReader(checkForm.Encode()))
	checkReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	checkRes := env.send(checkReq, adminCookies)
	if checkRes.Code != http.StatusOK {
		t.Fatalf("POST /admin/settings/update/check status = %d", checkRes.Code)
	}
	if conditionalHits.Load() != 1 {
		t.Fatalf("expected manual check to send conditional ETag request (304), got %d", conditionalHits.Load())
	}
	if !strings.Contains(checkRes.Body.String(), "Update recommended") {
		t.Fatalf("expected recommended badge after 48h on manual check")
	}
}

func TestUpdateStatusErrorCooldownProtectsGitHub(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	defer srv.Close()

	store := cache.NewStore(t.TempDir())
	fetcher := cache.NewHTTPFetcher(store, srv.Client(), nil)
	env := newUpdateTestEnv(t, "", fetcher, srv.URL+"/releases/latest")
	adminCookies, _ := env.login("admin@example.test", "password123")

	for i := 0; i < 3; i++ {
		res := env.send(httptest.NewRequest(http.MethodGet, "/admin/api/update/status", nil), adminCookies)
		if res.Code != http.StatusOK {
			t.Fatalf("call %d: status = %d", i, res.Code)
		}
		var payload struct {
			OK        bool `json:"ok"`
			Checked   bool `json:"checked"`
			Throttled bool `json:"throttled"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
			t.Fatalf("call %d: decode: %v", i, err)
		}
		if !payload.OK || payload.Checked {
			t.Fatalf("call %d: unexpected payload %+v", i, payload)
		}
		if i > 0 && !payload.Throttled {
			t.Fatalf("call %d: expected throttled=true during error cooldown", i)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("expected error cooldown to cap upstream hits at 1, got %d", hits.Load())
	}
}

func TestUpdateInvalidManifestInvalidatesHTTPCacheAfterCooldown(t *testing.T) {
	var hits atomic.Int32
	publishedAt := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	validBody := testGitHubReleaseJSON("v9.9.9", publishedAt)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"not_a_manifest": true}`))
			return
		}
		_, _ = w.Write([]byte(validBody))
	}))
	defer srv.Close()

	currentNow := time.Now().UTC().Truncate(time.Second)
	store := cache.NewStore(t.TempDir())
	fetcher := cache.NewHTTPFetcher(store, srv.Client(), nil)
	env := newUpdateTestEnv(t, "", fetcher, srv.URL+"/releases/latest")
	env.handler.updateNowFunc = func() time.Time { return currentNow }

	adminCookies, _ := env.login("admin@example.test", "password123")

	// First request hits upstream and receives an HTTP 200 invalid manifest.
	res1 := env.send(httptest.NewRequest(http.MethodGet, "/admin/api/update/status", nil), adminCookies)
	if res1.Code != http.StatusOK {
		t.Fatalf("first status = %d", res1.Code)
	}
	var payload1 struct {
		OK      bool `json:"ok"`
		Checked bool `json:"checked"`
	}
	if err := json.Unmarshal(res1.Body.Bytes(), &payload1); err != nil {
		t.Fatalf("decode payload1: %v", err)
	}
	if !payload1.OK || payload1.Checked {
		t.Fatalf("expected invalid manifest not to mark checked, got %+v", payload1)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
	}

	// Simulate the 1-hour error cooldown expiring while well within the 12-hour HTTP TTL.
	// Because the invalid HTTP 200 entry was invalidated on parse failure, the next
	// automatic check must contact upstream and succeed immediately.
	if err := store.Delete(updateCheckCacheNamespace, "error-cooldown:"+srv.URL+"/releases/latest"); err != nil {
		t.Fatalf("clear error cooldown: %v", err)
	}
	res2 := env.send(httptest.NewRequest(http.MethodGet, "/admin/api/update/status", nil), adminCookies)
	if res2.Code != http.StatusOK {
		t.Fatalf("second status = %d", res2.Code)
	}
	var payload2 struct {
		OK              bool   `json:"ok"`
		Checked         bool   `json:"checked"`
		UpdateAvailable bool   `json:"update_available"`
		LatestVersion   string `json:"latest_version"`
	}
	if err := json.Unmarshal(res2.Body.Bytes(), &payload2); err != nil {
		t.Fatalf("decode payload2: %v", err)
	}
	if !payload2.OK || !payload2.Checked || !payload2.UpdateAvailable || payload2.LatestVersion != "v9.9.9" {
		t.Fatalf("expected recovery after cooldown expires, got %+v", payload2)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 upstream hits after invalid manifest cache invalidation, got %d", hits.Load())
	}
}

func TestUpdateApplyRejectsVersionChangeAndRefreshesCache(t *testing.T) {
	versionAPublished := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	versionBPublished := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	currentNow := versionBPublished.Add(10 * time.Minute)

	var serveVersionB atomic.Bool
	var artifactHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/artifact") {
			artifactHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if serveVersionB.Load() {
			_, _ = w.Write([]byte(testGitHubReleaseJSON("v9.2.0", versionBPublished)))
			return
		}
		_, _ = w.Write([]byte(testGitHubReleaseJSON("v9.1.0", versionAPublished)))
	}))
	defer srv.Close()

	store := cache.NewStore(t.TempDir())
	fetcher := cache.NewHTTPFetcher(store, srv.Client(), nil)
	env := newUpdateTestEnv(t, "", fetcher, srv.URL+"/releases/latest")
	env.handler.updateNowFunc = func() time.Time { return currentNow }
	env.handler.updateHTTPClient = srv.Client()

	adminCookies, _ := env.login("admin@example.test", "password123")

	// 1. Cache version A (v9.1.0, already past 48h delay) and confirm Apply form includes expected_version=v9.1.0.
	statusRes := env.send(httptest.NewRequest(http.MethodGet, "/admin/api/update/status", nil), adminCookies)
	if statusRes.Code != http.StatusOK {
		t.Fatalf("status = %d", statusRes.Code)
	}
	pageRes := env.send(httptest.NewRequest(http.MethodGet, "/admin/settings/update", nil), adminCookies)
	if pageRes.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings/update status = %d", pageRes.Code)
	}
	if !strings.Contains(pageRes.Body.String(), `name="expected_version" value="v9.1.0"`) {
		t.Fatalf("expected apply form to carry expected_version=v9.1.0")
	}

	// 2. Upstream publishes version B (v9.2.0, only 10 minutes old).
	serveVersionB.Store(true)

	// 3. Admin submits Apply for reviewed v9.1.0: handler must NOT download or apply v9.2.0;
	// instead it refreshes cached details to v9.2.0 and redirects for re-confirmation.
	csrf := cookieValue(adminCookies, auth.CSRFCookieName)
	applyForm := url.Values{
		"_csrf_token":      {csrf},
		"expected_version": {"v9.1.0"},
	}
	applyReq := httptest.NewRequest(http.MethodPost, "/admin/settings/update/apply", strings.NewReader(applyForm.Encode()))
	applyReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	applyRes := env.send(applyReq, adminCookies)
	if applyRes.Code != http.StatusFound {
		t.Fatalf("POST /admin/settings/update/apply status = %d", applyRes.Code)
	}
	if artifactHits.Load() != 0 {
		t.Fatalf("expected apply mismatch not to download artifact, got %d hits", artifactHits.Load())
	}
	adminCookies = mergeCookies(adminCookies, applyRes.Result().Cookies())

	// 4. Reloading Updates page displays the refreshed v9.2.0 details, delay notice, and error banner.
	afterRes := env.send(httptest.NewRequest(http.MethodGet, "/admin/settings/update", nil), adminCookies)
	if afterRes.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings/update after mismatch status = %d", afterRes.Code)
	}
	body := afterRes.Body.String()
	for _, want := range []string{
		`Latest release changed from v9.1.0 to v9.2.0`,
		`name="expected_version" value="v9.2.0"`,
		`Released less than 48 hours ago.`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected post-mismatch Updates page to contain %q", want)
		}
	}
}
