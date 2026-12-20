package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/typedock/typedock/internal/component"
)

const (
	// APIVersion is the supported declarative site state schema version.
	APIVersion = "typedock/v1"
	// ExternalSourceName namespaces posts/pages managed via declarative CLI apply.
	ExternalSourceName = "state"
	// RedactedPlaceholder marks masked secret values in exported state and diffs.
	RedactedPlaceholder = "[REDACTED]"
)

// Document is the top-level declarative site state document (`typedock/v1`).
// Omitted sections are left untouched during apply.
type Document struct {
	Schema          string                 `json:"$schema,omitempty"`
	APIVersion      string                 `json:"apiVersion"`
	Site            *SiteSpec              `json:"site,omitempty"`
	Theme           *ThemeSpec             `json:"theme,omitempty"`
	Plugins         map[string]PluginSpec  `json:"plugins,omitempty"`
	Taxonomies      *TaxonomiesSpec        `json:"taxonomies,omitempty"`
	Pages           *ContentCollectionSpec `json:"pages,omitempty"`
	Posts           *ContentCollectionSpec `json:"posts,omitempty"`
	Menus           map[string]MenuSpec    `json:"menus,omitempty"`
	Slots           map[string]SlotSpec    `json:"slots,omitempty"`
	ExternalSources *ExternalSourcesSpec   `json:"external_sources,omitempty"`
}

// SiteSpec declares site-wide options. Nil fields are left unchanged.
type SiteSpec struct {
	Name              *string   `json:"name,omitempty"`
	Description       *string   `json:"description,omitempty"`
	Language          *string   `json:"language,omitempty"`
	AdminLocale       *string   `json:"admin_locale,omitempty"`
	Timezone          *string   `json:"timezone,omitempty"`
	HomeMode          *string   `json:"home_mode,omitempty"`
	HomePageSlug      *string   `json:"home_page_slug,omitempty"`
	PostsArchiveSlug  *string   `json:"posts_archive_slug,omitempty"`
	PostsArchiveLabel *string   `json:"posts_archive_label,omitempty"`
	PostPermalinkMode *string   `json:"post_permalink_mode,omitempty"`
	PostsPerPage      *int      `json:"posts_per_page,omitempty"`
	EmbedAllowedHosts *[]string `json:"embed_allowed_hosts,omitempty"`
	SEO               *SEOSpec  `json:"seo,omitempty"`
}

// SEOSpec declares SEO site options.
type SEOSpec struct {
	DefaultRobots     *string `json:"default_robots,omitempty"`
	RobotsDisallowAll *bool   `json:"robots_disallow_all,omitempty"`
	RobotsTxt         *string `json:"robots_txt,omitempty"`
	TwitterHandle     *string `json:"twitter_handle,omitempty"`
	DefaultOGImage    *string `json:"default_og_image,omitempty"`
}

// ThemeSpec declares the active theme and optional theme settings overrides.
type ThemeSpec struct {
	Slug     *string                   `json:"slug,omitempty"`
	Settings map[string]map[string]any `json:"settings,omitempty"`
}

// PluginSpec declares a plugin's enabled state and optional plugin option values.
type PluginSpec struct {
	Enabled  *bool          `json:"enabled,omitempty"`
	Settings map[string]any `json:"settings,omitempty"`
}

// TaxonomiesSpec declares desired categories and tags.
type TaxonomiesSpec struct {
	Prune      bool           `json:"prune,omitempty"`
	Categories []CategorySpec `json:"categories,omitempty"`
	Tags       []TagSpec      `json:"tags,omitempty"`
}

// CategorySpec declares a single category matched by slug.
type CategorySpec struct {
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Description string `json:"description,omitempty"`
	ParentSlug  string `json:"parent_slug,omitempty"`
	SortOrder   int    `json:"sort_order,omitempty"`
}

// TagSpec declares a single tag matched by slug.
type TagSpec struct {
	Name string `json:"name"`
	Slug string `json:"slug"`
}

// ContentCollectionSpec declares a set of posts or pages.
type ContentCollectionSpec struct {
	Prune bool              `json:"prune,omitempty"`
	Items []ContentItemSpec `json:"items,omitempty"`
}

// ContentItemSpec declares a single post or page reconciled by (external_source, external_id).
type ContentItemSpec struct {
	ExternalSource   string   `json:"external_source,omitempty"`
	ExternalID       string   `json:"external_id"`
	Slug             string   `json:"slug,omitempty"`
	Title            string   `json:"title"`
	Status           string   `json:"status,omitempty"`
	Body             *string  `json:"body,omitempty"`
	BodyMarkdown     *string  `json:"body_markdown,omitempty"`
	BodyMarkdownFile string   `json:"body_markdown_file,omitempty"`
	Excerpt          *string  `json:"excerpt,omitempty"`
	ParentSlug       *string  `json:"parent_slug,omitempty"`
	SortOrder        *int     `json:"sort_order,omitempty"`
	Template         *string  `json:"template,omitempty"`
	Layout           *string  `json:"layout,omitempty"`
	PublishedAt      *string  `json:"published_at,omitempty"`
	ScheduledAt      *string  `json:"scheduled_at,omitempty"`
	Categories       []string `json:"categories,omitempty"`
	Tags             []string `json:"tags,omitempty"`
	SEOTitle         *string  `json:"seo_title,omitempty"`
	MetaDescription  *string  `json:"meta_description,omitempty"`
	CanonicalURL     *string  `json:"canonical_url,omitempty"`
	Robots           *string  `json:"robots,omitempty"`
}

// MenuSpec declares a menu at a location (e.g. "header", "footer").
type MenuSpec struct {
	Name  string         `json:"name,omitempty"`
	Prune bool           `json:"prune,omitempty"`
	Items []MenuItemSpec `json:"items,omitempty"`
}

// MenuItemSpec declares a single ordered menu entry (supporting nested children and dynamic targets).
type MenuItemSpec struct {
	Label    string         `json:"label"`
	Page     string         `json:"page,omitempty"`
	Post     string         `json:"post,omitempty"`
	Category string         `json:"category,omitempty"`
	URL      string         `json:"url,omitempty"`
	CSSClass string         `json:"css_class,omitempty"`
	Icon     string         `json:"icon,omitempty"`
	Children []MenuItemSpec `json:"children,omitempty"`
}

// SlotSpec declares ordered component placements for a theme slot.
type SlotSpec struct {
	Prune bool           `json:"prune,omitempty"`
	Items []SlotItemSpec `json:"items,omitempty"`
}

// SlotItemSpec declares a single component placement inside a slot.
type SlotItemSpec struct {
	Component  string                    `json:"component"`
	Params     map[string]any            `json:"params,omitempty"`
	Conditions *component.SlotConditions `json:"conditions,omitempty"`
}

// ExternalSourcesSpec declares desired external content sources.
type ExternalSourcesSpec struct {
	Prune bool                 `json:"prune,omitempty"`
	Items []ExternalSourceSpec `json:"items,omitempty"`
}

// ExternalSourceSpec declares a single external source matched by slug.
type ExternalSourceSpec struct {
	Slug                   string            `json:"slug"`
	Name                   string            `json:"name"`
	Description            string            `json:"description,omitempty"`
	Provider               string            `json:"provider"`
	Status                 string            `json:"status,omitempty"`
	MountPath              string            `json:"mount_path,omitempty"`
	Searchable             *bool             `json:"searchable,omitempty"`
	IncludeInSitemap       *bool             `json:"include_in_sitemap,omitempty"`
	RefreshIntervalMinutes *int              `json:"refresh_interval_minutes,omitempty"`
	CacheTTLSeconds        *int              `json:"cache_ttl_seconds,omitempty"`
	Config                 map[string]string `json:"config,omitempty"`
	FieldMapping           map[string]string `json:"field_mapping,omitempty"`
	DetailTemplate         string            `json:"detail_template,omitempty"`
	Credentials            map[string]string `json:"credentials,omitempty"`
	RevalidateSecret       *string           `json:"revalidate_secret,omitempty"`
}

// Action values emitted in ChangeRecord.
const (
	ActionCreate = "create"
	ActionUpdate = "update"
	ActionDelete = "delete"
	ActionNoop   = "noop"
	ActionError  = "error"
)

// ChangeRecord describes the planned or executed transition for a single resource.
type ChangeRecord struct {
	Action   string         `json:"action"`
	Resource string         `json:"resource"`
	Key      string         `json:"key"`
	Diff     map[string]any `json:"diff,omitempty"`
	Error    string         `json:"error,omitempty"`
}

// Summary aggregates counts of planned or applied resource actions.
type Summary struct {
	Created int `json:"created"`
	Updated int `json:"updated"`
	Deleted int `json:"deleted"`
	Noop    int `json:"noop"`
	Errors  int `json:"errors"`
}

// Result is the structured output of Plan/Apply.
type Result struct {
	APIVersion string         `json:"apiVersion"`
	DryRun     bool           `json:"dry_run"`
	HasChanges bool           `json:"has_changes"`
	HasErrors  bool           `json:"has_errors"`
	Summary    Summary        `json:"summary"`
	Changes    []ChangeRecord `json:"changes"`
}

func (r *Result) add(rec ChangeRecord) {
	r.Changes = append(r.Changes, rec)
	switch rec.Action {
	case ActionCreate:
		r.Summary.Created++
		r.HasChanges = true
	case ActionUpdate:
		r.Summary.Updated++
		r.HasChanges = true
	case ActionDelete:
		r.Summary.Deleted++
		r.HasChanges = true
	case ActionNoop:
		r.Summary.Noop++
	case ActionError:
		r.Summary.Errors++
		r.HasErrors = true
	}
}

// ParseDocument strictly parses a typedock/v1 JSON state document.
func ParseDocument(raw []byte) (*Document, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var doc Document
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse state JSON: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("parse state JSON: unexpected trailing tokens")
	}
	if doc.APIVersion != APIVersion {
		return nil, fmt.Errorf("unsupported apiVersion %q (expected %q)", doc.APIVersion, APIVersion)
	}
	return &doc, nil
}
