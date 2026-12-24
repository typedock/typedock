package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/external"
	"golang.org/x/sync/singleflight"
)

const (
	dbSemaphoreWait         = time.Second
	defaultSearchCacheItems = 256
	defaultSearchCacheBytes = 8 << 20
)

// ErrBusy is returned when the process-local DB search semaphore wait times out.
var ErrBusy = errors.New("search busy")

// Service executes native, External Source and plugin-provided site search.
type Service struct {
	Posts      *content.PostService
	Categories *content.CategoryService
	Tags       *content.TagService
	Site       *content.SiteService
	External   *external.Service
	Plugins    CapabilityCaller

	sf    singleflight.Group
	cache *resultCache

	mu      sync.Mutex
	breaker map[string][]time.Time

	sem dbSemaphore
}

// NewService creates a search service with a bounded in-memory result cache.
// The store parameter is accepted for constructor compatibility and is not used
// to persist search result payloads.
func NewService(posts *content.PostService, cats *content.CategoryService, tags *content.TagService, site *content.SiteService, ext *external.Service, plugins CapabilityCaller, _ *cache.Store) *Service {
	return &Service{
		Posts:      posts,
		Categories: cats,
		Tags:       tags,
		Site:       site,
		External:   ext,
		Plugins:    plugins,
		cache:      newResultCache(defaultSearchCacheItems, defaultSearchCacheBytes),
		breaker:    make(map[string][]time.Time),
	}
}

// Invalidate clears cached search responses in this process.
func (s *Service) Invalidate() {
	if s != nil && s.cache != nil {
		s.cache.clear()
	}
}

// ProviderName returns the active search provider slug, or "core" for the built-in search.
func (s *Service) ProviderName() string {
	if s == nil || s.Plugins == nil || !s.Plugins.HasCapability(SearchCapability) {
		return "core"
	}
	if owner, _, ok := s.Plugins.CapabilityOwner(SearchCapability); ok && owner != "" {
		return owner
	}
	return "core"
}

func (s *Service) activeProvider() (string, bool) {
	if s == nil || s.Plugins == nil || !s.Plugins.HasCapability(SearchCapability) {
		return "core", false
	}
	if owner, _, ok := s.Plugins.CapabilityOwner(SearchCapability); ok && owner != "" {
		return owner, true
	}
	return "core", false
}

// Search executes a validated search query with core cache, singleflight coalescing,
// and automatic plugin provider delegation / partial fallback.
func (s *Service) Search(ctx context.Context, params Params) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	params, validQ := NormalizeParams(params)
	providerName, providerActive := s.activeProvider()
	if !validQ {
		return EmptyResult(params, "core"), nil
	}
	executable := params.Query != ""
	if params.SourceSlug() != "" {
		executable = true
	} else if params.Scope == ScopeAll || params.Scope == ScopePost {
		executable = executable || params.Category != "" || params.Tag != "" || params.Parent != ""
	} else if params.Scope == ScopePage {
		executable = executable || params.Category != "" || params.Tag != "" || params.Parent != ""
	}
	if !executable {
		return EmptyResult(params, "core"), nil
	}

	key := s.cacheKey(params, providerName)
	if cached := s.readCache(key, true); cached != nil {
		return cached, nil
	}
	val, err, _ := s.sf.Do(key, func() (any, error) {
		if cached := s.readCache(key, false); cached != nil {
			return cached, nil
		}
		res, runErr := s.runSearch(ctx, params, providerName, providerActive)
		if runErr != nil {
			return nil, runErr
		}
		if params.Page >= MaxPage {
			res.HasMore = false
		}
		if !res.Meta.CacheCold && !res.Meta.RateLimited {
			s.writeCache(key, res, s.ttlFor(params))
		}
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	return cloneResult(val.(*Result), false), nil
}

func (s *Service) runSearch(ctx context.Context, params Params, providerName string, providerActive bool) (*Result, error) {
	if providerActive {
		if res, handled := s.callProviderSearch(ctx, params, providerName); handled {
			return res, nil
		}
	}
	if slug := params.SourceSlug(); slug != "" {
		return s.searchSource(ctx, params, slug)
	}
	return s.searchNative(ctx, params)
}

func (s *Service) callProviderSearch(ctx context.Context, p Params, providerName string) (*Result, bool) {
	if s.Plugins == nil {
		return nil, false
	}
	payload := map[string]any{
		"action":   "search",
		"query":    p.Query,
		"scope":    p.Scope,
		"locale":   p.Locale,
		"category": p.Category,
		"tag":      p.Tag,
		"parent":   p.Parent,
		"group":    p.Group,
		"sort":     p.Sort,
		"limit":    p.Limit,
		"page":     p.Page,
	}
	raw, err := s.Plugins.CallCapabilityContext(ctx, SearchCapability, payload)
	if err != nil {
		slog.Warn("search provider capability failed; falling back to core search", "provider", providerName, "err", err)
		return nil, false
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	if handled, _ := m["handled"].(bool); !handled {
		return nil, false
	}
	items := convertProviderItems(m["items"])
	hasMoreRaw, hasMorePresent := m["has_more"]
	hasMore := boolValue(hasMoreRaw)
	total := intValue(m["total"], 0)
	if !hasMorePresent && total > 0 {
		hasMore = p.Page*p.Limit < total
	}
	if len(items) > p.Limit {
		items = items[:p.Limit]
		hasMore = true
	}
	res := EmptyResult(p, providerName)
	res.Items = items
	res.Total = total
	res.HasMore = hasMore
	return res, true
}

func convertProviderItems(raw any) []Item {
	var source []any
	switch v := raw.(type) {
	case []any:
		source = v
	case []map[string]any:
		source = make([]any, 0, len(v))
		for _, item := range v {
			source = append(source, item)
		}
	case nil:
		return []Item{}
	default:
		return []Item{}
	}
	out := make([]Item, 0, len(source))
	for _, entry := range source {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		item := Item{
			ID:          stringValue(m["id"]),
			Type:        stringValue(m["type"]),
			SourceSlug:  stringValue(m["source_slug"]),
			SourceName:  stringValue(m["source_name"]),
			Title:       stringValue(m["title"]),
			URL:         sanitizeItemURL(stringValue(m["url"])),
			Snippet:     stringValue(m["snippet"]),
			Date:        firstNonEmpty(stringValue(m["date"]), shortDate(stringValue(m["published_at"]))),
			Group:       stringValue(m["group"]),
			Categories:  stringSlice(m["categories"]),
			Tags:        stringSlice(m["tags"]),
			ResolvedURL: true,
		}
		if item.Type == "" {
			item.Type = "post"
		}
		if item.Snippet == "" {
			item.Snippet = stringValue(m["excerpt"])
		}
		if item.ID == "" {
			item.ID = item.URL
		}
		out = append(out, item)
	}
	return out
}

func sanitizeItemURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	return core.SanitizeSafeURL(raw, true)
}

func (s *Service) searchNative(ctx context.Context, p Params) (*Result, error) {
	res := EmptyResult(p, "core")
	if s.Posts == nil {
		return res, nil
	}

	scope := p.Scope
	filter := content.PostFilter{
		Locale:       p.Locale,
		Status:       "published",
		Query:        p.Query,
		PublicSearch: true,
		Sort:         p.Sort,
	}
	if p.Query != "" && !core.SearchQueryValid(p.Query) {
		return res, nil
	}
	if p.Query == "" && !p.HasNativeFacets() {
		return res, nil
	}

	switch scope {
	case ScopePost:
		filter.PostType = "post"
	case ScopePage:
		filter.PostType = "page"
	case ScopeAll:
		if p.Parent != "" {
			filter.PostType = "page"
		}
	}

	if p.Category != "" && (scope == ScopeAll || scope == ScopePost) {
		if s.Categories == nil {
			return res, nil
		}
		cat, err := s.Categories.GetBySlugInLocale(p.Locale, p.Category)
		if err != nil {
			return nil, err
		}
		if cat == nil {
			return res, nil
		}
		filter.CategoryID = cat.ID
	}
	if p.Tag != "" && (scope == ScopeAll || scope == ScopePost) {
		if s.Tags == nil {
			return res, nil
		}
		tag, err := s.Tags.GetBySlugInLocale(p.Locale, p.Tag)
		if err != nil {
			return nil, err
		}
		if tag == nil {
			return res, nil
		}
		filter.TagID = tag.ID
	}
	if p.Parent != "" && (scope == ScopeAll || scope == ScopePage) {
		ids, err := s.Posts.PublishedPageSubtreeIDs(p.Locale, p.Parent)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return res, nil
		}
		filter.PageIDs = ids
		if filter.PostType == "" {
			filter.PostType = "page"
		}
	}

	release, ok := s.sem.acquire(ctx, s.dbConcurrency(), dbSemaphoreWait)
	if !ok {
		return nil, ErrBusy
	}
	defer release()

	info := content.SiteInfo{Language: "en", PostsArchiveSlug: "posts"}
	if s.Site != nil {
		info = s.Site.Info()
	}
	var (
		posts   []*content.Post
		total   int
		hasMore bool
		err     error
	)
	if p.NoCount {
		filter.Limit = p.Limit + 1
		filter.Offset = (p.Page - 1) * p.Limit
		posts, err = s.Posts.ListLimit(filter)
		if err != nil {
			return nil, err
		}
		if len(posts) > p.Limit {
			hasMore = true
			posts = posts[:p.Limit]
		}
	} else {
		filter.Limit = p.Limit
		filter.Offset = (p.Page - 1) * p.Limit
		posts, total, err = s.Posts.List(filter)
		if err != nil {
			return nil, err
		}
		hasMore = filter.Offset+len(posts) < total
	}
	items := make([]Item, 0, len(posts))
	for _, post := range posts {
		if post == nil {
			continue
		}
		items = append(items, makePostItem(post, p.Query, info))
	}
	res.Items = items
	res.Total = total
	res.HasMore = hasMore
	return res, nil
}

func makePostItem(p *content.Post, query string, info content.SiteInfo) Item {
	publicText := strings.TrimSpace(p.PublicText)
	if publicText == "" {
		publicText = content.PlainTextFromPost(p.Body, p.BodyMarkdown)
	}
	excerpt := strings.TrimSpace(p.Excerpt)
	snippetExcerpt := strings.TrimSpace(content.StripHTMLToPlainText(excerpt))
	snippet := ""
	if query != "" {
		if snippetExcerpt != "" && containsFold(snippetExcerpt, query) {
			snippet = core.KWICSnippet(snippetExcerpt, query, 40, 100)
		} else if publicText != "" && containsFold(publicText, query) {
			snippet = core.KWICSnippet(publicText, query, 40, 100)
		}
	}
	if snippet == "" {
		if snippetExcerpt != "" {
			snippet = core.KWICSnippet(snippetExcerpt, "", 0, 160)
		} else {
			snippet = core.KWICSnippet(publicText, "", 0, 160)
		}
	}
	pubDate := firstNonEmpty(p.PublishedAt, p.CreatedAt)
	date := shortDate(pubDate)
	cats := make([]string, 0, len(p.Categories))
	for _, c := range p.Categories {
		if c != nil && c.Slug != "" {
			cats = append(cats, c.Slug)
		}
	}
	tags := make([]string, 0, len(p.Tags))
	for _, t := range p.Tags {
		if t != nil && t.Slug != "" {
			tags = append(tags, t.Slug)
		}
	}
	return Item{
		ID:         p.ID,
		Type:       p.PostType,
		Title:      p.Title,
		URL:        content.PostPublicPath(p, info),
		Snippet:    snippet,
		Date:       date,
		Categories: cats,
		Tags:       tags,
		Slug:       p.Slug,
		Excerpt:    p.Excerpt,
		BodyText:   publicText,
	}
}

func (s *Service) searchSource(ctx context.Context, p Params, slug string) (*Result, error) {
	res := EmptyResult(p, "core")
	if s.External == nil {
		return res, nil
	}
	src, err := s.External.GetBySlug(slug)
	if err != nil {
		return nil, err
	}
	if src == nil || src.Status != "active" || !src.IsMounted() || !src.Searchable {
		return res, nil
	}
	res.Source = src
	if p.Query != "" && !core.SearchQueryValid(p.Query) {
		return res, nil
	}

	if s.External.ProviderMode(src.Provider) == external.ModeCollection {
		_, col, cold, err := s.External.FetchCollectionCachedContext(ctx, src.Slug)
		if err != nil {
			return nil, err
		}
		if cold || col == nil {
			res.Meta.CacheCold = true
			return res, nil
		}
		q := external.QueryParams{
			Page:    p.Page,
			PerPage: p.Limit,
			Search:  p.Query,
			Group:   p.Group,
			Tag:     p.Tag,
			Sort:    p.Sort,
		}
		filtered := external.FilterAndPaginateCollection(col, q)
		if filtered == nil {
			return res, nil
		}
		res.Items = makeExternalItems(src, filtered.Items, p.Query)
		res.Total = filtered.Total
		res.HasMore = filtered.HasMore
		return res, nil
	}

	if p.Query == "" && !p.HasSourceFilters() {
		return res, nil
	}
	if !s.allowSourceQuery(src.Slug) {
		res.Meta.RateLimited = true
		return res, nil
	}
	q := external.QueryParams{
		Page:    p.Page,
		PerPage: p.Limit,
		Search:  p.Query,
		Group:   p.Group,
		Tag:     p.Tag,
		Sort:    p.Sort,
	}
	_, list, err := s.External.FetchQueryContext(ctx, src.Slug, q)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		slog.Warn("external source search failed", "source", src.Slug, "err", err)
		return res, nil
	}
	if list == nil {
		return res, nil
	}
	res.Items = makeExternalItems(src, list.Items, p.Query)
	res.Total = list.Total
	res.HasMore = list.HasMore
	return res, nil
}

func makeExternalItems(src *external.Source, items []external.Item, query string) []Item {
	out := make([]Item, 0, len(items))
	for i := range items {
		it := items[i]
		excerpt := strings.TrimSpace(content.StripHTMLToPlainText(it.Excerpt))
		plainBody := strings.TrimSpace(content.StripHTMLToPlainText(it.BodyHTML))
		snippet := ""
		if query != "" {
			if excerpt != "" && containsFold(excerpt, query) {
				snippet = core.KWICSnippet(excerpt, query, 40, 100)
			} else if plainBody != "" && containsFold(plainBody, query) {
				snippet = core.KWICSnippet(plainBody, query, 40, 100)
			}
		}
		if snippet == "" {
			if excerpt != "" {
				snippet = core.KWICSnippet(excerpt, "", 0, 160)
			} else {
				snippet = core.KWICSnippet(plainBody, "", 0, 160)
			}
		}
		group := strings.TrimSpace(it.GroupLabel)
		if group == "" {
			group = it.Group
		}
		rawPath := src.ItemPublicPath(it)
		if rawPath == "" {
			rawPath = core.SanitizeSafeURL(it.URL, false)
		}
		tags := append([]string(nil), it.Tags...)
		if tags == nil {
			tags = []string{}
		}
		out = append(out, Item{
			ID:          firstNonEmpty(it.EffectivePath(), it.ID),
			Type:        "source",
			SourceSlug:  src.Slug,
			SourceName:  src.Name,
			Title:       it.Title,
			URL:         rawPath,
			Snippet:     snippet,
			Date:        shortDate(firstNonEmpty(it.PublishedAt, it.UpdatedAt)),
			Group:       group,
			Categories:  []string{},
			Tags:        tags,
			Slug:        it.EffectivePath(),
			Excerpt:     it.Excerpt,
			BodyText:    plainBody,
			ExternalURL: core.SanitizeSafeURL(it.URL, false),
		})
	}
	return out
}

// SearchSourceGroups returns cached collection-source snippet groups for SSR scope=all.
// Query-mode sources and cold cache entries are intentionally skipped (no outbound HTTP).
func (s *Service) SearchSourceGroups(ctx context.Context, params Params, perSource int) []SourceGroup {
	if s.External == nil {
		return nil
	}
	p, valid := NormalizeParams(params)
	if !valid {
		return nil
	}
	if p.Query == "" {
		return nil
	}
	if perSource <= 0 {
		perSource = 5
	}
	sources, err := s.External.ListSearchable()
	if err != nil {
		return nil
	}
	groups := make([]SourceGroup, 0, len(sources))
	for _, src := range sources {
		if src == nil || s.External.ProviderMode(src.Provider) != external.ModeCollection {
			continue
		}
		_, col, cold, err := s.External.FetchCollectionCachedContext(ctx, src.Slug)
		if err != nil || cold || col == nil {
			continue
		}
		q := external.QueryParams{
			Page:    1,
			PerPage: perSource,
			Search:  p.Query,
			Group:   p.Group,
			Tag:     p.Tag,
			Sort:    p.Sort,
		}
		filtered := external.FilterAndPaginateCollection(col, q)
		if filtered == nil || len(filtered.Items) == 0 {
			continue
		}
		groups = append(groups, SourceGroup{
			Source:  src,
			Items:   makeExternalItems(src, filtered.Items, p.Query),
			HasMore: filtered.HasMore,
			Total:   filtered.Total,
		})
	}
	return groups
}

func (s *Service) allowSourceQuery(slug string) bool {
	limit := 10
	if s.Site != nil {
		limit = s.Site.GetInt("search.source_rate_limit_per_minute", 10)
	}
	if limit <= 0 {
		limit = 10
	}
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.breaker == nil {
		s.breaker = make(map[string][]time.Time)
	}
	window := s.breaker[slug]
	kept := window[:0]
	for _, ts := range window {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= limit {
		s.breaker[slug] = kept
		return false
	}
	kept = append(kept, now)
	s.breaker[slug] = kept
	return true
}

func (s *Service) dbConcurrency() int {
	n := 4
	if s.Site != nil {
		n = s.Site.GetInt("search.db_max_concurrency", 4)
	}
	if n < 1 {
		n = 4
	}
	if n > 64 {
		n = 64
	}
	return n
}

func (s *Service) resultTTL() time.Duration {
	secs := 60
	if s.Site != nil {
		secs = s.Site.GetInt("search.cache_ttl_seconds", 60)
	}
	if secs <= 0 {
		secs = 60
	}
	if secs > 3600 {
		secs = 3600
	}
	return time.Duration(secs) * time.Second
}

func (s *Service) queryTTL() time.Duration {
	secs := 300
	if s.Site != nil {
		secs = s.Site.GetInt("search.query_cache_ttl_seconds", 300)
	}
	if secs <= 0 {
		secs = 300
	}
	if secs > 3600 {
		secs = 3600
	}
	return time.Duration(secs) * time.Second
}

func (s *Service) ttlFor(p Params) time.Duration {
	if slug := p.SourceSlug(); slug != "" && s.External != nil {
		if src, err := s.External.GetBySlug(slug); err == nil && src != nil && s.External.ProviderMode(src.Provider) == external.ModeQuery {
			return s.queryTTL()
		}
	}
	return s.resultTTL()
}

func (s *Service) cacheKey(p Params, provider string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "v1|provider=%s|scope=%s|q=%s|cat=%s|tag=%s|parent=%s|group=%s|sort=%s|page=%d|limit=%d|locale=%s|nocount=%t",
		provider, p.Scope, p.Query, p.Category, p.Tag, p.Parent, p.Group, p.Sort, p.Page, p.Limit, p.Locale, p.NoCount)
	if s.Posts != nil {
		fmt.Fprintf(&b, "|pgen=%d", s.Posts.Generation())
	}
	if s.Categories != nil {
		fmt.Fprintf(&b, "|cgen=%d", s.Categories.Generation())
	}
	if s.Tags != nil {
		fmt.Fprintf(&b, "|tgen=%d", s.Tags.Generation())
	}
	if s.Site != nil {
		fmt.Fprintf(&b, "|sogen=%d", s.Site.Generation())
		if cg := s.Site.SyncGen("content"); cg != "" {
			b.WriteString("|scgen=" + cg)
		}
	}
	if slug := p.SourceSlug(); slug != "" && s.External != nil {
		b.WriteString("|sgen=" + s.External.CacheGeneration(slug))
	}
	return b.String()
}

type cachedResult struct {
	Query   string `json:"query"`
	Scope   string `json:"scope"`
	Page    int    `json:"page"`
	Limit   int    `json:"limit"`
	Total   int    `json:"total"`
	HasMore bool   `json:"has_more"`
	Items   []Item `json:"items"`
	Meta    Meta   `json:"meta"`
}

func (s *Service) readCache(key string, markCached bool) *Result {
	if s.cache == nil {
		return nil
	}
	body := s.cache.get(key)
	if len(body) == 0 {
		return nil
	}
	var cached cachedResult
	if err := json.Unmarshal(body, &cached); err != nil {
		return nil
	}
	res := &Result{
		Query:   cached.Query,
		Scope:   cached.Scope,
		Page:    cached.Page,
		Limit:   cached.Limit,
		Total:   cached.Total,
		HasMore: cached.HasMore,
		Items:   cached.Items,
		Meta:    cached.Meta,
	}
	if res.Items == nil {
		res.Items = []Item{}
	}
	if markCached {
		res.Meta.Cached = true
	}
	return res
}

func (s *Service) writeCache(key string, res *Result, ttl time.Duration) {
	if s.cache == nil || res == nil || ttl <= 0 {
		return
	}
	items := make([]Item, len(res.Items))
	copy(items, res.Items)
	for i := range items {
		if items[i].Snippet != "" {
			items[i].Excerpt = ""
			items[i].BodyText = ""
		}
	}
	stored := cachedResult{
		Query:   res.Query,
		Scope:   res.Scope,
		Page:    res.Page,
		Limit:   res.Limit,
		Total:   res.Total,
		HasMore: res.HasMore,
		Items:   items,
		Meta:    res.Meta,
	}
	stored.Meta.Cached = false
	body, err := json.Marshal(stored)
	if err != nil {
		return
	}
	s.cache.set(key, body, ttl)
}

type searchCacheEntry struct {
	body      []byte
	expiresAt time.Time
}

type resultCache struct {
	mu         sync.Mutex
	entries    map[string]searchCacheEntry
	order      []string
	maxEntries int
	maxBytes   int
	totalBytes int
}

func newResultCache(maxEntries, maxBytes int) *resultCache {
	return &resultCache{
		entries:    make(map[string]searchCacheEntry),
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
	}
}

func (c *resultCache) get(key string) []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[key]
	if !ok {
		return nil
	}
	if time.Now().After(ent.expiresAt) {
		c.deleteLocked(key)
		return nil
	}
	return ent.body
}

func (c *resultCache) set(key string, body []byte, ttl time.Duration) {
	if c == nil || len(body) == 0 || ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.maxBytes > 0 && len(body) > c.maxBytes {
		return
	}
	if _, exists := c.entries[key]; exists {
		c.deleteLocked(key)
	}
	now := time.Now()
	for len(c.order) > 0 && time.Now().After(c.entries[c.order[0]].expiresAt) {
		c.deleteLocked(c.order[0])
	}
	for len(c.entries) >= c.maxEntries || (c.maxBytes > 0 && c.totalBytes+len(body) > c.maxBytes) {
		if len(c.order) == 0 {
			break
		}
		c.deleteLocked(c.order[0])
	}
	c.entries[key] = searchCacheEntry{body: body, expiresAt: now.Add(ttl)}
	c.order = append(c.order, key)
	c.totalBytes += len(body)
}

func (c *resultCache) deleteLocked(key string) {
	ent, ok := c.entries[key]
	if !ok {
		return
	}
	delete(c.entries, key)
	c.totalBytes -= len(ent.body)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}

func (c *resultCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = make(map[string]searchCacheEntry)
	c.order = nil
	c.totalBytes = 0
	c.mu.Unlock()
}

func cloneResult(res *Result, cached bool) *Result {
	if res == nil {
		return nil
	}
	cp := *res
	cp.Items = append([]Item(nil), res.Items...)
	if cp.Items == nil {
		cp.Items = []Item{}
	}
	cp.Meta.Cached = cached
	return &cp
}

func containsFold(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}

func shortDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 10 {
		return raw[:10]
	}
	return raw
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func stringValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

func stringSlice(v any) []string {
	out := []string{}
	switch vals := v.(type) {
	case []string:
		return append(out, vals...)
	case []any:
		for _, item := range vals {
			if s := strings.TrimSpace(stringValue(item)); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func boolValue(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "1" || strings.EqualFold(x, "true")
	}
	return false
}

func intValue(v any, def int) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return def
}

type dbSemaphore struct {
	mu      sync.Mutex
	active  int
	waiters []chan struct{}
}

func (s *dbSemaphore) acquire(ctx context.Context, limit int, timeout time.Duration) (func(), bool) {
	if limit <= 0 {
		limit = 1
	}
	s.mu.Lock()
	if s.active < limit {
		s.active++
		s.mu.Unlock()
		return s.releaseOnce(), true
	}
	ch := make(chan struct{})
	s.waiters = append(s.waiters, ch)
	s.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
		return s.releaseOnce(), true
	case <-timer.C:
		s.mu.Lock()
		select {
		case <-ch:
			s.mu.Unlock()
			return s.releaseOnce(), true
		default:
		}
		s.removeWaiterLocked(ch)
		s.mu.Unlock()
		return nil, false
	case <-ctx.Done():
		s.mu.Lock()
		select {
		case <-ch:
			s.mu.Unlock()
			return s.releaseOnce(), true
		default:
		}
		s.removeWaiterLocked(ch)
		s.mu.Unlock()
		return nil, false
	}
}

func (s *dbSemaphore) removeWaiterLocked(target chan struct{}) {
	for i, ch := range s.waiters {
		if ch == target {
			s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
			return
		}
	}
}

func (s *dbSemaphore) releaseOnce() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.active--
			if len(s.waiters) > 0 {
				ch := s.waiters[0]
				s.waiters = s.waiters[1:]
				s.active++
				close(ch)
			}
		})
	}
}
