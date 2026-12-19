package component

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
)

const maxJSONLDNodesPerRequest = 64

// LocaleLink describes a public language destination for the current page.
type LocaleLink struct {
	Code           string
	Name           string
	URL            string
	IsCurrent      bool
	HasTranslation bool
	Indexable      bool
}

// RenderContext carries page-level context into component providers and slot evaluators.
type RenderContext struct {
	Locale            string
	DefaultLocale     string
	FallbackFrom      string
	Locales           []LocaleLink
	PageType          string // "home" | "archive" | "post" | "page" | "search" | "author" | "category" | "tag"
	Post              *content.Post
	Author            *auth.User
	Origin            string // e.g. "https://example.com" (no trailing slash)
	BasePath          string
	PostsArchiveSlug  string
	PostPermalinkMode string
	HomeMode          string
	HomePageID        string
	CurrentPath       string
	Query             string
	Request           *http.Request
	AllowGated        bool             // True when reader is authorized (or editor preview) to view content past reader_gate
	JSONLD            []map[string]any // Per-request Schema.org JSON-LD nodes contributed by rendered components
}

// AddJSONLD records a JSON-LD entity (without "@context") to be merged into the page's @graph.
func (rc *RenderContext) AddJSONLD(node map[string]any) {
	if rc == nil || len(node) == 0 || len(rc.JSONLD) >= maxJSONLDNodesPerRequest {
		return
	}
	typ, _ := node["@type"].(string)
	if strings.TrimSpace(typ) == "" {
		return
	}
	delete(node, "@context")
	rc.JSONLD = append(rc.JSONLD, node)
}

// URL builds a base-path-aware URL in the current public language.
func (rc *RenderContext) URL(p string) string {
	if rc == nil {
		return rc.baseURL(p)
	}
	return rc.URLForLocale(rc.Locale, p)
}

// URLForLocale builds a URL in the requested public language.
func (rc *RenderContext) URLForLocale(locale, p string) string {
	if rc == nil {
		return rc.baseURL(p)
	}
	return rc.baseURL(content.LocalizedPath(p, locale, rc.DefaultLocale))
}

func (rc *RenderContext) baseURL(p string) string {
	if p == "" {
		if rc == nil || rc.BasePath == "" {
			return "/"
		}
		return rc.BasePath + "/"
	}
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") || strings.HasPrefix(p, "//") {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if rc == nil || rc.BasePath == "" {
		return p
	}
	if p == "/" {
		return rc.BasePath + "/"
	}
	return rc.BasePath + p
}

// AbsoluteURL builds an absolute URL using Origin + BasePath when Origin is set,
// falling back to URL(p) when Origin is empty.
func (rc *RenderContext) AbsoluteURL(p string) string {
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return p
	}
	rel := rc.URL(p)
	if rc == nil || strings.TrimSpace(rc.Origin) == "" {
		return rel
	}
	return strings.TrimRight(strings.TrimSpace(rc.Origin), "/") + rel
}

// PostPath returns the canonical root-relative path (without BasePath) for a post or page.
func (rc *RenderContext) PostPath(p *content.Post) string {
	archiveSlug := "posts"
	mode := content.PermalinkModeArchive
	homeMode := ""
	homePageID := ""
	if rc != nil {
		if rc.PostsArchiveSlug != "" {
			archiveSlug = rc.PostsArchiveSlug
		}
		if rc.PostPermalinkMode != "" {
			mode = rc.PostPermalinkMode
		}
		homeMode = rc.HomeMode
		homePageID = rc.HomePageID
	}
	return content.PostPublicPath(p, content.SiteInfo{
		PostsArchiveSlug:  archiveSlug,
		PostPermalinkMode: mode,
		HomeMode:          homeMode,
		HomePageID:        homePageID,
	})
}

// PostURL returns the base-path-aware canonical URL for a post or page.
func (rc *RenderContext) PostURL(p *content.Post) string {
	if p != nil && p.Locale != "" {
		return rc.URLForLocale(p.Locale, rc.PostPath(p))
	}
	return rc.URL(rc.PostPath(p))
}

// CategoryURL returns the base-path-aware canonical URL for a category archive.
func (rc *RenderContext) CategoryURL(catSlug string) string {
	mode := content.PermalinkModeArchive
	if rc != nil && rc.PostPermalinkMode != "" {
		mode = rc.PostPermalinkMode
	}
	return rc.URL(content.CategoryPublicPath(catSlug, content.SiteInfo{
		PostPermalinkMode: mode,
	}))
}

// Provider computes template variables for a component.
type Provider func(ctx *RenderContext, params map[string]any) (map[string]any, error)

// ParamOption defines a selectable value/label pair for a "select" component parameter.
type ParamOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// ParamSpec describes a configurable parameter shown in the Tiptap editor component modal.
type ParamSpec struct {
	Name    string        `json:"name"`
	Label   string        `json:"label"`
	Type    string        `json:"type"` // "text" | "textarea" | "number" | "integer" | "boolean" | "select"
	Default any           `json:"default,omitempty"`
	Hint    string        `json:"hint,omitempty"`
	Options []ParamOption `json:"options,omitempty"`
}

// Definition describes a registered component (core or plugin-provided).
type Definition struct {
	Type               string
	Label              string
	Icon               string
	Description        string
	Placeable          []string // e.g. []string{"block", "slot"}; empty means both
	Params             []ParamSpec
	DefaultParams      map[string]any
	Template           string // relative template under components/, e.g. "latest-posts.html"
	RequiresCapability string // e.g. "content:unfiltered_html"
	Provider           Provider
	RenderDirect       func(ctx *RenderContext, params map[string]any) (string, error) // optional override for JS plugins
	FallbackRender     func(ctx *RenderContext, data map[string]any) (string, error)   // optional built-in HTML renderer used when Template is absent or Exec is nil
	RenderMarkdown     func(ctx *RenderContext, params map[string]any) (string, error) // optional public Markdown representation for componentBlock export
}

// EditorSchema returns the metadata object expected by window.typedockComponentDefs[type] in editor.bundle.js.
func (d *Definition) EditorSchema() map[string]any {
	icon := d.Icon
	if icon == "" {
		icon = "🧩"
	}
	defaults := make(map[string]any, len(d.Params)+len(d.DefaultParams))
	for _, p := range d.Params {
		if p.Default != nil {
			defaults[p.Name] = p.Default
		}
	}
	for k, v := range d.DefaultParams {
		defaults[k] = v
	}
	params := d.Params
	if params == nil {
		params = []ParamSpec{}
	}
	out := map[string]any{
		"name":          d.Label,
		"icon":          icon,
		"description":   d.Description,
		"params":        params,
		"defaultParams": defaults,
	}
	if len(d.Placeable) > 0 {
		out["placeable"] = d.Placeable
	}
	return out
}

// TemplateExecutor renders a component template with the provided context map.
type TemplateExecutor interface {
	RenderComponent(templateName string, data map[string]any) (string, error)
}

// Registry holds all core and plugin component definitions.
type Registry struct {
	mu   sync.RWMutex
	defs map[string]*Definition
}

func NewRegistry() *Registry {
	return &Registry{defs: make(map[string]*Definition)}
}

func (r *Registry) Register(def *Definition) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defs[def.Type] = def
}

// Unregister removes a component definition by type (used when disabling plugins).
func (r *Registry) Unregister(compType string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.defs, compType)
}

func (r *Registry) Get(compType string) *Definition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.defs[compType]
}

func (r *Registry) List() []*Definition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Definition, 0, len(r.defs))
	for _, d := range r.defs {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type < out[j].Type })
	return out
}

// RequiredCapability returns the RBAC capability required by compType, or "".
func (r *Registry) RequiredCapability(compType string) string {
	d := r.Get(compType)
	if d == nil {
		return ""
	}
	return d.RequiresCapability
}

// Renderer executes components and slot placements.
type Renderer struct {
	Registry *Registry
	Slots    *SlotService
	Exec     TemplateExecutor
}

func NewRenderer(reg *Registry, slots *SlotService, exec TemplateExecutor) *Renderer {
	return &Renderer{Registry: reg, Slots: slots, Exec: exec}
}

// Render renders a single component by type and params.
func (r *Renderer) Render(compType string, params map[string]any, ctx *RenderContext) (string, error) {
	def := r.Registry.Get(compType)
	if def == nil {
		return "", fmt.Errorf("unknown component %q", compType)
	}
	if ctx == nil {
		ctx = &RenderContext{PostsArchiveSlug: "posts"}
	}
	if params == nil {
		params = map[string]any{}
	}
	if def.RenderDirect != nil {
		return def.RenderDirect(ctx, params)
	}
	data := map[string]any{
		"params":         params,
		"locale":         ctx.Locale,
		"locales":        ctx.Locales,
		"base_path":      ctx.BasePath,
		"posts_slug":     ctx.PostsArchiveSlug,
		"url":            ctx.URL,
		"url_for_locale": ctx.URLForLocale,
	}
	if def.Provider != nil {
		provided, err := def.Provider(ctx, params)
		if err != nil {
			return "", err
		}
		for k, v := range provided {
			data[k] = v
		}
	}
	if def.Template != "" && r.Exec != nil {
		out, err := r.Exec.RenderComponent(def.Template, data)
		if err == nil {
			return out, nil
		}
		if def.FallbackRender != nil {
			return def.FallbackRender(ctx, data)
		}
		return "", err
	}
	if def.FallbackRender != nil {
		return def.FallbackRender(ctx, data)
	}
	if r.Exec == nil {
		return "", fmt.Errorf("template executor not configured")
	}
	return r.Exec.RenderComponent(def.Template, data)
}

// RenderMarkdown renders a component as public Markdown using its registered Markdown renderer.
// Unknown components or components without a Markdown representation return an empty string.
func (r *Renderer) RenderMarkdown(compType string, params map[string]any, ctx *RenderContext) (string, error) {
	if r == nil || r.Registry == nil {
		return "", nil
	}
	def := r.Registry.Get(compType)
	if def == nil || def.RenderMarkdown == nil {
		return "", nil
	}
	if ctx == nil {
		ctx = &RenderContext{PostsArchiveSlug: "posts"}
	}
	if params == nil {
		params = map[string]any{}
	}
	return def.RenderMarkdown(ctx, params)
}

// RenderSlot renders all matching placements in slotName concatenated together.
func (r *Renderer) RenderSlot(slotName string, ctx *RenderContext) string {
	if r.Slots == nil {
		return ""
	}
	if slotName == "translation_fallback" && (ctx == nil || ctx.FallbackFrom == "" || ctx.Post == nil || (ctx.Post.HasReaderGate && !ctx.AllowGated)) {
		return ""
	}
	placements, err := r.Slots.ListBySlot(slotName)
	if err != nil || len(placements) == 0 {
		return ""
	}
	var b strings.Builder
	for _, pl := range placements {
		if !EvaluateConditions(pl.Conditions, ctx) {
			continue
		}
		out, err := r.Render(pl.ComponentType, pl.Params, ctx)
		if err != nil || strings.TrimSpace(out) == "" {
			continue
		}
		b.WriteString(out)
		b.WriteByte('\n')
	}
	return b.String()
}
