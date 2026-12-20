package search

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
)

type searchTestEnv struct {
	cfg    *core.Config
	db     *db.DB
	site   *content.SiteService
	posts  *content.PostService
	cats   *content.CategoryService
	tags   *content.TagService
	ext    *external.Service
	store  *cache.Store
	search *Service
}

func newSearchTestEnv(t *testing.T) *searchTestEnv {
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
	site := content.NewSiteService(database)
	posts := content.NewPostService(database)
	cats := content.NewCategoryService(database)
	tags := content.NewTagService(database)
	store := cache.NewStore("")
	ext := external.NewServiceWithFetcher(database, cfg.AppKey, cache.NewHTTPFetcher(store, nil, nil))
	return &searchTestEnv{
		cfg:    cfg,
		db:     database,
		site:   site,
		posts:  posts,
		cats:   cats,
		tags:   tags,
		ext:    ext,
		store:  store,
		search: NewService(posts, cats, tags, site, ext, nil, store),
	}
}

func TestNativeSearchFiltersSnippetsAndPagination(t *testing.T) {
	env := newSearchTestEnv(t)
	cat, err := env.cats.CreateInLocale("en", "Tech", "tech", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := env.tags.CreateInLocale("en", "Go", "go")
	if err != nil {
		t.Fatal(err)
	}

	p1, err := env.posts.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "FastCGI on Shared Hosting", Slug: "fastcgi",
		Body:        `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"This article explains deployment options on minimal shared hosting accounts and runs as an Apache mod_fcgid FastCGI binary on shared hosting with detailed setup notes, process limits, and troubleshooting pointers for beginners."}]}]}`,
		CategoryIDs: []string{cat.ID}, TagIDs: []string{tag.ID}, PublishedAt: "2026-01-02T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.posts.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Older FastCGI Note", Slug: "older",
		Body:        `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Older FastCGI deployment guide."}]}]}`,
		CategoryIDs: []string{cat.ID}, PublishedAt: "2026-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	parent, err := env.posts.Create(content.PostInput{
		PostType: "page", Status: "published", Title: "Docs Root", Slug: "docs",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Documentation landing."}]}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.posts.Create(content.PostInput{
		PostType: "page", Status: "published", Title: "Install Guide", Slug: "install", ParentID: parent.ID,
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Install fastcgi runtime."}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.posts.Create(content.PostInput{
		PostType: "page", Status: "published", Title: "Other Page", Slug: "other",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Unrelated page."}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.posts.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "日本語の検索テスト", Slug: "jp",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"日本語の本文です。"}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	gatedBody := `{"type":"doc","content":[` +
		`{"type":"paragraph","content":[{"type":"text","text":"VisibleFast public teaser."}]},` +
		`{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"scopes":["plan:pro"]}}},` +
		`{"type":"paragraph","content":[{"type":"text","text":"HiddenFastSecret protected body."}]}]}`
	if _, err := env.posts.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Gated FastCGI Post", Slug: "gated", Body: gatedBody,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.posts.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Markdown Only", Slug: "markdown-only",
		BodyMarkdown: "OnlyInMarkdown body text.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.posts.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Visible JSON Post", Slug: "visible-json",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Visible wording only."}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := env.search.Search(context.Background(), Params{Query: "FastCGI", Scope: ScopeAll, Sort: SortNewest, Page: 1, Limit: 10, Locale: "en"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if res.Total != 4 || len(res.Items) != 4 {
		t.Fatalf("expected 4 fastcgi results, got total=%d items=%+v", res.Total, res.Items)
	}
	var p1Item *Item
	for i := range res.Items {
		if res.Items[i].ID == p1.ID {
			p1Item = &res.Items[i]
		}
	}
	if p1Item == nil {
		t.Fatalf("expected fastcgi post in results")
	}
	if !strings.Contains(p1Item.Snippet, "FastCGI") || !strings.Contains(p1Item.Snippet, "...") {
		t.Fatalf("expected KWIC snippet with context/ellipsis, got %q", p1Item.Snippet)
	}
	for _, item := range res.Items {
		if strings.Contains(item.Snippet, "HiddenFastSecret") {
			t.Fatalf("gated secret leaked into search snippet: %q", item.Snippet)
		}
	}

	oldest, err := env.search.Search(context.Background(), Params{Query: "fastcgi", Scope: ScopeAll, Sort: SortOldest, Page: 1, Limit: 10, Locale: "en"})
	if err != nil {
		t.Fatal(err)
	}
	if len(oldest.Items) == 0 || oldest.Items[0].Title != "Older FastCGI Note" {
		t.Fatalf("expected oldest first, got %+v", oldest.Items)
	}

	// q empty + category/tag/parent filters still execute.
	catRes, err := env.search.Search(context.Background(), Params{Scope: ScopeAll, Category: "tech", Page: 1, Limit: 10, Locale: "en"})
	if err != nil || catRes.Total != 2 {
		t.Fatalf("category-only search total=%d err=%v", catRes.Total, err)
	}
	tagRes, err := env.search.Search(context.Background(), Params{Scope: ScopeAll, Tag: "go", Page: 1, Limit: 10, Locale: "en"})
	if err != nil || tagRes.Total != 1 || tagRes.Items[0].ID != p1.ID {
		t.Fatalf("tag-only search total=%d err=%v", tagRes.Total, err)
	}
	parentRes, err := env.search.Search(context.Background(), Params{Scope: ScopePage, Parent: "docs", Page: 1, Limit: 10, Locale: "en"})
	if err != nil || len(parentRes.Items) != 2 {
		t.Fatalf("parent search total=%d err=%v items=%+v", parentRes.Total, err, parentRes.Items)
	}
	for _, item := range parentRes.Items {
		if item.Title == "Other Page" {
			t.Fatalf("parent filter leaked unrelated page")
		}
	}

	// Min-length validation: 1 ASCII char rejected, 1 Japanese char accepted.
	asciiShort, err := env.search.Search(context.Background(), Params{Query: "a", Scope: ScopeAll, Page: 1, Limit: 10, Locale: "en"})
	if err != nil || len(asciiShort.Items) != 0 {
		t.Fatalf("1-char ASCII query should return no results, got %+v err=%v", asciiShort.Items, err)
	}
	jp, err := env.search.Search(context.Background(), Params{Query: "語", Scope: ScopeAll, Page: 1, Limit: 10, Locale: "en"})
	if err != nil || len(jp.Items) != 1 {
		t.Fatalf("1-char multibyte query should match, got %d err=%v", len(jp.Items), err)
	}

	// Gated secret keyword must never match public search.
	secret, err := env.search.Search(context.Background(), Params{Query: "HiddenFastSecret", Scope: ScopeAll, Page: 1, Limit: 10, Locale: "en"})
	if err != nil || len(secret.Items) != 0 {
		t.Fatalf("gated secret matched public search: %+v err=%v", secret.Items, err)
	}

	// Markdown-only public_text and Tiptap JSON body handling.
	mdOnly, err := env.search.Search(context.Background(), Params{Query: "OnlyInMarkdown", Scope: ScopeAll, Page: 1, Limit: 10, Locale: "en"})
	if err != nil || len(mdOnly.Items) != 1 {
		t.Fatalf("markdown-only public_text missing from search: items=%+v err=%v", mdOnly.Items, err)
	}
	jsonMeta, err := env.search.Search(context.Background(), Params{Query: "paragraph", Scope: ScopeAll, Page: 1, Limit: 10, Locale: "en"})
	if err != nil || len(jsonMeta.Items) != 0 {
		t.Fatalf("Tiptap JSON node metadata matched public search: items=%+v err=%v", jsonMeta.Items, err)
	}

	// NoCount / LIMIT N+1 pagination.
	page1, err := env.search.Search(context.Background(), Params{Query: "fastcgi", Scope: ScopeAll, Page: 1, Limit: 1, Locale: "en", NoCount: true})
	if err != nil || len(page1.Items) != 1 || !page1.HasMore {
		t.Fatalf("expected has_more page1, got items=%d has_more=%v err=%v", len(page1.Items), page1.HasMore, err)
	}
}

type fakeCapability struct {
	mu      sync.Mutex
	calls   []map[string]any
	handled bool
	hasMore bool
	fail    bool
	items   []any
}

func (f *fakeCapability) HasCapability(name string) bool { return name == SearchCapability }
func (f *fakeCapability) CapabilityOwner(name string) (string, string, bool) {
	return "meili", "Meilisearch", name == SearchCapability
}
func (f *fakeCapability) CallCapabilityContext(_ context.Context, name string, payload map[string]any) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, payload)
	if f.fail {
		return nil, errors.New("provider down")
	}
	if !f.handled {
		return map[string]any{"handled": false}, nil
	}
	items := f.items
	if items == nil {
		items = []any{}
	}
	return map[string]any{"handled": true, "items": items, "has_more": f.hasMore}, nil
}

func TestSearchProviderDelegationFallbackAndCache(t *testing.T) {
	env := newSearchTestEnv(t)
	if _, err := env.posts.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Core Match", Slug: "core",
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"fallback keyword"}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeCapability{
		handled: true,
		items: []any{map[string]any{
			"id": "provider-1", "type": "post", "title": "Provider Result", "url": "/provider-result",
			"snippet": "provider snippet", "categories": []any{}, "tags": []any{"x"},
		}},
	}
	env.search.Plugins = fake

	res, err := env.search.Search(context.Background(), Params{Query: "Delegated", Scope: ScopeAll, Group: "guides", Page: 1, Limit: 5, Locale: "en"})
	if err != nil || len(res.Items) != 1 || res.Meta.Provider != "meili" || res.Meta.Cached {
		t.Fatalf("provider search result unexpected: %+v err=%v", res, err)
	}
	if res.Items[0].Title != "Provider Result" || len(res.Items[0].Tags) != 1 || !res.Items[0].ResolvedURL {
		t.Fatalf("provider item conversion failed: %+v", res.Items[0])
	}
	if fake.calls[0]["query"] != "delegated" || fake.calls[0]["action"] != "search" || fake.calls[0]["locale"] != "en" || fake.calls[0]["group"] != "guides" {
		t.Fatalf("unexpected provider payload: %#v", fake.calls[0])
	}
	again, err := env.search.Search(context.Background(), Params{Query: "delegated", Scope: ScopeAll, Group: "guides", Page: 1, Limit: 5, Locale: "en"})
	if err != nil || !again.Meta.Cached || len(fake.calls) != 1 {
		t.Fatalf("expected cached provider response without second call: calls=%d meta=%+v err=%v", len(fake.calls), again.Meta, err)
	}

	// Provider returns handled:false -> core fallback.
	fake.handled = false
	res, err = env.search.Search(context.Background(), Params{Query: "fallback keyword", Scope: ScopeAll, Page: 1, Limit: 5, Locale: "en"})
	if err != nil || res.Meta.Provider != "core" || len(res.Items) != 1 || res.Items[0].Title != "Core Match" {
		t.Fatalf("handled:false fallback failed: %+v err=%v", res, err)
	}

	// Provider failure -> core fallback.
	fake.fail = true
	res, err = env.search.Search(context.Background(), Params{Query: "core", Scope: ScopeAll, Page: 1, Limit: 5, Locale: "en"})
	if err != nil || res.Meta.Provider != "core" || len(res.Items) != 1 {
		t.Fatalf("provider error fallback failed: %+v err=%v", res, err)
	}

	// MaxPage caps has_more even when the provider advertises another page.
	capFake := &fakeCapability{
		handled: true, hasMore: true,
		items: []any{map[string]any{"id": "cap", "type": "post", "title": "Cap", "url": "/sub/ja/cap"}},
	}
	env.search.Plugins = capFake
	env.search.Invalidate()
	pageCap, err := env.search.Search(context.Background(), Params{Query: "cap", Scope: ScopePost, Page: MaxPage, Limit: 1, Locale: "ja"})
	if err != nil || pageCap.HasMore || !pageCap.Items[0].ResolvedURL {
		t.Fatalf("expected has_more=false at MaxPage and resolved provider URL, got items=%+v meta=%+v err=%v", pageCap.Items, pageCap.Meta, err)
	}
}

type fakeSourceProvider struct {
	key       string
	mode      string
	mu        sync.Mutex
	lists     int
	lastQuery external.QueryParams
	items     []external.Item
}

func (p *fakeSourceProvider) Info() external.ProviderInfo {
	return external.ProviderInfo{Key: p.key, Label: p.key, Mode: p.mode, PluginID: "test"}
}
func (p *fakeSourceProvider) FetchList(_ *external.ProviderContext, q external.QueryParams) (*external.ListResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lists++
	p.lastQuery = q
	items := p.items
	if q.Search != "" {
		filtered := make([]external.Item, 0)
		for _, it := range items {
			if strings.Contains(strings.ToLower(it.Title+" "+it.Excerpt), strings.ToLower(q.Search)) {
				filtered = append(filtered, it)
			}
		}
		items = filtered
	}
	return &external.ListResult{Items: items, Total: len(items), Page: max(1, q.Page), PerPage: q.PerPage}, nil
}
func (p *fakeSourceProvider) FetchDetail(_ *external.ProviderContext, itemPath string) (*external.Item, error) {
	return nil, nil
}
func (p *fakeSourceProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lists
}

func TestExternalCollectionCacheOnlyAndQueryRateLimit(t *testing.T) {
	env := newSearchTestEnv(t)
	colProv := &fakeSourceProvider{
		key: "fake_collection", mode: external.ModeCollection,
		items: []external.Item{
			{ID: "1", Path: "getting-started", Title: "Getting Started Guide", Excerpt: "Guide excerpt", BodyHTML: "<p>Guide body</p>", PublishedAt: "2020-01-01", Tags: []string{"guide"}},
			{ID: "2", Path: "newer-guide", Title: "Newer Guide", Excerpt: "Newer guide excerpt", BodyHTML: "<p>New guide body</p>", PublishedAt: "2026-01-01", Tags: []string{"guide"}},
		},
	}
	if err := env.ext.RegisterPluginProvider("test", colProv); err != nil {
		t.Fatal(err)
	}
	src, err := env.ext.Create(external.SourceInput{
		Name: "Docs", Slug: "docs", Provider: "fake_collection", Status: "active", MountPath: "/docs",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !src.Searchable {
		t.Fatalf("expected mounted collection source default searchable=true")
	}

	cold, err := env.search.Search(context.Background(), Params{Query: "guide", Scope: "source:docs", Page: 1, Limit: 5, Locale: "en"})
	if err != nil || !cold.Meta.CacheCold || len(cold.Items) != 0 || colProv.calls() != 0 {
		t.Fatalf("expected cache-only cold result with zero HTTP calls, got %+v calls=%d err=%v", cold.Meta, colProv.calls(), err)
	}

	if _, _, err := env.ext.FetchCollection("docs"); err != nil {
		t.Fatalf("FetchCollection: %v", err)
	}
	if colProv.calls() != 1 {
		t.Fatalf("expected 1 provider fetch after warm, got %d", colProv.calls())
	}

	warm, err := env.search.Search(context.Background(), Params{Query: "guide", Scope: "source:docs", Page: 1, Limit: 5, Locale: "en"})
	if err != nil || warm.Meta.CacheCold || len(warm.Items) != 2 {
		t.Fatalf("expected cached collection search hit, got %+v items=%+v err=%v", warm.Meta, warm.Items, err)
	}
	if colProv.calls() != 1 {
		t.Fatalf("search must not trigger external HTTP, calls=%d", colProv.calls())
	}
	if warm.Items[0].Title != "Newer Guide" {
		t.Fatalf("expected newest default sort, got %+v", warm.Items)
	}
	if !strings.Contains(warm.Items[0].Snippet, "Newer") {
		t.Fatalf("expected snippet from cached item, got %q", warm.Items[0].Snippet)
	}
	oldest, err := env.search.Search(context.Background(), Params{Query: "guide", Scope: "source:docs", Sort: SortOldest, Page: 1, Limit: 5, Locale: "en"})
	if err != nil || len(oldest.Items) != 2 || oldest.Items[0].Title != "Getting Started Guide" {
		t.Fatalf("expected oldest sort in collection search, got %+v err=%v", oldest.Items, err)
	}

	// Query mode defaults OFF and is not called from scope=all.
	queryProv := &fakeSourceProvider{
		key: "fake_query", mode: external.ModeQuery,
		items: []external.Item{{ID: "q1", Path: "item-1", Title: "Searchable Item", Excerpt: "item excerpt"}},
	}
	if err := env.ext.RegisterPluginProvider("test", queryProv); err != nil {
		t.Fatal(err)
	}
	qsrc, err := env.ext.Create(external.SourceInput{
		Name: "Shop", Slug: "shop", Provider: "fake_query", Status: "active", MountPath: "/shop",
	})
	if err != nil {
		t.Fatal(err)
	}
	if qsrc.Searchable {
		t.Fatalf("query-mode source should default searchable=false")
	}
	if _, err := env.search.Search(context.Background(), Params{Query: "item", Scope: ScopeAll, Page: 1, Limit: 5, Locale: "en"}); err != nil {
		t.Fatal(err)
	}
	if queryProv.calls() != 0 {
		t.Fatalf("non-searchable query source should not be called, calls=%d", queryProv.calls())
	}

	// Enable searchable and check query cache + per-source circuit breaker.
	if err := env.site.Set("search.source_rate_limit_per_minute", 2, "search"); err != nil {
		t.Fatal(err)
	}
	enable := true
	if _, err := env.ext.Update(qsrc.ID, external.SourceInput{
		Name: "Shop", Slug: "shop", Provider: "fake_query", Status: "active", MountPath: "/shop", Searchable: &enable,
	}); err != nil {
		t.Fatal(err)
	}
	r1, err := env.search.Search(context.Background(), Params{Query: "item", Scope: "source:shop", Sort: SortOldest, Page: 1, Limit: 5, Locale: "en"})
	if err != nil || len(r1.Items) != 1 || queryProv.calls() != 1 {
		t.Fatalf("query source search failed: %+v calls=%d err=%v", r1, queryProv.calls(), err)
	}
	if queryProv.lastQuery.Sort != SortOldest {
		t.Fatalf("expected sort forwarded to query provider, got %+v", queryProv.lastQuery)
	}
	r1again, err := env.search.Search(context.Background(), Params{Query: "item", Scope: "source:shop", Sort: SortOldest, Page: 1, Limit: 5, Locale: "en"})
	if err != nil || !r1again.Meta.Cached || queryProv.calls() != 1 {
		t.Fatalf("query source result should be cached: %+v calls=%d", r1again.Meta, queryProv.calls())
	}
	if _, err := env.search.Search(context.Background(), Params{Query: "second", Scope: "source:shop", Page: 1, Limit: 5, Locale: "en"}); err != nil {
		t.Fatal(err)
	}
	r3, err := env.search.Search(context.Background(), Params{Query: "third", Scope: "source:shop", Page: 1, Limit: 5, Locale: "en"})
	if err != nil || !r3.Meta.RateLimited || queryProv.calls() != 2 {
		t.Fatalf("expected circuit breaker rate limit after 2 calls, got meta=%+v calls=%d err=%v", r3.Meta, queryProv.calls(), err)
	}
}

func TestTaxonomyAndPermalinkChangesInvalidateSearchCache(t *testing.T) {
	env := newSearchTestEnv(t)
	if err := env.site.Set("site.post_permalink_mode", content.PermalinkModeCategory, "site"); err != nil {
		t.Fatal(err)
	}
	cat, err := env.cats.CreateInLocale("en", "Tech", "tech", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.posts.Create(content.PostInput{
		PostType: "post", Status: "published", Title: "Hello", Slug: "hello", CategoryIDs: []string{cat.ID},
		Body: `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"body"}]}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	first, err := env.search.Search(context.Background(), Params{Scope: ScopeAll, Category: "tech", Page: 1, Limit: 10, Locale: "en"})
	if err != nil || len(first.Items) != 1 || first.Items[0].URL != "/tech/hello" {
		t.Fatalf("first category search unexpected: %+v err=%v", first, err)
	}
	if err := env.cats.Update(cat.ID, "News", "news", "", "", 0); err != nil {
		t.Fatal(err)
	}
	oldSlug, err := env.search.Search(context.Background(), Params{Scope: ScopeAll, Category: "tech", Page: 1, Limit: 10, Locale: "en"})
	if err != nil || len(oldSlug.Items) != 0 {
		t.Fatalf("renamed category should invalidate stale search cache, got %+v err=%v", oldSlug, err)
	}
	newSlug, err := env.search.Search(context.Background(), Params{Scope: ScopeAll, Category: "news", Page: 1, Limit: 10, Locale: "en"})
	if err != nil || len(newSlug.Items) != 1 || newSlug.Items[0].URL != "/news/hello" {
		t.Fatalf("new category slug/permalink not reflected: %+v err=%v", newSlug, err)
	}
}

func TestSearchProviderHandledFalsePartiallyScaled(t *testing.T) {
	// Ensure a provider can handle posts while external source scope falls back to core.
	env := newSearchTestEnv(t)
	fake := &fakeCapability{handled: true, items: []any{map[string]any{
		"id": "provider-post", "type": "post", "title": "Handled Post", "url": "/handled", "snippet": "s",
	}}}
	env.search.Plugins = fake
	res, err := env.search.Search(context.Background(), Params{Query: "handled", Scope: ScopePost, Page: 1, Limit: 5, Locale: "en"})
	if err != nil || res.Meta.Provider != "meili" || res.Items[0].ID != "provider-post" {
		t.Fatalf("expected handled provider result, got %+v err=%v", res, err)
	}
}
