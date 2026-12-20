package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestSEOExternalSourcesAndQueueE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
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
	adminID, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Phase 3 Test Site",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
		WithDemo:      true,
	})
	if err != nil {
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

	// 1. Verify SEO public endpoints under /sub
	for _, tc := range []struct {
		path    string
		wantSub string
	}{
		{"/sitemap.xml", "/sub/sitemap-posts.xml"},
		{"/sitemap-posts.xml", "/sub/posts/"},
		{"/feed", "<rss version=\"2.0\""},
		{"/robots.txt", "Sitemap: " + base + "/sitemap.xml"},
	} {
		resp, err := client.Get(base + tc.path)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s: err=%v status=%d", tc.path, err, resp.StatusCode)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(body), tc.wantSub) {
			t.Fatalf("GET %s missing %q:\n%s", tc.path, tc.wantSub, string(body))
		}
	}

	// Verify OGP + JSON-LD + canonical tags injected into homepage HTML
	resp, err := client.Get(base + "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /: %v %d", err, resp.StatusCode)
	}
	homeHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, needle := range []string{`rel="canonical"`, `property="og:title"`, `application/ld+json`, `/sub/feed`} {
		if !strings.Contains(string(homeHTML), needle) {
			t.Fatalf("homepage missing SEO tag %q", needle)
		}
	}

	// 2. Admin login
	resp, err = client.Get(base + "/admin/login")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/login: %v %d", err, resp.StatusCode)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(loginHTML))

	resp, err = client.PostForm(base+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/login: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 3. Visit settings admin pages & verify tabbed Settings / Appearance navigation
	for _, path := range []string{
		"/admin/settings/general",
		"/admin/settings/mail",
		"/admin/settings/seo",
		"/admin/settings/api",
		"/admin/settings/update",
		"/admin/external-sources",
		"/admin/theme-settings",
		"/admin/menus",
		"/admin/slots",
	} {
		resp, err := client.Get(base + path)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s: err=%v status=%d", path, err, resp.StatusCode)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.HasPrefix(path, "/admin/settings/") && !strings.Contains(string(body), `class="tabs"`) {
			t.Fatalf("expected settings tabs on %s", path)
		}
		if (path == "/admin/theme-settings" || path == "/admin/menus" || path == "/admin/slots") && !strings.Contains(string(body), `class="tabs"`) {
			t.Fatalf("expected appearance tabs on %s", path)
		}
	}

	// 3b. Verify Queue UI page is removed (404) while background tick API stays active
	resp, err = client.Get(base + "/admin/queue")
	if err != nil {
		t.Fatalf("GET /admin/queue: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("expected GET /admin/queue to return 404 after removal, got %d", resp.StatusCode)
	}

	// 3c. Verify Slot placement create & edit workflow and component metadata defaults
	resp, _ = client.Get(base + "/admin/slots")
	slotsHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(slotsHTMLBytes), `\"links\"`) || !strings.Contains(string(slotsHTMLBytes), `\"slug\"`) {
		t.Fatalf("expected link_list and external_source default params in /admin/slots metadata")
	}

	// 3d. Verify author_profile is rendered only once on single post page (no legacy after_post duplicate)
	resp, err = client.Get(base + "/posts/welcome-to-typedock")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /posts/welcome-to-typedock: err=%v status=%d", err, resp.StatusCode)
	}
	welcomeHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := strings.Count(string(welcomeHTML), `class="author-profile"`); got != 1 {
		t.Fatalf("expected author-profile once on post page, got %d", got)
	}
	csrf = extractCSRF(t, string(slotsHTMLBytes))
	resp, err = client.PostForm(base+"/admin/slots", url.Values{
		"_csrf_token":    {csrf},
		"slot_name":      {"sidebar"},
		"component_type": {"latest_posts"},
		"params":         {`{"count":3}`},
		"sort_order":     {"10"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/slots: err=%v status=%d", err, resp.StatusCode)
	}
	resp.Body.Close()
	slotSvc := component.NewSlotService(database)
	slotItems, err := slotSvc.ListBySlot("sidebar")
	if err != nil || len(slotItems) == 0 {
		t.Fatalf("expected created slot placement in sidebar: err=%v len=%d", err, len(slotItems))
	}
	editID := slotItems[len(slotItems)-1].ID
	resp, err = client.Get(base + "/admin/slots?edit=" + editID)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/slots?edit=%s: err=%v status=%d", editID, err, resp.StatusCode)
	}
	editSlotHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(editSlotHTML), "/admin/slots/"+editID) {
		t.Fatalf("expected edit form action for slot %s", editID)
	}
	csrf = extractCSRF(t, string(editSlotHTML))
	resp, err = client.PostForm(base+"/admin/slots/"+editID, url.Values{
		"_csrf_token":    {csrf},
		"slot_name":      {"sidebar"},
		"component_type": {"latest_posts"},
		"params":         {`{"count":7}`},
		"sort_order":     {"25"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/slots/%s: err=%v status=%d", editID, err, resp.StatusCode)
	}
	resp.Body.Close()
	updatedSlot, err := slotSvc.GetByID(editID)
	if err != nil || updatedSlot == nil || updatedSlot.SortOrder != 25 || !strings.Contains(updatedSlot.ParamsJSON, "7") {
		t.Fatalf("expected updated slot placement (order=25, count=7), got %+v err=%v", updatedSlot, err)
	}

	// 4. Create External Sources via Admin UI:
	// 4a. generic_json with AES-GCM encrypted credential (expose_pages=1 by default)
	resp, _ = client.Get(base + "/admin/external-sources")
	extHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf = extractCSRF(t, string(extHTML))

	resp, err = client.PostForm(base+"/admin/external-sources", url.Values{
		"_csrf_token":       {csrf},
		"name":              {"Partner Feed"},
		"slug":              {"partner-feed"},
		"provider":          {"generic_json"},
		"endpoint_url":      {"https://example.com/api/items.json"},
		"credential_token":  {"secret-api-token-xyz"},
		"cache_ttl_seconds": {"300"},
	})
	if err != nil || resp.StatusCode != 200 || !strings.HasSuffix(resp.Request.URL.Path, "/edit") {
		t.Fatalf("POST /admin/external-sources: err=%v status=%d path=%s", err, resp.StatusCode, resp.Request.URL.Path)
	}
	resp.Body.Close()
	resp, err = client.Get(base + "/admin/external-sources")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/external-sources: %v %d", err, resp.StatusCode)
	}
	extListHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(extListHTML), "Partner Feed") || !strings.Contains(string(extListHTML), "Configured (encrypted)") {
		t.Fatalf("expected created external source with encrypted credentials in admin UI")
	}

	// 4b. rss source defaults to component-only (expose_pages=0) and returns 404 on /sources/{slug} and /sources/{slug}/{item}
	resp, err = client.PostForm(base+"/admin/external-sources", url.Values{
		"_csrf_token":       {csrf},
		"name":              {"YouTube Channel"},
		"slug":              {"yt-channel"},
		"provider":          {"rss"},
		"endpoint_url":      {"https://www.youtube.com/feeds/videos.xml?channel_id=UC123"},
		"cache_ttl_seconds": {"600"},
	})
	if err != nil || resp.StatusCode != 200 || !strings.HasSuffix(resp.Request.URL.Path, "/edit") {
		t.Fatalf("POST /admin/external-sources (rss): err=%v status=%d path=%s", err, resp.StatusCode, resp.Request.URL.Path)
	}
	resp.Body.Close()
	resp, err = client.Get(base + "/admin/external-sources")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/external-sources (rss): %v %d", err, resp.StatusCode)
	}
	rssListHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(rssListHTML), "YouTube Channel") || !strings.Contains(string(rssListHTML), "Component only") {
		t.Fatalf("expected created RSS source to show Component only badge in admin UI")
	}
	for _, route := range []string{"/sources/yt-channel", "/sources/yt-channel/some-video"} {
		resp, err := client.Get(base + route)
		if err != nil {
			t.Fatalf("GET %s: %v", route, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Fatalf("expected 404 for component-only source route %s, got %d", route, resp.StatusCode)
		}
	}

	// 5. Scheduled post publishing via POST /sub/admin/api/queue/tick
	postSvc := content.NewPostService(database)
	schedPost, err := postSvc.Create(content.PostInput{
		Title:       "Scheduled Launch Announcement",
		Slug:        "scheduled-launch",
		PostType:    "post",
		Status:      "scheduled",
		AuthorID:    adminID,
		ScheduledAt: time.Now().UTC().Add(-2 * time.Minute).Format(core.SQLDateTimeFormat),
		Body:        `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Live via queue tick!"}]}]}`,
	})
	if err != nil {
		t.Fatalf("create scheduled post: %v", err)
	}

	// Before tick, scheduled post must NOT be publicly accessible (404)
	resp, _ = client.Get(base + "/posts/" + schedPost.Slug)
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404 before queue tick, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Call POST /sub/admin/api/queue/tick with X-CSRF-Token header
	req, _ := http.NewRequest(http.MethodPost, base+"/admin/api/queue/tick", nil)
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err = client.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/api/queue/tick: err=%v status=%d", err, resp.StatusCode)
	}
	var tickOut struct {
		OK                 bool  `json:"ok"`
		PublishedScheduled int64 `json:"published_scheduled"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tickOut); err != nil {
		t.Fatalf("decode tick response: %v", err)
	}
	resp.Body.Close()
	if !tickOut.OK || tickOut.PublishedScheduled != 1 {
		t.Fatalf("expected ok=true published_scheduled=1, got %+v", tickOut)
	}

	// After tick, scheduled post is live (200) and present in sitemap-posts.xml
	resp, err = client.Get(base + "/posts/" + schedPost.Slug)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("expected 200 after queue tick, got err=%v status=%d", err, resp.StatusCode)
	}
	postBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(postBody), "Live via queue tick!") {
		t.Fatalf("scheduled post body missing expected text")
	}

	resp, _ = client.Get(base + "/sitemap-posts.xml")
	smBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(smBody), "/sub/posts/scheduled-launch") {
		t.Fatalf("newly published scheduled post missing from sitemap-posts.xml")
	}
}
