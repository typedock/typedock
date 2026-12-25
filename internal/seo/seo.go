package seo

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/i18n"
)

// Breadcrumb represents a single navigation breadcrumb item for HTML & JSON-LD.
type Breadcrumb struct {
	Label string
	URL   string
}

// Meta holds computed SEO / OGP / Twitter Card / JSON-LD metadata for a page.
type Alternate struct {
	Locale string
	URL    string
}

type Meta struct {
	Alternates    []Alternate
	PageType      string
	Title         string
	Description   string
	Canonical     string
	Robots        string
	OGType        string
	OGImage       string
	SiteName      string
	Locale        string
	PublishedAt   string
	UpdatedAt     string
	AuthorName    string
	TwitterHandle string
	FeedURL       string
	Breadcrumbs   []Breadcrumb
	ExtraGraph    []map[string]any
	Paywall       bool
}

// TemplateMap returns the stable snake_case map exposed to theme templates as `seo`.
func (m Meta) TemplateMap() map[string]any {
	return map[string]any{
		"page_type":      m.PageType,
		"title":          m.Title,
		"description":    m.Description,
		"canonical":      m.Canonical,
		"robots":         m.Robots,
		"og_type":        m.OGType,
		"og_image":       m.OGImage,
		"site_name":      m.SiteName,
		"locale":         m.Locale,
		"published_at":   m.PublishedAt,
		"updated_at":     m.UpdatedAt,
		"author_name":    m.AuthorName,
		"twitter_handle": m.TwitterHandle,
		"feed_url":       m.FeedURL,
		"paywall":        m.Paywall,
	}
}

// Service generates SEO tags, XML sitemaps, RSS 2.0 feeds, and robots.txt.
type Service struct {
	Config     *core.Config
	Site       *content.SiteService
	Posts      *content.PostService
	Categories *content.CategoryService
	Tags       *content.TagService
	External   *external.Service
}

func NewService(cfg *core.Config, site *content.SiteService, posts *content.PostService, cats *content.CategoryService, tags *content.TagService) *Service {
	return &Service{
		Config:     cfg,
		Site:       site,
		Posts:      posts,
		Categories: cats,
		Tags:       tags,
	}
}

// BaseOrigin returns the absolute origin + base path without trailing slash (e.g. "https://example.com/sub").
func (s *Service) BaseOrigin(r *http.Request) string {
	if s.Config != nil && strings.TrimSpace(s.Config.AppURL) != "" {
		base := strings.TrimRight(strings.TrimSpace(s.Config.AppURL), "/")
		bp := core.BasePath(r.Context())
		if bp != "" && !strings.HasSuffix(base, bp) {
			return base + bp
		}
		return base
	}
	scheme := "http"
	if core.IsHTTPS(r) {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return scheme + "://" + host + core.BasePath(r.Context())
}

// AbsoluteURL builds an absolute URL for a root-relative path.
func (s *Service) AbsoluteURL(r *http.Request, relPath string) string {
	if strings.HasPrefix(relPath, "http://") || strings.HasPrefix(relPath, "https://") {
		return relPath
	}
	origin := s.BaseOrigin(r)
	if relPath == "" || relPath == "/" {
		return origin + "/"
	}
	if !strings.HasPrefix(relPath, "/") {
		relPath = "/" + relPath
	}
	// Avoid double base-path if relPath already carries it
	bp := core.BasePath(r.Context())
	if bp != "" && strings.HasPrefix(relPath, bp+"/") {
		relPath = strings.TrimPrefix(relPath, bp)
	}
	return origin + relPath
}

// AbsoluteLocalizedURL builds the canonical public URL in a specific language.
func (s *Service) AbsoluteLocalizedURL(r *http.Request, path, locale, defaultLocale string) string {
	return s.AbsoluteURL(r, content.LocalizedPath(path, locale, defaultLocale))
}

// BuildMeta constructs SEO metadata for a rendered public page.
func (s *Service) BuildMeta(r *http.Request, pageType string, post *content.Post, titleOverride, descOverride string, crumbs []Breadcrumb) *Meta {
	info := s.Site.Info()
	locale := i18n.Locale(r.Context())
	if locale == "" {
		locale = info.Language
	}
	m := &Meta{
		PageType:      pageType,
		Title:         info.Name,
		Description:   info.Description,
		Canonical:     s.AbsoluteLocalizedURL(r, r.URL.EscapedPath(), locale, info.Language),
		Robots:        s.Site.GetString("seo.default_robots", "index, follow"),
		OGType:        "website",
		OGImage:       s.Site.GetString("seo.default_og_image", ""),
		SiteName:      info.Name,
		Locale:        locale,
		TwitterHandle: s.Site.GetString("seo.twitter_handle", ""),
		FeedURL:       s.AbsoluteLocalizedURL(r, "/feed", locale, info.Language),
		Breadcrumbs:   crumbs,
	}

	if titleOverride != "" {
		m.Title = titleOverride + " — " + info.Name
	}
	if descOverride != "" {
		m.Description = descOverride
	}

	if post != nil {
		if post.SEOTitle != "" {
			m.Title = post.SEOTitle
		} else if post.Title != "" {
			m.Title = post.Title + " — " + info.Name
		}
		if post.MetaDescription != "" {
			m.Description = post.MetaDescription
		} else if post.Excerpt != "" {
			m.Description = post.Excerpt
		} else if autoDesc := content.TruncatePlainText(content.PlainTextFromPost(post.Body, post.BodyMarkdown), 160); autoDesc != "" {
			m.Description = autoDesc
		}
		if strings.TrimSpace(post.CanonicalURL) != "" {
			m.Canonical = s.AbsoluteURL(r, strings.TrimSpace(post.CanonicalURL))
		}
		if post.Robots != "" {
			m.Robots = post.Robots
		}
		if post.PostType == "post" {
			m.OGType = "article"
			m.PublishedAt = toISO8601(post.PublishedAt, post.CreatedAt)
			m.UpdatedAt = toISO8601(post.UpdatedAt, post.CreatedAt)
			m.AuthorName = post.AuthorName
		}
		if post.OGImageURL != "" {
			m.OGImage = s.mediaAbsoluteURL(r, post.OGImageURL)
		}
		if post.HasReaderGate {
			m.Paywall = true
		}
	}

	if m.OGImage != "" && strings.HasPrefix(m.OGImage, "/") {
		m.OGImage = s.mediaAbsoluteURL(r, m.OGImage)
	}
	if pageType == "search" || pageType == "404" {
		m.Robots = "noindex, follow"
	}
	if s.Site.GetString("seo.robots_disallow_all", "0") == "1" {
		m.Robots = "noindex, nofollow"
	}
	if r != nil && r.URL != nil && r.URL.Query().Get("preview") == "1" {
		m.Robots = "noindex, nofollow"
	}
	return m
}

func (s *Service) mediaAbsoluteURL(r *http.Request, raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
		return v
	}
	if s.Config != nil && s.Config.MediaBaseURL != "" && strings.HasPrefix(v, "/uploads/") {
		return core.MediaPublicURL(s.Config.MediaBaseURL, "", v)
	}
	return s.AbsoluteURL(r, v)
}

// RenderHeadHTML renders canonical, robots, OGP, Twitter Card, RSS link, and JSON-LD script tags.
func (s *Service) RenderHeadHTML(m *Meta) string {
	if m == nil {
		return ""
	}
	var b strings.Builder
	writeMeta := func(attr, key, val string) {
		if strings.TrimSpace(val) == "" {
			return
		}
		fmt.Fprintf(&b, "<meta %s=\"%s\" content=\"%s\">\n", attr, html.EscapeString(key), html.EscapeString(val))
	}

	if m.Canonical != "" {
		fmt.Fprintf(&b, "<link rel=\"canonical\" href=\"%s\">\n", html.EscapeString(m.Canonical))
	}
	for _, alternate := range m.Alternates {
		fmt.Fprintf(&b, "<link rel=\"alternate\" hreflang=\"%s\" href=\"%s\">\n", html.EscapeString(alternate.Locale), html.EscapeString(alternate.URL))
	}
	writeMeta("name", "robots", m.Robots)
	writeMeta("property", "og:site_name", m.SiteName)
	writeMeta("property", "og:type", m.OGType)
	writeMeta("property", "og:title", m.Title)
	writeMeta("property", "og:description", m.Description)
	writeMeta("property", "og:url", m.Canonical)
	writeMeta("property", "og:image", m.OGImage)
	if m.OGType == "article" {
		writeMeta("property", "article:published_time", m.PublishedAt)
		writeMeta("property", "article:modified_time", m.UpdatedAt)
	}

	card := "summary"
	if m.OGImage != "" {
		card = "summary_large_image"
	}
	writeMeta("name", "twitter:card", card)
	writeMeta("name", "twitter:title", m.Title)
	writeMeta("name", "twitter:description", m.Description)
	writeMeta("name", "twitter:image", m.OGImage)
	if m.TwitterHandle != "" {
		handle := m.TwitterHandle
		if !strings.HasPrefix(handle, "@") {
			handle = "@" + handle
		}
		writeMeta("name", "twitter:site", handle)
	}

	if m.FeedURL != "" {
		fmt.Fprintf(&b, "<link rel=\"alternate\" type=\"application/rss+xml\" title=\"%s RSS Feed\" href=\"%s\">\n",
			html.EscapeString(m.SiteName), html.EscapeString(m.FeedURL))
	}

	// JSON-LD structured data (@graph with WebSite/BlogPosting + optional BreadcrumbList + component-contributed entities)
	graph := []map[string]any{}
	if m.OGType == "article" {
		posting := map[string]any{
			"@type":            "BlogPosting",
			"headline":         m.Title,
			"description":      m.Description,
			"mainEntityOfPage": m.Canonical,
			"datePublished":    m.PublishedAt,
			"dateModified":     m.UpdatedAt,
		}
		if m.OGImage != "" {
			posting["image"] = m.OGImage
		}
		if m.AuthorName != "" {
			posting["author"] = map[string]any{"@type": "Person", "name": m.AuthorName}
		}
		if m.Paywall {
			posting["isAccessibleForFree"] = false
			posting["hasPart"] = []map[string]any{
				{
					"@type":               "WebPageElement",
					"isAccessibleForFree": false,
					"cssSelector":         ".typedock-paywall-content",
				},
			}
		}
		graph = append(graph, posting)
	} else {
		graph = append(graph, map[string]any{
			"@type":       "WebSite",
			"name":        m.SiteName,
			"description": m.Description,
			"url":         m.Canonical,
		})
	}
	if len(m.Breadcrumbs) > 0 {
		items := make([]map[string]any, 0, len(m.Breadcrumbs))
		for i, c := range m.Breadcrumbs {
			item := map[string]any{
				"@type":    "ListItem",
				"position": i + 1,
				"name":     c.Label,
			}
			if c.URL != "" {
				item["item"] = c.URL
			}
			items = append(items, item)
		}
		graph = append(graph, map[string]any{
			"@type":           "BreadcrumbList",
			"itemListElement": items,
		})
	}

	if len(m.ExtraGraph) > 0 {
		// Merge multiple FAQPage contributions into a single FAQPage entity
		// per Google's structured data guideline (duplicate FAQPage items cause Search Console errors).
		var faqEntities []any
		for _, rawNode := range m.ExtraGraph {
			if len(rawNode) == 0 {
				continue
			}
			typ, _ := rawNode["@type"].(string)
			if strings.TrimSpace(typ) == "" {
				continue
			}
			if typ == "FAQPage" {
				switch me := rawNode["mainEntity"].(type) {
				case []any:
					for _, item := range me {
						if item != nil {
							faqEntities = append(faqEntities, item)
						}
					}
				case []map[string]any:
					for _, item := range me {
						if len(item) > 0 {
							faqEntities = append(faqEntities, item)
						}
					}
				case map[string]any:
					if len(me) > 0 {
						faqEntities = append(faqEntities, me)
					}
				}
				continue
			}
			cloned := make(map[string]any, len(rawNode))
			for k, v := range rawNode {
				if k == "@context" {
					continue
				}
				cloned[k] = v
			}
			graph = append(graph, cloned)
		}
		if len(faqEntities) > 0 {
			graph = append(graph, map[string]any{
				"@type":      "FAQPage",
				"mainEntity": faqEntities,
			})
		}
	}

	if rawLD, err := json.Marshal(map[string]any{
		"@context": "https://schema.org",
		"@graph":   graph,
	}); err == nil {
		// Prevent breaking out of <script>
		safeLD := strings.ReplaceAll(string(rawLD), "</", `<\/`)
		fmt.Fprintf(&b, "<script type=\"application/ld+json\">%s</script>\n", safeLD)
	}
	return b.String()
}

// --- XML Sitemaps ---

type xmlSitemapIndex struct {
	XMLName  xml.Name          `xml:"sitemapindex"`
	Xmlns    string            `xml:"xmlns,attr"`
	Sitemaps []xmlSitemapEntry `xml:"sitemap"`
}

type xmlSitemapEntry struct {
	Loc     string `xml:"loc"`
	LastMod string `xml:"lastmod,omitempty"`
}

type xmlURLSet struct {
	XMLName xml.Name      `xml:"urlset"`
	Xmlns   string        `xml:"xmlns,attr"`
	XHTML   string        `xml:"xmlns:xhtml,attr,omitempty"`
	URLs    []xmlURLEntry `xml:"url"`
}

type xmlURLEntry struct {
	Loc        string         `xml:"loc"`
	LastMod    string         `xml:"lastmod,omitempty"`
	ChangeFreq string         `xml:"changefreq,omitempty"`
	Priority   string         `xml:"priority,omitempty"`
	Alternates []xmlAlternate `xml:"xhtml:link,omitempty"`
}

type xmlAlternate struct {
	Rel      string `xml:"rel,attr"`
	Language string `xml:"hreflang,attr"`
	Href     string `xml:"href,attr"`
}

const sitemapNS = "http://www.sitemaps.org/schemas/sitemap/0.9"

func (s *Service) hasSitemapSources() bool {
	if s.External == nil {
		return false
	}
	sources, err := s.External.ListMounted()
	if err != nil {
		return false
	}
	for _, src := range sources {
		if src.IncludeInSitemap {
			return true
		}
	}
	return false
}

func (s *Service) RenderSitemapIndex(r *http.Request) ([]byte, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	sitemaps := []xmlSitemapEntry{
		{Loc: s.AbsoluteURL(r, "/sitemap-pages.xml"), LastMod: now},
		{Loc: s.AbsoluteURL(r, "/sitemap-posts.xml"), LastMod: now},
		{Loc: s.AbsoluteURL(r, "/sitemap-taxonomies.xml"), LastMod: now},
	}
	if s.hasSitemapSources() {
		sitemaps = append(sitemaps, xmlSitemapEntry{
			Loc:     s.AbsoluteURL(r, "/sitemap-sources.xml"),
			LastMod: now,
		})
	}
	idx := xmlSitemapIndex{
		Xmlns:    sitemapNS,
		Sitemaps: sitemaps,
	}
	return marshalXML(idx)
}

func (s *Service) RenderSourcesSitemap(r *http.Request) ([]byte, error) {
	set := xmlURLSet{Xmlns: sitemapNS}
	if s.External == nil {
		return marshalXML(set)
	}
	sources, err := s.External.ListMounted()
	if err != nil {
		return nil, err
	}

	// Deduplicate mount roots already claimed by published static Hub/LP pages in sitemap-pages.xml
	pagePaths := map[string]bool{}
	if s.Posts != nil {
		if pages, _, perr := s.Posts.List(content.PostFilter{PostType: "page", Status: "published", Limit: 1000}); perr == nil {
			for _, pg := range pages {
				pagePaths["/"+strings.Trim(pg.Slug, "/")] = true
			}
		}
	}

	const maxTotalURLs = 5000
	seen := map[string]bool{}
	addURL := func(sitePath, lastMod, changeFreq, priority string) {
		if len(set.URLs) >= maxTotalURLs || sitePath == "" {
			return
		}
		loc := s.AbsoluteURL(r, sitePath)
		if seen[loc] {
			return
		}
		seen[loc] = true
		set.URLs = append(set.URLs, xmlURLEntry{
			Loc:        loc,
			LastMod:    toISO8601(lastMod, ""),
			ChangeFreq: changeFreq,
			Priority:   priority,
		})
	}

	for _, src := range sources {
		if !src.IncludeInSitemap || !src.IsMounted() {
			continue
		}
		_, entries, ferr := s.External.FetchSitemapEntries(src.Slug)
		if ferr != nil {
			// Skip failing upstream gracefully so other sources remain indexable
			continue
		}
		// Emit mount root unless a published static page already covers it
		if !pagePaths[src.MountPath] {
			addURL(src.MountPath, src.LastRefreshedAt, "daily", "0.7")
		}
		for _, ent := range entries {
			if len(set.URLs) >= maxTotalURLs {
				break
			}
			p := src.ItemPublicPath(external.Item{Path: ent.Path})
			if p == "" || pagePaths[p] {
				continue
			}
			addURL(p, ent.LastMod, "weekly", "0.6")
		}
	}
	return marshalXML(set)
}

func (s *Service) RenderPostsSitemap(r *http.Request) ([]byte, error) {
	return s.renderContentSitemap(r, "post", 5000)
}

func (s *Service) RenderPagesSitemap(r *http.Request) ([]byte, error) {
	return s.renderContentSitemap(r, "page", 1000)
}

func (s *Service) renderContentSitemap(r *http.Request, kind string, limit int) ([]byte, error) {
	info := s.Site.Info()
	locales, err := s.Site.PublicLocales()
	if err != nil {
		return nil, err
	}
	pages := kind == "page"
	var homeGroup string
	if pages && info.HomeMode == "page" && info.HomePageID != "" {
		home, err := s.Posts.GetByID(info.HomePageID)
		if err != nil {
			return nil, err
		}
		if home != nil {
			homeGroup = home.TranslationGroupID
		}
	}
	entries := make(map[string][]xmlAlternate)
	set := xmlURLSet{Xmlns: sitemapNS}
	var groups []string
	add := func(group, locale, path, lastmod, frequency, priority string) {
		addr := s.AbsoluteLocalizedURL(r, path, locale, info.Language)
		set.URLs = append(set.URLs, xmlURLEntry{Loc: addr, LastMod: lastmod, ChangeFreq: frequency, Priority: priority})
		groups = append(groups, group)
		if group == "" {
			return
		}
		entries[group] = append(entries[group], xmlAlternate{"alternate", locale, addr})
		if locale == info.Language {
			entries[group] = append(entries[group], xmlAlternate{"alternate", "x-default", addr})
		}
	}
	for _, locale := range locales {
		posts, _, err := s.Posts.List(content.PostFilter{Locale: locale.Code, PostType: kind, Status: "published", Limit: limit})
		if err != nil {
			return nil, err
		}
		if pages && homeGroup == "" {
			add("", locale.Code, "/", time.Now().UTC().Format(time.RFC3339), "daily", "1.0")
		}
		for _, post := range posts {
			if strings.Contains(strings.ToLower(post.Robots), "noindex") {
				continue
			}
			path := content.PostPublicPath(post, info)
			frequency, priority := "weekly", "0.8"
			if pages {
				frequency, priority = "monthly", "0.7"
				if homeGroup != "" && post.TranslationGroupID == homeGroup {
					path, frequency, priority = "/", "daily", "1.0"
				}
			}
			add(post.TranslationGroupID, post.Locale, path, toISO8601(post.UpdatedAt, post.PublishedAt), frequency, priority)
		}
	}
	if len(locales) > 1 {
		for i, group := range groups {
			if group != "" {
				set.URLs[i].Alternates = entries[group]
			}
		}
		set.XHTML = "http://www.w3.org/1999/xhtml"
	}
	return marshalXML(set)
}

func (s *Service) RenderTaxonomiesSitemap(r *http.Request) ([]byte, error) {
	info := s.Site.Info()
	locales, err := s.Site.PublicLocales()
	if err != nil {
		return nil, err
	}
	set := xmlURLSet{Xmlns: sitemapNS}
	for _, locale := range locales {
		if s.Categories != nil {
			pageSlugs := map[string]bool{}
			if info.PostPermalinkMode == content.PermalinkModeCategory && s.Posts != nil {
				pages, _, err := s.Posts.List(content.PostFilter{Locale: locale.Code, PostType: "page", Status: "published", Limit: 1000})
				if err != nil {
					return nil, err
				}
				for _, page := range pages {
					pageSlugs[page.Slug] = true
				}
			}
			categories, err := s.Categories.ListInLocale(locale.Code)
			if err != nil {
				return nil, err
			}
			for _, category := range categories {
				if !pageSlugs[category.Slug] {
					set.URLs = append(set.URLs, xmlURLEntry{
						Loc:        s.AbsoluteLocalizedURL(r, content.CategoryPublicPath(category.Slug, info), locale.Code, info.Language),
						ChangeFreq: "weekly", Priority: "0.5",
					})
				}
			}
		}
		if s.Tags != nil {
			tags, err := s.Tags.ListInLocale(locale.Code)
			if err != nil {
				return nil, err
			}
			for _, tag := range tags {
				set.URLs = append(set.URLs, xmlURLEntry{
					Loc:        s.AbsoluteLocalizedURL(r, "/tag/"+content.EncodeSlugPath(tag.Slug), locale.Code, info.Language),
					ChangeFreq: "weekly", Priority: "0.4",
				})
			}
		}
	}
	return marshalXML(set)
}

// --- RSS 2.0 Feed ---

type xmlRSS struct {
	XMLName      xml.Name      `xml:"rss"`
	Version      string        `xml:"version,attr"`
	XmlnsContent string        `xml:"xmlns:content,attr"`
	XmlnsAtom    string        `xml:"xmlns:atom,attr"`
	Channel      xmlRSSChannel `xml:"channel"`
}

type xmlRSSChannel struct {
	Title         string       `xml:"title"`
	Link          string       `xml:"link"`
	Description   string       `xml:"description"`
	Language      string       `xml:"language,omitempty"`
	LastBuildDate string       `xml:"lastBuildDate"`
	AtomLink      xmlAtomLink  `xml:"atom:link"`
	Items         []xmlRSSItem `xml:"item"`
}

type xmlAtomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type xmlRSSItem struct {
	Title       string   `xml:"title"`
	Link        string   `xml:"link"`
	GUID        string   `xml:"guid"`
	PubDate     string   `xml:"pubDate"`
	Description string   `xml:"description"`
	Content     xmlCDATA `xml:"content:encoded"`
	Categories  []string `xml:"category,omitempty"`
}

type xmlCDATA struct {
	Text string `xml:",cdata"`
}

func (s *Service) RenderRSS(r *http.Request) ([]byte, error) {
	info := s.Site.Info()
	locale := i18n.Locale(r.Context())
	if locale == "" {
		locale = info.Language
	}
	posts, _, err := s.Posts.List(content.PostFilter{Locale: locale, PostType: "post", Status: "published", Limit: 30})
	if err != nil {
		return nil, err
	}
	renderer := content.NewTiptapRenderer(nil)
	items := make([]xmlRSSItem, 0, len(posts))
	for _, p := range posts {
		link := s.AbsoluteLocalizedURL(r, content.PostPublicPath(p, info), locale, info.Language)
		pubTime := time.Now().UTC()
		if t, err := core.ParseTime(p.PublishedAt); err == nil {
			pubTime = t
		} else if t, err := core.ParseTime(p.CreatedAt); err == nil {
			pubTime = t
		}
		desc := p.Excerpt
		if desc == "" {
			desc = content.TruncatePlainText(content.PlainTextFromPost(p.Body, p.BodyMarkdown), 200)
		}
		var cats []string
		for _, c := range p.Categories {
			cats = append(cats, c.Name)
		}
		items = append(items, xmlRSSItem{
			Title:       p.Title,
			Link:        link,
			GUID:        link,
			PubDate:     pubTime.Format(time.RFC1123Z),
			Description: desc,
			Content:     xmlCDATA{Text: renderer.Render(p.Body, p.BodyMarkdown)},
			Categories:  cats,
		})
	}

	feed := xmlRSS{
		Version:      "2.0",
		XmlnsContent: "http://purl.org/rss/1.0/modules/content/",
		XmlnsAtom:    "http://www.w3.org/2005/Atom",
		Channel: xmlRSSChannel{
			Title:         info.Name,
			Link:          s.AbsoluteLocalizedURL(r, "/", locale, info.Language),
			Description:   info.Description,
			Language:      locale,
			LastBuildDate: time.Now().UTC().Format(time.RFC1123Z),
			AtomLink: xmlAtomLink{
				Href: s.AbsoluteLocalizedURL(r, "/feed", locale, info.Language),
				Rel:  "self",
				Type: "application/rss+xml",
			},
			Items: items,
		},
	}
	return marshalXML(feed)
}

// --- robots.txt ---

func (s *Service) RenderRobotsTxt(r *http.Request) string {
	if s.Site.GetString("seo.robots_disallow_all", "0") == "1" {
		return "User-agent: *\nDisallow: /\n"
	}
	custom := strings.TrimSpace(s.Site.GetString("seo.robots_txt", ""))
	if custom != "" {
		if !strings.Contains(strings.ToLower(custom), "sitemap:") {
			custom += "\n\nSitemap: " + s.AbsoluteURL(r, "/sitemap.xml") + "\n"
		}
		return custom + "\n"
	}
	return fmt.Sprintf("User-agent: *\nAllow: /\nDisallow: %s\n\nSitemap: %s\n",
		core.URL(r.Context(), "/admin/"),
		s.AbsoluteURL(r, "/sitemap.xml"),
	)
}

func marshalXML(v any) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func toISO8601(primary, fallback string) string {
	val := primary
	if val == "" {
		val = fallback
	}
	if t, err := core.ParseTime(val); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return val
}
