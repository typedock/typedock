package embed

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/flosch/pongo2/v6"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/theme"
)

// RenderOptions supplies per-request context needed to build absolute links and select cache keys.
type RenderOptions struct {
	Origin      string // e.g. "https://blog.example.com" (no trailing slash)
	BasePath    string // e.g. "/blog" or ""
	BypassCache bool
}

// RenderResult holds the rendered iframe HTML and HTTP caching metadata.
type RenderResult struct {
	HTML      []byte
	ETag      string
	CacheHit  bool
	TTL       int
	UpdatedAt time.Time
}

// Renderer fetches data sources, composites 4-layer CSS, executes sandboxed Pongo2 templates,
// and caches rendered iframe documents in cache.Store.
type Renderer struct {
	Loader        *Loader
	Cache         *cache.Store
	Site          *content.SiteService
	Posts         *content.PostService
	Categories    *content.CategoryService
	Tags          *content.TagService
	ThemeLoader   *theme.Loader
	ThemeSettings *theme.SettingsService
	MediaBaseURL  string
}

// Render builds (or returns from cache) the complete standalone iframe HTML for embed e.
func (r *Renderer) Render(e *Embed, opts RenderOptions) (*RenderResult, error) {
	if e == nil {
		return nil, fmt.Errorf("embed is nil")
	}

	origin := strings.TrimRight(strings.TrimSpace(opts.Origin), "/")
	basePath := strings.TrimRight(strings.TrimSpace(opts.BasePath), "/")

	var activeTheme *theme.Manifest
	activeThemeSlug := ""
	activeThemeHash := ""
	if r.ThemeLoader != nil {
		if m, err := r.ThemeLoader.Active(); err == nil && m != nil {
			activeTheme = m
			activeThemeSlug = m.Slug
			activeThemeHash = m.ContentHash
		}
	}

	siteInfo := content.SiteInfo{
		Name:             "TypeDock",
		PostsArchiveSlug: "posts",
	}
	contentGen := ""
	if r.Site != nil {
		siteInfo = r.Site.Info()
		contentGen = r.Site.SyncGen("content")
	}

	manifest, err := r.Loader.Load(e.Template)
	if err != nil {
		return nil, fmt.Errorf("load embed template %q: %w", e.Template, err)
	}

	cacheKey := fmt.Sprintf("v3|%s|%s|%s|%s|%s|%s|%s|%s|%s",
		e.Slug, e.UpdatedAt, origin, basePath, activeThemeSlug, activeThemeHash, manifest.ContentHash, siteInfo.Language, contentGen)
	if !opts.BypassCache && r.Cache != nil && e.CacheTTLSeconds > 0 {
		if ent, state := r.Cache.Get(CacheNamespace, cacheKey); state == cache.LookupFresh && ent != nil && len(ent.Body) > 0 {
			return &RenderResult{
				HTML:      ent.Body,
				ETag:      ent.ETag,
				CacheHit:  true,
				TTL:       e.CacheTTLSeconds,
				UpdatedAt: ent.FetchedAt,
			}, nil
		}
	}

	items, err := r.loadItems(e, siteInfo, origin, basePath)
	if err != nil {
		return nil, fmt.Errorf("load embed items: %w", err)
	}

	bodyHTML, err := r.renderTemplate(manifest, e, siteInfo, items, origin, basePath)
	if err != nil {
		return nil, fmt.Errorf("render embed template %q: %w", manifest.Slug, err)
	}

	cssBlock := r.buildCompositeCSS(manifest, e, activeTheme, basePath)
	fullHTML := r.wrapIframeDocument(e, siteInfo, cssBlock, bodyHTML)

	sum := sha256.Sum256(fullHTML)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	now := time.Now().UTC()

	if !opts.BypassCache && r.Cache != nil && e.CacheTTLSeconds > 0 {
		ttl := time.Duration(e.CacheTTLSeconds) * time.Second
		_ = r.Cache.Set(CacheNamespace, cacheKey, &cache.Entry{
			Key:         cacheKey,
			Body:        fullHTML,
			ContentType: "text/html; charset=utf-8",
			ETag:        etag,
			StatusCode:  200,
			FetchedAt:   now,
			ExpiresAt:   now.Add(ttl),
			StaleUntil:  now.Add(ttl),
		})
	}

	return &RenderResult{
		HTML:      fullHTML,
		ETag:      etag,
		CacheHit:  false,
		TTL:       e.CacheTTLSeconds,
		UpdatedAt: now,
	}, nil
}

func (r *Renderer) loadItems(e *Embed, siteInfo content.SiteInfo, origin, basePath string) ([]map[string]any, error) {
	if r.Posts == nil {
		return []map[string]any{}, nil
	}
	limit := e.SourceConfig.Count
	if limit <= 0 || limit > MaxCount {
		limit = DefaultCount
	}

	filter := content.PostFilter{
		Locale: siteInfo.Language,
		Status: "published",
		Limit:  limit,
	}

	switch e.SourceType {
	case "pages":
		filter.PostType = "page"
		if e.SourceConfig.ParentID != "" {
			filter.ParentID = e.SourceConfig.ParentID
		}
	default:
		filter.PostType = "post"
		if e.SourceConfig.CategorySlug != "" && r.Categories != nil {
			cat, err := r.Categories.GetBySlugInLocale(siteInfo.Language, e.SourceConfig.CategorySlug)
			if err != nil || cat == nil {
				return []map[string]any{}, nil
			}
			filter.CategoryID = cat.ID
		}
		if e.SourceConfig.TagSlug != "" && r.Tags != nil {
			tag, err := r.Tags.GetBySlugInLocale(siteInfo.Language, e.SourceConfig.TagSlug)
			if err != nil || tag == nil {
				return []map[string]any{}, nil
			}
			filter.TagID = tag.ID
		}
	}

	posts, _, err := r.Posts.List(filter)
	if err != nil {
		return nil, err
	}

	items := make([]map[string]any, 0, len(posts))
	for _, p := range posts {
		pubDate := p.PublishedAt
		if pubDate == "" {
			pubDate = p.CreatedAt
		}
		shortDate := pubDate
		if len(shortDate) >= 10 {
			shortDate = shortDate[:10]
		}
		excerpt := strings.TrimSpace(p.Excerpt)
		if excerpt == "" {
			plain := content.PlainTextFromPost(p.Body, p.BodyMarkdown)
			excerpt = content.TruncatePlainText(plain, 120)
		}

		postPath := content.PostPublicPath(p, siteInfo)
		itemURL := makeAbsoluteURL(origin, basePath, postPath)
		thumbURL := ""
		if strings.TrimSpace(p.OGImageURL) != "" {
			thumbURL = makeAbsoluteURL(origin, basePath, p.OGImageURL)
		}

		cats := make([]map[string]string, 0, len(p.Categories))
		primaryCat := ""
		for i, c := range p.Categories {
			if i == 0 {
				primaryCat = c.Name
			}
			cats = append(cats, map[string]string{
				"name": c.Name,
				"slug": c.Slug,
				"url":  makeAbsoluteURL(origin, basePath, content.CategoryPublicPath(c.Slug, siteInfo)),
			})
		}

		tags := make([]map[string]string, 0, len(p.Tags))
		for _, t := range p.Tags {
			tags = append(tags, map[string]string{
				"name": t.Name,
				"slug": t.Slug,
				"url":  makeAbsoluteURL(origin, basePath, "/tag/"+content.EncodeSlugPath(t.Slug)),
			})
		}

		items = append(items, map[string]any{
			"id":               p.ID,
			"title":            p.Title,
			"slug":             p.Slug,
			"url":              itemURL,
			"date":             shortDate,
			"published_at":     pubDate,
			"excerpt":          excerpt,
			"thumbnail":        thumbURL,
			"categories":       cats,
			"primary_category": primaryCat,
			"tags":             tags,
			"author_name":      p.AuthorName,
		})
	}
	return items, nil
}

func makeAbsoluteURL(origin, basePath, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	rel := p
	if basePath != "" {
		if p == "/" {
			rel = basePath + "/"
		} else if !strings.HasPrefix(p, basePath+"/") && p != basePath {
			rel = basePath + p
		}
	}
	if origin == "" {
		return rel
	}
	return origin + rel
}

const maxEmbedTemplateLoads = 32

// sandboxedLoader restricts Pongo2 template resolution strictly inside an embed template directory
// and bounds total template loads to prevent infinite self/mutual include recursion.
type sandboxedLoader struct {
	rootDir string
	loads   int
}

func (l *sandboxedLoader) Abs(base, name string) string {
	clean := filepath.Clean(name)
	if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
		return filepath.Join(l.rootDir, "template.html")
	}
	absRoot, err1 := filepath.Abs(l.rootDir)
	absTarget, err2 := filepath.Abs(filepath.Join(l.rootDir, clean))
	if err1 != nil || err2 != nil || (absTarget != absRoot && !strings.HasPrefix(absTarget, absRoot+string(filepath.Separator))) {
		return filepath.Join(l.rootDir, "template.html")
	}
	return absTarget
}

func (l *sandboxedLoader) Get(path string) (io.Reader, error) {
	l.loads++
	if l.loads > maxEmbedTemplateLoads {
		return nil, fmt.Errorf("embed template include limit exceeded (possible circular include)")
	}
	absRoot, err1 := filepath.Abs(l.rootDir)
	absTarget, err2 := filepath.Abs(path)
	if err1 != nil || err2 != nil || !strings.HasPrefix(absTarget, absRoot+string(filepath.Separator)) {
		return nil, fmt.Errorf("template path outside embed directory")
	}
	raw, err := os.ReadFile(absTarget)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(raw), nil
}

// sandboxedMemLoader validates embed templates directly from an uploaded ZIP map
// while enforcing the same path and include-depth limits as sandboxedLoader.
type sandboxedMemLoader struct {
	files map[string][]byte
	loads int
}

func (l *sandboxedMemLoader) Abs(base, name string) string {
	clean := filepath.ToSlash(filepath.Clean(name))
	if strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") {
		return "template.html"
	}
	return clean
}

func (l *sandboxedMemLoader) Get(path string) (io.Reader, error) {
	l.loads++
	if l.loads > maxEmbedTemplateLoads {
		return nil, fmt.Errorf("embed template include limit exceeded (possible circular include)")
	}
	raw, ok := l.files[filepath.ToSlash(filepath.Clean(path))]
	if !ok {
		return nil, fmt.Errorf("included template %q not found in embed archive", path)
	}
	return bytes.NewReader(raw), nil
}

func (r *Renderer) renderTemplate(
	manifest *Manifest,
	e *Embed,
	siteInfo content.SiteInfo,
	items []map[string]any,
	origin, basePath string,
) (string, error) {
	set := pongo2.NewSet("embed-"+manifest.Slug, &sandboxedLoader{rootDir: manifest.Dir})
	tpl, err := set.FromFile("template.html")
	if err != nil {
		return "", err
	}
	ctx := pongo2.Context{
		"embed": map[string]any{
			"id":          e.ID,
			"name":        e.Name,
			"slug":        e.Slug,
			"template":    e.Template,
			"source_type": e.SourceType,
		},
		"site": map[string]any{
			"name":        siteInfo.Name,
			"description": siteInfo.Description,
			"url":         makeAbsoluteURL(origin, basePath, "/"),
		},
		"items": items,
		"style": map[string]any{
			"show_date":     e.StyleConfig.ShowDateEnabled(),
			"show_category": e.StyleConfig.ShowCategoryEnabled(),
			"show_excerpt":  e.StyleConfig.ShowExcerptEnabled(),
			"accent_color":  e.StyleConfig.AccentColor,
			"text_color":    e.StyleConfig.TextColor,
			"muted_color":   e.StyleConfig.MutedColor,
			"bg_color":      e.StyleConfig.BgColor,
			"border_color":  e.StyleConfig.BorderColor,
			"border_radius": e.StyleConfig.BorderRadius,
			"font_family":   e.StyleConfig.FontFamily,
		},
		"link_target": "_blank",
	}
	return tpl.Execute(ctx)
}

var unsafeCSSValueRe = regexp.MustCompile(`(?i)[;{}<>\\]|url\s*\(|expression\s*\(|@import|\r|\n`)

func sanitizeCSSValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 200 {
		return ""
	}
	if unsafeCSSValueRe.MatchString(v) {
		return ""
	}
	return v
}

func resolveThemeFontStack(key string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "serif":
		return `Georgia, "Times New Roman", "Hiragino Mincho ProN", "Yu Mincho", serif`
	case "mono":
		return `ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace`
	case "sans":
		return `system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Hiragino Sans", "Noto Sans JP", sans-serif`
	default:
		return sanitizeCSSValue(key)
	}
}

func readThemeEmbedsCSS(m *theme.Manifest) string {
	if m == nil || m.Dir == "" {
		return ""
	}
	for _, rel := range []string{filepath.Join("assets", "embeds.css"), "embeds.css"} {
		p := filepath.Join(m.Dir, rel)
		if raw, err := os.ReadFile(p); err == nil {
			return SanitizeCustomCSS(string(raw))
		}
	}
	return ""
}

// buildCompositeCSS constructs the 4-layer stylesheet:
//  0. Base iframe reset + default --td-embed-* design tokens
//  1. Embed template style.css (embeds/<template>/style.css)
//  2. Optional active theme inheritance (--td-* vars + optional themes/<slug>/assets/embeds.css)
//  3. Per-embed style settings overrides (StyleConfig)
//  4. Per-embed custom CSS (SanitizeCustomCSS)
var cssRelativeURLRe = regexp.MustCompile(`url\(\s*(['"]?)([^)'"]+)['"]?\s*\)`)

func rewriteInlineCSSAssetURLs(css, assetBaseURL string) string {
	if css == "" || assetBaseURL == "" || !strings.Contains(css, "url(") {
		return css
	}
	base := strings.TrimRight(assetBaseURL, "/")
	return cssRelativeURLRe.ReplaceAllStringFunc(css, func(match string) string {
		m := cssRelativeURLRe.FindStringSubmatch(match)
		if len(m) < 3 {
			return match
		}
		quote, target := m[1], strings.TrimSpace(m[2])
		lower := strings.ToLower(target)
		if target == "" || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
			strings.HasPrefix(lower, "data:") || strings.HasPrefix(target, "/") || strings.HasPrefix(target, "#") {
			return match
		}
		rel := strings.TrimPrefix(target, "./")
		rel = strings.TrimPrefix(rel, "assets/")
		return "url(" + quote + base + "/" + rel + quote + ")"
	})
}

func (r *Renderer) buildCompositeCSS(manifest *Manifest, e *Embed, activeTheme *theme.Manifest, basePath string) string {
	var b strings.Builder

	// Base iframe document reset + sensible default design tokens
	b.WriteString(`*, *::before, *::after { box-sizing: border-box; }
:root {
  --td-embed-accent: #2563eb;
  --td-embed-text: #0f172a;
  --td-embed-muted: #64748b;
  --td-embed-bg: transparent;
  --td-embed-card-bg: #ffffff;
  --td-embed-border: rgba(15, 23, 42, 0.12);
  --td-embed-radius: 10px;
  --td-embed-font: system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Hiragino Sans", "Noto Sans JP", sans-serif;
}
html, body {
  margin: 0;
  padding: 0;
  background: var(--td-embed-bg);
  color: var(--td-embed-text);
  font-family: var(--td-embed-font);
  -webkit-font-smoothing: antialiased;
  overflow-x: hidden;
}
`)

	// Layer 1: Embed template style.css
	if tplCSS := SanitizeCustomCSS(r.Loader.ReadStyleCSS(manifest.Slug)); tplCSS != "" {
		if manifest != nil && manifest.IsOverride && manifest.ContentHash != "" {
			assetBase := core.MediaPublicURL(r.MediaBaseURL, basePath, pkgstore.PublicAssetURLPath(pkgstore.KindEmbed, manifest.Slug, manifest.ContentHash, ""))
			tplCSS = rewriteInlineCSSAssetURLs(tplCSS, assetBase)
		}
		b.WriteString("\n/* Embed template stylesheet */\n")
		b.WriteString(tplCSS)
		b.WriteString("\n")
	}

	// Layer 2: Active theme tokens + optional theme embeds.css
	if e.InheritThemeCSS && activeTheme != nil {
		if r.ThemeSettings != nil {
			vals := r.ThemeSettings.All(activeTheme)
			if varsBlock := theme.RenderCSSVariables(activeTheme, vals); varsBlock != "" {
				b.WriteString("\n/* Active theme tokens */\n")
				b.WriteString(SanitizeCustomCSS(varsBlock))
				b.WriteString("\n")
			}

			var mapped []string
			if v, ok := theme.LookupSetting(vals, "colors.accent", "").(string); ok {
				if sv := sanitizeCSSValue(v); sv != "" {
					mapped = append(mapped, "  --td-embed-accent: "+sv+";")
				}
			}
			if v, ok := theme.LookupSetting(vals, "colors.body_text", "").(string); ok {
				if sv := sanitizeCSSValue(v); sv != "" {
					mapped = append(mapped, "  --td-embed-text: "+sv+";")
				}
			}
			if v, ok := theme.LookupSetting(vals, "typography.font_family", "").(string); ok {
				if stack := resolveThemeFontStack(v); stack != "" {
					mapped = append(mapped, "  --td-embed-font: "+stack+";")
				}
			}
			if len(mapped) > 0 {
				b.WriteString(":root {\n")
				b.WriteString(strings.Join(mapped, "\n"))
				b.WriteString("\n}\n")
			}
		}

		if themeEmbedCSS := readThemeEmbedsCSS(activeTheme); themeEmbedCSS != "" {
			if activeTheme.IsOverride && activeTheme.ContentHash != "" {
				assetBase := core.MediaPublicURL(r.MediaBaseURL, basePath, pkgstore.PublicAssetURLPath(pkgstore.KindTheme, activeTheme.Slug, activeTheme.ContentHash, ""))
				themeEmbedCSS = rewriteInlineCSSAssetURLs(themeEmbedCSS, assetBase)
			}
			b.WriteString("\n/* Theme embeds.css */\n")
			b.WriteString(themeEmbedCSS)
			b.WriteString("\n")
		}
	}

	// Layer 3: Per-embed style settings overrides
	var overrides []string
	if v := sanitizeCSSValue(e.StyleConfig.AccentColor); v != "" {
		overrides = append(overrides, "  --td-embed-accent: "+v+";")
	}
	if v := sanitizeCSSValue(e.StyleConfig.TextColor); v != "" {
		overrides = append(overrides, "  --td-embed-text: "+v+";")
	}
	if v := sanitizeCSSValue(e.StyleConfig.MutedColor); v != "" {
		overrides = append(overrides, "  --td-embed-muted: "+v+";")
	}
	if v := sanitizeCSSValue(e.StyleConfig.BgColor); v != "" {
		overrides = append(overrides, "  --td-embed-bg: "+v+";")
	}
	if v := sanitizeCSSValue(e.StyleConfig.CardBgColor); v != "" {
		overrides = append(overrides, "  --td-embed-card-bg: "+v+";")
	}
	if v := sanitizeCSSValue(e.StyleConfig.BorderColor); v != "" {
		overrides = append(overrides, "  --td-embed-border: "+v+";")
	}
	if v := sanitizeCSSValue(e.StyleConfig.BorderRadius); v != "" {
		overrides = append(overrides, "  --td-embed-radius: "+v+";")
	}
	if v := sanitizeCSSValue(e.StyleConfig.FontFamily); v != "" {
		overrides = append(overrides, "  --td-embed-font: "+v+";")
	}
	if len(overrides) > 0 {
		b.WriteString("\n/* Per-embed style overrides */\n:root {\n")
		b.WriteString(strings.Join(overrides, "\n"))
		b.WriteString("\n}\n")
	}

	// Layer 4: Per-embed custom CSS
	if custom := SanitizeCustomCSS(e.CustomCSS); custom != "" {
		b.WriteString("\n/* Custom CSS */\n")
		b.WriteString(custom)
		b.WriteString("\n")
	}

	return b.String()
}

func (r *Renderer) wrapIframeDocument(e *Embed, siteInfo content.SiteInfo, cssBlock, bodyHTML string) []byte {
	slugJSON, _ := json.Marshal(e.Slug)
	title := html.EscapeString(e.Name)
	if siteInfo.Name != "" {
		title += " — " + html.EscapeString(siteInfo.Name)
	}

	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html lang=\"ja\">\n<head>\n")
	b.WriteString("<meta charset=\"UTF-8\">\n")
	b.WriteString("<meta name=\"viewport\" content=\"width=device-width, initial-scale=1.0\">\n")
	b.WriteString("<meta name=\"robots\" content=\"noindex, nofollow\">\n")
	b.WriteString("<title>")
	b.WriteString(title)
	b.WriteString("</title>\n<style>\n")
	b.WriteString(cssBlock)
	b.WriteString("</style>\n</head>\n<body>\n<div id=\"td-embed-root\">\n")
	b.WriteString(bodyHTML)
	b.WriteString("\n</div>\n<script>\n(function(){\n")
	b.WriteString("  var slug = " + string(slugJSON) + ";\n")
	b.WriteString(`  var params = new URLSearchParams(window.location.search);
  var rawId = params.get('eid') || '';
  var eid = /^[a-zA-Z0-9_-]{1,64}$/.test(rawId) ? rawId : '';
  var root = document.getElementById('td-embed-root') || document.body;
  var lastHeight = -1;
  function measure() {
    var rect = root.getBoundingClientRect();
    var h = Math.ceil(Math.max(rect.height, root.scrollHeight, document.body.scrollHeight));
    if (h < 0) h = 0;
    if (h > 20000) h = 20000;
    return h;
  }
  function notify() {
    if (!window.parent || window.parent === window) return;
    var h = measure();
    if (h === lastHeight) return;
    lastHeight = h;
    try {
      window.parent.postMessage({ type: 'typedock:embed:resize', id: eid, slug: slug, height: h }, '*');
    } catch (e) {}
  }
  notify();
  if (typeof ResizeObserver !== 'undefined') {
    try { new ResizeObserver(notify).observe(root); } catch (e) {}
  }
  window.addEventListener('load', notify);
  window.addEventListener('resize', notify);
  var imgs = document.querySelectorAll('img');
  for (var i = 0; i < imgs.length; i++) {
    imgs[i].addEventListener('load', notify);
    imgs[i].addEventListener('error', notify);
  }
})();
</script>
</body>
</html>
`)
	return []byte(b.String())
}
