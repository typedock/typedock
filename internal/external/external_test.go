package external

import (
	"encoding/base64"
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
		switch {
		case r.URL.Path == "/json-feed":
			if r.Header.Get("Authorization") != "Bearer secret-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"items":[{"id":"1","slug":"hello-ext","headline":"Hello External","content":"# Markdown Title\n\nBody text."}]}}`))
		case r.URL.Path == "/wp-json/wp/v2/posts":
			_, _ = w.Write([]byte(`[{"id":42,"slug":"wp-post","link":"https://wp.example/wp-post","date_gmt":"2026-01-01T00:00:00","title":{"rendered":"WP Article"},"excerpt":{"rendered":"<p>Summary</p>"},"content":{"rendered":"<p>Full WP HTML</p>"}}]`))
		case strings.HasPrefix(r.URL.Path, "/repos/org/repo/issues"):
			_, _ = w.Write([]byte(`[{"number":7,"title":"Release v1.0","body":"**Awesome** release!","html_url":"https://github.com/org/repo/issues/7","created_at":"2026-02-01T00:00:00Z","user":{"login":"alice"}}]`))
		case strings.HasPrefix(r.URL.Path, "/spaces/sp1/environments/master/entries"):
			_, _ = w.Write([]byte(`{"items":[{"sys":{"id":"cf1","createdAt":"2026-03-01T00:00:00Z"},"fields":{"title":"Contentful Entry","slug":"cf-entry","body":"Hello from Contentful"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc := setupExternalTestService(t)

	// 1. Generic JSON with encrypted Bearer token + dot-path + field mapping + caching
	src, err := svc.Create(SourceInput{
		Slug:            "news",
		Name:            "External News",
		Provider:        "generic_json",
		Config:          map[string]string{"endpoint": srv.URL + "/json-feed", "items_path": "data.items"},
		FieldMapping:    map[string]string{"title": "headline", "body": "content"},
		Credentials:     map[string]string{"bearer_token": "secret-tok"},
		CacheTTLSeconds: 60,
	})
	if err != nil || !src.HasCredentials || !src.ExposePages {
		t.Fatalf("Create generic_json source: %v %#v", err, src)
	}

	_, items, err := svc.FetchList("news", 10)
	if err != nil || len(items) != 1 || items[0].Title != "Hello External" || !strings.Contains(items[0].BodyHTML, "<h1>Markdown Title</h1>") {
		t.Fatalf("FetchList generic_json failed: %v %#v", err, items)
	}
	beforeHits := hits.Load()
	// Second call must hit in-memory TTL cache
	_, items2, err := svc.FetchList("news", 10)
	if err != nil || len(items2) != 1 || hits.Load() != beforeHits {
		t.Fatalf("expected cache hit without extra upstream call (before=%d after=%d)", beforeHits, hits.Load())
	}

	// Component rendering (fallback renderer when Exec == nil)
	reg := component.NewRegistry()
	svc.RegisterComponent(reg)
	renderer := component.NewRenderer(reg, nil, nil)
	compHTML, err := renderer.Render("external_source", map[string]any{"slug": "news"}, &component.RenderContext{BasePath: "/sub"})
	if err != nil || !strings.Contains(compHTML, `/sub/sources/news/hello-ext`) || !strings.Contains(compHTML, "Hello External") {
		t.Fatalf("external_source component failed: %v %s", err, compHTML)
	}

	// 2. WordPress REST
	_, err = svc.Create(SourceInput{
		Slug:     "wp",
		Name:     "WP Feed",
		Provider: "wordpress_rest",
		Config:   map[string]string{"base_url": srv.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, wpItem, err := svc.FetchDetail("wp", "wp-post")
	if err != nil || wpItem == nil || wpItem.Title != "WP Article" || !strings.Contains(wpItem.BodyHTML, "Full WP HTML") {
		t.Fatalf("wordpress_rest detail failed: %v %#v", err, wpItem)
	}

	// 3. GitHub Issues
	_, err = svc.Create(SourceInput{
		Slug:     "changelog",
		Name:     "Changelog",
		Provider: "github_issues",
		Config:   map[string]string{"api_base": srv.URL, "repo": "org/repo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, ghItems, err := svc.FetchList("changelog", 10)
	if err != nil || len(ghItems) != 1 || !strings.Contains(ghItems[0].BodyHTML, "<strong>Awesome</strong>") {
		t.Fatalf("github_issues failed: %v %#v", err, ghItems)
	}

	// 4. Contentful
	_, err = svc.Create(SourceInput{
		Slug:        "cf",
		Name:        "Contentful",
		Provider:    "contentful",
		Config:      map[string]string{"api_base": srv.URL, "space_id": "sp1"},
		Credentials: map[string]string{"access_token": "cf-tok"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, cfItems, err := svc.FetchList("cf", 10)
	if err != nil || len(cfItems) != 1 || cfItems[0].Title != "Contentful Entry" {
		t.Fatalf("contentful failed: %v %#v", err, cfItems)
	}
}

func TestRSSAndYouTubeProviderExposePagesAndComponent(t *testing.T) {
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

	// 1. YouTube Atom feed: ExposePages defaults to false for rss
	ytSrc, err := svc.Create(SourceInput{
		Slug:     "youtube",
		Name:     "YouTube Videos",
		Provider: "rss",
		Config:   map[string]string{"url": srv.URL + "/youtube.xml"},
	})
	if err != nil {
		t.Fatalf("Create rss source: %v", err)
	}
	if ytSrc.ExposePages {
		t.Fatal("expected rss source to default to ExposePages=false")
	}

	_, ytItems, err := svc.FetchList("youtube", 10)
	if err != nil {
		t.Fatalf("FetchList youtube: %v", err)
	}
	if !strings.Contains(gotAccept, "application/rss+xml") {
		t.Fatalf("expected RSS Accept header, got %q", gotAccept)
	}
	if len(ytItems) != 2 {
		t.Fatalf("expected 2 YouTube items, got %d", len(ytItems))
	}
	if ytItems[0].Title != "Building Fast Sites with TypeDock" ||
		ytItems[0].URL != "https://www.youtube.com/watch?v=abc123XYZ" ||
		ytItems[0].ImageURL != "https://i.ytimg.com/vi/abc123XYZ/hqdefault.jpg" ||
		ytItems[0].Author != "TypeDock Studio" ||
		!strings.Contains(ytItems[0].Excerpt, "TypeDock themes & components") {
		t.Fatalf("unexpected YouTube item[0]: %+v", ytItems[0])
	}
	if ytItems[1].ImageURL != "" {
		t.Fatalf("expected empty ImageURL for item without thumbnail, got %q", ytItems[1].ImageURL)
	}

	// 2. RSS 2.0 feed with explicit ExposePages=true
	exposeTrue := true
	rssSrc, err := svc.Create(SourceInput{
		Slug:        "eng-blog",
		Name:        "Engineering Blog",
		Provider:    "rss",
		Config:      map[string]string{"url": srv.URL + "/blog.xml"},
		ExposePages: &exposeTrue,
	})
	if err != nil || !rssSrc.ExposePages {
		t.Fatalf("Create rss source with ExposePages=true: err=%v src=%+v", err, rssSrc)
	}
	_, rssItems, err := svc.FetchList("eng-blog", 10)
	if err != nil || len(rssItems) != 2 {
		t.Fatalf("FetchList eng-blog: err=%v items=%+v", err, rssItems)
	}
	if rssItems[0].Title != "Release Notes & Roadmap" ||
		rssItems[0].ImageURL != "https://cdn.example.com/cover.jpg" ||
		rssItems[0].Author != "Jane Doe" ||
		!strings.HasPrefix(rssItems[0].PublishedAt, "2026-04-06T") {
		t.Fatalf("unexpected RSS item[0]: %+v", rssItems[0])
	}
	if strings.Contains(rssItems[0].BodyHTML, "<script") {
		t.Fatalf("expected script tag to be stripped from RSS BodyHTML, got: %s", rssItems[0].BodyHTML)
	}

	// 3. Verify component EditorSchema & rendering via real theme.Engine (themes/default/components/external-source.html)
	reg := component.NewRegistry()
	svc.RegisterComponent(reg)
	def := reg.Get("external_source")
	if def == nil || len(def.Params) < 5 {
		t.Fatalf("expected external_source component with Params schema, got %+v", def)
	}

	themesDir, err := filepath.Abs(filepath.Join("..", "..", "themes"))
	if err != nil {
		t.Fatal(err)
	}
	engine := theme.NewEngine(theme.NewLoader(themesDir, nil, nil), nil, nil, nil)
	renderer := component.NewRenderer(reg, nil, engine)

	// 3a. Component-only RSS source (ExposePages=false) -> defaults to external links + cards with text-only card when no image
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
		`Audio Only Update`,
	} {
		if !strings.Contains(cardsHTML, want) {
			t.Fatalf("expected cards HTML to contain %q, got:\n%s", want, cardsHTML)
		}
	}
	// Only 1 image element should exist (the second card must be text-only with no placeholder image)
	if strings.Count(cardsHTML, "td-external-card-media") != 1 {
		t.Fatalf("expected exactly 1 card media block (second card text-only), got %d:\n%s", strings.Count(cardsHTML, "td-external-card-media"), cardsHTML)
	}

	// 3b. Explicit link_mode="external" on a source with ExposePages=true
	extOverrideHTML, err := renderer.Render("external_source", map[string]any{
		"slug":      "eng-blog",
		"layout":    "list",
		"link_mode": "external",
	}, &component.RenderContext{BasePath: "/sub"})
	if err != nil {
		t.Fatalf("render list override: %v", err)
	}
	if !strings.Contains(extOverrideHTML, `href="https://blog.example.com/release-notes" target="_blank" rel="noopener noreferrer"`) {
		t.Fatalf("expected explicit external link_mode to link externally, got:\n%s", extOverrideHTML)
	}

	// 3c. Default link_mode on source with ExposePages=true -> internal links
	intDefaultHTML, err := renderer.Render("external_source", map[string]any{
		"slug":   "eng-blog",
		"layout": "list",
	}, &component.RenderContext{BasePath: "/sub"})
	if err != nil {
		t.Fatalf("render internal default: %v", err)
	}
	if !strings.Contains(intDefaultHTML, `href="/sub/sources/eng-blog/`) || strings.Contains(intDefaultHTML, `target="_blank"`) {
		t.Fatalf("expected internal links by default when ExposePages=true, got:\n%s", intDefaultHTML)
	}

	// 3d. SetExposePages toggle persists cleanly
	if err := svc.SetExposePages(ytSrc.ID, true); err != nil {
		t.Fatalf("SetExposePages: %v", err)
	}
	reloaded, err := svc.GetByID(ytSrc.ID)
	if err != nil || reloaded == nil || !reloaded.ExposePages {
		t.Fatalf("expected reloaded source to have ExposePages=true, got %+v err=%v", reloaded, err)
	}
}

func TestExternalSourcePersistentL2CacheETagAndStaleIfError(t *testing.T) {
	var (
		hits         atomic.Int32
		failUpstream atomic.Bool
	)
	docContent := base64.StdEncoding.EncodeToString([]byte("# Cached Guide\n\nWorks even offline."))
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
		if strings.HasSuffix(r.URL.Path, "/contents/docs/guide.md") {
			_, _ = w.Write([]byte(`{"name":"guide.md","path":"docs/guide.md","encoding":"base64","content":"` + docContent + `","html_url":"https://github.com/org/repo/blob/main/docs/guide.md"}`))
			return
		}
		_, _ = w.Write([]byte(`[{"name":"guide.md","path":"docs/guide.md","type":"file","html_url":"https://github.com/org/repo/blob/main/docs/guide.md"}]`))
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
		fetcher.StaleRetryCooldown = 0 // allow immediate stale re-check in test
		svc := NewServiceWithFetcher(database, cfg.AppKey, fetcher)
		svc.HTTPClient = srv.Client()
		return svc
	}

	worker1 := makeSvc()
	src, err := worker1.Create(SourceInput{
		Slug:            "docs",
		Name:            "Repo Docs",
		Provider:        "github_docs",
		Config:          map[string]string{"api_base": srv.URL, "repo": "org/repo", "path": "docs"},
		CacheTTLSeconds: 1,
	})
	if err != nil {
		t.Fatalf("Create github_docs: %v", err)
	}

	// 1. Worker 1 populates L1 + L2
	_, item, err := worker1.FetchDetail("docs", "guide")
	if err != nil || item == nil || !strings.Contains(item.BodyHTML, "Cached Guide") {
		t.Fatalf("worker1 FetchDetail failed: err=%v item=%#v", err, item)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
	}

	// 2. Worker 2 (fresh process / FastCGI worker) hits L2 disk cache with 0 upstream calls
	worker2 := makeSvc()
	_, item2, err := worker2.FetchDetail("docs", "guide")
	if err != nil || item2 == nil || !strings.Contains(item2.BodyHTML, "Cached Guide") {
		t.Fatalf("worker2 L2 FetchDetail failed: err=%v item=%#v", err, item2)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected worker2 to serve from L2 disk without upstream hit, got %d", hits.Load())
	}

	// 3. Wait for 1s TTL to expire -> conditional ETag -> 304 Not Modified
	time.Sleep(1100 * time.Millisecond)
	_, item3, err := worker2.FetchDetail("docs", "guide")
	if err != nil || item3 == nil || !strings.Contains(item3.BodyHTML, "Cached Guide") {
		t.Fatalf("304 revalidation failed: err=%v item=%#v", err, item3)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 upstream hits after 304, got %d", hits.Load())
	}

	// 4. Wait for TTL to expire while upstream is 503 -> Stale-If-Error fallback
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

	// 6. ClearSourceCache on worker1 invalidates worker2's L1 & L2 via .generation token
	failUpstream.Store(false)
	worker1.ClearSourceCache("docs")
	before := hits.Load()
	_, item5, err := worker2.FetchDetail("docs", "guide")
	if err != nil || item5 == nil || hits.Load() <= before {
		t.Fatalf("expected worker2 to refetch after worker1 ClearSourceCache: err=%v hits=%d (before=%d)", err, hits.Load(), before)
	}
}
