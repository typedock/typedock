package external

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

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
}

type cacheEntry struct {
	items     []Item
	detail    *Item
	expiresAt time.Time
}

// Service manages external source definitions, encrypted credentials, and cached reads.
type Service struct {
	db         *db.DB
	appKey     string
	HTTPClient *http.Client // defaults to SSRF-guarded core.NewSafeHTTPClient(10s)

	mu    sync.RWMutex
	cache map[string]cacheEntry
}

func NewService(database *db.DB, appKey string) *Service {
	return &Service{
		db:         database,
		appKey:     appKey,
		HTTPClient: core.NewSafeHTTPClient(10 * time.Second),
		cache:      make(map[string]cacheEntry),
	}
}

func (s *Service) client() *http.Client {
	if s.HTTPClient != nil {
		return s.HTTPClient
	}
	return core.NewSafeHTTPClient(10 * time.Second)
}

func (s *Service) List() ([]*Source, error) {
	rows, err := s.db.Query(`
		SELECT es.id, es.slug, es.name, COALESCE(es.description, ''), es.provider, es.status,
		       COALESCE(es.config, '{}'), COALESCE(es.field_mapping, '{}'), COALESCE(es.detail_template, ''),
		       es.cache_ttl_seconds, es.created_at, es.updated_at,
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
		       es.cache_ttl_seconds, es.created_at, es.updated_at,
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
		       es.cache_ttl_seconds, es.created_at, es.updated_at,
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
		src        Source
		cfgRaw     string
		mapRaw     string
		hasCredInt int
	)
	if err := scanner.Scan(
		&src.ID, &src.Slug, &src.Name, &src.Description, &src.Provider, &src.Status,
		&cfgRaw, &mapRaw, &src.DetailTemplate, &src.CacheTTLSeconds,
		&src.CreatedAt, &src.UpdatedAt, &hasCredInt,
	); err != nil {
		return nil, err
	}
	src.Config = map[string]string{}
	src.FieldMapping = map[string]string{}
	_ = json.Unmarshal([]byte(cfgRaw), &src.Config)
	_ = json.Unmarshal([]byte(mapRaw), &src.FieldMapping)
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
	cfgJSON, _ := json.Marshal(in.Config)
	mapJSON, _ := json.Marshal(in.FieldMapping)

	id := core.NewID()
	now := core.NowUTC()
	_, err := s.db.Exec(`
		INSERT INTO external_sources (id, slug, name, description, provider, status, config, field_mapping, detail_template, cache_ttl_seconds, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, slug, name, in.Description, provider, status, string(cfgJSON), string(mapJSON), in.DetailTemplate, ttl, now, now)
	if err != nil {
		return nil, err
	}

	if len(in.Credentials) > 0 {
		if err := s.saveCredentials(id, in.Credentials); err != nil {
			return nil, err
		}
	}
	s.ClearCache()
	return s.GetByID(id)
}

func (s *Service) Delete(id string) error {
	_, err := s.db.Exec(`DELETE FROM external_sources WHERE id = ?`, id)
	s.ClearCache()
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

func (s *Service) ClearCache() {
	s.mu.Lock()
	s.cache = make(map[string]cacheEntry)
	s.mu.Unlock()
}

// FetchList retrieves items for an active external source slug with TTL caching.
func (s *Service) FetchList(slug string, limit int) (*Source, []Item, error) {
	src, err := s.GetBySlug(slug)
	if err != nil || src == nil || src.Status != "active" {
		return src, nil, err
	}
	cacheKey := fmt.Sprintf("list:%s:%d", slug, limit)
	s.mu.RLock()
	if ent, ok := s.cache[cacheKey]; ok && time.Now().Before(ent.expiresAt) {
		s.mu.RUnlock()
		return src, ent.items, nil
	}
	s.mu.RUnlock()

	prov, ok := builtinProviders[src.Provider]
	if !ok {
		return src, nil, fmt.Errorf("unknown provider %q", src.Provider)
	}
	creds, err := s.loadCredentials(src.ID)
	if err != nil {
		return src, nil, err
	}
	items, err := prov.FetchList(s.client(), src.Config, creds, src.FieldMapping, limit)
	if err != nil {
		return src, nil, err
	}
	s.mu.Lock()
	s.cache[cacheKey] = cacheEntry{
		items:     items,
		expiresAt: time.Now().Add(time.Duration(src.CacheTTLSeconds) * time.Second),
	}
	s.mu.Unlock()
	return src, items, nil
}

// FetchDetail retrieves a single item from an active external source with TTL caching.
func (s *Service) FetchDetail(slug, itemSlug string) (*Source, *Item, error) {
	src, err := s.GetBySlug(slug)
	if err != nil || src == nil || src.Status != "active" {
		return src, nil, err
	}
	cacheKey := fmt.Sprintf("detail:%s:%s", slug, itemSlug)
	s.mu.RLock()
	if ent, ok := s.cache[cacheKey]; ok && time.Now().Before(ent.expiresAt) {
		s.mu.RUnlock()
		return src, ent.detail, nil
	}
	s.mu.RUnlock()

	prov, ok := builtinProviders[src.Provider]
	if !ok {
		return src, nil, fmt.Errorf("unknown provider %q", src.Provider)
	}
	creds, err := s.loadCredentials(src.ID)
	if err != nil {
		return src, nil, err
	}
	item, err := prov.FetchDetail(s.client(), src.Config, creds, src.FieldMapping, itemSlug)
	if err != nil {
		return src, nil, err
	}
	if item != nil {
		s.mu.Lock()
		s.cache[cacheKey] = cacheEntry{
			detail:    item,
			expiresAt: time.Now().Add(time.Duration(src.CacheTTLSeconds) * time.Second),
		}
		s.mu.Unlock()
	}
	return src, item, nil
}

// TestSource bypasses cache and verifies connectivity to an external source by ID.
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
	items, err := prov.FetchList(s.client(), src.Config, creds, src.FieldMapping, 10)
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
		Label:       "External Source List",
		Description: "Displays cached items from a configured External Source.",
		RenderDirect: func(rc *component.RenderContext, params map[string]any) (string, error) {
			slug, _ := params["slug"].(string)
			if strings.TrimSpace(slug) == "" {
				return "", nil
			}
			limit := 5
			if lv, ok := params["limit"].(float64); ok && lv > 0 {
				limit = int(lv)
			} else if lv, ok := params["limit"].(int); ok && lv > 0 {
				limit = lv
			}
			src, items, err := s.FetchList(slug, limit)
			if err != nil || src == nil || len(items) == 0 {
				return "", nil
			}
			var b strings.Builder
			b.WriteString(`<ul class="td-external-source-list">`)
			for _, it := range items {
				href := rc.URL("/sources/" + src.Slug + "/" + it.Slug)
				fmt.Fprintf(&b, `<li><a href="%s">%s</a></li>`, html.EscapeString(href), html.EscapeString(it.Title))
			}
			b.WriteString(`</ul>`)
			return b.String(), nil
		},
	})
}
