package external

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

const externalCachePrefix = "external-"

func sourceCacheNamespace(slug string) string {
	return externalCachePrefix + slug
}

// Source represents a configured external content source in `external_sources`.
type Source struct {
	ID              string            `json:"id"`
	Slug            string            `json:"slug"`
	Name            string            `json:"name"`
	Description     string            `json:"description"`
	Provider        string            `json:"provider"`
	Status          string            `json:"status"`
	Config          map[string]string `json:"config"`
	FieldMapping    map[string]string `json:"field_mapping"`
	DetailTemplate  string            `json:"detail_template"`
	CacheTTLSeconds int               `json:"cache_ttl_seconds"`
	ExposePages     bool              `json:"expose_pages"`
	HasCredentials  bool              `json:"has_credentials"`
	CreatedAt       string            `json:"created_at"`
	UpdatedAt       string            `json:"updated_at"`
}

// SourceInput carries creation/update parameters for an external source.
type SourceInput struct {
	Slug            string
	Name            string
	Description     string
	Provider        string
	Status          string
	Config          map[string]string
	FieldMapping    map[string]string
	Credentials     map[string]string // encrypted via APP_KEY AES-GCM
	DetailTemplate  string
	CacheTTLSeconds int
	ExposePages     *bool // nil uses DefaultExposePages(Provider) (false for rss, true for others)
}

type parsedCacheEntry struct {
	namespace  string
	generation string
	items      []Item
	detail     *Item
	expiresAt  time.Time
}

// Service manages external source definitions, encrypted credentials, and cached reads.
type Service struct {
	db         *db.DB
	appKey     string
	HTTPClient *http.Client       // optional override (used by tests or custom transports)
	Fetcher    *cache.HTTPFetcher // L1+L2 file-backed HTTP fetcher with singleflight, ETag(304), stale-if-error

	mu    sync.RWMutex
	cache map[string]parsedCacheEntry
	sf    singleflight.Group
}

// NewService creates an External Source service backed by an ephemeral in-memory HTTPFetcher.
// For production persistence across restarts and FastCGI workers, use NewServiceWithFetcher.
func NewService(database *db.DB, appKey string) *Service {
	return NewServiceWithFetcher(database, appKey, cache.NewHTTPFetcher(cache.NewStore(""), core.NewSafeHTTPClient(10*time.Second), nil))
}

// NewServiceWithFetcher creates an External Source service using a shared L1+L2 HTTPFetcher.
func NewServiceWithFetcher(database *db.DB, appKey string, fetcher *cache.HTTPFetcher) *Service {
	if fetcher == nil {
		fetcher = cache.NewHTTPFetcher(cache.NewStore(""), core.NewSafeHTTPClient(10*time.Second), nil)
	}
	return &Service{
		db:      database,
		appKey:  appKey,
		Fetcher: fetcher,
		cache:   make(map[string]parsedCacheEntry),
	}
}

func (s *Service) fetcher() *cache.HTTPFetcher {
	if s.Fetcher != nil {
		return s.Fetcher
	}
	return cache.NewHTTPFetcher(cache.NewStore(""), core.NewSafeHTTPClient(10*time.Second), nil)
}

func acceptHeaderForProvider(provider string) string {
	if strings.TrimSpace(provider) == "rss" {
		return "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.8"
	}
	return "application/json"
}

func (s *Service) makeFetchFunc(src *Source, bypassCache bool, servedStale *bool) fetchFunc {
	ttl := time.Duration(src.CacheTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	ns := sourceCacheNamespace(src.Slug)
	accept := acceptHeaderForProvider(src.Provider)
	return func(rawURL string, headers map[string]string) ([]byte, error) {
		res, err := s.fetcher().Get(context.Background(), cache.FetchOptions{
			Namespace:   ns,
			URL:         rawURL,
			Accept:      accept,
			UserAgent:   "TypeDock-ExternalSource/1.0",
			Headers:     headers,
			TTL:         ttl,
			BypassCache: bypassCache,
			Client:      s.HTTPClient,
		})
		if err != nil {
			return nil, err
		}
		if res.Stale && servedStale != nil {
			*servedStale = true
		}
		return res.Body, nil
	}
}

func (s *Service) List() ([]*Source, error) {
	rows, err := s.db.Query(`
		SELECT es.id, es.slug, es.name, COALESCE(es.description, ''), es.provider, es.status,
		       COALESCE(es.config, '{}'), COALESCE(es.field_mapping, '{}'), COALESCE(es.detail_template, ''),
		       es.cache_ttl_seconds, es.expose_pages, es.created_at, es.updated_at,
		       CASE WHEN c.source_id IS NOT NULL THEN 1 ELSE 0 END AS has_creds
		FROM external_sources es
		LEFT JOIN external_source_credentials c ON c.source_id = es.id
		ORDER BY es.created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Source
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

func (s *Service) GetByID(id string) (*Source, error) {
	row := s.db.QueryRow(`
		SELECT es.id, es.slug, es.name, COALESCE(es.description, ''), es.provider, es.status,
		       COALESCE(es.config, '{}'), COALESCE(es.field_mapping, '{}'), COALESCE(es.detail_template, ''),
		       es.cache_ttl_seconds, es.expose_pages, es.created_at, es.updated_at,
		       CASE WHEN c.source_id IS NOT NULL THEN 1 ELSE 0 END AS has_creds
		FROM external_sources es
		LEFT JOIN external_source_credentials c ON c.source_id = es.id
		WHERE es.id = ? LIMIT 1
	`, id)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return src, err
}

func (s *Service) GetBySlug(slug string) (*Source, error) {
	row := s.db.QueryRow(`
		SELECT es.id, es.slug, es.name, COALESCE(es.description, ''), es.provider, es.status,
		       COALESCE(es.config, '{}'), COALESCE(es.field_mapping, '{}'), COALESCE(es.detail_template, ''),
		       es.cache_ttl_seconds, es.expose_pages, es.created_at, es.updated_at,
		       CASE WHEN c.source_id IS NOT NULL THEN 1 ELSE 0 END AS has_creds
		FROM external_sources es
		LEFT JOIN external_source_credentials c ON c.source_id = es.id
		WHERE es.slug = ? LIMIT 1
	`, slug)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return src, err
}

func scanSource(scanner interface{ Scan(dest ...any) error }) (*Source, error) {
	var (
		src            Source
		cfgRaw         string
		mapRaw         string
		exposePagesInt int
		hasCredInt     int
	)
	if err := scanner.Scan(
		&src.ID, &src.Slug, &src.Name, &src.Description, &src.Provider, &src.Status,
		&cfgRaw, &mapRaw, &src.DetailTemplate, &src.CacheTTLSeconds, &exposePagesInt,
		&src.CreatedAt, &src.UpdatedAt, &hasCredInt,
	); err != nil {
		return nil, err
	}
	src.Config = map[string]string{}
	src.FieldMapping = map[string]string{}
	_ = json.Unmarshal([]byte(cfgRaw), &src.Config)
	_ = json.Unmarshal([]byte(mapRaw), &src.FieldMapping)
	src.ExposePages = exposePagesInt != 0
	src.HasCredentials = hasCredInt != 0
	return &src, nil
}

func (s *Service) Create(in SourceInput) (*Source, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errors.New("external source name is required")
	}
	slug := content.Slugify(in.Slug, content.Slugify(name, "source"))
	provider := strings.TrimSpace(in.Provider)
	if _, ok := builtinProviders[provider]; !ok {
		return nil, fmt.Errorf("unsupported provider %q", provider)
	}
	status := in.Status
	if status == "" {
		status = "active"
	}
	ttl := in.CacheTTLSeconds
	if ttl <= 0 {
		ttl = 600
	}
	exposePages := DefaultExposePages(provider)
	if in.ExposePages != nil {
		exposePages = *in.ExposePages
	}
	exposePagesInt := 0
	if exposePages {
		exposePagesInt = 1
	}

	cfgJSON, _ := json.Marshal(in.Config)
	mapJSON, _ := json.Marshal(in.FieldMapping)

	id := core.NewID()
	now := core.NowUTC()
	_, err := s.db.Exec(`
		INSERT INTO external_sources (id, slug, name, description, provider, status, config, field_mapping, detail_template, cache_ttl_seconds, expose_pages, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, slug, name, in.Description, provider, status, string(cfgJSON), string(mapJSON), in.DetailTemplate, ttl, exposePagesInt, now, now)
	if err != nil {
		return nil, err
	}

	if len(in.Credentials) > 0 {
		if err := s.saveCredentials(id, in.Credentials); err != nil {
			return nil, err
		}
	}
	s.ClearSourceCache(slug)
	return s.GetByID(id)
}

// SetExposePages updates whether an external source generates public CMS pages (/sources/{slug}*).
func (s *Service) SetExposePages(id string, expose bool) error {
	val := 0
	if expose {
		val = 1
	}
	_, err := s.db.Exec(`UPDATE external_sources SET expose_pages = ?, updated_at = ? WHERE id = ?`, val, core.NowUTC(), id)
	return err
}

func (s *Service) Delete(id string) error {
	src, _ := s.GetByID(id)
	_, err := s.db.Exec(`DELETE FROM external_sources WHERE id = ?`, id)
	if src != nil {
		s.ClearSourceCache(src.Slug)
	} else {
		s.ClearCache()
	}
	return err
}

func (s *Service) saveCredentials(sourceID string, creds map[string]string) error {
	enc, err := EncryptCredentials(s.appKey, creds)
	if err != nil {
		return err
	}
	now := core.NowUTC()
	_, err = s.db.Exec(`
		INSERT INTO external_source_credentials (source_id, payload, created_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(source_id) DO UPDATE SET payload = excluded.payload, updated_at = excluded.updated_at
	`, sourceID, enc, now, now)
	return err
}

func (s *Service) loadCredentials(sourceID string) (map[string]string, error) {
	var payload string
	err := s.db.QueryRow(`SELECT payload FROM external_source_credentials WHERE source_id = ? LIMIT 1`, sourceID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	return DecryptCredentials(s.appKey, payload)
}

// ClearSourceCache purges both L1 parsed items and L2 HTTP disk cache for a single external source slug.
func (s *Service) ClearSourceCache(slug string) {
	ns := sourceCacheNamespace(slug)
	s.mu.Lock()
	for k, ent := range s.cache {
		if ent.namespace == ns {
			delete(s.cache, k)
		}
	}
	s.mu.Unlock()
	if f := s.fetcher(); f != nil && f.Store != nil {
		_ = f.Store.Clear(ns)
	}
}

// ClearCache purges all external source L1 and L2 caches across all configured sources.
func (s *Service) ClearCache() {
	s.mu.Lock()
	s.cache = make(map[string]parsedCacheEntry)
	s.mu.Unlock()
	if f := s.fetcher(); f != nil && f.Store != nil {
		_ = f.Store.ClearPrefix(externalCachePrefix)
	}
}

func (s *Service) currentGeneration(ns string) string {
	if f := s.fetcher(); f != nil && f.Store != nil {
		return f.Store.Generation(ns)
	}
	return ""
}

func (s *Service) parsedTTL(src *Source, servedStale bool) time.Duration {
	ttl := time.Duration(src.CacheTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if servedStale {
		cooldown := s.fetcher().StaleRetryCooldown
		if cooldown <= 0 {
			return 0
		}
		if cooldown < ttl {
			return cooldown
		}
	}
	return ttl
}

// FetchList retrieves items for an active external source slug with L1+L2 caching,
// singleflight coalescing, ETag/Last-Modified 304 revalidation, and stale-if-error fallback.
func (s *Service) FetchList(slug string, limit int) (*Source, []Item, error) {
	src, err := s.GetBySlug(slug)
	if err != nil || src == nil || src.Status != "active" {
		return src, nil, err
	}
	ns := sourceCacheNamespace(src.Slug)
	cacheKey := fmt.Sprintf("list:%s:%d", src.Slug, limit)
	gen := s.currentGeneration(ns)

	s.mu.RLock()
	if ent, ok := s.cache[cacheKey]; ok && ent.generation == gen && time.Now().Before(ent.expiresAt) {
		items := ent.items
		s.mu.RUnlock()
		return src, items, nil
	}
	s.mu.RUnlock()

	prov, ok := builtinProviders[src.Provider]
	if !ok {
		return src, nil, fmt.Errorf("unknown provider %q", src.Provider)
	}

	val, err, _ := s.sf.Do(cacheKey, func() (any, error) {
		curGen := s.currentGeneration(ns)
		s.mu.RLock()
		if ent, ok := s.cache[cacheKey]; ok && ent.generation == curGen && time.Now().Before(ent.expiresAt) {
			items := ent.items
			s.mu.RUnlock()
			return items, nil
		}
		s.mu.RUnlock()

		creds, err := s.loadCredentials(src.ID)
		if err != nil {
			return nil, err
		}
		servedStale := false
		items, err := prov.FetchList(s.makeFetchFunc(src, false, &servedStale), src.Config, creds, src.FieldMapping, limit)
		if err != nil {
			return nil, err
		}
		if l1TTL := s.parsedTTL(src, servedStale); l1TTL > 0 {
			s.mu.Lock()
			s.cache[cacheKey] = parsedCacheEntry{
				namespace:  ns,
				generation: curGen,
				items:      items,
				expiresAt:  time.Now().Add(l1TTL),
			}
			s.mu.Unlock()
		}
		return items, nil
	})
	if err != nil {
		return src, nil, err
	}
	return src, val.([]Item), nil
}

// FetchDetail retrieves a single item from an active external source with L1+L2 caching,
// singleflight coalescing, ETag/Last-Modified 304 revalidation, and stale-if-error fallback.
func (s *Service) FetchDetail(slug, itemSlug string) (*Source, *Item, error) {
	src, err := s.GetBySlug(slug)
	if err != nil || src == nil || src.Status != "active" {
		return src, nil, err
	}
	ns := sourceCacheNamespace(src.Slug)
	cacheKey := fmt.Sprintf("detail:%s:%s", src.Slug, itemSlug)
	gen := s.currentGeneration(ns)

	s.mu.RLock()
	if ent, ok := s.cache[cacheKey]; ok && ent.generation == gen && time.Now().Before(ent.expiresAt) {
		detail := ent.detail
		s.mu.RUnlock()
		return src, detail, nil
	}
	s.mu.RUnlock()

	prov, ok := builtinProviders[src.Provider]
	if !ok {
		return src, nil, fmt.Errorf("unknown provider %q", src.Provider)
	}

	val, err, _ := s.sf.Do(cacheKey, func() (any, error) {
		curGen := s.currentGeneration(ns)
		s.mu.RLock()
		if ent, ok := s.cache[cacheKey]; ok && ent.generation == curGen && time.Now().Before(ent.expiresAt) {
			detail := ent.detail
			s.mu.RUnlock()
			return detail, nil
		}
		s.mu.RUnlock()

		creds, err := s.loadCredentials(src.ID)
		if err != nil {
			return nil, err
		}
		servedStale := false
		item, err := prov.FetchDetail(s.makeFetchFunc(src, false, &servedStale), src.Config, creds, src.FieldMapping, itemSlug)
		if err != nil {
			return nil, err
		}
		if item != nil {
			if l1TTL := s.parsedTTL(src, servedStale); l1TTL > 0 {
				s.mu.Lock()
				s.cache[cacheKey] = parsedCacheEntry{
					namespace:  ns,
					generation: curGen,
					detail:     item,
					expiresAt:  time.Now().Add(l1TTL),
				}
				s.mu.Unlock()
			}
		}
		return item, nil
	})
	if err != nil {
		return src, nil, err
	}
	return src, val.(*Item), nil
}

// TestSource bypasses cache and verifies live connectivity to an external source by ID.
func (s *Service) TestSource(id string) (int, error) {
	src, err := s.GetByID(id)
	if err != nil || src == nil {
		return 0, errors.New("external source not found")
	}
	prov, ok := builtinProviders[src.Provider]
	if !ok {
		return 0, fmt.Errorf("unknown provider %q", src.Provider)
	}
	creds, err := s.loadCredentials(src.ID)
	if err != nil {
		return 0, err
	}
	items, err := prov.FetchList(s.makeFetchFunc(src, true, nil), src.Config, creds, src.FieldMapping, 10)
	if err != nil {
		return 0, err
	}
	return len(items), nil
}

// RegisterComponent registers the `external_source` declarative component in reg.
func (s *Service) RegisterComponent(reg *component.Registry) {
	if reg == nil {
		return
	}
	reg.Register(&component.Definition{
		Type:        "external_source",
		Label:       "External Source",
		Icon:        "📡",
		Description: "Displays cached items from a configured External Source (RSS, YouTube, JSON API, WordPress, GitHub, Contentful).",
		Template:    "external-source.html",
		Params: []component.ParamSpec{
			{Name: "slug", Label: "Source slug", Type: "text", Default: "", Hint: "Slug of the External Source configured in Admin → External Sources."},
			{Name: "title", Label: "Heading", Type: "text", Default: "", Hint: "Optional heading shown above the items."},
			{Name: "limit", Label: "Number of items", Type: "number", Default: 6, Hint: "Maximum items to display (1–50)."},
			{
				Name:    "layout",
				Label:   "Layout",
				Type:    "select",
				Default: "cards",
				Options: []component.ParamOption{
					{Value: "cards", Label: "Cards"},
					{Value: "list", Label: "List"},
				},
			},
			{
				Name:    "link_mode",
				Label:   "Link destination",
				Type:    "select",
				Default: "",
				Hint:    "Leave blank to follow the source's public-page setting (internal when pages are enabled, external when component-only).",
				Options: []component.ParamOption{
					{Value: "", Label: "Source default"},
					{Value: "external", Label: "External URL (original link)"},
					{Value: "internal", Label: "Internal page (/sources/{slug}/{item})"},
				},
			},
			{Name: "show_image", Label: "Show thumbnail images", Type: "boolean", Default: true},
			{Name: "show_excerpt", Label: "Show excerpts", Type: "boolean", Default: true},
			{Name: "show_date", Label: "Show dates", Type: "boolean", Default: true},
		},
		Provider: func(rc *component.RenderContext, params map[string]any) (map[string]any, error) {
			slug := strings.TrimSpace(compParamString(params, "slug", ""))
			title := strings.TrimSpace(compParamString(params, "title", ""))
			layout := strings.ToLower(strings.TrimSpace(compParamString(params, "layout", "cards")))
			if layout != "list" {
				layout = "cards"
			}
			showImage := compParamBool(params, "show_image", true)
			showExcerpt := compParamBool(params, "show_excerpt", true)
			showDate := compParamBool(params, "show_date", true)

			empty := map[string]any{
				"title":        title,
				"layout":       layout,
				"link_mode":    "external",
				"show_image":   showImage,
				"show_excerpt": showExcerpt,
				"show_date":    showDate,
				"source":       nil,
				"items":        []map[string]any{},
			}
			if slug == "" {
				return empty, nil
			}

			limit := compParamInt(params, "limit", compParamInt(params, "count", 6))
			if limit <= 0 {
				limit = 6
			} else if limit > 50 {
				limit = 50
			}

			src, items, err := s.FetchList(slug, limit)
			if err != nil || src == nil || len(items) == 0 {
				return empty, nil
			}

			linkMode := strings.ToLower(strings.TrimSpace(compParamString(params, "link_mode", "")))
			if linkMode != "internal" && linkMode != "external" {
				if src.ExposePages {
					linkMode = "internal"
				} else {
					linkMode = "external"
				}
			}

			sourceURL := ""
			if src.ExposePages {
				sourceURL = rc.URL("/sources/" + content.EncodeSlugPath(src.Slug))
			}

			viewItems := make([]map[string]any, 0, len(items))
			for _, it := range items {
				internalURL := rc.URL("/sources/" + content.EncodeSlugPath(src.Slug) + "/" + content.EncodeSlugPath(it.Slug))
				externalURL := safeHTTPURL(it.URL)

				href := ""
				isExternal := false
				if linkMode == "internal" {
					href = internalURL
				} else {
					if externalURL != "" {
						href = externalURL
						isExternal = true
					} else if src.ExposePages {
						href = internalURL
					}
				}

				shortDate := it.PublishedAt
				if len(shortDate) >= 10 {
					shortDate = shortDate[:10]
				}
				imgURL := safeHTTPURL(it.ImageURL)
				hasImage := showImage && imgURL != ""

				viewItems = append(viewItems, map[string]any{
					"id":           it.ID,
					"slug":         it.Slug,
					"title":        it.Title,
					"excerpt":      it.Excerpt,
					"url":          href,
					"external_url": externalURL,
					"internal_url": internalURL,
					"is_external":  isExternal,
					"author":       it.Author,
					"published_at": it.PublishedAt,
					"date":         shortDate,
					"image_url":    imgURL,
					"has_image":    hasImage,
				})
			}

			return map[string]any{
				"title":        title,
				"layout":       layout,
				"link_mode":    linkMode,
				"show_image":   showImage,
				"show_excerpt": showExcerpt,
				"show_date":    showDate,
				"source": map[string]any{
					"name":         src.Name,
					"slug":         src.Slug,
					"provider":     src.Provider,
					"expose_pages": src.ExposePages,
					"url":          sourceURL,
				},
				"items": viewItems,
			}, nil
		},
		FallbackRender: renderExternalSourceFallback,
	})
}

func renderExternalSourceFallback(_ *component.RenderContext, data map[string]any) (string, error) {
	items, _ := data["items"].([]map[string]any)
	if len(items) == 0 {
		return "", nil
	}
	title, _ := data["title"].(string)
	layout, _ := data["layout"].(string)
	if layout != "list" {
		layout = "cards"
	}
	showExcerpt, _ := data["show_excerpt"].(bool)
	showDate, _ := data["show_date"].(bool)

	var b strings.Builder
	fmt.Fprintf(&b, `<section class="widget td-external-source td-external-source--%s">`, html.EscapeString(layout))
	if title != "" {
		fmt.Fprintf(&b, `<h3 class="widget-title td-external-source-title">%s</h3>`, html.EscapeString(title))
	}

	if layout == "list" {
		b.WriteString(`<ul class="td-external-source-list">`)
		for _, it := range items {
			itemTitle, _ := it["title"].(string)
			href, _ := it["url"].(string)
			isExt, _ := it["is_external"].(bool)
			date, _ := it["date"].(string)
			pub, _ := it["published_at"].(string)
			b.WriteString(`<li class="td-external-source-list-item">`)
			if href != "" {
				if isExt {
					fmt.Fprintf(&b, `<a href="%s" target="_blank" rel="noopener noreferrer">%s</a>`, html.EscapeString(href), html.EscapeString(itemTitle))
				} else {
					fmt.Fprintf(&b, `<a href="%s">%s</a>`, html.EscapeString(href), html.EscapeString(itemTitle))
				}
			} else {
				fmt.Fprintf(&b, `<span>%s</span>`, html.EscapeString(itemTitle))
			}
			if showDate && date != "" {
				fmt.Fprintf(&b, ` <time class="td-external-source-date" datetime="%s">%s</time>`, html.EscapeString(pub), html.EscapeString(date))
			}
			b.WriteString(`</li>`)
		}
		b.WriteString(`</ul>`)
	} else {
		b.WriteString(`<div class="td-external-source-grid">`)
		for _, it := range items {
			itemTitle, _ := it["title"].(string)
			href, _ := it["url"].(string)
			isExt, _ := it["is_external"].(bool)
			date, _ := it["date"].(string)
			pub, _ := it["published_at"].(string)
			excerpt, _ := it["excerpt"].(string)
			imgURL, _ := it["image_url"].(string)
			hasImg, _ := it["has_image"].(bool)

			cardClass := "td-external-card"
			if !hasImg {
				cardClass += " td-external-card--text-only"
			}
			fmt.Fprintf(&b, `<article class="%s">`, cardClass)
			if hasImg {
				if href != "" {
					if isExt {
						fmt.Fprintf(&b, `<a class="td-external-card-media" href="%s" target="_blank" rel="noopener noreferrer"><img src="%s" alt="%s" loading="lazy"></a>`,
							html.EscapeString(href), html.EscapeString(imgURL), html.EscapeString(itemTitle))
					} else {
						fmt.Fprintf(&b, `<a class="td-external-card-media" href="%s"><img src="%s" alt="%s" loading="lazy"></a>`,
							html.EscapeString(href), html.EscapeString(imgURL), html.EscapeString(itemTitle))
					}
				} else {
					fmt.Fprintf(&b, `<div class="td-external-card-media"><img src="%s" alt="%s" loading="lazy"></div>`,
						html.EscapeString(imgURL), html.EscapeString(itemTitle))
				}
			}
			b.WriteString(`<div class="td-external-card-body">`)
			b.WriteString(`<h4 class="td-external-card-title">`)
			if href != "" {
				if isExt {
					fmt.Fprintf(&b, `<a href="%s" target="_blank" rel="noopener noreferrer">%s</a>`, html.EscapeString(href), html.EscapeString(itemTitle))
				} else {
					fmt.Fprintf(&b, `<a href="%s">%s</a>`, html.EscapeString(href), html.EscapeString(itemTitle))
				}
			} else {
				b.WriteString(html.EscapeString(itemTitle))
			}
			b.WriteString(`</h4>`)
			if showDate && date != "" {
				fmt.Fprintf(&b, `<time class="td-external-card-date" datetime="%s">%s</time>`, html.EscapeString(pub), html.EscapeString(date))
			}
			if showExcerpt && excerpt != "" {
				fmt.Fprintf(&b, `<p class="td-external-card-excerpt">%s</p>`, html.EscapeString(excerpt))
			}
			b.WriteString(`</div></article>`)
		}
		b.WriteString(`</div>`)
	}

	b.WriteString(`</section>`)
	return b.String(), nil
}

func compParamString(params map[string]any, key, def string) string {
	v, ok := params[key]
	if !ok || v == nil {
		return def
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func compParamInt(params map[string]any, key string, def int) int {
	v, ok := params[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return parsed
		}
	}
	return def
}

func compParamBool(params map[string]any, key string, def bool) bool {
	v, ok := params[key]
	if !ok || v == nil {
		return def
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		ls := strings.ToLower(strings.TrimSpace(b))
		if ls == "false" || ls == "0" || ls == "no" {
			return false
		}
		if ls == "true" || ls == "1" || ls == "yes" {
			return true
		}
	case int:
		return b != 0
	case float64:
		return b != 0
	}
	return def
}
