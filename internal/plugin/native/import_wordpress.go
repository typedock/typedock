package native

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/plugin"
)

// WordPressImportOptions configures a WXR import run.
type WordPressImportOptions struct {
	SourceName    string
	DownloadMedia bool
	BasePath      string
	// FilterUnsafeBlocks strips capability-gated blocks (such as custom_html) and sanitizes embeds.
	FilterUnsafeBlocks bool
	// HTTPClient optionally overrides the HTTP client used when DownloadMedia is true (mainly for tests).
	HTTPClient *http.Client
}

// WordPressImportReport summarizes a WXR import run.
type WordPressImportReport struct {
	BatchID           string         `json:"batch_id"`
	Imported          int            `json:"imported"`
	Skipped           int            `json:"skipped"`
	MediaImported     int            `json:"media_imported"`
	MediaReused       int            `json:"media_reused"`
	MediaFailed       int            `json:"media_failed"`
	SkippedTypes      map[string]int `json:"skipped_types,omitempty"`
	ShortcodeWarnings []string       `json:"shortcode_warnings,omitempty"`
	Warnings          []string       `json:"warnings,omitempty"`
	Errors            []string       `json:"errors,omitempty"`
}

// WordPressImportPlugin imports WordPress WXR XML exports into TypeDock posts/pages/taxonomies/media.
type WordPressImportPlugin struct {
	ctx *plugin.NativeContext
}

func NewWordPressImportPlugin() *WordPressImportPlugin { return &WordPressImportPlugin{} }

// NewCoreWordPressImporter creates a WordPressImportPlugin wired directly to core services
// for use from Admin Settings -> Data without plugin registration.
func NewCoreWordPressImporter(
	cfg *core.Config,
	database *db.DB,
	site *content.SiteService,
	posts *content.PostService,
	cats *content.CategoryService,
	tags *content.TagService,
	med *media.Service,
) *WordPressImportPlugin {
	return &WordPressImportPlugin{
		ctx: &plugin.NativeContext{
			Slug:       "import-wordpress",
			Config:     cfg,
			DB:         database,
			Site:       site,
			Posts:      posts,
			Categories: cats,
			Tags:       tags,
			Media:      med,
		},
	}
}

func (p *WordPressImportPlugin) Manifest() *plugin.Manifest {
	return &plugin.Manifest{
		Slug:        "import-wordpress",
		Name:        "WordPress WXR Importer",
		Version:     "1.1.0",
		Description: "WXR XML importer converting WordPress posts, hierarchical pages, taxonomies, and media into TypeDock Tiptap 3 JSON with duplicate protection.",
		Author:      "TypeDock",
		Native:      true,
	}
}

func (p *WordPressImportPlugin) Init(ctx *plugin.NativeContext) error {
	p.ctx = ctx
	ctx.RegisterAdminMenu("WordPress Import")
	ctx.RegisterAdminRoute("GET", "/", p.handleIndex)
	ctx.RegisterAdminRoute("POST", "/import", p.handleImport)
	return nil
}

func (p *WordPressImportPlugin) Shutdown() error { return nil }

type wxrItem struct {
	Title                string
	Slug                 string
	Link                 string
	PostID               string
	ParentID             string
	PostType             string
	Status               string
	PostPassword         string
	MenuOrder            int
	PublishedAt          string
	ContentHTML          string
	Excerpt              string
	AttachmentURL        string
	FeaturedAttachmentID string
	ImageAlt             string
	Categories           []string
	Tags                 []string
}

var (
	wpResizeSuffixRe = regexp.MustCompile(`-\d+x\d+(\.[a-zA-Z0-9]+)$`)
	wpShortcodeRe    = regexp.MustCompile(`\[([a-zA-Z][a-zA-Z0-9_-]{1,40})(?:\s[^\]]*)?\]`)
)

var ignoredWPPostTypes = map[string]bool{
	"attachment":          true,
	"revision":            true,
	"nav_menu_item":       true,
	"wp_global_styles":    true,
	"wp_navigation":       true,
	"wp_block":            true,
	"wp_template":         true,
	"wp_template_part":    true,
	"custom_css":          true,
	"customize_changeset": true,
	"oembed_cache":        true,
	"user_request":        true,
}

// HTMLToTiptapJSON converts WordPress / HTML content into a clean Tiptap 3 JSON document.
func HTMLToTiptapJSON(rawHTML string) string {
	return content.HTMLToTiptapJSON(rawHTML)
}

// ImportWXR parses a WordPress WXR XML stream and inserts posts/pages/categories/tags.
// Media downloading is off by default here for backward compatibility; use ImportWXRWithOptions to enable it.
func (p *WordPressImportPlugin) ImportWXR(r io.Reader, authorID string) (*WordPressImportReport, error) {
	return p.ImportWXRWithOptions(r, authorID, WordPressImportOptions{})
}

// ImportWXRWithOptions parses a WordPress WXR XML stream with full options including page hierarchy,
// percent-decoded slugs, media sideloading + URL rewriting, and structured warning reporting.
func (p *WordPressImportPlugin) ImportWXRWithOptions(r io.Reader, authorID string, opts WordPressImportOptions) (*WordPressImportReport, error) {
	if p.ctx == nil || p.ctx.DB == nil {
		return nil, fmt.Errorf("import-wordpress plugin not initialized")
	}
	report := &WordPressImportReport{
		BatchID:      core.NewID(),
		SkippedTypes: map[string]int{},
	}

	// Pass 1: stream-parse all items so attachments and page parents can be resolved regardless of XML order.
	dec := xml.NewDecoder(r)
	var contentItems []*wxrItem
	attachmentsByID := map[string]*wxrItem{}
	attachmentsByURL := map[string]*wxrItem{}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			p.saveImportBatch(report, opts, authorID, "failed")
			return report, fmt.Errorf("parse wxr xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "item" {
			continue
		}
		item, err := decodeWXRItem(dec)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		switch item.PostType {
		case "attachment":
			if item.PostID != "" {
				attachmentsByID[item.PostID] = item
			}
			if u := strings.TrimSpace(item.AttachmentURL); u != "" {
				attachmentsByURL[u] = item
			}
		case "post", "page":
			contentItems = append(contentItems, item)
		default:
			if item.PostType != "" && !ignoredWPPostTypes[item.PostType] {
				report.SkippedTypes[item.PostType]++
			}
		}
	}

	// Sort pages topologically (parents before children) while keeping relative order for posts.
	ordered := orderWXRItemsParentsFirst(contentItems)

	// Pass 2: import items, resolving page parent IDs and optionally sideloading referenced media.
	wpIDToLocalID := map[string]string{}
	mediaURLCache := map[string]*media.Item{}
	mediaFailedCache := map[string]bool{}

	importImageURL := func(rawURL, extID, alt string) *media.Item {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" || (!strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://")) {
			return nil
		}
		if cached, ok := mediaURLCache[rawURL]; ok {
			report.MediaReused++
			return cached
		}
		if mediaFailedCache[rawURL] {
			return nil
		}

		tryURL := func(targetURL, eid, altText string) (*media.Item, error) {
			res, err := p.ctx.Media.ImportFromURL(context.Background(), media.ImportURLOptions{
				SourceURL:      targetURL,
				AltText:        altText,
				UploadedBy:     authorID,
				BasePath:       opts.BasePath,
				ExternalSource: "wordpress",
				ExternalID:     eid,
				ImportBatchID:  report.BatchID,
				HTTPClient:     opts.HTTPClient,
			})
			if err != nil {
				return nil, err
			}
			if res.Deduplicated {
				report.MediaReused++
			} else {
				report.MediaImported++
			}
			return res.Item, nil
		}

		// Match attachment metadata if exact or resized variant matches an attachment.
		att := attachmentsByURL[rawURL]
		baseURL := wpResizeSuffixRe.ReplaceAllString(rawURL, "$1")
		if att == nil && baseURL != rawURL {
			att = attachmentsByURL[baseURL]
		}
		if extID == "" && att != nil && baseURL == rawURL {
			extID = att.PostID
		}
		if alt == "" && att != nil {
			alt = att.ImageAlt
		}

		uploaded, err := tryURL(rawURL, extID, alt)
		if err != nil && baseURL != rawURL {
			// Fallback to full-size original attachment URL when resized variant fails.
			if cachedBase, ok := mediaURLCache[baseURL]; ok {
				mediaURLCache[rawURL] = cachedBase
				report.MediaReused++
				return cachedBase
			}
			baseExtID := ""
			if att != nil {
				baseExtID = att.PostID
			}
			if fallbackItem, fbErr := tryURL(baseURL, baseExtID, alt); fbErr == nil && fallbackItem != nil {
				mediaURLCache[baseURL] = fallbackItem
				mediaURLCache[rawURL] = fallbackItem
				return fallbackItem
			}
		}
		if err != nil {
			mediaFailedCache[rawURL] = true
			report.MediaFailed++
			report.Warnings = append(report.Warnings, fmt.Sprintf("media %s: %v", rawURL, err))
			return nil
		}
		mediaURLCache[rawURL] = uploaded
		return uploaded
	}

	for _, item := range ordered {
		// Duplicate guard via (external_source, external_id)
		if item.PostID != "" {
			var existingID string
			err := p.ctx.DB.QueryRow(
				`SELECT id FROM posts WHERE external_source = 'wordpress' AND external_id = ? LIMIT 1`,
				item.PostID,
			).Scan(&existingID)
			if err == nil && existingID != "" {
				wpIDToLocalID[item.PostID] = existingID
				report.Skipped++
				continue
			}
		}

		// Detect unmapped shortcodes for report visibility
		if scs := detectShortcodes(item.ContentHTML); len(scs) > 0 {
			report.ShortcodeWarnings = append(report.ShortcodeWarnings,
				fmt.Sprintf("%s %q: contains shortcodes [%s]", item.PostType, item.Title, strings.Join(scs, ", ")))
		}

		status := mapWPStatus(item.Status)
		if strings.TrimSpace(item.PostPassword) != "" && status != "trash" {
			status = "draft"
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("%s %q had a WordPress password and was imported as draft to prevent accidental publication", item.PostType, item.Title))
		}
		bodyJSON := content.HTMLToTiptapJSON(item.ContentHTML)
		if opts.FilterUnsafeBlocks {
			var extraHosts []string
			if p.ctx != nil && p.ctx.Site != nil {
				extraHosts = content.ParseEmbedAllowedHosts(p.ctx.Site.Info().EmbedAllowedHosts)
			}
			reqCap := func(compType string) string {
				if compType == "custom_html" {
					return "content:unfiltered_html"
				}
				return ""
			}
			hasCap := func(cap string) bool { return false }
			bodyJSON, _ = content.FilterUnsafeBlocksWithHosts(bodyJSON, reqCap, hasCap, extraHosts)
		}
		ogImageID := ""

		if opts.DownloadMedia && p.ctx.Media != nil {
			imgURLs := content.CollectTiptapImageURLs(bodyJSON)
			if len(imgURLs) > 0 {
				rewrites := make(map[string]string, len(imgURLs))
				for _, u := range imgURLs {
					if m := importImageURL(u, "", ""); m != nil && m.URL != "" {
						rewrites[u] = m.URL
					}
				}
				if len(rewrites) > 0 {
					bodyJSON, _ = content.RewriteTiptapImageURLs(bodyJSON, func(src string) string {
						if next, ok := rewrites[src]; ok {
							return next
						}
						return src
					})
				}
			}
			if item.FeaturedAttachmentID != "" {
				if att := attachmentsByID[item.FeaturedAttachmentID]; att != nil && att.AttachmentURL != "" {
					if m := importImageURL(att.AttachmentURL, att.PostID, att.ImageAlt); m != nil {
						ogImageID = m.ID
					}
				}
			}
		}

		var catIDs []string
		if p.ctx.Categories != nil {
			for _, name := range item.Categories {
				if c, err := p.ensureCategory(name); err == nil && c != nil {
					catIDs = append(catIDs, c.ID)
				}
			}
		}
		var tagIDs []string
		if p.ctx.Tags != nil {
			for _, name := range item.Tags {
				if tg, err := p.ensureTag(name); err == nil && tg != nil {
					tagIDs = append(tagIDs, tg.ID)
				}
			}
		}

		localParentID := ""
		if item.PostType == "page" && item.ParentID != "" && item.ParentID != "0" {
			if pid, ok := wpIDToLocalID[item.ParentID]; ok {
				localParentID = pid
			} else {
				var dbParentID string
				if err := p.ctx.DB.QueryRow(
					`SELECT id FROM posts WHERE external_source = 'wordpress' AND external_id = ? AND post_type = 'page' LIMIT 1`,
					item.ParentID,
				).Scan(&dbParentID); err == nil && dbParentID != "" {
					localParentID = dbParentID
					wpIDToLocalID[item.ParentID] = dbParentID
				}
			}
		}

		decodedSlug := decodeWPSlug(item.Slug)

		post, err := p.ctx.Posts.Create(content.PostInput{
			PostType:    item.PostType,
			Title:       item.Title,
			Slug:        decodedSlug,
			Body:        bodyJSON,
			Excerpt:     strings.TrimSpace(item.Excerpt),
			ParentID:    localParentID,
			SortOrder:   item.MenuOrder,
			Status:      status,
			AuthorID:    authorID,
			PublishedAt: normalizeWPDate(item.PublishedAt),
			CategoryIDs: catIDs,
			TagIDs:      tagIDs,
			OGImageID:   ogImageID,
		})
		var postID string
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%q: %v", item.Title, err))
			var partial *content.PartialPostSaveError
			if !errors.As(err, &partial) {
				continue
			}
			postID = partial.PostID
		} else {
			postID = post.ID
		}
		if item.PostID != "" {
			wpIDToLocalID[item.PostID] = postID
			_, _ = p.ctx.DB.Exec(
				`UPDATE posts
				 SET external_source = 'wordpress', external_id = ?, external_parent_id = ?,
				     external_url = ?, external_featured_id = ?, import_batch_id = ?
				 WHERE id = ?`,
				item.PostID,
				core.NullIfBlank(normalizeWPParentID(item.ParentID)),
				core.NullIfBlank(strings.TrimSpace(item.Link)),
				core.NullIfBlank(strings.TrimSpace(item.FeaturedAttachmentID)),
				report.BatchID,
				postID,
			)
		}
		report.Imported++
	}

	p.saveImportBatch(report, opts, authorID, "completed")
	return report, nil
}

func (p *WordPressImportPlugin) saveImportBatch(report *WordPressImportReport, opts WordPressImportOptions, authorID, status string) {
	if p.ctx == nil || p.ctx.DB == nil || report == nil {
		return
	}
	summaryBytes, err := json.Marshal(report)
	if err != nil {
		log.Printf("import-wordpress: marshal report: %v", err)
		summaryBytes = []byte("{}")
	}
	optBytes, err := json.Marshal(map[string]any{
		"download_media": opts.DownloadMedia,
	})
	if err != nil {
		log.Printf("import-wordpress: marshal options: %v", err)
		optBytes = []byte("{}")
	}
	now := core.NowUTC()
	if _, err := p.ctx.DB.Exec(`
		INSERT INTO imports (id, importer, source_name, status, processed, options, summary, created_by, created_at, updated_at)
		VALUES (?, 'wordpress', ?, ?, ?, ?, ?, ?, ?, ?)
	`, report.BatchID, core.NullIfBlank(opts.SourceName), status, report.Imported, string(optBytes), string(summaryBytes), core.NullIfBlank(authorID), now, now); err != nil {
		log.Printf("import-wordpress: save import batch %s: %v", report.BatchID, err)
	}
}

// LatestReport returns the most recent persisted WordPress WXR import report and filename, if any.
func (p *WordPressImportPlugin) LatestReport() (*WordPressImportReport, string) {
	return p.latestReport()
}

func (p *WordPressImportPlugin) latestReport() (*WordPressImportReport, string) {
	if p.ctx == nil || p.ctx.DB == nil {
		return nil, ""
	}
	var summaryRaw, sourceName string
	err := p.ctx.DB.QueryRow(`
		SELECT COALESCE(summary, ''), COALESCE(source_name, '')
		FROM imports WHERE importer = 'wordpress'
		ORDER BY created_at DESC LIMIT 1
	`).Scan(&summaryRaw, &sourceName)
	if err != nil || strings.TrimSpace(summaryRaw) == "" {
		return nil, ""
	}
	var rep WordPressImportReport
	if err := json.Unmarshal([]byte(summaryRaw), &rep); err != nil {
		return nil, ""
	}
	return &rep, sourceName
}

func orderWXRItemsParentsFirst(items []*wxrItem) []*wxrItem {
	var pages []*wxrItem
	var others []*wxrItem
	pageByID := map[string]*wxrItem{}
	for _, it := range items {
		if it.PostType == "page" {
			pages = append(pages, it)
			if it.PostID != "" {
				pageByID[it.PostID] = it
			}
		} else {
			others = append(others, it)
		}
	}

	visited := map[*wxrItem]bool{}
	visiting := map[*wxrItem]bool{}
	sortedPages := make([]*wxrItem, 0, len(pages))

	var visit func(it *wxrItem)
	visit = func(it *wxrItem) {
		if it == nil || visited[it] || visiting[it] {
			return
		}
		visiting[it] = true
		if pid := normalizeWPParentID(it.ParentID); pid != "" {
			if parent := pageByID[pid]; parent != nil && parent != it {
				visit(parent)
			}
		}
		visiting[it] = false
		visited[it] = true
		sortedPages = append(sortedPages, it)
	}
	for _, pg := range pages {
		visit(pg)
	}

	out := make([]*wxrItem, 0, len(items))
	out = append(out, sortedPages...)
	out = append(out, others...)
	return out
}

func decodeWPSlug(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if unesc, err := url.PathUnescape(raw); err == nil && strings.TrimSpace(unesc) != "" {
		return strings.TrimSpace(unesc)
	}
	return raw
}

func normalizeWPParentID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" {
		return ""
	}
	return raw
}

func detectShortcodes(rawHTML string) []string {
	matches := wpShortcodeRe.FindAllStringSubmatch(rawHTML, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		name := strings.ToLower(m[1])
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (p *WordPressImportPlugin) ensureCategory(name string) (*content.Category, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	slug := content.Slugify(name, "category")
	if existing, err := p.ctx.Categories.GetBySlug(slug); err == nil && existing != nil {
		return existing, nil
	}
	return p.ctx.Categories.Create(name, slug, "", "", 0)
}

func (p *WordPressImportPlugin) ensureTag(name string) (*content.Tag, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	slug := content.Slugify(name, "tag")
	if existing, err := p.ctx.Tags.GetBySlug(slug); err == nil && existing != nil {
		return existing, nil
	}
	return p.ctx.Tags.Create(name, slug)
}

func decodeWXRItem(dec *xml.Decoder) (*wxrItem, error) {
	item := &wxrItem{PostType: "post", Status: "draft"}
	for {
		tok, err := dec.Token()
		if err != nil {
			return item, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "item" {
				return item, nil
			}
		case xml.StartElement:
			local := t.Name.Local
			space := t.Name.Space
			if local == "postmeta" {
				key, val := decodeWXRPostmeta(dec)
				switch key {
				case "_thumbnail_id":
					item.FeaturedAttachmentID = val
				case "_wp_attachment_image_alt":
					item.ImageAlt = val
				}
				continue
			}
			var text string
			if err := dec.DecodeElement(&text, &t); err != nil {
				continue
			}
			text = strings.TrimSpace(text)
			switch {
			case local == "title" && space == "":
				item.Title = text
			case local == "link" && space == "":
				item.Link = text
			case local == "post_id":
				item.PostID = text
			case local == "post_parent":
				item.ParentID = text
			case local == "menu_order":
				if n, err := strconv.Atoi(text); err == nil {
					item.MenuOrder = n
				}
			case local == "post_name":
				item.Slug = text
			case local == "post_type":
				item.PostType = text
			case local == "status":
				item.Status = text
			case local == "post_password":
				item.PostPassword = text
			case local == "post_date_gmt":
				item.PublishedAt = text
			case local == "attachment_url":
				item.AttachmentURL = text
			case local == "encoded" && strings.Contains(space, "content"):
				item.ContentHTML = text
			case local == "encoded" && strings.Contains(space, "excerpt"):
				item.Excerpt = text
			case local == "encoded" && item.ContentHTML == "":
				item.ContentHTML = text
			case local == "category":
				domain := ""
				for _, a := range t.Attr {
					if a.Name.Local == "domain" {
						domain = a.Value
					}
				}
				if domain == "post_tag" {
					item.Tags = append(item.Tags, text)
				} else if domain == "category" && strings.ToLower(text) != "uncategorized" {
					item.Categories = append(item.Categories, text)
				}
			}
		}
	}
}

func decodeWXRPostmeta(dec *xml.Decoder) (string, string) {
	var key, val string
	for {
		tok, err := dec.Token()
		if err != nil {
			return key, val
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "postmeta" {
				return key, val
			}
		case xml.StartElement:
			var text string
			if err := dec.DecodeElement(&text, &t); err != nil {
				continue
			}
			text = strings.TrimSpace(text)
			switch t.Name.Local {
			case "meta_key":
				key = text
			case "meta_value":
				val = text
			}
		}
	}
}

func mapWPStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "publish":
		return "published"
	case "future":
		return "scheduled"
	case "trash":
		return "trash"
	default:
		return "draft"
	}
}

func normalizeWPDate(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "0000-00-00") {
		return ""
	}
	return s
}

func (p *WordPressImportPlugin) handleIndex(w http.ResponseWriter, r *http.Request) {
	tr := adminLabel(r)
	base := core.URL(r.Context(), "/admin/plugins/import-wordpress/_frame")
	csrf := html.EscapeString(auth.CSRFToken(r.Context()))
	msg := html.EscapeString(r.URL.Query().Get("msg"))
	errMsg := html.EscapeString(r.URL.Query().Get("err"))

	banner := ""
	if msg != "" {
		banner = `<div class="ok">` + msg + `</div>`
	} else if errMsg != "" {
		banner = `<div class="err">` + errMsg + `</div>`
	}

	reportHTML := ""
	if rep, srcName := p.latestReport(); rep != nil {
		var sb strings.Builder
		sb.WriteString(`<div class="card"><h3>` + tr("native.import-wordpress.report", "Latest Import Report"))
		if srcName != "" {
			sb.WriteString(` <span class="muted">(` + html.EscapeString(srcName) + `)</span>`)
		}
		sb.WriteString(`</h3>`)
		fmt.Fprintf(&sb, `<p class="stats">Imported: <strong>%d</strong> &middot; Skipped: <strong>%d</strong> &middot; Media imported: <strong>%d</strong> (reused: %d, failed: %d) &middot; Errors: <strong>%d</strong></p>`,
			rep.Imported, rep.Skipped, rep.MediaImported, rep.MediaReused, rep.MediaFailed, len(rep.Errors))

		if len(rep.SkippedTypes) > 0 {
			types := make([]string, 0, len(rep.SkippedTypes))
			for k := range rep.SkippedTypes {
				types = append(types, k)
			}
			sort.Strings(types)
			sb.WriteString(`<div class="warn"><strong>` + tr("native.import-wordpress.types", "Skipped custom post types (not imported):") + `</strong> `)
			parts := make([]string, 0, len(types))
			for _, k := range types {
				parts = append(parts, fmt.Sprintf("<code>%s</code> (%d)", html.EscapeString(k), rep.SkippedTypes[k]))
			}
			sb.WriteString(strings.Join(parts, ", "))
			sb.WriteString(`</div>`)
		}
		if len(rep.ShortcodeWarnings) > 0 {
			sb.WriteString(`<div class="warn"><strong>` + tr("native.import-wordpress.shortcodes", "Unconverted shortcodes detected:") + `</strong><ul>`)
			for _, w := range rep.ShortcodeWarnings {
				sb.WriteString(`<li>` + html.EscapeString(w) + `</li>`)
			}
			sb.WriteString(`</ul></div>`)
		}
		if len(rep.Warnings) > 0 {
			sb.WriteString(`<div class="warn"><strong>` + tr("native.import-wordpress.warnings", "Warnings:") + `</strong><ul>`)
			limit := len(rep.Warnings)
			if limit > 20 {
				limit = 20
			}
			for _, w := range rep.Warnings[:limit] {
				sb.WriteString(`<li>` + html.EscapeString(w) + `</li>`)
			}
			if len(rep.Warnings) > limit {
				fmt.Fprintf(&sb, `<li>... and %d more warnings</li>`, len(rep.Warnings)-limit)
			}
			sb.WriteString(`</ul></div>`)
		}
		if len(rep.Errors) > 0 {
			sb.WriteString(`<div class="err"><strong>` + tr("native.import-wordpress.errors", "Errors:") + `</strong><ul>`)
			for _, e := range rep.Errors {
				sb.WriteString(`<li>` + html.EscapeString(e) + `</li>`)
			}
			sb.WriteString(`</ul></div>`)
		}
		sb.WriteString(`</div>`)
		reportHTML = sb.String()
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>
body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff;max-width:740px}
h2{margin:0 0 12px;font-size:18px}h3{margin:0 0 8px;font-size:14px}
p{font-size:13px;color:#475569;line-height:1.6}
label.chk{display:flex;align-items:center;gap:8px;margin-top:12px;font-size:13px;color:#334155;cursor:pointer}
button{margin-top:14px;background:#0f172a;color:#fff;border:0;padding:9px 16px;border-radius:6px;cursor:pointer;font-size:13px}
.ok{background:#dcfce7;color:#166534;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.warn{background:#fef9c3;color:#854d0e;padding:10px 12px;border-radius:6px;margin-top:10px;font-size:12px;line-height:1.5}
.err{background:#fee2e2;color:#991b1b;padding:10px 12px;border-radius:6px;margin-top:10px;font-size:12px;line-height:1.5}
.card{margin-top:20px;border:1px solid #e2e8f0;border-radius:8px;padding:14px 16px;background:#f8fafc}
.stats{margin:0;font-size:13px;color:#0f172a}.muted{color:#64748b;font-weight:400}
ul{margin:6px 0 0 18px;padding:0}code{background:#e2e8f0;padding:1px 5px;border-radius:4px;font-size:12px}
</style></head><body><h2>%s</h2>%s
<p>%s</p>
<form method="post" action="%s/import" enctype="multipart/form-data">
<input type="hidden" name="_csrf_token" value="%s">
<div><input type="file" name="wxr_file" accept=".xml,text/xml,application/xml" required></div>
<label class="chk"><input type="checkbox" name="download_media" value="1" checked> %s</label>
<button type="submit">%s</button></form>%s</body></html>`,
		tr("native.import-wordpress.title", "WordPress WXR Importer"),
		banner,
		tr("native.import-wordpress.instructions", "Upload a WordPress export file (.xml). Posts, hierarchical pages (including parent/child paths and multilingual slugs), categories, tags, and referenced images will be imported and converted to Tiptap 3 JSON. Previously imported items are skipped automatically."),
		html.EscapeString(base),
		csrf,
		tr("native.import-wordpress.download_media", "Download & import referenced images into Media Library (rewrites URLs)"),
		tr("native.import-wordpress.submit", "Import WXR XML"),
		reportHTML)
}

func (p *WordPressImportPlugin) handleImport(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/import-wordpress/_frame/")
	r.Body = http.MaxBytesReader(w, r.Body, (32<<20)+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		redirectWithMsg(w, r, base, "err", "Upload failed")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	f, hdr, err := r.FormFile("wxr_file")
	if err != nil {
		redirectWithMsg(w, r, base, "err", "Select a WXR XML file")
		return
	}
	defer f.Close()

	authorID := ""
	filterUnsafe := true
	if u := auth.CurrentUser(r.Context()); u != nil {
		authorID = u.ID
		filterUnsafe = !auth.Can(u, "content:unfiltered_html")
	}
	downloadMedia := r.FormValue("download_media") == "1"
	srcName := ""
	if hdr != nil {
		srcName = hdr.Filename
	}
	report, err := p.ImportWXRWithOptions(f, authorID, WordPressImportOptions{
		SourceName:         srcName,
		DownloadMedia:      downloadMedia,
		BasePath:           core.BasePath(r.Context()),
		FilterUnsafeBlocks: filterUnsafe,
	})
	if err != nil {
		redirectWithMsg(w, r, base, "err", core.PublicError(p.ctx.Config, "Import failed", err))
		return
	}
	summary := fmt.Sprintf("Imported %d items (%d skipped, %d media imported, %d errors)",
		report.Imported, report.Skipped, report.MediaImported, len(report.Errors))
	redirectWithMsg(w, r, base, "msg", summary)
}
