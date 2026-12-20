package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
)

func TestFederatedSearchSSRAndPublicAPI(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "search.db")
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
	if _, err := database.SeedInitial(db.SeedOptions{
		AdminEmail: "admin@example.com", AdminPassword: "supersecret123", AdminName: "Admin",
		SiteName: "Search Site", SiteLanguage: "en", WithDemo: false,
	}); err != nil {
		t.Fatal(err)
	}

	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	catSvc := content.NewCategoryService(database)
	tagSvc := content.NewTagService(database)

	tech, err := catSvc.CreateInLocale("en", "Tech", "tech", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	goTag, err := tagSvc.CreateInLocale("en", "Go", "go")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := postSvc.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "FastCGI Guide", Slug: "fastcgi-guide",
		Body:        `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"This detailed guide covers running FastCGI on shared hosting with safe defaults and lots of surrounding context for snippets."}]}]}`,
		CategoryIDs: []string{tech.ID}, TagIDs: []string{goTag.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := postSvc.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Uncategorized FastCGI Note", Slug: "other",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Another FastCGI note."}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	parent, err := postSvc.Create(content.PostInput{
		PostType: "page", Status: "published", Title: "Docs", Slug: "docs",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Docs landing."}]}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := postSvc.Create(content.PostInput{
		PostType: "page", Status: "published", Title: "Docs FastCGI", Slug: "fastcgi", ParentID: parent.ID,
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Child FastCGI docs."}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := siteSvc.SetPublicLocale("ja", "Japanese", true); err != nil {
		t.Fatal(err)
	}
	if _, err := postSvc.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Japanese Search Target", Slug: "jp-target", Locale: "ja",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"onlyjpkeyword の本文"}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"items":[
			{"id":"doc-1","slug":"deployment","path":"getting-started/deployment","title":"Getting Started with Deployment","excerpt":"FastCGI deployment guide for shared hosting","body":"Deployment body text","group":"getting-started","group_label":"Getting Started","tags":["deployment","fastcgi"]}
		]}}`))
	}))
	defer upstream.Close()

	cacheStore := cache.NewStore(filepath.Join(cfg.DataDir, "cache"))
	extWarm := external.NewServiceWithFetcher(database, cfg.AppKey, cache.NewHTTPFetcher(cacheStore, http.DefaultClient, nil))
	extWarm.HTTPClient = http.DefaultClient
	if _, err := extWarm.Create(external.SourceInput{
		Name: "Documentation", Slug: "docs-ext", Provider: "generic_json", Status: "active", MountPath: "/docs-ext",
		Config: map[string]string{"endpoint": upstream.URL + "/items", "items_path": "data.items"},
	}); err != nil {
		t.Fatalf("create external source: %v", err)
	}
	if _, _, err := extWarm.FetchCollectionContext(core.WithBasePath(context.Background(), "/sub"), "docs-ext"); err != nil {
		t.Fatalf("warm external source: %v", err)
	}
	warmHits := upstreamHits.Load()

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	base := srv.URL + "/sub"

	// SSR native search with category filter + KWIC snippet.
	resp, err := http.Get(base + "/search?q=fastcgi&category=tech")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /search: err=%v status=%d", err, resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	if !strings.Contains(html, "FastCGI Guide") || strings.Contains(html, "Uncategorized FastCGI Note") {
		t.Fatalf("category filter not applied in SSR search:\n%s", html)
	}
	if !strings.Contains(html, "Getting Started with Deployment") || !strings.Contains(html, "Documentation") {
		t.Fatalf("expected cached external source snippet group in SSR search:\n%s", html)
	}
	if upstreamHits.Load() != warmHits {
		t.Fatalf("SSR search triggered external HTTP requests: before=%d after=%d", warmHits, upstreamHits.Load())
	}

	// SSR single-source scope.
	resp, err = http.Get(base + "/search?scope=source:docs-ext&q=deployment")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET source search: err=%v status=%d", err, resp.StatusCode)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "Getting Started with Deployment") {
		t.Fatalf("source scope SSR missing external item:\n%s", string(body))
	}
	if upstreamHits.Load() != warmHits {
		t.Fatalf("source scope SSR triggered external HTTP requests: before=%d after=%d", warmHits, upstreamHits.Load())
	}

	// Public JSON API requires same-origin by default.
	resp, err = http.Get(base + "/api/public/search?q=fastcgi")
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without same-origin headers, got err=%v status=%d", err, resp.StatusCode)
	}
	resp.Body.Close()

	apiReq, _ := http.NewRequest(http.MethodGet, base+"/api/public/search?q=fastcgi", nil)
	apiReq.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err = http.DefaultClient.Do(apiReq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET public search API: err=%v status=%d", err, resp.StatusCode)
	}
	if got := resp.Header.Get("X-Robots-Tag"); !strings.Contains(got, "noindex") {
		t.Fatalf("X-Robots-Tag = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "max-age=60") {
		t.Fatalf("Cache-Control = %q", got)
	}
	var apiResp struct {
		Query   string `json:"query"`
		Scope   string `json:"scope"`
		HasMore bool   `json:"has_more"`
		MoreURL string `json:"more_url"`
		Meta    struct {
			Provider    string `json:"provider"`
			Cached      bool   `json:"cached"`
			CacheCold   bool   `json:"cache_cold"`
			RateLimited bool   `json:"rate_limited"`
		} `json:"meta"`
		Items []map[string]any `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		t.Fatalf("decode API: %v", err)
	}
	resp.Body.Close()
	if apiResp.Query != "fastcgi" || apiResp.Scope != "all" || len(apiResp.Items) != 3 || apiResp.Meta.Provider != "core" || apiResp.Meta.Cached {
		t.Fatalf("unexpected API response: %+v", apiResp)
	}
	if !strings.HasPrefix(apiResp.MoreURL, "/sub/search?") {
		t.Fatalf("more_url missing base path: %q", apiResp.MoreURL)
	}
	foundSnippet := false
	for _, item := range apiResp.Items {
		if snippet, _ := item["snippet"].(string); strings.Contains(strings.ToLower(snippet), "fastcgi") {
			foundSnippet = true
		}
	}
	if !foundSnippet {
		t.Fatalf("expected snippet containing query in API items: %+v", apiResp.Items)
	}

	// Second identical API request is served from the result cache.
	resp, err = http.DefaultClient.Do(apiReq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("second API request: %v %d", err, resp.StatusCode)
	}
	var cachedResp struct {
		Meta struct {
			Cached bool `json:"cached"`
		} `json:"meta"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cachedResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !cachedResp.Meta.Cached {
		t.Fatalf("expected second API request to report meta.cached=true")
	}

	// Source API scope returns external item metadata and respects cache-only search.
	srcReq, _ := http.NewRequest(http.MethodGet, base+"/api/public/search?scope=source:docs-ext&q=deployment", nil)
	srcReq.Header.Set("Origin", base)
	resp, err = http.DefaultClient.Do(srcReq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("source API search: %v %d", err, resp.StatusCode)
	}
	var srcResp struct {
		Scope string           `json:"scope"`
		Items []map[string]any `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&srcResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if srcResp.Scope != "source:docs-ext" || len(srcResp.Items) != 1 {
		t.Fatalf("unexpected source API response: %+v", srcResp)
	}
	if srcResp.Items[0]["source_slug"] != "docs-ext" || srcResp.Items[0]["type"] != "source" {
		t.Fatalf("unexpected source API item: %+v", srcResp.Items[0])
	}
	if upstreamHits.Load() != warmHits {
		t.Fatalf("source API search triggered external HTTP: before=%d after=%d", warmHits, upstreamHits.Load())
	}

	// Explicit locale parameter selects non-default language and localizes API result URLs.
	jaReq, _ := http.NewRequest(http.MethodGet, base+"/api/public/search?q=onlyjpkeyword&locale=ja", nil)
	jaReq.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err = http.DefaultClient.Do(jaReq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("locale=ja API search: %v %d", err, resp.StatusCode)
	}
	var jaResp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jaResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(jaResp.Items) != 1 || jaResp.Items[0]["url"] != "/sub/ja/posts/jp-target" {
		t.Fatalf("unexpected Japanese API result: %+v", jaResp.Items)
	}
	badLocaleReq, _ := http.NewRequest(http.MethodGet, base+"/api/public/search?q=x&locale=zz", nil)
	badLocaleReq.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err = http.DefaultClient.Do(badLocaleReq)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid locale, got %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Japanese SSR source scope keeps External Source links base-path aware without a /ja prefix.
	resp, err = http.Get(base + "/ja/search?scope=source:docs-ext&q=deployment")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /ja source search: %v %d", err, resp.StatusCode)
	}
	jaSourceHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	jaSourceHTML := string(jaSourceHTMLBytes)
	if !strings.Contains(jaSourceHTML, `href="/sub/docs-ext/getting-started/deployment"`) {
		t.Fatalf("expected mounted source link without /ja prefix:\n%s", jaSourceHTML)
	}
	if strings.Contains(jaSourceHTML, `/sub/ja/docs-ext`) {
		t.Fatalf("localized source link leaked /ja prefix:\n%s", jaSourceHTML)
	}

	// Allow cross-origin via site option.
	if err := siteSvc.Set("search.public_api_allow_cross_origin", "1", "search"); err != nil {
		t.Fatal(err)
	}
	crossReq, _ := http.NewRequest(http.MethodGet, base+"/api/public/search?q=fastcgi", nil)
	crossReq.Header.Set("Origin", "https://external.example")
	resp, err = http.DefaultClient.Do(crossReq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("expected cross-origin opt-in to allow request, got %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Ensure query param URL encoding works for source scope links in SSR.
	resp, err = http.Get(base + "/search?q=deployment&scope=" + url.QueryEscape("source:docs-ext"))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("encoded source scope: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()
}
