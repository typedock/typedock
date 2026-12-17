package external

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/theme"
)

func TestEncryptDecryptCredentialsAESGCM(t *testing.T) {
	key := "base64:super-secret-app-key-32bytes"
	orig := map[string]string{"bearer_token": "ghp_secret123", "api_key": "k_xyz"}

	enc1, err := EncryptCredentials(key, orig)
	if err != nil || !strings.HasPrefix(enc1, "v1:") {
		t.Fatalf("EncryptCredentials: %q %v", enc1, err)
	}
	enc2, _ := EncryptCredentials(key, orig)
	if enc1 == enc2 {
		t.Fatal("expected random AES-GCM nonce to produce distinct ciphertexts")
	}
	if strings.Contains(enc1, "ghp_secret123") {
		t.Fatal("ciphertext must not contain plaintext token")
	}

	dec, err := DecryptCredentials(key, enc1)
	if err != nil || dec["bearer_token"] != "ghp_secret123" || dec["api_key"] != "k_xyz" {
		t.Fatalf("DecryptCredentials mismatch: %v %#v", err, dec)
	}
	if _, err := DecryptCredentials("wrong-key", enc1); err == nil {
		t.Fatal("expected decryption with wrong APP_KEY to fail")
	}
}

func TestMountPathNormalizationAndValidation(t *testing.T) {
	validCases := map[string]string{
		"":            "",
		"docs":        "/docs",
		"/docs/":      "/docs",
		"/docs/v2/":   "/docs/v2",
		"en/guide/v1": "/en/guide/v1",
	}
	for raw, want := range validCases {
		got, err := NormalizeMountPath(raw)
		if err != nil || got != want {
			t.Fatalf("NormalizeMountPath(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
		if err := ValidateMountPath(got, "blog"); err != nil {
			t.Fatalf("ValidateMountPath(%q, blog) unexpected error: %v", got, err)
		}
	}

	invalidCases := []string{
		"/",
		"///",
		"/docs/../admin",
		"/docs//v2",
		"/docs?foo=bar",
		"/docs#sec",
		"/docs with space",
		"/a/b/c/d/e/f/g",
	}
	for _, raw := range invalidCases {
		if got, err := NormalizeMountPath(raw); err == nil {
			t.Fatalf("NormalizeMountPath(%q) expected error, got %q", raw, got)
		}
	}

	reservedCases := []string{
		"/admin",
		"/admin/custom",
		"/api",
		"/api/v2",
		"/posts",
		"/posts/extra",
		"/sitemap-sources.xml",
		"/robots.txt",
		"/llms.txt",
		"/healthz",
		"/e",
		"/embeds",
		"/blog",
		"/blog/sub",
	}
	for _, mp := range reservedCases {
		if err := ValidateMountPath(mp, "blog"); err == nil {
			t.Fatalf("ValidateMountPath(%q, blog) expected reserved conflict error", mp)
		}
	}
}

func setupExternalTestService(t *testing.T) *Service {
	t.Helper()
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	svc := NewService(database, cfg.AppKey)
	svc.HTTPClient = http.DefaultClient // allow localhost httptest.Server
	return svc
}

func TestExternalSourceProvidersAndCaching(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/json-feed":
			if r.Header.Get("Authorization") != "Bearer secret-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"items":[
				{"id":"1","slug":"install","path":"getting-started/install","headline":"Install Guide","content":"# Markdown Title\n\nBody text.","section":"getting-started","section_label":"Getting Started","sort_order":2,"tags":["setup","go"],"meta":{"badge":"New"}},
				{"id":"2","slug":"intro","path":"getting-started/intro","headline":"Introduction","content":"Welcome.","section":"getting-started","section_label":"Getting Started","sort_order":1,"tags":["intro"]}
			]}}`))
		case "/json-detail/getting-started/install":
			_, _ = w.Write([]byte(`{"id":"1","slug":"install","path":"getting-started/install","headline":"Install Guide Full","content":"# Full Install\n\nDetailed steps.","section":"getting-started"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc := setupExternalTestService(t)

	// Built-in core providers should be strictly rss + generic_json
	infos := svc.ProviderInfos()
	if len(infos) != 2 || infos[0].Key != "rss" || infos[1].Key != "generic_json" {
		t.Fatalf("expected slim core providers [rss, generic_json], got %#v", infos)
	}

	// 1. Generic JSON with mount_path, encrypted Bearer token, extended field mapping, and caching
	src, err := svc.Create(SourceInput{
		Slug:            "news",
		Name:            "External Docs",
		Provider:        "generic_json",
		MountPath:       "/docs/",
		Config:          map[string]string{"endpoint": srv.URL + "/json-feed", "items_path": "data.items", "detail_endpoint": srv.URL + "/json-detail/{path}"},
		FieldMapping:    map[string]string{"title": "headline", "body": "content", "group": "section", "group_label": "section_label", "order": "sort_order"},
		Credentials:     map[string]string{"bearer_token": "secret-tok"},
		CacheTTLSeconds: 60,
	})
	if err != nil || !src.HasCredentials || !src.IsMounted() || src.MountPath != "/docs" || !src.IncludeInSitemap {
		t.Fatalf("Create generic_json source: %v %#v", err, src)
	}

	// Duplicate mount_path must be rejected
	if _, err := svc.Create(SourceInput{
		Slug:      "dup-docs",
		Name:      "Dup Docs",
		Provider:  "generic_json",
		MountPath: "/DOCS",
		Config:    map[string]string{"endpoint": srv.URL + "/json-feed"},
	}); err == nil {
		t.Fatal("expected duplicate mount_path to be rejected")
	}

	_, items, err := svc.FetchList("news", 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("FetchList generic_json failed: %v %#v", err, items)
	}
	// Explicit Order should sort intro (1) before install (2)
	if items[0].Slug != "intro" || items[1].Slug != "install" {
		t.Fatalf("expected order sorting [intro, install], got [%s, %s]", items[0].Slug, items[1].Slug)
	}
	if !strings.Contains(items[1].BodyHTML, "<h1>Markdown Title</h1>") || items[1].Group != "getting-started" || items[1].Meta["badge"] != "New" {
		t.Fatalf("unexpected extended fields on item[1]: %#v", items[1])
	}

	beforeHits := hits.Load()
	_, items2, err := svc.FetchList("news", 10)
	if err != nil || len(items2) != 2 || hits.Load() != beforeHits {
		t.Fatalf("expected cache hit without extra upstream call (before=%d after=%d)", beforeHits, hits.Load())
	}

	// Detail endpoint template fetches full detail for nested path
	_, detail, err := svc.FetchDetail("news", "getting-started/install")
	if err != nil || detail == nil || detail.Title != "Install Guide Full" || !strings.Contains(detail.BodyHTML, "<h1>Full Install</h1>") {
		t.Fatalf("FetchDetail nested path failed: err=%v detail=%#v", err, detail)
	}

	// Component rendering uses mount_path (/sub/docs/getting-started/intro), NOT /sources/{slug}
	reg := component.NewRegistry()
	svc.RegisterComponent(reg)
	renderer := component.NewRenderer(reg, nil, nil)
	compHTML, err := renderer.Render("external_source", map[string]any{"slug": "news", "group": "getting-started"}, &component.RenderContext{BasePath: "/sub"})
	if err != nil || !strings.Contains(compHTML, `/sub/docs/getting-started/intro`) || !strings.Contains(compHTML, "Install Guide") {
		t.Fatalf("external_source component failed: %v %s", err, compHTML)
	}
}

func TestRSSAndYouTubeProviderMountPathAndComponent(t *testing.T) {
	const youtubeAtomFeed = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns:yt="http://www.youtube.com/xml/schemas/2015"
      xmlns:media="http://search.yahoo.com/mrss/"
      xmlns="http://www.w3.org/2005/Atom">
  <title>TypeDock Channel</title>
  <entry>
    <id>yt:video:abc123XYZ</id>
    <yt:videoId>abc123XYZ</yt:videoId>
    <title>Building Fast Sites with TypeDock</title>
    <link rel="alternate" href="https://www.youtube.com/watch?v=abc123XYZ"/>
    <author><name>TypeDock Studio</name></author>
    <published>2026-04-10T09:30:00+00:00</published>
    <media:group>
      <media:title>Building Fast Sites with TypeDock</media:title>
      <media:thumbnail url="https://i.ytimg.com/vi/abc123XYZ/hqdefault.jpg" width="480" height="360"/>
      <media:description>Walkthrough of TypeDock themes &amp; components.</media:description>
    </media:group>
  </entry>
  <entry>
    <id>yt:video:noimg999</id>
    <yt:videoId>noimg999</yt:videoId>
    <title>Audio Only Update</title>
    <link rel="alternate" href="https://www.youtube.com/watch?v=noimg999"/>
    <published>2026-04-08T12:00:00Z</published>
    <summary>No thumbnail attached here.</summary>
  </entry>
</feed>`

	const rss2Feed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <channel>
    <title>Engineering Blog</title>
    <item>
      <guid>post-1</guid>
      <title>Release Notes &amp; Roadmap</title>
      <link>https://blog.example.com/release-notes</link>
      <dc:creator>Jane Doe</dc:creator>
      <category>Releases</category>
      <pubDate>Mon, 06 Apr 2026 10:00:00 +0900</pubDate>
      <enclosure url="https://cdn.example.com/cover.jpg" type="image/jpeg" length="12345"/>
      <description><![CDATA[<p>Highlights from the spring release.</p><script>alert(1)</script>]]></description>
    </item>
    <item>
      <guid>post-2</guid>
      <title>Plain Text Announcement</title>
      <link>https://blog.example.com/plain</link>
      <pubDate>Sun, 05 Apr 2026 08:00:00 GMT</pubDate>
      <description>Short update without any image.</description>
    </item>
  </channel>
</rss>`

	var gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAccept = r.Header.Get("Accept")
		switch r.URL.Path {
		case "/youtube.xml":
			w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
			_, _ = w.Write([]byte(youtubeAtomFeed))
		case "/blog.xml":
			w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
			_, _ = w.Write([]byte(rss2Feed))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc := setupExternalTestService(t)

	// 1. YouTube Atom feed: component-only (MountPath == "")
	ytSrc, err := svc.Create(SourceInput{
		Slug:        "youtube",
		Name:        "YouTube Videos",
		Provider:    "rss",
		Config:      map[string]string{"url": srv.URL + "/youtube.xml"},
		Credentials: map[string]string{"bearer_token": "yt-secret"},
	})
	if err != nil {
		t.Fatalf("Create rss source: %v", err)
	}
	if ytSrc.IsMounted() {
		t.Fatal("expected rss source without mount_path to be component-only")
	}

	_, ytItems, err := svc.FetchList("youtube", 10)
	if err != nil {
		t.Fatalf("FetchList youtube: %v", err)
	}
	if !strings.Contains(gotAccept, "application/rss+xml") {
		t.Fatalf("expected RSS Accept header, got %q", gotAccept)
	}
	if len(ytItems) != 2 || ytItems[0].Path != ytItems[0].Slug {
		t.Fatalf("unexpected YouTube items: %+v", ytItems)
	}
	if ytItems[0].Title != "Building Fast Sites with TypeDock" ||
		ytItems[0].URL != "https://www.youtube.com/watch?v=abc123XYZ" ||
		ytItems[0].ImageURL != "https://i.ytimg.com/vi/abc123XYZ/hqdefault.jpg" ||
		ytItems[0].Author != "TypeDock Studio" ||
		!strings.Contains(ytItems[0].Excerpt, "TypeDock themes & components") {
		t.Fatalf("unexpected YouTube item[0]: %+v", ytItems[0])
	}

	// 2. RSS 2.0 feed mounted at /eng-blog
	rssSrc, err := svc.Create(SourceInput{
		Slug:      "eng-blog",
		Name:      "Engineering Blog",
		Provider:  "rss",
		MountPath: "/eng-blog",
		Config:    map[string]string{"url": srv.URL + "/blog.xml"},
	})
	if err != nil || !rssSrc.IsMounted() || rssSrc.MountPath != "/eng-blog" {
		t.Fatalf("Create mounted rss source: err=%v src=%+v", err, rssSrc)
	}
	_, rssItems, err := svc.FetchList("eng-blog", 10)
	if err != nil || len(rssItems) != 2 {
		t.Fatalf("FetchList eng-blog: err=%v items=%+v", err, rssItems)
	}
	if len(rssItems[0].Tags) != 1 || rssItems[0].Tags[0] != "Releases" {
		t.Fatalf("expected RSS category tag [Releases], got %#v", rssItems[0].Tags)
	}
	if strings.Contains(rssItems[0].BodyHTML, "<script") {
		t.Fatalf("expected script tag to be stripped from RSS BodyHTML, got: %s", rssItems[0].BodyHTML)
	}

	// 3. Verify component rendering via real theme.Engine
	reg := component.NewRegistry()
	svc.RegisterComponent(reg)
	themesDir, err := filepath.Abs(filepath.Join("..", "..", "themes"))
	if err != nil {
		t.Fatal(err)
	}
	engine := theme.NewEngine(theme.NewLoader(themesDir, nil, nil), nil, nil, nil)
	renderer := component.NewRenderer(reg, nil, engine)

	cardsHTML, err := renderer.Render("external_source", map[string]any{
		"slug":   "youtube",
		"title":  "Latest Videos",
		"layout": "cards",
	}, &component.RenderContext{BasePath: ""})
	if err != nil {
		t.Fatalf("render cards via theme.Engine: %v", err)
	}
	for _, want := range []string{
		"Latest Videos",
		`href="https://www.youtube.com/watch?v=abc123XYZ" target="_blank" rel="noopener noreferrer"`,
		`src="https://i.ytimg.com/vi/abc123XYZ/hqdefault.jpg"`,
		`td-external-card--text-only`,
	} {
		if !strings.Contains(cardsHTML, want) {
			t.Fatalf("expected cards HTML to contain %q, got:\n%s", want, cardsHTML)
		}
	}

	// Mounted source defaults to internal links at /sub/eng-blog/{path}
	intDefaultHTML, err := renderer.Render("external_source", map[string]any{
		"slug":   "eng-blog",
		"layout": "list",
	}, &component.RenderContext{BasePath: "/sub"})
	if err != nil {
		t.Fatalf("render internal default: %v", err)
	}
	if !strings.Contains(intDefaultHTML, `href="/sub/eng-blog/`) || strings.Contains(intDefaultHTML, `target="_blank"`) {
		t.Fatalf("expected internal links under /sub/eng-blog/, got:\n%s", intDefaultHTML)
	}

	// 4. Update source preserves existing credentials when KeepExistingCredentials=true
	updated, err := svc.Update(ytSrc.ID, SourceInput{
		Name:                    "YouTube Mounted",
		MountPath:               "/videos",
		Config:                  ytSrc.Config,
		KeepExistingCredentials: true,
	})
	if err != nil || !updated.IsMounted() || updated.MountPath != "/videos" || !updated.HasCredentials {
		t.Fatalf("Update failed: err=%v updated=%+v", err, updated)
	}
	creds, err := svc.loadCredentials(updated.ID)
	if err != nil || creds["bearer_token"] != "yt-secret" {
		t.Fatalf("expected credentials preserved on update, got %#v err=%v", creds, err)
	}
}

func TestExternalSourcePersistentL2CacheETagAndRefresh(t *testing.T) {
	var (
		hits         atomic.Int32
		failUpstream atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if failUpstream.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"upstream down"}`))
			return
		}
		if r.Header.Get("If-None-Match") == `"docs-v1"` {
			w.Header().Set("ETag", `"docs-v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"docs-v1"`)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/item/guide" {
			_, _ = w.Write([]byte(`{"id":"1","slug":"guide","title":"Guide","body":"# Cached Guide\n\nWorks even offline."}`))
			return
		}
		_, _ = w.Write([]byte(`[{"id":"1","slug":"guide","title":"Guide","body":"# Cached Guide\n\nWorks even offline."}]`))
	}))
	defer srv.Close()

	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	cfg := core.DefaultConfig(root)
	cfg.DBSQLitePath = filepath.Join(root, "cms.db")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	makeSvc := func() *Service {
		store := cache.NewStore(cacheDir)
		fetcher := cache.NewHTTPFetcher(store, srv.Client(), nil)
		fetcher.StaleRetryCooldown = 0
		svc := NewServiceWithFetcher(database, cfg.AppKey, fetcher)
		svc.HTTPClient = srv.Client()
		return svc
	}

	worker1 := makeSvc()
	src, err := worker1.Create(SourceInput{
		Slug:                   "docs",
		Name:                   "Repo Docs",
		Provider:               "generic_json",
		MountPath:              "/docs",
		Config:                 map[string]string{"endpoint": srv.URL + "/items", "detail_endpoint": srv.URL + "/item/{path}"},
		CacheTTLSeconds:        1,
		RefreshIntervalMinutes: 15,
	})
	if err != nil {
		t.Fatalf("Create source: %v", err)
	}

	// 1. Worker 1 populates L1 + L2
	_, item, err := worker1.FetchDetail("docs", "guide")
	if err != nil || item == nil || !strings.Contains(item.BodyHTML, "Cached Guide") {
		t.Fatalf("worker1 FetchDetail failed: err=%v item=%#v", err, item)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
	}

	// 2. Worker 2 hits L2 disk cache with 0 upstream calls
	worker2 := makeSvc()
	_, item2, err := worker2.FetchDetail("docs", "guide")
	if err != nil || item2 == nil || !strings.Contains(item2.BodyHTML, "Cached Guide") {
		t.Fatalf("worker2 L2 FetchDetail failed: err=%v item=%#v", err, item2)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected worker2 to serve from L2 disk without upstream hit, got %d", hits.Load())
	}

	// 3. Wait for 1s TTL -> conditional ETag -> 304 Not Modified
	time.Sleep(1100 * time.Millisecond)
	_, item3, err := worker2.FetchDetail("docs", "guide")
	if err != nil || item3 == nil || !strings.Contains(item3.BodyHTML, "Cached Guide") {
		t.Fatalf("304 revalidation failed: err=%v item=%#v", err, item3)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 upstream hits after 304, got %d", hits.Load())
	}

	// 4. Stale-If-Error fallback when upstream returns 503
	time.Sleep(1100 * time.Millisecond)
	failUpstream.Store(true)
	_, item4, err := worker2.FetchDetail("docs", "guide")
	if err != nil || item4 == nil || !strings.Contains(item4.BodyHTML, "Cached Guide") {
		t.Fatalf("expected stale-if-error fallback when upstream is 503, got err=%v item=%#v", err, item4)
	}

	// 5. TestSource bypasses cache and surfaces live error while upstream is down
	if _, err := worker2.TestSource(src.ID); err == nil {
		t.Fatal("expected TestSource to bypass cache and report upstream error")
	}

	// 6. RefreshDueSources warms source and records last_refreshed_at (then skips on immediate second run)
	failUpstream.Store(false)
	refreshed, failed, err := worker1.RefreshDueSources(context.Background())
	if err != nil || refreshed != 1 || failed != 0 {
		t.Fatalf("RefreshDueSources first run: refreshed=%d failed=%d err=%v", refreshed, failed, err)
	}
	reloaded, _ := worker1.GetByID(src.ID)
	if reloaded.LastRefreshedAt == "" {
		t.Fatal("expected last_refreshed_at to be recorded after RefreshDueSources")
	}
	refreshed2, failed2, err := worker1.RefreshDueSources(context.Background())
	if err != nil || refreshed2 != 0 || failed2 != 0 {
		t.Fatalf("RefreshDueSources immediate second run should skip: refreshed=%d failed=%d err=%v", refreshed2, failed2, err)
	}

	// 7. ClearSourceCache on worker1 invalidates worker2 via .generation token
	worker1.ClearSourceCache("docs")
	before := hits.Load()
	_, item5, err := worker2.FetchDetail("docs", "guide")
	if err != nil || item5 == nil || hits.Load() <= before {
		t.Fatalf("expected worker2 to refetch after worker1 ClearSourceCache: err=%v hits=%d (before=%d)", err, hits.Load(), before)
	}
}

type mockQueryProvider struct {
	lastQuery QueryParams
}

func (m *mockQueryProvider) Info() ProviderInfo {
	return ProviderInfo{
		Key:             "mock_catalog",
		Label:           "Mock Catalog",
		Mode:            ModeQuery,
		SupportsSitemap: true,
	}
}

func (m *mockQueryProvider) FetchList(ctx *ProviderContext, q QueryParams) (*ListResult, error) {
	m.lastQuery = q
	return &ListResult{
		Items: []Item{
			{ID: "p1", Slug: "p1", Path: "item-" + q.Search, Title: "Catalog Item", Meta: map[string]any{"price": 1980}},
		},
		Total:   120,
		Page:    q.Page,
		PerPage: q.PerPage,
		HasMore: true,
	}, nil
}

func (m *mockQueryProvider) FetchDetail(ctx *ProviderContext, itemPath string) (*Item, error) {
	return &Item{ID: itemPath, Slug: itemPath, Path: itemPath, Title: "Detail " + itemPath}, nil
}

func (m *mockQueryProvider) FetchSitemap(ctx *ProviderContext) ([]SitemapEntry, error) {
	return []SitemapEntry{{Path: "widget-1", LastMod: "2026-05-01T00:00:00Z"}}, nil
}

func TestLongestPrefixMatchQueryModeAndSecrets(t *testing.T) {
	svc := setupExternalTestService(t)
	if err := svc.RegisterProvider(&mockQueryProvider{}); err != nil {
		t.Fatalf("RegisterProvider: %v", err)
	}
	// Core providers cannot be overridden
	if err := svc.RegisterProvider(&rssProvider{}); err == nil {
		t.Fatal("expected overriding core provider rss to fail")
	}

	s1, err := svc.Create(SourceInput{
		Slug:      "docs-v1",
		Name:      "Docs",
		Provider:  "generic_json",
		MountPath: "/docs",
	})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := svc.Create(SourceInput{
		Slug:             "docs-v2",
		Name:             "Docs v2",
		Provider:         "generic_json",
		MountPath:        "/docs/v2",
		RevalidateSecret: "s3cr3t-token",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Longest-prefix matching
	matched, rem, err := svc.MatchMountPath("/docs/v2/getting-started/install")
	if err != nil || matched == nil || matched.ID != s2.ID || rem != "getting-started/install" {
		t.Fatalf("expected longest prefix /docs/v2, got matched=%v rem=%q err=%v", matched, rem, err)
	}
	matchedRoot, remRoot, err := svc.MatchMountPath("/docs")
	if err != nil || matchedRoot == nil || matchedRoot.ID != s1.ID || remRoot != "" {
		t.Fatalf("expected /docs match, got matched=%v rem=%q err=%v", matchedRoot, remRoot, err)
	}

	// VerifyRevalidateSecret constant-time check
	if !VerifyRevalidateSecret(s2, "s3cr3t-token") {
		t.Fatal("expected matching revalidate secret to succeed")
	}
	if VerifyRevalidateSecret(s2, "wrong") || VerifyRevalidateSecret(s1, "") {
		t.Fatal("expected invalid/empty revalidate secret to fail")
	}

	// Query mode source defaults IncludeInSitemap to false unless explicitly enabled
	qSrc, err := svc.Create(SourceInput{
		Slug:      "shop",
		Name:      "Shop",
		Provider:  "mock_catalog",
		MountPath: "/shop",
	})
	if err != nil {
		t.Fatal(err)
	}
	if qSrc.IncludeInSitemap {
		t.Fatal("expected query mode source to default IncludeInSitemap=false")
	}
	_, qRes, err := svc.FetchQuery("shop", QueryParams{Page: 2, PerPage: 20, Search: "shoe"})
	if err != nil || qRes == nil || qRes.Total != 120 || !qRes.HasMore || qRes.Items[0].Path != "item-shoe" {
		t.Fatalf("FetchQuery query mode unexpected result: err=%v res=%#v", err, qRes)
	}
	_, smEntries, err := svc.FetchSitemapEntries("shop")
	if err != nil || len(smEntries) != 1 || smEntries[0].Path != "widget-1" {
		t.Fatalf("FetchSitemapEntries for SitemapProvider failed: err=%v entries=%#v", err, smEntries)
	}
}

type ownedMockProvider struct {
	key      string
	pluginID string
	tag      string
}

func (o *ownedMockProvider) Info() ProviderInfo {
	return ProviderInfo{Key: o.key, Label: o.tag, Mode: ModeCollection, PluginID: o.pluginID}
}

func (o *ownedMockProvider) FetchList(ctx *ProviderContext, q QueryParams) (*ListResult, error) {
	return &ListResult{Items: []Item{{ID: "1", Slug: "one", Path: "one", Title: o.tag}}}, nil
}

func (o *ownedMockProvider) FetchDetail(ctx *ProviderContext, itemPath string) (*Item, error) {
	return &Item{ID: itemPath, Slug: itemPath, Path: itemPath, Title: o.tag}, nil
}

func TestProviderOwnershipAndDuplicateRejection(t *testing.T) {
	svc := setupExternalTestService(t)

	orig := &ownedMockProvider{key: "custom_docs", pluginID: "plugin-a", tag: "orig"}
	if err := svc.RegisterPluginProvider("plugin-a", orig); err != nil {
		t.Fatalf("RegisterPluginProvider plugin-a: %v", err)
	}

	// Another plugin attempting to overwrite the same provider key must be rejected
	rogue := &ownedMockProvider{key: "custom_docs", pluginID: "plugin-b", tag: "rogue"}
	if err := svc.RegisterPluginProvider("plugin-b", rogue); err == nil {
		t.Fatal("expected duplicate provider key registration by plugin-b to fail")
	}

	// Same plugin re-registering without unregistering must also be rejected
	if err := svc.RegisterPluginProvider("plugin-a", orig); err == nil {
		t.Fatal("expected duplicate registration by same owner to fail")
	}

	// Mismatched declared PluginID vs owner must be rejected
	spoofed := &ownedMockProvider{key: "spoofed_docs", pluginID: "plugin-a", tag: "spoofed"}
	if err := svc.RegisterPluginProvider("plugin-b", spoofed); err == nil {
		t.Fatal("expected mismatched plugin_id vs owner to fail")
	}

	// Verify original provider is still intact
	got, ok := svc.GetProvider("custom_docs")
	if !ok || got.Info().Label != "orig" {
		t.Fatalf("expected original provider intact, got ok=%v info=%+v", ok, got)
	}
	if owner, ok := svc.ProviderOwner("custom_docs"); !ok || owner != "plugin-a" {
		t.Fatalf("expected owner plugin-a, got ok=%v owner=%q", ok, owner)
	}

	// Non-owner cannot unregister another plugin's provider
	if err := svc.UnregisterProvider("plugin-b", "custom_docs"); err == nil {
		t.Fatal("expected unregister by non-owner plugin-b to fail")
	}
	if _, ok := svc.GetProvider("custom_docs"); !ok {
		t.Fatal("provider should still be registered after rejected unregister")
	}

	// Owner can unregister cleanly
	if err := svc.UnregisterProvider("plugin-a", "custom_docs"); err != nil {
		t.Fatalf("UnregisterProvider by owner failed: %v", err)
	}
	if _, ok := svc.GetProvider("custom_docs"); ok {
		t.Fatal("expected provider to be removed after owner unregister")
	}
}

func TestWarmSourceRefreshesDetailsAndInvalidatesOtherWorkers(t *testing.T) {
	var (
		version      atomic.Int32
		detailHits   atomic.Int32
		notModHits   atomic.Int32
		failUpstream atomic.Bool
	)
	version.Store(1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failUpstream.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/list":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"list-v1"`)
			if r.Header.Get("If-None-Match") == `"list-v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = w.Write([]byte(`{"items":[
				{"id":"install","slug":"install","title":"Install Guide"},
				{"id":"unchanged","slug":"unchanged","title":"Unchanged Guide"}
			]}`))
		case "/detail/install":
			detailHits.Add(1)
			v := version.Load()
			etag := `"install-v1"`
			body := `{"id":"install","slug":"install","title":"Install v1","content":"<p>Old Install Body</p>"}`
			if v >= 2 {
				etag = `"install-v2"`
				body = `{"id":"install","slug":"install","title":"Install v2","content":"<p>Updated Install Body v2</p>"}`
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", etag)
			if r.Header.Get("If-None-Match") == etag {
				notModHits.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = w.Write([]byte(body))
		case "/detail/unchanged":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"unchanged-v1"`)
			if r.Header.Get("If-None-Match") == `"unchanged-v1"` {
				notModHits.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = w.Write([]byte(`{"id":"unchanged","slug":"unchanged","title":"Unchanged","content":"<p>Same Body</p>"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = filepath.Join(tmp, "shared.db")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(tmp, "cache")
	// Simulate two separate FastCGI worker processes sharing the same L2 cache directory and DB
	workerA := NewServiceWithFetcher(database, cfg.AppKey, cache.NewHTTPFetcher(cache.NewStore(cacheDir), srv.Client(), nil))
	workerB := NewServiceWithFetcher(database, cfg.AppKey, cache.NewHTTPFetcher(cache.NewStore(cacheDir), srv.Client(), nil))

	_, err = workerA.Create(SourceInput{
		Slug:            "docs-sync",
		Name:            "Docs Sync",
		Provider:        "generic_json",
		MountPath:       "/docs-sync",
		CacheTTLSeconds: 600,
		Config: map[string]string{
			"endpoint":        srv.URL + "/list",
			"detail_endpoint": srv.URL + "/detail/{path}",
			"items_path":      "items",
		},
		FieldMapping: map[string]string{
			"body": "content",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Both workers prime their own L1 parsed + L1/L2 HTTP caches with v1
	if _, detA, err := workerA.FetchDetail("docs-sync", "install"); err != nil || detA == nil || !strings.Contains(detA.BodyHTML, "Old Install Body") {
		t.Fatalf("workerA v1 detail failed: err=%v det=%#v", err, detA)
	}
	if _, _, err := workerA.FetchDetail("docs-sync", "unchanged"); err != nil {
		t.Fatalf("workerA unchanged detail failed: %v", err)
	}
	if _, detB, err := workerB.FetchDetail("docs-sync", "install"); err != nil || detB == nil || !strings.Contains(detB.BodyHTML, "Old Install Body") {
		t.Fatalf("workerB v1 detail failed: err=%v det=%#v", err, detB)
	}

	// Upstream updates install detail to v2; workerA runs WarmSource (e.g. webhook warm=1)
	version.Store(2)
	if count, err := workerA.WarmSource("docs-sync"); err != nil || count != 2 {
		t.Fatalf("workerA WarmSource failed: count=%d err=%v", count, err)
	}

	// WorkerA must immediately serve updated v2 detail
	if _, detA2, err := workerA.FetchDetail("docs-sync", "install"); err != nil || detA2 == nil || !strings.Contains(detA2.BodyHTML, "Updated Install Body v2") {
		t.Fatalf("workerA expected updated v2 detail after WarmSource, got err=%v det=%#v", err, detA2)
	}

	// WorkerB (separate L1 cache) MUST also observe the .generation bump and immediately serve v2
	if _, detB2, err := workerB.FetchDetail("docs-sync", "install"); err != nil || detB2 == nil || !strings.Contains(detB2.BodyHTML, "Updated Install Body v2") {
		t.Fatalf("workerB expected updated v2 detail after workerA WarmSource, got err=%v det=%#v", err, detB2)
	}

	// Unchanged detail page should have been conditionally revalidated via 304 Not Modified
	if notModHits.Load() < 1 {
		t.Fatalf("expected at least 1 conditional 304 hit for unchanged detail, got %d", notModHits.Load())
	}

	// If upstream goes down, WarmSource/MarkStale must preserve stale-if-error fallback
	failUpstream.Store(true)
	if _, err := workerA.WarmSource("docs-sync"); err != nil {
		t.Fatalf("expected WarmSource to survive upstream outage via stale-if-error, got %v", err)
	}
	if _, detStale, err := workerB.FetchDetail("docs-sync", "install"); err != nil || detStale == nil || !strings.Contains(detStale.BodyHTML, "Updated Install Body v2") {
		t.Fatalf("expected stale-if-error fallback to serve v2 body during outage, got err=%v det=%#v", err, detStale)
	}
}
