package search

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/external"
)

const (
	ScopeAll    = "all"
	ScopePost   = "post"
	ScopePage   = "page"
	ScopeSource = "source:"

	SortNewest = "newest"
	SortOldest = "oldest"

	MaxQueryRunes = 100
	MaxPage       = 20
	DefaultLimit  = 5
	MaxLimit      = 20

	SearchCapability = "search"
)

// Params is the normalized search request shared by HTML SSR and the public JSON API.
type Params struct {
	Query    string
	Scope    string
	Category string
	Tag      string
	Parent   string
	Group    string
	Sort     string
	Page     int
	Limit    int
	Locale   string
	NoCount  bool // Avoid COUNT(*) for LIMIT N+1 has_more checks (public JSON API)
}

// NormalizeParams canonicalizes user input and clamps pagination to bounded values.
// The boolean result is false when a non-empty q fails the minimum-length rule.
func NormalizeParams(p Params) (Params, bool) {
	p.Query = core.NormalizeSearchQuery(p.Query)
	p.Category = strings.TrimSpace(p.Category)
	p.Tag = strings.TrimSpace(p.Tag)
	p.Parent = strings.Trim(strings.TrimSpace(p.Parent), "/")
	p.Group = strings.Trim(strings.TrimSpace(p.Group), "/")
	p.Locale = strings.TrimSpace(p.Locale)

	scope := strings.ToLower(strings.TrimSpace(p.Scope))
	switch {
	case scope == "" || scope == ScopeAll:
		scope = ScopeAll
	case scope == ScopePost || scope == ScopePage:
	case strings.HasPrefix(scope, ScopeSource):
		slug := strings.TrimSpace(strings.TrimPrefix(scope, ScopeSource))
		if slug == "" {
			scope = ScopeAll
		} else {
			scope = ScopeSource + slug
		}
	default:
		scope = ScopeAll
	}
	p.Scope = scope

	sort := strings.ToLower(strings.TrimSpace(p.Sort))
	if sort != SortOldest {
		sort = SortNewest
	}
	p.Sort = sort

	if p.Page < 1 {
		p.Page = 1
	} else if p.Page > MaxPage {
		p.Page = MaxPage
	}
	if p.Limit < 1 {
		p.Limit = DefaultLimit
	} else if p.Limit > MaxLimit {
		p.Limit = MaxLimit
	}
	validQ := p.Query == "" || core.SearchQueryValid(p.Query)
	return p, validQ
}

// SourceSlug extracts the slug from scope=source:<slug>, or "" for other scopes.
func (p Params) SourceSlug() string {
	if !strings.HasPrefix(p.Scope, ScopeSource) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(p.Scope, ScopeSource))
}

// HasNativeFacets reports whether category/tag/parent filters are present.
func (p Params) HasNativeFacets() bool {
	return p.Category != "" || p.Tag != "" || p.Parent != ""
}

// HasSourceFilters reports whether source-specific filters are present.
func (p Params) HasSourceFilters() bool {
	return p.Group != "" || p.Tag != ""
}

// QueryValues returns the canonical query string preserving the active search
// parameters (without pagination), used for more_url links and cache keys.
func (p Params) QueryValues() url.Values {
	vals := url.Values{}
	if p.Query != "" {
		vals.Set("q", p.Query)
	}
	if p.Scope != "" && p.Scope != ScopeAll {
		vals.Set("scope", p.Scope)
	}
	if p.Category != "" {
		vals.Set("category", p.Category)
	}
	if p.Tag != "" {
		vals.Set("tag", p.Tag)
	}
	if p.Parent != "" {
		vals.Set("parent", p.Parent)
	}
	if p.Group != "" {
		vals.Set("group", p.Group)
	}
	if p.Sort != "" && p.Sort != SortNewest {
		vals.Set("sort", p.Sort)
	}
	return vals
}

// MoreURL builds the SSR search URL for the current query, optionally overriding page.
func (p Params) MoreURL(page int) string {
	vals := p.QueryValues()
	if page > 1 {
		vals.Set("page", strconv.Itoa(page))
	}
	encoded := strings.ReplaceAll(vals.Encode(), "%3A", ":")
	if encoded == "" {
		return "/search"
	}
	return "/search?" + encoded
}

// EncodeQuery encodes canonical search parameters while keeping the scope
// source:<slug> colon readable.
func EncodeQuery(vals url.Values) string {
	return strings.ReplaceAll(vals.Encode(), "%3A", ":")
}

// Meta carries cache/provider observability returned by the public search API.
type Meta struct {
	Provider    string `json:"provider"`
	Cached      bool   `json:"cached"`
	CacheCold   bool   `json:"cache_cold"`
	RateLimited bool   `json:"rate_limited"`
}

// Item is a unified search result item across posts, pages, External Sources and plugins.
type Item struct {
	ID         string   `json:"id"`
	Type       string   `json:"type"`
	SourceSlug string   `json:"source_slug,omitempty"`
	SourceName string   `json:"source_name,omitempty"`
	Title      string   `json:"title"`
	URL        string   `json:"url"`
	Snippet    string   `json:"snippet"`
	Date       string   `json:"date"`
	Group      string   `json:"group,omitempty"`
	Categories []string `json:"categories"`
	Tags       []string `json:"tags"`

	// Internal cache/display fields (not part of the public JSON contract).
	Slug        string `json:"_slug,omitempty"`
	Excerpt     string `json:"_excerpt,omitempty"`
	BodyText    string `json:"_body_text,omitempty"`
	ExternalURL string `json:"_external_url,omitempty"`
	ResolvedURL bool   `json:"_resolved_url,omitempty"`
}

// SourceGroup groups cached collection-source matches for SSR scope=all rendering.
type SourceGroup struct {
	Source  *external.Source
	Items   []Item
	HasMore bool
	Total   int
}

// Result is the outcome of a single search execution.
type Result struct {
	Query         string
	Scope         string
	Page          int
	Limit         int
	Total         int
	HasMore       bool
	Items         []Item
	Meta          Meta
	Source        *external.Source
	SourceResults []SourceGroup
}

// EmptyResult returns an empty result preserving the normalized request shape.
func EmptyResult(p Params, provider string) *Result {
	if provider == "" {
		provider = "core"
	}
	return &Result{
		Query: p.Query,
		Scope: p.Scope,
		Page:  p.Page,
		Limit: p.Limit,
		Items: []Item{},
		Meta:  Meta{Provider: provider},
	}
}

// PostDocument creates a SearchDocument for a post/page using only public text
// (content past reader_gate is never included).
func PostDocument(p *content.Post, info content.SiteInfo, basePath, parentSlug string) Document {
	if p == nil {
		return Document{}
	}
	publicText := strings.TrimSpace(p.PublicText)
	if publicText == "" {
		publicText = content.PlainTextFromPost(p.Body, p.BodyMarkdown)
	}
	path := content.PostPublicPath(p, info)
	if p.Locale != "" {
		path = content.LocalizedPath(path, p.Locale, info.Language)
	}
	if bp := core.NormalizeBasePath(basePath); bp != "" && strings.HasPrefix(path, "/") {
		if path == "/" {
			path = bp + "/"
		} else if !strings.HasPrefix(path, bp+"/") {
			path = bp + path
		}
	}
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
	locale := strings.TrimSpace(p.Locale)
	if locale == "" {
		locale = strings.TrimSpace(info.Language)
	}
	return Document{
		ID:          p.ID,
		Type:        p.PostType,
		Slug:        p.Slug,
		URL:         path,
		Locale:      locale,
		Title:       p.Title,
		Excerpt:     p.Excerpt,
		PublicText:  publicText,
		Categories:  cats,
		Tags:        tags,
		ParentSlug:  parentSlug,
		PublishedAt: p.PublishedAt,
		UpdatedAt:   p.UpdatedAt,
	}
}

// Document is the index document schema sent to search provider plugins.
type Document struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	Slug        string   `json:"slug"`
	URL         string   `json:"url"`
	Locale      string   `json:"locale"`
	Title       string   `json:"title"`
	Excerpt     string   `json:"excerpt"`
	PublicText  string   `json:"public_text"`
	Categories  []string `json:"categories"`
	Tags        []string `json:"tags"`
	ParentSlug  string   `json:"parent_slug"`
	PublishedAt string   `json:"published_at"`
	UpdatedAt   string   `json:"updated_at"`
}

// CapabilityCaller is implemented by *plugin.Manager without importing it here.
type CapabilityCaller interface {
	HasCapability(name string) bool
	CapabilityOwner(name string) (slug string, displayName string, ok bool)
	CallCapabilityContext(ctx context.Context, capability string, payload map[string]any) (any, error)
}
