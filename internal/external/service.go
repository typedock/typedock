package external

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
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

const (
	externalCachePrefix = "external-"
	mountCacheNamespace = "external-mounts"
	maxSitemapEntries   = 5000
	defaultCacheTTLSecs = 600
	defaultPageSize     = 24
	maxQueryPageSize    = 100
	maxWarmDetailItems  = 50
)

func sourceCacheNamespace(slug string) string {
	return externalCachePrefix + slug
}

// Source represents a configured external content source in `external_sources`.
type Source struct {
	ID                     string            `json:"id"`
	Slug                   string            `json:"slug"`
	Name                   string            `json:"name"`
	Description            string            `json:"description"`
	Provider               string            `json:"provider"`
	Status                 string            `json:"status"`
	MountPath              string            `json:"mount_path"`
	Searchable             bool              `json:"searchable"`
	IncludeInSitemap       bool              `json:"include_in_sitemap"`
	RefreshIntervalMinutes int               `json:"refresh_interval_minutes"`
	LastRefreshedAt        string            `json:"last_refreshed_at,omitempty"`
	RevalidateSecret       string            `json:"-"`
	Config                 map[string]string `json:"config"`
	FieldMapping           map[string]string `json:"field_mapping"`
	DetailTemplate         string            `json:"detail_template"`
	CacheTTLSeconds        int               `json:"cache_ttl_seconds"`
	HasCredentials         bool              `json:"has_credentials"`
	CreatedAt              string            `json:"created_at"`
	UpdatedAt              string            `json:"updated_at"`
}

// IsMounted returns true when the source exposes public CMS pages under MountPath.
func (s *Source) IsMounted() bool {
	return s != nil && strings.TrimSpace(s.MountPath) != ""
}

// HasRevalidateSecret returns true when the source has a non-empty webhook revalidate secret.
func (s *Source) HasRevalidateSecret() bool {
	return s != nil && strings.TrimSpace(s.RevalidateSecret) != ""
}

// ItemPublicPath returns the site-relative URL path for an item within this mounted source.
// Returns "" if the source is component-only (not mounted).
func (s *Source) ItemPublicPath(it Item) string {
	if !s.IsMounted() {
		return ""
	}
	p := it.EffectivePath()
	if p == "" || strings.EqualFold(p, "index") {
		return s.MountPath
	}
	return s.MountPath + "/" + encodePathSegments(p)
}

// ItemMarkdownPath returns the site-relative raw Markdown URL path (e.g. /docs/guide.md)
// when the source is mounted and the item provides raw Markdown.
func (s *Source) ItemMarkdownPath(it Item) string {
	if !s.IsMounted() || strings.TrimSpace(it.Markdown) == "" {
		return ""
	}
	p := it.EffectivePath()
	if p == "" || strings.EqualFold(p, "index") {
		return s.MountPath + "/index.md"
	}
	return s.MountPath + "/" + encodePathSegments(p) + ".md"
}

// GroupPublicPath returns the site-relative URL path for a group archive within this mounted source.
func (s *Source) GroupPublicPath(group string) string {
	if !s.IsMounted() {
		return ""
	}
	g := SanitizeItemPath(group)
	if g == "" {
		return s.MountPath
	}
	return s.MountPath + "/" + encodePathSegments(g)
}

func encodePathSegments(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

// SourceInput carries creation/update parameters for an external source.
type SourceInput struct {
	Slug                    string
	Name                    string
	Description             string
	Provider                string
	Status                  string
	MountPath               string
	Searchable              *bool // nil on Create: true for mounted collection sources, false otherwise
	IncludeInSitemap        *bool // nil on Create: true for mounted collection sources, false otherwise
	RefreshIntervalMinutes  int
	RevalidateSecret        string
	KeepRevalidateSecret    bool // on Update: preserve existing secret if RevalidateSecret == ""
	ClearRevalidateSecret   bool // on Update: explicitly clear secret
	Config                  map[string]string
	FieldMapping            map[string]string
	Credentials             map[string]string // encrypted via APP_KEY AES-GCM
	KeepExistingCredentials bool              // on Update: merge non-empty keys onto existing credentials
	ClearCredentials        bool              // on Update: delete stored credentials
	DetailTemplate          string
	CacheTTLSeconds         int
	PostsArchiveSlug        string // optional site posts_archive_slug for mount_path conflict check
}

type parsedCacheEntry struct {
	namespace  string
	generation string
	basePath   string
	list       *ListResult
	detail     *Item
	sitemap    []SitemapEntry
	expiresAt  time.Time
}

type registeredProvider struct {
	owner    string
	provider Provider
}

type mountedCacheState struct {
	generation string
	sources    []*Source
	loaded     bool
}

// Service manages external source definitions, provider registry, encrypted credentials, and cached reads.
type Service struct {
	db         *db.DB
	appKey     string
	BasePath   string             // normalized APP_BASE_PATH (e.g. "/sub" or "") for public URL generation
	HTTPClient *http.Client       // optional override (used by tests or custom transports)
	Fetcher    *cache.HTTPFetcher // L1+L2 file-backed HTTP fetcher with singleflight, ETag(304), stale-if-error

	provMu          sync.RWMutex
	pluginProviders map[string]registeredProvider

	mu         sync.RWMutex
	cache      map[string]parsedCacheEntry
	mountCache mountedCacheState
	sf         singleflight.Group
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
		db:              database,
		appKey:          appKey,
		Fetcher:         fetcher,
		pluginProviders: make(map[string]registeredProvider),
		cache:           make(map[string]parsedCacheEntry),
	}
}

func (s *Service) fetcher() *cache.HTTPFetcher {
	if s.Fetcher != nil {
		return s.Fetcher
	}
	return cache.NewHTTPFetcher(cache.NewStore(""), core.NewSafeHTTPClient(10*time.Second), nil)
}

// --- Dynamic Provider Registry ---

// RegisterProvider registers a source provider using its declared Info().PluginID as owner.
// Duplicate provider keys and built-in core providers ("rss", "generic_json") are always rejected.
func (s *Service) RegisterProvider(p Provider) error {
	if p == nil {
		return errors.New("provider is nil")
	}
	return s.RegisterPluginProvider(strings.TrimSpace(p.Info().PluginID), p)
}

// RegisterPluginProvider registers a plugin-owned source provider.
// Core providers and already-registered keys are strictly rejected so one plugin cannot
// hijack another plugin's provider key or receive decrypted credentials for its sources.
func (s *Service) RegisterPluginProvider(owner string, p Provider) error {
	if p == nil {
		return errors.New("provider is nil")
	}
	info := p.Info()
	key := strings.TrimSpace(info.Key)
	if key == "" {
		return errors.New("provider key is required")
	}
	if _, isCore := coreProviders[key]; isCore {
		return fmt.Errorf("cannot override built-in core provider %q", key)
	}
	owner = strings.TrimSpace(owner)
	declaredOwner := strings.TrimSpace(info.PluginID)
	if owner != "" && declaredOwner != "" && declaredOwner != owner {
		return fmt.Errorf("provider %q plugin_id %q does not match owning plugin %q", key, declaredOwner, owner)
	}

	s.provMu.Lock()
	defer s.provMu.Unlock()
	if s.pluginProviders == nil {
		s.pluginProviders = make(map[string]registeredProvider)
	}
	if existing, exists := s.pluginProviders[key]; exists {
		if existing.owner != "" {
			return fmt.Errorf("source provider %q is already registered by plugin %q", key, existing.owner)
		}
		return fmt.Errorf("source provider %q is already registered", key)
	}
	s.pluginProviders[key] = registeredProvider{
		owner:    owner,
		provider: p,
	}
	return nil
}

// UnregisterProvider removes a previously registered plugin provider only if owner matches its registered owner.
func (s *Service) UnregisterProvider(owner, key string) error {
	key = strings.TrimSpace(key)
	owner = strings.TrimSpace(owner)
	s.provMu.Lock()
	defer s.provMu.Unlock()
	existing, exists := s.pluginProviders[key]
	if !exists {
		return nil
	}
	if existing.owner != owner {
		return fmt.Errorf("cannot unregister source provider %q: owned by %q, not %q", key, existing.owner, owner)
	}
	delete(s.pluginProviders, key)
	return nil
}

// ProviderOwner returns the owning plugin slug for a plugin-registered provider key.
func (s *Service) ProviderOwner(key string) (string, bool) {
	s.provMu.RLock()
	defer s.provMu.RUnlock()
	ent, ok := s.pluginProviders[strings.TrimSpace(key)]
	if !ok {
		return "", false
	}
	return ent.owner, true
}

// ResetPluginProviders removes all plugin-registered providers (called before plugin reload).
func (s *Service) ResetPluginProviders() {
	s.provMu.Lock()
	s.pluginProviders = make(map[string]registeredProvider)
	s.provMu.Unlock()
}

// GetProvider returns a core or plugin-registered provider by key.
func (s *Service) GetProvider(key string) (Provider, bool) {
	key = strings.TrimSpace(key)
	if p, ok := coreProviders[key]; ok {
		return p, true
	}
	s.provMu.RLock()
	ent, ok := s.pluginProviders[key]
	s.provMu.RUnlock()
	if !ok {
		return nil, false
	}
	return ent.provider, true
}

// ProviderMode returns ModeQuery or ModeCollection for a given provider key.
func (s *Service) ProviderMode(key string) string {
	if p, ok := s.GetProvider(key); ok {
		if strings.EqualFold(strings.TrimSpace(p.Info().Mode), ModeQuery) {
			return ModeQuery
		}
	}
	return ModeCollection
}

// ProviderInfos returns metadata and schemas for all core and plugin providers.
func (s *Service) ProviderInfos() []ProviderInfo {
	out := make([]ProviderInfo, 0, len(coreProviders)+len(s.pluginProviders))
	for _, k := range CoreProviderKeys() {
		if p, ok := coreProviders[k]; ok {
			out = append(out, p.Info())
		}
	}
	s.provMu.RLock()
	keys := make([]string, 0, len(s.pluginProviders))
	for k := range s.pluginProviders {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ent := s.pluginProviders[k]
		info := ent.provider.Info()
		if info.PluginID == "" && ent.owner != "" {
			info.PluginID = ent.owner
		}
		out = append(out, info)
	}
	s.provMu.RUnlock()
	return out
}

// --- Fetcher & ProviderContext Construction ---

func acceptHeaderForProvider(provider string) string {
	if strings.TrimSpace(provider) == "rss" {
		return "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.8"
	}
	return "application/json"
}

func (s *Service) makeFetchFunc(src *Source, bypassCache, forceRevalidate bool, servedStale *bool) FetchFunc {
	ttl := time.Duration(src.CacheTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = time.Duration(defaultCacheTTLSecs) * time.Second
	}
	ns := sourceCacheNamespace(src.Slug)
	defaultAccept := acceptHeaderForProvider(src.Provider)
	return func(req FetchRequest) (*FetchResponse, error) {
		accept := strings.TrimSpace(req.Accept)
		if accept == "" {
			accept = defaultAccept
		}
		res, err := s.fetcher().Do(context.Background(), cache.FetchOptions{
			Namespace:       ns,
			Method:          req.Method,
			URL:             req.URL,
			Accept:          accept,
			UserAgent:       "TypeDock-ExternalSource/2.0",
			Headers:         req.Headers,
			Body:            req.Body,
			TTL:             ttl,
			BypassCache:     bypassCache,
			ForceRevalidate: forceRevalidate,
			Client:          s.HTTPClient,
		})
		if err != nil {
			return nil, err
		}
		if res.Stale && servedStale != nil {
			*servedStale = true
		}
		hdrs := map[string]string{}
		if res.ContentType != "" {
			hdrs["content-type"] = res.ContentType
		}
		if res.ETag != "" {
			hdrs["etag"] = res.ETag
		}
		if res.LastModified != "" {
			hdrs["last-modified"] = res.LastModified
		}
		return &FetchResponse{
			Status:    res.StatusCode,
			Body:      res.Body,
			Headers:   hdrs,
			FromCache: res.FromCache,
			Stale:     res.Stale,
		}, nil
	}
}

func (s *Service) effectiveBasePath(ctx context.Context) string {
	if ctx != nil {
		if bp := core.BasePath(ctx); bp != "" {
			return bp
		}
	}
	return core.NormalizeBasePath(s.BasePath)
}

func (s *Service) buildProviderContext(ctx context.Context, src *Source, creds map[string]string, bypassCache, forceRevalidate bool, servedStale *bool) *ProviderContext {
	cfgCopy := cloneStringMap(src.Config)
	mapCopy := cloneStringMap(src.FieldMapping)
	credsCopy := cloneStringMap(creds)
	bp := s.effectiveBasePath(ctx)
	return &ProviderContext{
		Source:          src,
		BasePath:        bp,
		MountPath:       src.MountPath,
		PublicMountPath: JoinBasePath(bp, src.MountPath),
		Config:          cfgCopy,
		Credentials:     credsCopy,
		FieldMapping:    mapCopy,
		Fetch:           s.makeFetchFunc(src, bypassCache, forceRevalidate, servedStale),
		UpdateCredentials: func(patch map[string]string) error {
			if len(patch) == 0 {
				return nil
			}
			if err := s.UpdateCredentialsPatch(src.ID, patch); err != nil {
				return err
			}
			for k, v := range patch {
				if v == "" {
					delete(credsCopy, k)
				} else {
					credsCopy[k] = v
				}
			}
			return nil
		},
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// --- Database Queries & CRUD ---

const selectSourceColumns = `
	SELECT es.id, es.slug, es.name, COALESCE(es.description, ''), es.provider, es.status,
	       COALESCE(es.mount_path, ''), es.searchable, es.include_in_sitemap, es.refresh_interval_minutes,
	       COALESCE(es.last_refreshed_at, ''), COALESCE(es.revalidate_secret, ''),
	       COALESCE(es.config, '{}'), COALESCE(es.field_mapping, '{}'), COALESCE(es.detail_template, ''),
	       es.cache_ttl_seconds, es.created_at, es.updated_at,
	       CASE WHEN c.source_id IS NOT NULL THEN 1 ELSE 0 END AS has_creds
	FROM external_sources es
	LEFT JOIN external_source_credentials c ON c.source_id = es.id
`

func scanSource(scanner interface{ Scan(dest ...any) error }) (*Source, error) {
	var (
		src              Source
		cfgRaw           string
		mapRaw           string
		searchableIn     int
		includeSitemapIn int
		hasCredInt       int
	)
	if err := scanner.Scan(
		&src.ID, &src.Slug, &src.Name, &src.Description, &src.Provider, &src.Status,
		&src.MountPath, &searchableIn, &includeSitemapIn, &src.RefreshIntervalMinutes,
		&src.LastRefreshedAt, &src.RevalidateSecret,
		&cfgRaw, &mapRaw, &src.DetailTemplate,
		&src.CacheTTLSeconds, &src.CreatedAt, &src.UpdatedAt, &hasCredInt,
	); err != nil {
		return nil, err
	}
	src.Config = map[string]string{}
	src.FieldMapping = map[string]string{}
	_ = json.Unmarshal([]byte(cfgRaw), &src.Config)
	_ = json.Unmarshal([]byte(mapRaw), &src.FieldMapping)
	src.Searchable = searchableIn != 0
	src.IncludeInSitemap = includeSitemapIn != 0
	src.HasCredentials = hasCredInt != 0
	return &src, nil
}

func (s *Service) List() ([]*Source, error) {
	rows, err := s.db.Query(selectSourceColumns + ` ORDER BY es.created_at DESC`)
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
	row := s.db.QueryRow(selectSourceColumns+` WHERE es.id = ? LIMIT 1`, id)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return src, err
}

func (s *Service) GetBySlug(slug string) (*Source, error) {
	row := s.db.QueryRow(selectSourceColumns+` WHERE es.slug = ? LIMIT 1`, slug)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return src, err
}

func (s *Service) GetByMountPath(mountPath string) (*Source, error) {
	norm, err := NormalizeMountPath(mountPath)
	if err != nil || norm == "" {
		return nil, err
	}
	row := s.db.QueryRow(selectSourceColumns+` WHERE LOWER(es.mount_path) = LOWER(?) LIMIT 1`, norm)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return src, err
}

// ListSearchable returns active mounted sources explicitly enabled for site search.
func (s *Service) ListSearchable() (_ []*Source, err error) {
	rows, err := s.db.Query(selectSourceColumns + ` WHERE es.status = 'active' AND COALESCE(es.mount_path, '') <> '' AND es.searchable = 1 ORDER BY es.name ASC, es.slug ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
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

// ListMounted returns all active sources with a non-empty mount_path, sorted by longest prefix first.
func (s *Service) ListMounted() ([]*Source, error) {
	gen := s.currentGeneration(mountCacheNamespace)
	s.mu.RLock()
	if s.mountCache.loaded && s.mountCache.generation == gen {
		out := s.mountCache.sources
		s.mu.RUnlock()
		return out, nil
	}
	s.mu.RUnlock()

	rows, err := s.db.Query(selectSourceColumns + ` WHERE es.status = 'active' AND COALESCE(es.mount_path, '') <> ''`)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].MountPath) != len(out[j].MountPath) {
			return len(out[i].MountPath) > len(out[j].MountPath)
		}
		return out[i].Slug < out[j].Slug
	})

	s.mu.Lock()
	s.mountCache = mountedCacheState{
		generation: gen,
		sources:    out,
		loaded:     true,
	}
	s.mu.Unlock()
	return out, nil
}

// MatchMountPath finds the active mounted source whose mount_path is the longest prefix of reqPath.
// Returns (source, remainderPath, nil). remainderPath is "" when reqPath == mount_path,
// or the relative path without leading slash (e.g. "getting-started/install").
func (s *Service) MatchMountPath(reqPath string) (*Source, string, error) {
	clean := "/" + strings.Trim(strings.TrimSpace(reqPath), "/")
	if clean == "/" {
		return nil, "", nil
	}
	mounted, err := s.ListMounted()
	if err != nil {
		return nil, "", err
	}
	for _, src := range mounted {
		mp := src.MountPath
		if mp == "" {
			continue
		}
		if clean == mp {
			return src, "", nil
		}
		if strings.HasPrefix(clean, mp+"/") {
			return src, strings.TrimPrefix(clean, mp+"/"), nil
		}
	}
	return nil, "", nil
}

func (s *Service) invalidateMountCache() {
	s.mu.Lock()
	s.mountCache = mountedCacheState{}
	s.mu.Unlock()
	if f := s.fetcher(); f != nil && f.Store != nil {
		_ = f.Store.Clear(mountCacheNamespace)
	}
}

func (s *Service) checkMountPathUnique(mountPath, excludeID string) error {
	if mountPath == "" {
		return nil
	}
	var existingID string
	err := s.db.QueryRow(`SELECT id FROM external_sources WHERE LOWER(mount_path) = LOWER(?) LIMIT 1`, mountPath).Scan(&existingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if excludeID != "" && existingID == excludeID {
		return nil
	}
	return fmt.Errorf("mount path %q is already used by another external source", mountPath)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Service) Create(in SourceInput) (*Source, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errors.New("external source name is required")
	}
	slug := content.Slugify(in.Slug, content.Slugify(name, "source"))
	provider := strings.TrimSpace(in.Provider)
	if _, ok := s.GetProvider(provider); !ok {
		return nil, fmt.Errorf("unsupported provider %q", provider)
	}
	mountPath, err := NormalizeMountPath(in.MountPath)
	if err != nil {
		return nil, err
	}
	if err := ValidateMountPath(mountPath, in.PostsArchiveSlug); err != nil {
		return nil, err
	}
	if err := s.db.CheckPublicLocalePath(mountPath); err != nil {
		return nil, err
	}
	if err := s.checkMountPathUnique(mountPath, ""); err != nil {
		return nil, err
	}

	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "active"
	}
	ttl := in.CacheTTLSeconds
	if ttl <= 0 {
		ttl = defaultCacheTTLSecs
	}
	refreshInterval := in.RefreshIntervalMinutes
	if refreshInterval < 0 {
		refreshInterval = 0
	}

	includeSitemap := mountPath != "" && s.ProviderMode(provider) == ModeCollection
	if in.IncludeInSitemap != nil {
		includeSitemap = *in.IncludeInSitemap
	}
	searchable := mountPath != "" && s.ProviderMode(provider) != ModeQuery
	if in.Searchable != nil {
		searchable = *in.Searchable && mountPath != ""
	}

	cfg := in.Config
	if cfg == nil {
		cfg = map[string]string{}
	}
	mapping := in.FieldMapping
	if mapping == nil {
		mapping = map[string]string{}
	}
	cfgJSON, _ := json.Marshal(cfg)
	mapJSON, _ := json.Marshal(mapping)

	id := core.NewID()
	now := core.NowUTC()
	_, err = s.db.Exec(`
		INSERT INTO external_sources (
			id, slug, name, description, provider, status,
			mount_path, searchable, include_in_sitemap, refresh_interval_minutes, revalidate_secret,
			config, field_mapping, detail_template, cache_ttl_seconds, expose_pages,
			created_at, updated_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, slug, name, strings.TrimSpace(in.Description), provider, status,
		mountPath, boolToInt(searchable), boolToInt(includeSitemap), refreshInterval, strings.TrimSpace(in.RevalidateSecret),
		string(cfgJSON), string(mapJSON), strings.TrimSpace(in.DetailTemplate), ttl, boolToInt(mountPath != ""),
		now, now)
	if err != nil {
		return nil, err
	}

	if len(in.Credentials) > 0 {
		cleanCreds := filterNonEmptyStrings(in.Credentials)
		if len(cleanCreds) > 0 {
			if err := s.saveCredentials(id, cleanCreds); err != nil {
				return nil, err
			}
		}
	}
	s.ClearSourceCache(slug)
	s.invalidateMountCache()
	return s.GetByID(id)
}

// Update modifies an existing external source, preserving credentials/secrets when requested.
func (s *Service) Update(id string, in SourceInput) (*Source, error) {
	existing, err := s.GetByID(id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, errors.New("external source not found")
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errors.New("external source name is required")
	}
	slug := existing.Slug
	if strings.TrimSpace(in.Slug) != "" {
		slug = content.Slugify(in.Slug, existing.Slug)
	}
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		provider = existing.Provider
	}
	if provider != existing.Provider {
		if _, ok := s.GetProvider(provider); !ok {
			return nil, fmt.Errorf("unsupported provider %q", provider)
		}
	}

	mountPath, err := NormalizeMountPath(in.MountPath)
	if err != nil {
		return nil, err
	}
	if err := ValidateMountPath(mountPath, in.PostsArchiveSlug); err != nil {
		return nil, err
	}
	if err := s.db.CheckPublicLocalePath(mountPath); err != nil {
		return nil, err
	}
	if err := s.checkMountPathUnique(mountPath, existing.ID); err != nil {
		return nil, err
	}

	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = existing.Status
	}
	ttl := in.CacheTTLSeconds
	if ttl <= 0 {
		ttl = existing.CacheTTLSeconds
		if ttl <= 0 {
			ttl = defaultCacheTTLSecs
		}
	}
	refreshInterval := in.RefreshIntervalMinutes
	if refreshInterval < 0 {
		refreshInterval = 0
	}

	includeSitemap := existing.IncludeInSitemap
	if in.IncludeInSitemap != nil {
		includeSitemap = *in.IncludeInSitemap
	}
	searchable := existing.Searchable
	if in.Searchable != nil {
		searchable = *in.Searchable
	} else if !existing.IsMounted() && mountPath != "" && s.ProviderMode(provider) != ModeQuery {
		searchable = true
	}
	if mountPath == "" {
		searchable = false
	}

	revalSecret := strings.TrimSpace(in.RevalidateSecret)
	if in.ClearRevalidateSecret {
		revalSecret = ""
	} else if revalSecret == "" && in.KeepRevalidateSecret {
		revalSecret = existing.RevalidateSecret
	}

	cfg := in.Config
	if cfg == nil {
		cfg = map[string]string{}
	}
	mapping := in.FieldMapping
	if mapping == nil {
		mapping = map[string]string{}
	}
	cfgJSON, _ := json.Marshal(cfg)
	mapJSON, _ := json.Marshal(mapping)

	now := core.NowUTC()
	_, err = s.db.Exec(`
		UPDATE external_sources
		SET slug = ?, name = ?, description = ?, provider = ?, status = ?,
		    mount_path = ?, searchable = ?, include_in_sitemap = ?, refresh_interval_minutes = ?, revalidate_secret = ?,
		    config = ?, field_mapping = ?, detail_template = ?, cache_ttl_seconds = ?, expose_pages = ?,
		    updated_at = ?
		WHERE id = ?
	`, slug, name, strings.TrimSpace(in.Description), provider, status,
		mountPath, boolToInt(searchable), boolToInt(includeSitemap), refreshInterval, revalSecret,
		string(cfgJSON), string(mapJSON), strings.TrimSpace(in.DetailTemplate), ttl, boolToInt(mountPath != ""),
		now, existing.ID)
	if err != nil {
		return nil, err
	}

	if in.ClearCredentials {
		if err := s.ClearCredentials(existing.ID); err != nil {
			return nil, err
		}
	} else if len(in.Credentials) > 0 {
		clean := filterNonEmptyStrings(in.Credentials)
		if len(clean) > 0 {
			if in.KeepExistingCredentials {
				if err := s.UpdateCredentialsPatch(existing.ID, clean); err != nil {
					return nil, err
				}
			} else {
				if err := s.saveCredentials(existing.ID, clean); err != nil {
					return nil, err
				}
			}
		}
	}

	s.ClearSourceCache(existing.Slug)
	if slug != existing.Slug {
		s.ClearSourceCache(slug)
	}
	s.invalidateMountCache()
	return s.GetByID(existing.ID)
}

func (s *Service) Delete(id string) error {
	src, _ := s.GetByID(id)
	_, err := s.db.Exec(`DELETE FROM external_sources WHERE id = ?`, id)
	if src != nil {
		s.ClearSourceCache(src.Slug)
	} else {
		s.ClearCache()
	}
	s.invalidateMountCache()
	return err
}

func filterNonEmptyStrings(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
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

// UpdateCredentialsPatch merges patch into a source's stored encrypted credentials (e.g. OAuth2 token refresh).
// Keys with an empty string value are removed.
func (s *Service) UpdateCredentialsPatch(sourceID string, patch map[string]string) error {
	if len(patch) == 0 {
		return nil
	}
	cur, err := s.loadCredentials(sourceID)
	if err != nil {
		return err
	}
	for k, v := range patch {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if v == "" {
			delete(cur, k)
		} else {
			cur[k] = v
		}
	}
	if len(cur) == 0 {
		return s.ClearCredentials(sourceID)
	}
	return s.saveCredentials(sourceID, cur)
}

// ClearCredentials deletes stored encrypted credentials for a source.
func (s *Service) ClearCredentials(sourceID string) error {
	_, err := s.db.Exec(`DELETE FROM external_source_credentials WHERE source_id = ?`, sourceID)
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

// TouchLastRefreshed records the timestamp of the most recent successful refresh for a source.
func (s *Service) TouchLastRefreshed(sourceID string, at time.Time) error {
	ts := at.UTC().Format(time.RFC3339)
	_, err := s.db.Exec(`UPDATE external_sources SET last_refreshed_at = ? WHERE id = ?`, ts, sourceID)
	return err
}

// VerifyRevalidateSecret compares a caller-supplied webhook secret against src.RevalidateSecret in constant time.
func VerifyRevalidateSecret(src *Source, provided string) bool {
	if src == nil {
		return false
	}
	expected := strings.TrimSpace(src.RevalidateSecret)
	provided = strings.TrimSpace(provided)
	if expected == "" || provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
}

// --- Cache Management ---

func (s *Service) clearL1SourceCache(slug string) {
	ns := sourceCacheNamespace(slug)
	s.mu.Lock()
	for k, ent := range s.cache {
		if ent.namespace == ns {
			delete(s.cache, k)
		}
	}
	s.mu.Unlock()
}

// markSourceCacheStale clears this worker's L1 parsed cache and marks all cached HTTP responses
// (both list and detail entries) in the source namespace as stale while bumping .generation so
// other workers invalidate their L1 caches too (preserving ETag/304 & stale-if-error safety).
func (s *Service) markSourceCacheStale(slug string) {
	ns := sourceCacheNamespace(slug)
	s.clearL1SourceCache(slug)
	if f := s.fetcher(); f != nil && f.Store != nil {
		_ = f.Store.MarkStale(ns)
	}
}

// ClearSourceCache purges both L1 parsed items and L2 HTTP disk cache for a single external source slug.
func (s *Service) ClearSourceCache(slug string) {
	ns := sourceCacheNamespace(slug)
	s.clearL1SourceCache(slug)
	if f := s.fetcher(); f != nil && f.Store != nil {
		_ = f.Store.Clear(ns)
	}
}

// ClearCache purges all external source L1 and L2 caches across all configured sources.
func (s *Service) ClearCache() {
	s.mu.Lock()
	s.cache = make(map[string]parsedCacheEntry)
	s.mountCache = mountedCacheState{}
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

// CacheGeneration exposes the cache invalidation generation for a source slug so
// search result caches can key off source updates.
func (s *Service) CacheGeneration(slug string) string {
	return s.currentGeneration(sourceCacheNamespace(strings.TrimSpace(slug)))
}

func (s *Service) parsedTTL(src *Source, servedStale bool) time.Duration {
	ttl := time.Duration(src.CacheTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = time.Duration(defaultCacheTTLSecs) * time.Second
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

// --- Data Fetching (Collection & Query Modes) ---

func normalizeListResult(res *ListResult) *ListResult {
	if res == nil {
		return &ListResult{Items: []Item{}, Page: 1}
	}
	items := make([]Item, len(res.Items))
	for i, it := range res.Items {
		items[i] = NormalizeItem(it)
	}
	out := *res
	out.Items = items
	if out.Total < len(items) {
		out.Total = len(items)
	}
	if out.Page <= 0 {
		out.Page = 1
	}
	return &out
}

// FetchCollection retrieves the full normalized collection for an active external source.
// Cached as a single collection entry for navigation trees, group archives, and XML sitemaps.
func (s *Service) FetchCollection(slug string) (*Source, *ListResult, error) {
	return s.FetchCollectionContext(context.Background(), slug)
}

// FetchCollectionContext retrieves the full normalized collection using request context BasePath when present.
func (s *Service) FetchCollectionContext(ctx context.Context, slug string) (*Source, *ListResult, error) {
	src, err := s.GetBySlug(slug)
	if err != nil || src == nil || src.Status != "active" {
		return src, nil, err
	}
	return s.fetchCollectionForSource(ctx, src, false)
}

func (s *Service) fetchCollectionForSource(ctx context.Context, src *Source, forceRevalidate bool) (*Source, *ListResult, error) {
	ns := sourceCacheNamespace(src.Slug)
	bp := s.effectiveBasePath(ctx)
	cacheKey := fmt.Sprintf("collection:%s:%s", bp, src.Slug)
	gen := s.currentGeneration(ns)

	if !forceRevalidate {
		s.mu.RLock()
		if ent, ok := s.cache[cacheKey]; ok && ent.generation == gen && ent.basePath == bp && time.Now().Before(ent.expiresAt) && ent.list != nil {
			res := ent.list
			s.mu.RUnlock()
			return src, res, nil
		}
		s.mu.RUnlock()
	}

	prov, ok := s.GetProvider(src.Provider)
	if !ok {
		return src, nil, fmt.Errorf("unknown provider %q", src.Provider)
	}

	sfKey := cacheKey
	if forceRevalidate {
		sfKey += ":revalidate"
	}

	val, err, _ := s.sf.Do(sfKey, func() (any, error) {
		curGen := s.currentGeneration(ns)
		if !forceRevalidate {
			s.mu.RLock()
			if ent, ok := s.cache[cacheKey]; ok && ent.generation == curGen && ent.basePath == bp && time.Now().Before(ent.expiresAt) && ent.list != nil {
				res := ent.list
				s.mu.RUnlock()
				return res, nil
			}
			s.mu.RUnlock()
		}

		creds, err := s.loadCredentials(src.ID)
		if err != nil {
			return nil, err
		}
		servedStale := false
		pctx := s.buildProviderContext(ctx, src, creds, false, forceRevalidate, &servedStale)
		rawRes, err := prov.FetchList(pctx, QueryParams{Page: 1, PerPage: 0})
		if err != nil {
			return nil, err
		}
		res := normalizeListResult(rawRes)
		// Sort collection items if explicit Order values are present
		sortCollectionItems(res.Items)
		if len(res.Groups) == 0 {
			res.Groups = BuildGroupSummaries(res.Items)
		}

		l1TTL := s.parsedTTL(src, servedStale)
		if l1TTL > 0 {
			s.mu.Lock()
			s.cache[cacheKey] = parsedCacheEntry{
				namespace:  ns,
				generation: curGen,
				basePath:   bp,
				list:       res,
				expiresAt:  time.Now().Add(l1TTL),
			}
			s.mu.Unlock()
		}
		s.storeParsedCollection(ns, bp, src, res, l1TTL)
		return res, nil
	})
	if err != nil {
		return src, nil, err
	}
	return src, val.(*ListResult), nil
}

func parsedCollectionCacheKey(basePath, slug string) string {
	return fmt.Sprintf("parsed-collection:%s:%s", basePath, slug)
}

func (s *Service) storeParsedCollection(ns, basePath string, src *Source, res *ListResult, ttl time.Duration) {
	f := s.fetcher()
	if f == nil || f.Store == nil || res == nil {
		return
	}
	if ttl <= 0 {
		ttl = time.Duration(src.CacheTTLSeconds) * time.Second
	}
	if ttl <= 0 {
		ttl = time.Duration(defaultCacheTTLSecs) * time.Second
	}
	body, err := json.Marshal(res)
	if err != nil {
		return
	}
	now := time.Now()
	ent := &cache.Entry{
		Body:        body,
		ContentType: "application/json",
		FetchedAt:   now,
		ExpiresAt:   now.Add(ttl),
		StaleUntil:  now.Add(30 * 24 * time.Hour),
	}
	if err := f.Store.Set(ns, parsedCollectionCacheKey(basePath, src.Slug), ent); err != nil {
		slog.Debug("store parsed external source collection cache failed", "slug", src.Slug, "err", err)
	}
}

// FetchCollectionCachedContext reads a collection strictly from L1/L2 cache without
// triggering any outbound HTTP request. Stale cached data is still returned; cold=true
// means no cached collection exists at all.
func (s *Service) FetchCollectionCachedContext(ctx context.Context, slug string) (*Source, *ListResult, bool, error) {
	src, err := s.GetBySlug(slug)
	if err != nil || src == nil || src.Status != "active" {
		return src, nil, false, err
	}
	bp := s.effectiveBasePath(ctx)
	ns := sourceCacheNamespace(src.Slug)
	gen := s.currentGeneration(ns)
	cacheKey := fmt.Sprintf("collection:%s:%s", bp, src.Slug)

	s.mu.RLock()
	if ent, ok := s.cache[cacheKey]; ok && ent.generation == gen && ent.basePath == bp && ent.list != nil {
		res := ent.list
		s.mu.RUnlock()
		return src, res, false, nil
	}
	s.mu.RUnlock()

	if f := s.fetcher(); f != nil && f.Store != nil {
		if ent, state := f.Store.Get(ns, parsedCollectionCacheKey(bp, src.Slug)); state != cache.LookupMiss && len(ent.Body) > 0 {
			var res ListResult
			if err := json.Unmarshal(ent.Body, &res); err == nil {
				normalized := normalizeListResult(&res)
				if len(normalized.Groups) == 0 {
					normalized.Groups = BuildGroupSummaries(normalized.Items)
				}
				return src, normalized, false, nil
			}
		}
	}
	return src, nil, true, nil
}

// FilterAndPaginateCollection applies in-memory search/filter/pagination to a collection.
func FilterAndPaginateCollection(col *ListResult, q QueryParams) *ListResult {
	return filterAndPaginateCollection(col, q)
}

func sortCollectionItems(items []Item) {
	hasOrder := false
	for _, it := range items {
		if it.Order != 0 {
			hasOrder = true
			break
		}
	}
	if !hasOrder {
		return
	}
	sort.SliceStable(items, func(i, j int) bool {
		oi, oj := items[i].Order, items[j].Order
		if oi == 0 && oj != 0 {
			return false
		}
		if oi != 0 && oj == 0 {
			return true
		}
		if oi != oj {
			return oi < oj
		}
		return false
	})
}

// BuildGroupSummaries computes distinct ordered groups with counts from a slice of items.
func BuildGroupSummaries(items []Item) []GroupSummary {
	order := make([]string, 0)
	byKey := make(map[string]*GroupSummary)
	for _, it := range items {
		g := SanitizeItemPath(it.Group)
		if g == "" {
			continue
		}
		gs, ok := byKey[g]
		if !ok {
			lbl := strings.TrimSpace(it.GroupLabel)
			if lbl == "" {
				lbl = humanizeGroupKey(g)
			}
			gs = &GroupSummary{Key: g, Label: lbl}
			byKey[g] = gs
			order = append(order, g)
		} else if gs.Label == humanizeGroupKey(g) && strings.TrimSpace(it.GroupLabel) != "" {
			gs.Label = strings.TrimSpace(it.GroupLabel)
		}
		gs.Count++
	}
	out := make([]GroupSummary, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out
}

func humanizeGroupKey(g string) string {
	return core.HumanizeKey(g)
}

func canonicalQueryKey(slug string, q QueryParams) string {
	var b strings.Builder
	fmt.Fprintf(&b, "query:%s:p=%d:pp=%d:g=%s:t=%s:q=%s:s=%s",
		slug, q.Page, q.PerPage, q.Group, q.Tag, q.Search, q.Sort)
	if len(q.Filters) > 0 {
		keys := make([]string, 0, len(q.Filters))
		for k := range q.Filters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, ":f.%s=%s", k, q.Filters[k])
		}
	}
	return b.String()
}

// FetchQuery retrieves a paginated and optionally filtered list of items for an active source.
// In collection mode, filtering and pagination are applied over the cached full collection.
// In query mode, parameters are forwarded directly to the provider and cached per canonical query key.
func (s *Service) FetchQuery(slug string, q QueryParams) (*Source, *ListResult, error) {
	return s.FetchQueryContext(context.Background(), slug, q)
}

// FetchQueryContext retrieves a paginated and optionally filtered list using request context BasePath when present.
func (s *Service) FetchQueryContext(ctx context.Context, slug string, q QueryParams) (*Source, *ListResult, error) {
	src, err := s.GetBySlug(slug)
	if err != nil || src == nil || src.Status != "active" {
		return src, nil, err
	}
	if q.Page <= 0 {
		q.Page = 1
	}
	mode := s.ProviderMode(src.Provider)
	if mode == ModeCollection {
		_, col, err := s.fetchCollectionForSource(ctx, src, false)
		if err != nil {
			return src, nil, err
		}
		return src, filterAndPaginateCollection(col, q), nil
	}

	// Query mode: forward QueryParams directly to the provider with per-query caching.
	if q.PerPage <= 0 {
		q.PerPage = defaultPageSize
	} else if q.PerPage > maxQueryPageSize {
		q.PerPage = maxQueryPageSize
	}
	return s.fetchQueryDirect(ctx, src, q, false)
}

func (s *Service) fetchQueryDirect(ctx context.Context, src *Source, q QueryParams, forceRevalidate bool) (*Source, *ListResult, error) {
	ns := sourceCacheNamespace(src.Slug)
	bp := s.effectiveBasePath(ctx)
	cacheKey := bp + ":" + canonicalQueryKey(src.Slug, q)
	gen := s.currentGeneration(ns)

	if !forceRevalidate {
		s.mu.RLock()
		if ent, ok := s.cache[cacheKey]; ok && ent.generation == gen && ent.basePath == bp && time.Now().Before(ent.expiresAt) && ent.list != nil {
			res := ent.list
			s.mu.RUnlock()
			return src, res, nil
		}
		s.mu.RUnlock()
	}

	prov, ok := s.GetProvider(src.Provider)
	if !ok {
		return src, nil, fmt.Errorf("unknown provider %q", src.Provider)
	}

	sfKey := cacheKey
	if forceRevalidate {
		sfKey += ":revalidate"
	}

	val, err, _ := s.sf.Do(sfKey, func() (any, error) {
		curGen := s.currentGeneration(ns)
		if !forceRevalidate {
			s.mu.RLock()
			if ent, ok := s.cache[cacheKey]; ok && ent.generation == curGen && ent.basePath == bp && time.Now().Before(ent.expiresAt) && ent.list != nil {
				res := ent.list
				s.mu.RUnlock()
				return res, nil
			}
			s.mu.RUnlock()
		}

		creds, err := s.loadCredentials(src.ID)
		if err != nil {
			return nil, err
		}
		servedStale := false
		pctx := s.buildProviderContext(ctx, src, creds, false, forceRevalidate, &servedStale)
		rawRes, err := prov.FetchList(pctx, q)
		if err != nil {
			return nil, err
		}
		res := normalizeListResult(rawRes)
		if res.Page <= 0 {
			res.Page = q.Page
		}
		if res.PerPage <= 0 {
			res.PerPage = q.PerPage
		}
		if l1TTL := s.parsedTTL(src, servedStale); l1TTL > 0 {
			s.mu.Lock()
			s.cache[cacheKey] = parsedCacheEntry{
				namespace:  ns,
				generation: curGen,
				basePath:   bp,
				list:       res,
				expiresAt:  time.Now().Add(l1TTL),
			}
			s.mu.Unlock()
		}
		return res, nil
	})
	if err != nil {
		return src, nil, err
	}
	return src, val.(*ListResult), nil
}

func filterAndPaginateCollection(col *ListResult, q QueryParams) *ListResult {
	if col == nil {
		return &ListResult{Items: []Item{}, Page: 1}
	}
	groupFilter := SanitizeItemPath(q.Group)
	tagFilter := strings.ToLower(strings.TrimSpace(q.Tag))
	searchFilter := strings.ToLower(strings.TrimSpace(q.Search))

	filtered := make([]Item, 0, len(col.Items))
	for _, it := range col.Items {
		if groupFilter != "" {
			ig := SanitizeItemPath(it.Group)
			if ig != groupFilter && !strings.HasPrefix(ig, groupFilter+"/") {
				continue
			}
		}
		if tagFilter != "" {
			matched := false
			for _, t := range it.Tags {
				if strings.EqualFold(strings.TrimSpace(t), tagFilter) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if searchFilter != "" {
			haystack := strings.ToLower(it.Title + " " + it.Excerpt + " " + it.Author + " " + it.Group + " " + it.GroupLabel + " " + strings.Join(it.Tags, " "))
			if !strings.Contains(haystack, searchFilter) {
				continue
			}
		}
		filtered = append(filtered, it)
	}

	if q.Sort != "" {
		switch strings.ToLower(strings.TrimSpace(q.Sort)) {
		case "title", "title_asc":
			sort.SliceStable(filtered, func(i, j int) bool {
				return strings.ToLower(filtered[i].Title) < strings.ToLower(filtered[j].Title)
			})
		case "title_desc":
			sort.SliceStable(filtered, func(i, j int) bool {
				return strings.ToLower(filtered[i].Title) > strings.ToLower(filtered[j].Title)
			})
		case "date_asc", "oldest":
			sort.SliceStable(filtered, func(i, j int) bool {
				return filtered[i].PublishedAt < filtered[j].PublishedAt
			})
		case "date_desc", "newest":
			sort.SliceStable(filtered, func(i, j int) bool {
				return filtered[i].PublishedAt > filtered[j].PublishedAt
			})
		}
	}

	total := len(filtered)
	page := q.Page
	if page <= 0 {
		page = 1
	}
	perPage := q.PerPage
	if perPage <= 0 {
		return &ListResult{
			Items:   filtered,
			Total:   total,
			Page:    1,
			PerPage: total,
			HasMore: false,
			Groups:  col.Groups,
		}
	}

	start := (page - 1) * perPage
	if start >= total {
		return &ListResult{
			Items:   []Item{},
			Total:   total,
			Page:    page,
			PerPage: perPage,
			HasMore: false,
			Groups:  col.Groups,
		}
	}
	end := start + perPage
	if end > total {
		end = total
	}
	return &ListResult{
		Items:   filtered[start:end],
		Total:   total,
		Page:    page,
		PerPage: perPage,
		HasMore: end < total,
		Groups:  col.Groups,
	}
}

// FetchList retrieves up to `limit` items for an active external source slug.
func (s *Service) FetchList(slug string, limit int) (*Source, []Item, error) {
	src, res, err := s.FetchQuery(slug, QueryParams{Page: 1, PerPage: limit})
	if err != nil || res == nil {
		return src, nil, err
	}
	return src, res.Items, nil
}

// FetchDetail retrieves a single item from an active external source by item path or slug.
func (s *Service) FetchDetail(slug, itemPath string) (*Source, *Item, error) {
	return s.FetchDetailContext(context.Background(), slug, itemPath)
}

// FetchDetailContext retrieves a single item using request context BasePath when present.
func (s *Service) FetchDetailContext(ctx context.Context, slug, itemPath string) (*Source, *Item, error) {
	src, err := s.GetBySlug(slug)
	if err != nil || src == nil || src.Status != "active" {
		return src, nil, err
	}
	return s.fetchDetailForSource(ctx, src, itemPath, false)
}

func (s *Service) fetchDetailForSource(ctx context.Context, src *Source, itemPath string, forceRevalidate bool) (*Source, *Item, error) {
	cleanPath := SanitizeItemPath(itemPath)
	ns := sourceCacheNamespace(src.Slug)
	bp := s.effectiveBasePath(ctx)
	cacheKey := fmt.Sprintf("detail:%s:%s:%s", bp, src.Slug, cleanPath)
	gen := s.currentGeneration(ns)

	if !forceRevalidate {
		s.mu.RLock()
		if ent, ok := s.cache[cacheKey]; ok && ent.generation == gen && ent.basePath == bp && time.Now().Before(ent.expiresAt) {
			detail := ent.detail
			s.mu.RUnlock()
			return src, detail, nil
		}
		s.mu.RUnlock()
	}

	prov, ok := s.GetProvider(src.Provider)
	if !ok {
		return src, nil, fmt.Errorf("unknown provider %q", src.Provider)
	}

	sfKey := cacheKey
	if forceRevalidate {
		sfKey += ":revalidate"
	}

	val, err, _ := s.sf.Do(sfKey, func() (any, error) {
		curGen := s.currentGeneration(ns)
		if !forceRevalidate {
			s.mu.RLock()
			if ent, ok := s.cache[cacheKey]; ok && ent.generation == curGen && ent.basePath == bp && time.Now().Before(ent.expiresAt) {
				detail := ent.detail
				s.mu.RUnlock()
				return detail, nil
			}
			s.mu.RUnlock()
		}

		creds, err := s.loadCredentials(src.ID)
		if err != nil {
			return nil, err
		}
		servedStale := false
		pctx := s.buildProviderContext(ctx, src, creds, false, forceRevalidate, &servedStale)
		item, err := prov.FetchDetail(pctx, cleanPath)
		if err != nil {
			return nil, err
		}
		if item != nil {
			norm := NormalizeItem(*item)
			item = &norm
			if l1TTL := s.parsedTTL(src, servedStale); l1TTL > 0 {
				s.mu.Lock()
				s.cache[cacheKey] = parsedCacheEntry{
					namespace:  ns,
					generation: curGen,
					basePath:   bp,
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

// FetchSitemapEntries returns indexable item paths and lastmod values for an active mounted source.
func (s *Service) FetchSitemapEntries(slug string) (*Source, []SitemapEntry, error) {
	src, err := s.GetBySlug(slug)
	if err != nil || src == nil || src.Status != "active" || !src.IsMounted() {
		return src, nil, err
	}
	prov, ok := s.GetProvider(src.Provider)
	if !ok {
		return src, nil, fmt.Errorf("unknown provider %q", src.Provider)
	}

	if sp, ok := prov.(SitemapProvider); ok {
		ns := sourceCacheNamespace(src.Slug)
		cacheKey := fmt.Sprintf("sitemap:%s", src.Slug)
		gen := s.currentGeneration(ns)

		s.mu.RLock()
		if ent, ok := s.cache[cacheKey]; ok && ent.generation == gen && time.Now().Before(ent.expiresAt) && ent.sitemap != nil {
			entries := ent.sitemap
			s.mu.RUnlock()
			return src, entries, nil
		}
		s.mu.RUnlock()

		creds, err := s.loadCredentials(src.ID)
		if err != nil {
			return src, nil, err
		}
		servedStale := false
		pctx := s.buildProviderContext(context.Background(), src, creds, false, false, &servedStale)
		rawEntries, err := sp.FetchSitemap(pctx)
		if err != nil {
			return src, nil, err
		}
		entries := make([]SitemapEntry, 0, min(len(rawEntries), maxSitemapEntries))
		for _, e := range rawEntries {
			if len(entries) >= maxSitemapEntries {
				break
			}
			entries = append(entries, SitemapEntry{
				Path:    SanitizeItemPath(e.Path),
				LastMod: strings.TrimSpace(e.LastMod),
			})
		}
		if l1TTL := s.parsedTTL(src, servedStale); l1TTL > 0 {
			s.mu.Lock()
			s.cache[cacheKey] = parsedCacheEntry{
				namespace:  ns,
				generation: gen,
				sitemap:    entries,
				expiresAt:  time.Now().Add(l1TTL),
			}
			s.mu.Unlock()
		}
		return src, entries, nil
	}

	if s.ProviderMode(src.Provider) == ModeCollection {
		_, col, err := s.fetchCollectionForSource(context.Background(), src, false)
		if err != nil {
			return src, nil, err
		}
		entries := make([]SitemapEntry, 0, min(len(col.Items), maxSitemapEntries))
		for _, it := range col.Items {
			if len(entries) >= maxSitemapEntries {
				break
			}
			entries = append(entries, SitemapEntry{
				Path:    it.EffectivePath(),
				LastMod: core.FirstNonEmpty(it.UpdatedAt, it.PublishedAt),
			})
		}
		return src, entries, nil
	}

	return src, nil, nil
}

// TestSource bypasses cache and verifies live connectivity to an external source by ID.
func (s *Service) TestSource(id string) (int, error) {
	src, err := s.GetByID(id)
	if err != nil || src == nil {
		return 0, errors.New("external source not found")
	}
	prov, ok := s.GetProvider(src.Provider)
	if !ok {
		return 0, fmt.Errorf("unknown provider %q", src.Provider)
	}
	creds, err := s.loadCredentials(src.ID)
	if err != nil {
		return 0, err
	}
	pctx := s.buildProviderContext(context.Background(), src, creds, true, false, nil)
	res, err := prov.FetchList(pctx, QueryParams{Page: 1, PerPage: 10})
	if err != nil {
		return 0, err
	}
	if res == nil {
		return 0, nil
	}
	return len(res.Items), nil
}

// WarmSource revalidates and warms the cache for a single active source using conditional requests
// (preserving stale-if-error safety), invalidating all workers via generation bump, and updates last_refreshed_at.
func (s *Service) WarmSource(slug string) (int, error) {
	return s.WarmSourceContext(context.Background(), slug)
}

// WarmSourceContext performs WarmSource with optional request context (e.g. BasePath).
func (s *Service) WarmSourceContext(ctx context.Context, slug string) (int, error) {
	src, err := s.GetBySlug(slug)
	if err != nil {
		return 0, err
	}
	if src == nil {
		return 0, errors.New("external source not found")
	}
	if src.Status != "active" {
		return 0, fmt.Errorf("external source %q is not active", src.Slug)
	}

	// Mark all cached HTTP responses (list + details) stale while retaining bodies/ETags for 304 & stale-if-error,
	// and bump .generation so every worker invalidates its L1 parsed & HTTP caches.
	s.markSourceCacheStale(src.Slug)

	var count int
	if s.ProviderMode(src.Provider) == ModeQuery {
		_, res, err := s.fetchQueryDirect(ctx, src, QueryParams{Page: 1, PerPage: defaultPageSize}, true)
		if err != nil {
			return 0, err
		}
		if res != nil {
			count = len(res.Items)
		}
	} else {
		_, res, err := s.fetchCollectionForSource(ctx, src, true)
		if err != nil {
			return 0, err
		}
		if res != nil {
			count = len(res.Items)
			// Warm collection detail pages (up to maxWarmDetailItems). Because markSourceCacheStale
			// already expired detail HTTP entries while fetchCollectionForSource refreshed the list URL,
			// detail-specific endpoints (e.g. GitHub Docs markdown files) conditionally revalidate via
			// ETag/304 while feed-based providers hit the freshly-warmed list cache with zero extra requests.
			seenPaths := make(map[string]struct{}, min(len(res.Items), maxWarmDetailItems))
			warmed := 0
			for _, it := range res.Items {
				if warmed >= maxWarmDetailItems {
					break
				}
				if ctx != nil && ctx.Err() != nil {
					break
				}
				p := it.EffectivePath()
				if p == "" {
					continue
				}
				if _, dup := seenPaths[p]; dup {
					continue
				}
				seenPaths[p] = struct{}{}
				_, _, _ = s.fetchDetailForSource(ctx, src, p, false)
				warmed++
			}
		}
	}
	_ = s.TouchLastRefreshed(src.ID, time.Now().UTC())
	return count, nil
}

// RefreshDueSources checks all active sources with refresh_interval_minutes > 0
// and warms any source whose last_refreshed_at is due.
func (s *Service) RefreshDueSources(ctx context.Context) (refreshed int, failed int, err error) {
	rows, err := s.db.Query(selectSourceColumns + ` WHERE es.status = 'active' AND es.refresh_interval_minutes > 0`)
	if err != nil {
		return 0, 0, err
	}
	var sources []*Source
	for rows.Next() {
		src, scanErr := scanSource(rows)
		if scanErr != nil {
			rows.Close()
			return 0, 0, scanErr
		}
		sources = append(sources, src)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, 0, err
	}
	rows.Close()

	now := time.Now().UTC()
	for _, src := range sources {
		if ctx != nil && ctx.Err() != nil {
			return refreshed, failed, ctx.Err()
		}
		if !isSourceDueForRefresh(src, now) {
			continue
		}
		if _, warmErr := s.WarmSourceContext(ctx, src.Slug); warmErr != nil {
			failed++
			continue
		}
		refreshed++
	}
	return refreshed, failed, nil
}

func isSourceDueForRefresh(src *Source, now time.Time) bool {
	if src == nil || src.RefreshIntervalMinutes <= 0 {
		return false
	}
	if strings.TrimSpace(src.LastRefreshedAt) == "" {
		return true
	}
	last, err := time.Parse(time.RFC3339, src.LastRefreshedAt)
	if err != nil {
		return true
	}
	interval := time.Duration(src.RefreshIntervalMinutes) * time.Minute
	return now.Sub(last) >= interval
}

// --- Declarative Component Registration ---

// RegisterComponent registers the `external_source` declarative component in reg.
func (s *Service) RegisterComponent(reg *component.Registry) {
	if reg == nil {
		return
	}
	reg.Register(&component.Definition{
		Type:        "external_source",
		Label:       "External Source",
		Icon:        "📡",
		Description: "Displays cached items from a configured External Source (RSS, YouTube, JSON API, or plugin providers).",
		Template:    "external-source.html",
		Params: []component.ParamSpec{
			{Name: "slug", Label: "Source slug", Type: "text", Default: "", Hint: "Slug of the External Source configured in Admin → External Sources."},
			{Name: "title", Label: "Heading", Type: "text", Default: "", Hint: "Optional heading shown above the items."},
			{Name: "group", Label: "Group / Section filter", Type: "text", Default: "", Hint: "Optional group key to filter items."},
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
				Hint:    "Leave blank to follow the source's mount_path setting (internal when mounted, external when component-only).",
				Options: []component.ParamOption{
					{Value: "", Label: "Source default"},
					{Value: "external", Label: "External URL (original link)"},
					{Value: "internal", Label: "Internal page ({mount_path}/{path})"},
				},
			},
			{Name: "show_image", Label: "Show thumbnail images", Type: "boolean", Default: true},
			{Name: "show_excerpt", Label: "Show excerpts", Type: "boolean", Default: true},
			{Name: "show_date", Label: "Show dates", Type: "boolean", Default: true},
		},
		Provider: func(rc *component.RenderContext, params map[string]any) (map[string]any, error) {
			slug := strings.TrimSpace(compParamString(params, "slug", ""))
			title := strings.TrimSpace(compParamString(params, "title", ""))
			group := strings.TrimSpace(compParamString(params, "group", ""))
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

			src, res, err := s.FetchQuery(slug, QueryParams{Page: 1, PerPage: limit, Group: group})
			if err != nil || src == nil || res == nil || len(res.Items) == 0 {
				return empty, nil
			}
			items := res.Items

			linkMode := strings.ToLower(strings.TrimSpace(compParamString(params, "link_mode", "")))
			if linkMode != "internal" && linkMode != "external" {
				if src.IsMounted() {
					linkMode = "internal"
				} else {
					linkMode = "external"
				}
			}

			sourceURL := ""
			if src.IsMounted() {
				sourceURL = rc.URL(src.MountPath)
			}

			viewItems := make([]map[string]any, 0, len(items))
			for _, it := range items {
				internalURL := ""
				if pubPath := src.ItemPublicPath(it); pubPath != "" {
					internalURL = rc.URL(pubPath)
				}
				externalURL := safeHTTPURL(it.URL)

				href := ""
				isExternal := false
				if linkMode == "internal" {
					if internalURL != "" {
						href = internalURL
					} else if externalURL != "" {
						href = externalURL
						isExternal = true
					}
				} else {
					if externalURL != "" {
						href = externalURL
						isExternal = true
					} else if internalURL != "" {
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
					"path":         it.EffectivePath(),
					"title":        it.Title,
					"excerpt":      it.Excerpt,
					"url":          href,
					"external_url": externalURL,
					"internal_url": internalURL,
					"is_external":  isExternal,
					"author":       it.Author,
					"published_at": it.PublishedAt,
					"updated_at":   it.UpdatedAt,
					"date":         shortDate,
					"image_url":    imgURL,
					"has_image":    hasImage,
					"group":        it.Group,
					"group_label":  it.GroupLabel,
					"order":        it.Order,
					"tags":         it.Tags,
					"meta":         it.Meta,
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
					"mount_path":   src.MountPath,
					"is_mounted":   src.IsMounted(),
					"expose_pages": src.IsMounted(),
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
