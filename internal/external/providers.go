package external

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"

	"github.com/yuin/goldmark"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
)

const (
	// ModeCollection fetches a bounded collection (typically <= 500 items),
	// cached as a whole for navigation trees, group archives, and XML sitemaps.
	ModeCollection = "collection"
	// ModeQuery fetches paginated/filtered lists and details on demand per request
	// (suitable for large catalogs of 1,000–100,000+ items).
	ModeQuery = "query"
)

// Item is a normalized read-only content item fetched from any external source provider.
type Item struct {
	ID          string         `json:"id"`
	Slug        string         `json:"slug"`
	Path        string         `json:"path,omitempty"`
	Title       string         `json:"title"`
	Excerpt     string         `json:"excerpt"`
	BodyHTML    string         `json:"body_html"`
	Markdown    string         `json:"markdown,omitempty"`
	URL         string         `json:"url"`
	Author      string         `json:"author"`
	PublishedAt string         `json:"published_at"`
	UpdatedAt   string         `json:"updated_at,omitempty"`
	ImageURL    string         `json:"image_url"`
	Group       string         `json:"group,omitempty"`
	GroupLabel  string         `json:"group_label,omitempty"`
	Order       int            `json:"order,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Meta        map[string]any `json:"meta,omitempty"`
	Raw         map[string]any `json:"raw,omitempty"`
}

// EffectivePath returns the normalized relative path for this item within its source's mount_path.
// Falls back to Slug if Path is empty.
func (it Item) EffectivePath() string {
	if p := SanitizeItemPath(it.Path); p != "" {
		return p
	}
	return SanitizeItemPath(it.Slug)
}

// FieldOption defines an option for a select field in ProviderInfo schemas.
type FieldOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// FieldSchema describes a single configuration or credential field rendered dynamically in Admin UI.
type FieldSchema struct {
	Key         string        `json:"key"`
	Label       string        `json:"label"`
	Type        string        `json:"type"` // "text" | "url" | "password" | "select" | "number" | "textarea"
	Required    bool          `json:"required,omitempty"`
	Placeholder string        `json:"placeholder,omitempty"`
	Help        string        `json:"help,omitempty"`
	Default     string        `json:"default,omitempty"`
	Options     []FieldOption `json:"options,omitempty"`
}

// ProviderInfo describes a built-in or plugin-registered external source provider.
type ProviderInfo struct {
	Key                  string        `json:"key"`
	Label                string        `json:"label"`
	Description          string        `json:"description,omitempty"`
	Mode                 string        `json:"mode"` // "collection" | "query"
	SupportsFieldMapping bool          `json:"supports_field_mapping,omitempty"`
	SupportsSitemap      bool          `json:"supports_sitemap,omitempty"`
	PluginID             string        `json:"plugin_id,omitempty"`
	ConfigSchema         []FieldSchema `json:"config_schema,omitempty"`
	CredentialSchema     []FieldSchema `json:"credential_schema,omitempty"`
}

// FetchRequest specifies an outbound HTTP request executed via TypeDock's cached, SSRF-guarded fetcher.
type FetchRequest struct {
	Method  string
	URL     string
	Accept  string
	Headers map[string]string
	Body    []byte
}

// FetchResponse returns the HTTP response from the cached fetcher.
type FetchResponse struct {
	Status    int
	Body      []byte
	Headers   map[string]string
	FromCache bool
	Stale     bool
}

// FetchFunc executes an outbound HTTP request through the Service's L1+L2 cached fetcher.
type FetchFunc func(req FetchRequest) (*FetchResponse, error)

// QueryParams holds list pagination and filter parameters passed to Provider.FetchList.
type QueryParams struct {
	Page    int               `json:"page"`
	PerPage int               `json:"per_page"`
	Group   string            `json:"group,omitempty"`
	Tag     string            `json:"tag,omitempty"`
	Search  string            `json:"search,omitempty"`
	Sort    string            `json:"sort,omitempty"`
	Filters map[string]string `json:"filters,omitempty"`
}

// GroupSummary represents a single category/section/group summary returned by a provider.
type GroupSummary struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Count int    `json:"count,omitempty"`
}

// ListResult holds the normalized output of Provider.FetchList.
type ListResult struct {
	Items   []Item         `json:"items"`
	Total   int            `json:"total"`
	Page    int            `json:"page"`
	PerPage int            `json:"per_page"`
	HasMore bool           `json:"has_more"`
	Groups  []GroupSummary `json:"groups,omitempty"`
}

// SitemapEntry represents a URL path and optional lastmod timestamp for /sitemap-sources.xml.
type SitemapEntry struct {
	Path    string `json:"path"`
	LastMod string `json:"lastmod,omitempty"`
}

// ProviderContext supplies source configuration, decrypted credentials, and safe helpers to a Provider.
type ProviderContext struct {
	Source            *Source
	BasePath          string
	MountPath         string
	PublicMountPath   string
	Config            map[string]string
	Credentials       map[string]string
	FieldMapping      map[string]string
	Fetch             FetchFunc
	UpdateCredentials func(patch map[string]string) error
}

// JoinBasePath prefixes a site-relative path (e.g. "/docs") with a normalized BasePath (e.g. "/sub").
// Returns "" if siteRelPath is empty, and avoids double-prefixing if already prefixed.
func JoinBasePath(basePath, siteRelPath string) string {
	p := strings.TrimSpace(siteRelPath)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	bp := core.NormalizeBasePath(basePath)
	if bp == "" {
		return p
	}
	if p == "/" {
		return bp + "/"
	}
	if p == bp || strings.HasPrefix(p, bp+"/") {
		return p
	}
	return bp + p
}

// Provider fetches normalized lists and single detail items from an external API or feed.
type Provider interface {
	Info() ProviderInfo
	FetchList(ctx *ProviderContext, q QueryParams) (*ListResult, error)
	FetchDetail(ctx *ProviderContext, itemPath string) (*Item, error)
}

// SitemapProvider is an optional interface implemented by query-mode (or custom) providers
// that supply an explicit list of indexable item paths for /sitemap-sources.xml.
type SitemapProvider interface {
	FetchSitemap(ctx *ProviderContext) ([]SitemapEntry, error)
}

var coreProviders = map[string]Provider{
	"rss":          rssProvider{},
	"generic_json": genericJSONProvider{},
}

// CoreProviderKeys returns the built-in Go core provider keys in display order.
func CoreProviderKeys() []string {
	return []string{"rss", "generic_json"}
}

// RenderMarkdownHTML converts Markdown text into HTML using Goldmark.
func RenderMarkdownHTML(md string) string {
	var buf bytes.Buffer
	if err := goldmark.Convert([]byte(md), &buf); err != nil {
		return "<p>" + html.EscapeString(md) + "</p>"
	}
	return buf.String()
}

// NormalizeItem ensures Path and Slug are consistent on a normalized Item.
func NormalizeItem(it Item) Item {
	it.Path = SanitizeItemPath(it.Path)
	it.Slug = strings.TrimSpace(it.Slug)
	if it.Path == "" && it.Slug != "" {
		it.Path = SanitizeItemPath(it.Slug)
	}
	if it.Slug == "" && it.Path != "" {
		parts := strings.Split(it.Path, "/")
		it.Slug = parts[len(parts)-1]
	}
	if it.URL != "" {
		it.URL = core.SanitizeSafeURL(it.URL, false)
	}
	if it.ImageURL != "" {
		it.ImageURL = core.SanitizeSafeURL(it.ImageURL, false)
	}
	return it
}

func lookupDotPath(v any, dotPath string) any {
	if dotPath == "" {
		return v
	}
	cur := v
	for _, seg := range strings.Split(dotPath, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[seg]
	}
	return cur
}

func strFromMap(m map[string]any, key, fallbackKey string) string {
	if key != "" {
		if v := lookupDotPath(m, key); v != nil {
			return fmt.Sprint(v)
		}
	}
	if fallbackKey != "" {
		if v := lookupDotPath(m, fallbackKey); v != nil {
			return fmt.Sprint(v)
		}
	}
	return ""
}

func intFromMap(m map[string]any, key, fallbackKey string) int {
	raw := strFromMap(m, key, fallbackKey)
	if raw == "" {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
		return int(f)
	}
	return 0
}

func tagsFromMap(m map[string]any, key, fallbackKey string) []string {
	var v any
	if key != "" {
		v = lookupDotPath(m, key)
	}
	if v == nil && fallbackKey != "" {
		v = lookupDotPath(m, fallbackKey)
	}
	if v == nil {
		return nil
	}
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, el := range t {
			s := strings.TrimSpace(fmt.Sprint(el))
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(t))
		for _, el := range t {
			if s := strings.TrimSpace(el); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		var out []string
		for _, part := range strings.Split(t, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// --- Core Provider: Generic JSON ---

type genericJSONProvider struct{}

func (p genericJSONProvider) Info() ProviderInfo {
	return ProviderInfo{
		Key:                  "generic_json",
		Label:                "Generic JSON API",
		Description:          "Fetches a JSON array from any HTTP endpoint with dot-path extraction and configurable field mapping.",
		Mode:                 ModeCollection,
		SupportsFieldMapping: true,
		ConfigSchema: []FieldSchema{
			{
				Key:         "endpoint",
				Label:       "Endpoint URL",
				Type:        "url",
				Required:    true,
				Placeholder: "https://api.example.com/items",
				Help:        "JSON API URL returning an array or an object containing an array.",
			},
			{
				Key:         "items_path",
				Label:       "Items JSON Path",
				Type:        "text",
				Placeholder: "data.items",
				Help:        "Optional dot-separated path to the items array (leave blank if root is an array).",
			},
			{
				Key:         "detail_endpoint",
				Label:       "Detail Endpoint Template (Optional)",
				Type:        "text",
				Placeholder: "https://api.example.com/items/{path}",
				Help:        "Optional URL template with {path} or {slug} for fetching full item details.",
			},
			{
				Key:         "api_key_header",
				Label:       "API Key Header Name",
				Type:        "text",
				Placeholder: "X-API-Key",
				Default:     "X-API-Key",
				Help:        "HTTP header used when the API Key credential is set.",
			},
		},
		CredentialSchema: []FieldSchema{
			{
				Key:         "bearer_token",
				Label:       "Bearer Token",
				Type:        "password",
				Placeholder: "Optional Bearer token",
			},
			{
				Key:         "api_key",
				Label:       "API Key",
				Type:        "password",
				Placeholder: "Optional API key header value",
			},
		},
	}
}

func (p genericJSONProvider) authHeaders(cfg, creds map[string]string) map[string]string {
	h := map[string]string{}
	if tok := strings.TrimSpace(creds["bearer_token"]); tok != "" {
		h["Authorization"] = "Bearer " + tok
	} else if tok := strings.TrimSpace(creds["api_key"]); tok != "" {
		hdrName := strings.TrimSpace(cfg["api_key_header"])
		if hdrName == "" {
			hdrName = "X-API-Key"
		}
		h[hdrName] = tok
	}
	return h
}

func (p genericJSONProvider) mapObject(m map[string]any, mapping map[string]string, idx int) Item {
	id := strFromMap(m, mapping["id"], "id")
	if id == "" {
		id = strconv.Itoa(idx + 1)
	}
	title := strFromMap(m, mapping["title"], "title")
	slug := strFromMap(m, mapping["slug"], "slug")
	itemPath := SanitizeItemPath(strFromMap(m, mapping["path"], "path"))
	if slug == "" {
		if itemPath != "" {
			parts := strings.Split(itemPath, "/")
			slug = parts[len(parts)-1]
		} else {
			slug = content.Slugify(title, id)
		}
	}
	if itemPath == "" {
		itemPath = SanitizeItemPath(slug)
	}

	rawMD := strFromMap(m, mapping["markdown"], "markdown")
	body := strFromMap(m, mapping["body"], "body")
	if body == "" && rawMD != "" {
		body = RenderMarkdownHTML(rawMD)
	} else if body != "" && !strings.Contains(body, "<p>") && !strings.Contains(body, "<div") && !strings.Contains(body, "<h1") {
		if rawMD == "" {
			rawMD = body
		}
		body = RenderMarkdownHTML(body)
	}

	var meta map[string]any
	if mv, ok := lookupDotPath(m, mapping["meta"]).(map[string]any); ok && mapping["meta"] != "" {
		meta = mv
	} else if mv, ok := m["meta"].(map[string]any); ok {
		meta = mv
	}

	return NormalizeItem(Item{
		ID:          id,
		Slug:        slug,
		Path:        itemPath,
		Title:       title,
		Excerpt:     strFromMap(m, mapping["excerpt"], "excerpt"),
		BodyHTML:    core.SanitizeHTML(body),
		Markdown:    rawMD,
		URL:         strFromMap(m, mapping["url"], "url"),
		Author:      strFromMap(m, mapping["author"], "author"),
		PublishedAt: strFromMap(m, mapping["published_at"], "published_at"),
		UpdatedAt:   strFromMap(m, mapping["updated_at"], "updated_at"),
		ImageURL:    strFromMap(m, mapping["image_url"], "image_url"),
		Group:       strFromMap(m, mapping["group"], "group"),
		GroupLabel:  strFromMap(m, mapping["group_label"], "group_label"),
		Order:       intFromMap(m, mapping["order"], "order"),
		Tags:        tagsFromMap(m, mapping["tags"], "tags"),
		Meta:        meta,
		Raw:         m,
	})
}

func (p genericJSONProvider) FetchList(ctx *ProviderContext, q QueryParams) (*ListResult, error) {
	endpoint := strings.TrimSpace(ctx.Config["endpoint"])
	if endpoint == "" {
		endpoint = strings.TrimSpace(ctx.Config["url"])
	}
	if endpoint == "" {
		return nil, fmt.Errorf("generic_json requires config.endpoint")
	}
	resp, err := ctx.Fetch(FetchRequest{
		URL:     endpoint,
		Accept:  "application/json",
		Headers: p.authHeaders(ctx.Config, ctx.Credentials),
	})
	if err != nil {
		return nil, err
	}
	var parsed any
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, fmt.Errorf("parse json: %w", err)
	}
	listAny := lookupDotPath(parsed, ctx.Config["items_path"])
	arr, ok := listAny.([]any)
	if !ok {
		return nil, fmt.Errorf("json response at path %q is not an array", ctx.Config["items_path"])
	}
	items := make([]Item, 0, len(arr))
	for i, el := range arr {
		m, ok := el.(map[string]any)
		if !ok {
			continue
		}
		items = append(items, p.mapObject(m, ctx.FieldMapping, i))
	}
	return &ListResult{
		Items:   items,
		Total:   len(items),
		Page:    1,
		PerPage: len(items),
		HasMore: false,
	}, nil
}

func (p genericJSONProvider) FetchDetail(ctx *ProviderContext, itemPath string) (*Item, error) {
	clean := SanitizeItemPath(itemPath)
	if tmpl := strings.TrimSpace(ctx.Config["detail_endpoint"]); tmpl != "" && clean != "" {
		encoded := url.PathEscape(clean)
		// Preserve slashes inside nested paths
		encoded = strings.ReplaceAll(encoded, "%2F", "/")
		u := strings.ReplaceAll(tmpl, "{path}", encoded)
		u = strings.ReplaceAll(u, "{slug}", encoded)
		resp, err := ctx.Fetch(FetchRequest{
			URL:     u,
			Accept:  "application/json",
			Headers: p.authHeaders(ctx.Config, ctx.Credentials),
		})
		if err != nil {
			return nil, err
		}
		var parsed any
		if err := json.Unmarshal(resp.Body, &parsed); err != nil {
			return nil, fmt.Errorf("parse detail json: %w", err)
		}
		if m, ok := parsed.(map[string]any); ok {
			it := p.mapObject(m, ctx.FieldMapping, 0)
			if it.Path == "" {
				it.Path = clean
			}
			return &it, nil
		}
		return nil, nil
	}

	res, err := p.FetchList(ctx, QueryParams{})
	if err != nil {
		return nil, err
	}
	for i := range res.Items {
		if res.Items[i].EffectivePath() == clean || res.Items[i].Slug == clean || res.Items[i].ID == clean {
			return &res.Items[i], nil
		}
	}
	return nil, nil
}

func bearerIfSet(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	return "Bearer " + tok
}

func stripBasicTags(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		if r == '<' {
			inTag = true
			continue
		}
		if r == '>' {
			inTag = false
			continue
		}
		if !inTag {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(html.UnescapeString(b.String()))
}

func truncateText(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}
