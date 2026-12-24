package content

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// ComponentRenderFunc renders a named component block with params.
type ComponentRenderFunc func(componentType string, params map[string]any) (string, error)

// Heading represents an extracted heading for table-of-contents generation.
type Heading struct {
	Level int
	ID    string
	Text  string
}

// TiptapRenderer renders Tiptap 3 / ProseMirror JSON documents into safe HTML.
type TiptapRenderer struct {
	RenderComponent ComponentRenderFunc
	ExtraEmbedHosts []string
	AllowGated      bool
}

var (
	cssIdentRe   = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	multiSpaceRe = regexp.MustCompile(`[ \t\r\n]+`)
)

// NewTiptapRenderer creates a TiptapRenderer with an optional component callback.
func NewTiptapRenderer(compFn ComponentRenderFunc) *TiptapRenderer {
	return &TiptapRenderer{RenderComponent: compFn}
}

// Render converts a Tiptap JSON string into safe HTML.
// If raw is empty and fallbackMarkdown is provided, it renders the Markdown via goldmark.
func (r *TiptapRenderer) Render(raw string, fallbackMarkdown ...string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if len(fallbackMarkdown) > 0 && strings.TrimSpace(fallbackMarkdown[0]) != "" {
			return renderMarkdownFallback(fallbackMarkdown[0])
		}
		return ""
	}

	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		// Graceful fallback for non-JSON legacy/markdown bodies
		return renderMarkdownFallback(raw)
	}
	if strVal(doc["type"]) != "doc" {
		return ""
	}
	return r.renderTopLevelNodes(sliceVal(doc["content"]))
}

// ToPlainText extracts plain text from a Tiptap JSON document (or strips HTML from legacy non-JSON bodies).
func ToPlainText(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return StripHTMLToPlainText(raw)
	}
	if strVal(doc["type"]) != "doc" {
		return ""
	}
	var parts []string
	stopped := false
	collectPlainText(sliceVal(doc["content"]), &parts, &stopped)
	return strings.TrimSpace(multiSpaceRe.ReplaceAllString(strings.Join(parts, " "), " "))
}

// PlainTextFromPost extracts normalized plain text from a post's Tiptap JSON body,
// falling back to its Markdown body when the JSON body is empty and ungated.
func PlainTextFromPost(body, bodyMarkdown string) string {
	if s := strings.TrimSpace(ToPlainText(body)); s != "" {
		return s
	}
	if HasReaderGate(body) {
		return ""
	}
	md := strings.TrimSpace(bodyMarkdown)
	if md == "" {
		return ""
	}
	return StripHTMLToPlainText(renderMarkdownFallback(md))
}

// StripHTMLToPlainText removes HTML tags, unescapes HTML entities, and collapses whitespace.
// Block-level tags insert a space boundary while inline tags (e.g. <strong>, <a>) do not split words.
// Bare '<' characters that do not start a valid closed HTML tag (e.g. "x < 10") are preserved literally.
func StripHTMLToPlainText(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '<' && i+1 < len(s) && isHTMLTagStart(s[i+1]) {
			end := strings.IndexByte(s[i+1:], '>')
			if end >= 0 {
				tag := strings.TrimSpace(s[i+1 : i+1+end])
				if isBlockHTMLTag(tag) {
					b.WriteByte(' ')
				}
				i += end + 2
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	unescaped := html.UnescapeString(b.String())
	return strings.TrimSpace(multiSpaceRe.ReplaceAllString(unescaped, " "))
}

func isHTMLTagStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '/' || c == '!' || c == '?'
}

func isBlockHTMLTag(tag string) bool {
	tag = strings.TrimLeft(tag, "/")
	if idx := strings.IndexAny(tag, " \t\r\n/"); idx >= 0 {
		tag = tag[:idx]
	}
	switch strings.ToLower(tag) {
	case "p", "div", "br", "hr", "li", "ul", "ol", "blockquote", "pre",
		"h1", "h2", "h3", "h4", "h5", "h6", "tr", "td", "th", "table",
		"section", "article", "header", "footer", "figure", "figcaption":
		return true
	default:
		return false
	}
}

// TruncatePlainText collapses whitespace in plain text and truncates to maxRunes (default 160).
// Unlike StripHTMLToPlainText, it does not treat '<' or '>' as HTML markup.
func TruncatePlainText(s string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 160
	}
	plain := strings.TrimSpace(multiSpaceRe.ReplaceAllString(s, " "))
	if plain == "" {
		return ""
	}
	runes := []rune(plain)
	if len(runes) <= maxRunes {
		return plain
	}
	return strings.TrimSpace(string(runes[:maxRunes])) + "..."
}

// ExtractHeadings returns all public h2-h4 headings (stopping at reader_gate) for TOC rendering.
func ExtractHeadings(raw string) []Heading {
	return ExtractHeadingsWithOptions(raw, false)
}

// ExtractHeadingsWithOptions returns h2-h4 headings; when allowGated is false, extraction stops at reader_gate.
func ExtractHeadingsWithOptions(raw string, allowGated bool) []Heading {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || strVal(doc["type"]) != "doc" {
		return nil
	}
	var headings []Heading
	stopped := false
	extractHeadingsWalk(sliceVal(doc["content"]), &headings, allowGated, &stopped)
	return headings
}

func extractHeadingsWalk(nodes []any, out *[]Heading, allowGated bool, stopped *bool) {
	for _, n := range nodes {
		if *stopped {
			return
		}
		m, ok := n.(map[string]any)
		if !ok {
			continue
		}
		if !allowGated && isReaderGateNode(m) {
			*stopped = true
			return
		}
		if strVal(m["type"]) == "heading" {
			attrs := mapVal(m["attrs"])
			level := intVal(attrs["level"], 2)
			if level < 2 || level > 4 {
				level = 2
			}
			text := strings.TrimSpace(nodeText(m))
			if text != "" {
				*out = append(*out, Heading{
					Level: level,
					ID:    SlugifyHeading(text),
					Text:  text,
				})
			}
		}
		if children := sliceVal(m["content"]); len(children) > 0 {
			extractHeadingsWalk(children, out, allowGated, stopped)
		}
	}
}

func collectPlainText(nodes []any, out *[]string, stopped *bool) {
	for _, n := range nodes {
		if *stopped {
			return
		}
		m, ok := n.(map[string]any)
		if !ok {
			continue
		}
		if isReaderGateNode(m) {
			*stopped = true
			return
		}
		switch strVal(m["type"]) {
		case "text":
			if t := strVal(m["text"]); t != "" {
				*out = append(*out, t)
			}
		case "hardBreak":
			*out = append(*out, "\n")
		default:
			if children := sliceVal(m["content"]); len(children) > 0 {
				collectPlainText(children, out, stopped)
			}
		}
	}
}

func (r *TiptapRenderer) renderTopLevelNodes(nodes []any) string {
	var b strings.Builder
	stopped := false
	for i, n := range nodes {
		if stopped {
			break
		}
		m, ok := n.(map[string]any)
		if !ok {
			continue
		}
		if isReaderGateNode(m) {
			if !r.AllowGated {
				b.WriteString(r.renderComponentBlock(m))
				break
			}
			protectedHTML := r.renderNodesWithStop(nodes[i+1:], &stopped)
			if protectedHTML != "" {
				b.WriteString(`<div class="typedock-paywall-content">`)
				b.WriteString(protectedHTML)
				b.WriteString(`</div>`)
			}
			break
		}
		b.WriteString(r.renderNodeWithStop(m, &stopped))
	}
	return b.String()
}

func (r *TiptapRenderer) renderNodes(nodes []any) string {
	stopped := false
	return r.renderNodesWithStop(nodes, &stopped)
}

func (r *TiptapRenderer) renderNodesWithStop(nodes []any, stopped *bool) string {
	var b strings.Builder
	for _, n := range nodes {
		if *stopped {
			break
		}
		m, ok := n.(map[string]any)
		if !ok {
			continue
		}
		if isReaderGateNode(m) {
			if !r.AllowGated {
				b.WriteString(r.renderComponentBlock(m))
				*stopped = true
				break
			}
			continue
		}
		b.WriteString(r.renderNodeWithStop(m, stopped))
	}
	return b.String()
}

func (r *TiptapRenderer) renderNode(node map[string]any) string {
	stopped := false
	return r.renderNodeWithStop(node, &stopped)
}

func (r *TiptapRenderer) renderNodeWithStop(node map[string]any, stopped *bool) string {
	switch strVal(node["type"]) {
	case "heading":
		return r.renderHeading(node)
	case "paragraph":
		inner := r.renderInline(sliceVal(node["content"]))
		if inner == "" {
			return ""
		}
		return "<p>" + inner + "</p>"
	case "bulletList":
		return "<ul>" + r.renderNodesWithStop(sliceVal(node["content"]), stopped) + "</ul>"
	case "orderedList":
		return "<ol>" + r.renderNodesWithStop(sliceVal(node["content"]), stopped) + "</ol>"
	case "listItem":
		return "<li>" + r.renderNodesWithStop(sliceVal(node["content"]), stopped) + "</li>"
	case "blockquote":
		return "<blockquote>" + r.renderNodesWithStop(sliceVal(node["content"]), stopped) + "</blockquote>"
	case "codeBlock":
		return r.renderCodeBlock(node)
	case "horizontalRule":
		return "<hr>"
	case "hardBreak":
		return "<br>"
	case "image":
		return r.renderImage(node)
	case "bookmark", "linkCard":
		return r.renderBookmark(node)
	case "embed", "oembed":
		return r.renderEmbed(node)
	case "table":
		return r.renderTable(node)
	case "tableRow":
		return "<tr>" + r.renderNodesWithStop(sliceVal(node["content"]), stopped) + "</tr>"
	case "tableHeader":
		return r.renderTableCell("th", node)
	case "tableCell":
		return r.renderTableCell("td", node)
	case "componentBlock":
		return r.renderComponentBlock(node)
	default:
		return r.renderNodes(sliceVal(node["content"]))
	}
}

func (r *TiptapRenderer) renderHeading(node map[string]any) string {
	attrs := mapVal(node["attrs"])
	level := intVal(attrs["level"], 2)
	if level < 2 || level > 4 {
		level = 2
	}
	inner := r.renderInline(sliceVal(node["content"]))
	if inner == "" {
		return ""
	}
	id := SlugifyHeading(nodeText(node))
	return fmt.Sprintf(`<h%d id="%s">%s</h%d>`, level, html.EscapeString(id), inner, level)
}

func (r *TiptapRenderer) renderCodeBlock(node map[string]any) string {
	attrs := mapVal(node["attrs"])
	lang := strVal(attrs["language"])
	langAttr := ""
	if lang != "" {
		langAttr = ` class="language-` + html.EscapeString(lang) + `"`
	}
	code := html.EscapeString(nodeText(node))
	return "<pre><code" + langAttr + ">" + code + "</code></pre>"
}

func (r *TiptapRenderer) renderImage(node map[string]any) string {
	attrs := mapVal(node["attrs"])
	src := core.SanitizeSafeURL(strVal(attrs["src"]), false)
	if src == "" {
		return ""
	}
	alt := strVal(attrs["alt"])
	align := strVal(attrs["align"])
	if align != "left" && align != "center" && align != "right" {
		align = "center"
	}
	width := intVal(attrs["width"], 0)
	caption := strVal(attrs["caption"])

	style := ""
	if width > 0 {
		style = fmt.Sprintf(` style="width:%dpx"`, width)
	}

	var b strings.Builder
	b.WriteString(`<figure class="block block-image align-` + align + `">`)
	b.WriteString(`<img src="` + html.EscapeString(src) + `" alt="` + html.EscapeString(alt) + `"` + style + ` loading="lazy" decoding="async">`)
	if caption != "" {
		b.WriteString(`<figcaption>` + html.EscapeString(caption) + `</figcaption>`)
	}
	b.WriteString(`</figure>`)
	return b.String()
}

func (r *TiptapRenderer) renderBookmark(node map[string]any) string {
	attrs := mapVal(node["attrs"])
	rawURL := core.SanitizeSafeURL(strVal(attrs["url"]), false)
	if rawURL == "" {
		return ""
	}
	title := strVal(attrs["title"])
	if title == "" {
		title = rawURL
	}
	desc := strVal(attrs["description"])
	thumb := core.SanitizeSafeURL(strVal(attrs["thumbnail"]), false)
	if thumb == "" {
		thumb = core.SanitizeSafeURL(strVal(attrs["image"]), false)
	}
	fav := core.SanitizeSafeURL(strVal(attrs["favicon"]), false)
	host := rawURL
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		host = u.Host
	}

	var b strings.Builder
	b.WriteString(`<a href="` + html.EscapeString(rawURL) + `" class="block block-bookmark bookmark-card" target="_blank" rel="noopener noreferrer">`)
	if thumb != "" {
		b.WriteString(`<img src="` + html.EscapeString(thumb) + `" class="bookmark-thumb" alt="" loading="lazy">`)
	}
	b.WriteString(`<div class="bookmark-info">`)
	b.WriteString(`<strong class="bookmark-title">` + html.EscapeString(title) + `</strong>`)
	if desc != "" {
		b.WriteString(`<p class="bookmark-desc">` + html.EscapeString(desc) + `</p>`)
	}
	b.WriteString(`<span class="bookmark-url">`)
	if fav != "" {
		b.WriteString(`<img src="` + html.EscapeString(fav) + `" class="bookmark-favicon" alt="">`)
	}
	b.WriteString(html.EscapeString(host) + `</span></div></a>`)
	return b.String()
}

func (r *TiptapRenderer) renderEmbed(node map[string]any) string {
	attrs := mapVal(node["attrs"])
	rawURL := core.SanitizeSafeURL(strVal(attrs["url"]), false)
	embedHTML := strVal(attrs["html"])
	if embedHTML != "" {
		// Only permit iframe embeds from allowlisted providers.
		if sanitized := r.sanitizeEmbedHTML(embedHTML); sanitized != "" {
			return `<div class="block block-embed"><div class="embed-wrapper">` + sanitized + `</div></div>`
		}
	}
	if rawURL == "" {
		return ""
	}
	return `<div class="block block-embed"><a href="` + html.EscapeString(rawURL) + `" target="_blank" rel="noopener noreferrer">` + html.EscapeString(rawURL) + `</a></div>`
}

var (
	embedHostRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)
	ytWatchRe   = regexp.MustCompile(`(?:youtube\.com/watch\?.*v=|youtu\.be/|youtube\.com/shorts/|youtube\.com/embed/|youtube-nocookie\.com/embed/)([A-Za-z0-9_-]{11})`)
	vimeoRe     = regexp.MustCompile(`vimeo\.com/(?:video/)?(\d+)`)
)

// ResolveKnownEmbed builds a deterministic, allowlisted iframe snippet for supported video providers
// (YouTube via youtube-nocookie.com and Vimeo via player.vimeo.com) without external network calls.
func ResolveKnownEmbed(rawURL string) (provider, embedHTML string) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", ""
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "youtube.com", "www.youtube.com", "m.youtube.com", "youtu.be", "www.youtube-nocookie.com":
		if m := ytWatchRe.FindStringSubmatch(u.String()); len(m) == 2 {
			return "YouTube", fmt.Sprintf(`<iframe src="https://www.youtube-nocookie.com/embed/%s" loading="lazy" allowfullscreen frameborder="0"></iframe>`, m[1])
		}
	case "vimeo.com", "www.vimeo.com", "player.vimeo.com":
		if m := vimeoRe.FindStringSubmatch(u.String()); len(m) == 2 {
			return "Vimeo", fmt.Sprintf(`<iframe src="https://player.vimeo.com/video/%s" loading="lazy" allowfullscreen frameborder="0"></iframe>`, m[1])
		}
	}
	return "", ""
}

var allowedEmbedHosts = map[string]bool{
	"www.youtube.com":          true,
	"youtube.com":              true,
	"www.youtube-nocookie.com": true,
	"player.vimeo.com":         true,
	"speakerdeck.com":          true,
	"codepen.io":               true,
	"open.spotify.com":         true,
}

// ParseEmbedAllowedHosts parses comma-, whitespace-, or newline-separated hostnames
// (or URLs whose hostnames are extracted) into a deduplicated, normalized allowlist.
func ParseEmbedAllowedHosts(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == '\t' || r == ' '
	})
	seen := make(map[string]bool, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		s := strings.ToLower(strings.TrimSpace(f))
		if s == "" {
			continue
		}
		if strings.Contains(s, "://") {
			if u, err := url.Parse(s); err == nil {
				s = strings.ToLower(u.Hostname())
			} else {
				continue
			}
		} else {
			s = strings.TrimPrefix(s, "//")
			if idx := strings.IndexAny(s, "/?#"); idx >= 0 {
				s = s[:idx]
			}
			if idx := strings.IndexByte(s, ':'); idx >= 0 {
				s = s[:idx]
			}
		}
		s = strings.Trim(s, ".")
		if !embedHostRe.MatchString(s) || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func (r *TiptapRenderer) isAllowedEmbedHost(host string) bool {
	host = strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	if allowedEmbedHosts[host] {
		return true
	}
	if r != nil {
		for _, extra := range r.ExtraEmbedHosts {
			if strings.EqualFold(strings.TrimRight(strings.TrimSpace(extra), "."), host) {
				return true
			}
		}
	}
	return false
}

func extractIframeSrc(raw string) string {
	ctx := &xhtml.Node{Type: xhtml.ElementNode, DataAtom: atom.Body, Data: "body"}
	nodes, err := xhtml.ParseFragment(strings.NewReader(raw), ctx)
	if err != nil {
		return ""
	}
	var walk func(*xhtml.Node) string
	walk = func(n *xhtml.Node) string {
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, "iframe") {
			for _, a := range n.Attr {
				if strings.EqualFold(a.Key, "src") {
					return a.Val
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if src := walk(c); src != "" {
				return src
			}
		}
		return ""
	}
	for _, n := range nodes {
		if src := walk(n); src != "" {
			return src
		}
	}
	return ""
}

func (r *TiptapRenderer) sanitizeEmbedHTML(raw string) string {
	rawSrc := extractIframeSrc(raw)
	if rawSrc == "" {
		return ""
	}
	safeSrc := core.SanitizeSafeURL(rawSrc, false)
	if safeSrc == "" {
		return ""
	}
	u, err := url.Parse(safeSrc)
	if err != nil || (strings.ToLower(u.Scheme) != "https" && strings.ToLower(u.Scheme) != "http") {
		return ""
	}
	if !r.isAllowedEmbedHost(u.Hostname()) {
		return ""
	}
	return `<iframe src="` + html.EscapeString(u.String()) + `" loading="lazy" allowfullscreen frameborder="0" referrerpolicy="strict-origin-when-cross-origin"></iframe>`
}

func isHeaderOnlyRow(row map[string]any) bool {
	if strVal(row["type"]) != "tableRow" {
		return false
	}
	cells := sliceVal(row["content"])
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		cm, ok := c.(map[string]any)
		if !ok || strVal(cm["type"]) != "tableHeader" {
			return false
		}
	}
	return true
}

func (r *TiptapRenderer) renderTable(node map[string]any) string {
	rows := sliceVal(node["content"])
	if len(rows) == 0 {
		return ""
	}

	var headRows, bodyRows []any
	inHead := true
	for _, item := range rows {
		rm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if inHead && isHeaderOnlyRow(rm) {
			headRows = append(headRows, rm)
		} else {
			inHead = false
			bodyRows = append(bodyRows, rm)
		}
	}

	var b strings.Builder
	b.WriteString(`<div class="table-wrapper"><table>`)
	if len(headRows) > 0 {
		b.WriteString(`<thead>`)
		b.WriteString(r.renderNodes(headRows))
		b.WriteString(`</thead>`)
	}
	if len(bodyRows) > 0 {
		b.WriteString(`<tbody>`)
		b.WriteString(r.renderNodes(bodyRows))
		b.WriteString(`</tbody>`)
	}
	b.WriteString(`</table></div>`)
	return b.String()
}

func (r *TiptapRenderer) renderTableCell(tag string, node map[string]any) string {
	attrs := mapVal(node["attrs"])
	var extra strings.Builder
	if cs := intVal(attrs["colspan"], 1); cs > 1 {
		fmt.Fprintf(&extra, ` colspan="%d"`, cs)
	}
	if rs := intVal(attrs["rowspan"], 1); rs > 1 {
		fmt.Fprintf(&extra, ` rowspan="%d"`, rs)
	}
	return "<" + tag + extra.String() + ">" + r.renderNodes(sliceVal(node["content"])) + "</" + tag + ">"
}

func (r *TiptapRenderer) renderComponentBlock(node map[string]any) string {
	attrs := mapVal(node["attrs"])
	compType := strVal(attrs["component"])
	if compType == "" {
		return ""
	}
	if r.RenderComponent == nil {
		return `<!-- component "` + html.EscapeString(compType) + `" renderer not configured -->`
	}
	params := mapVal(attrs["params"])
	inner, err := r.RenderComponent(compType, params)
	if err != nil {
		return `<!-- component "` + html.EscapeString(compType) + `" failed to render -->`
	}
	cssType := cssIdentRe.ReplaceAllString(compType, "")
	return `<div class="td-component-block td-component-block--` + cssType + `">` + inner + `</div>`
}

func (r *TiptapRenderer) renderInline(nodes []any) string {
	var b strings.Builder
	for _, n := range nodes {
		m, ok := n.(map[string]any)
		if !ok {
			continue
		}
		switch strVal(m["type"]) {
		case "text":
			text := html.EscapeString(strVal(m["text"]))
			marks := sliceVal(m["marks"])
			for i := len(marks) - 1; i >= 0; i-- {
				if mark, ok := marks[i].(map[string]any); ok {
					text = wrapMark(mark, text)
				}
			}
			b.WriteString(text)
		case "hardBreak":
			b.WriteString("<br>")
		default:
			b.WriteString(html.EscapeString(nodeText(m)))
		}
	}
	return b.String()
}

func wrapMark(mark map[string]any, text string) string {
	attrs := mapVal(mark["attrs"])
	switch strVal(mark["type"]) {
	case "bold", "strong":
		return "<strong>" + text + "</strong>"
	case "italic", "em":
		return "<em>" + text + "</em>"
	case "strike":
		return "<del>" + text + "</del>"
	case "code":
		return "<code>" + text + "</code>"
	case "underline":
		return "<u>" + text + "</u>"
	case "subscript":
		return "<sub>" + text + "</sub>"
	case "superscript":
		return "<sup>" + text + "</sup>"
	case "link":
		href := core.SanitizeSafeURL(strVal(attrs["href"]), true)
		if href == "" {
			return text
		}
		target := strVal(attrs["target"])
		extra := ""
		if target != "" {
			extra = ` target="` + html.EscapeString(target) + `" rel="noopener noreferrer"`
		}
		return `<a href="` + html.EscapeString(href) + `"` + extra + `>` + text + `</a>`
	case "highlight":
		color := strVal(attrs["color"])
		switch color {
		case "yellow", "red", "green", "blue":
		default:
			color = "yellow"
		}
		return `<mark class="highlight highlight--` + color + `">` + text + `</mark>`
	default:
		return text
	}
}

func nodeText(node map[string]any) string {
	if t, ok := node["text"].(string); ok {
		return t
	}
	var b strings.Builder
	for _, child := range sliceVal(node["content"]) {
		if m, ok := child.(map[string]any); ok {
			b.WriteString(nodeText(m))
		}
	}
	return b.String()
}

func renderMarkdownFallback(md string) string {
	gm := goldmark.New(goldmark.WithExtensions(extension.GFM))
	var buf bytes.Buffer
	if err := gm.Convert([]byte(md), &buf); err != nil {
		return "<p>" + html.EscapeString(md) + "</p>"
	}
	return buf.String()
}

// FilterUnsafeBlocks strips componentBlock nodes whose required capability the current user lacks,
// and sanitizes embed/oembed node attrs.html & attrs.url against the built-in allowlist.
func FilterUnsafeBlocks(bodyJSON string, capabilityForComponent func(compType string) string, userCan func(cap string) bool) (string, []string) {
	return FilterUnsafeBlocksWithHosts(bodyJSON, capabilityForComponent, userCan, nil)
}

// FilterUnsafeBlocksWithHosts strips disallowed componentBlock nodes and sanitizes embed/oembed
// nodes' attrs.html (allowing only allowlisted iframe hosts including extraEmbedHosts) so untrusted
// scripts/event handlers can never be persisted in Tiptap JSON.
func FilterUnsafeBlocksWithHosts(bodyJSON string, capabilityForComponent func(compType string) string, userCan func(cap string) bool, extraEmbedHosts []string) (string, []string) {
	if strings.TrimSpace(bodyJSON) == "" {
		return bodyJSON, nil
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(bodyJSON), &doc); err != nil {
		return bodyJSON, nil
	}
	embedRenderer := &TiptapRenderer{ExtraEmbedHosts: extraEmbedHosts}
	var removed []string
	seenRemoved := map[string]bool{}

	var walk func(nodes []any) []any
	walk = func(nodes []any) []any {
		out := make([]any, 0, len(nodes))
		for _, n := range nodes {
			m, ok := n.(map[string]any)
			if !ok {
				continue
			}
			nodeType := strVal(m["type"])
			if nodeType == "componentBlock" {
				compType := strVal(mapVal(m["attrs"])["component"])
				if compType != "" && capabilityForComponent != nil {
					if reqCap := capabilityForComponent(compType); reqCap != "" {
						if userCan == nil || !userCan(reqCap) {
							if !seenRemoved[compType] {
								seenRemoved[compType] = true
								removed = append(removed, compType)
							}
							continue
						}
					}
				}
			}
			if nodeType == "embed" || nodeType == "oembed" {
				if attrs, ok := m["attrs"].(map[string]any); ok {
					if rawHTML := strVal(attrs["html"]); rawHTML != "" {
						attrs["html"] = embedRenderer.sanitizeEmbedHTML(rawHTML)
					}
					if rawURL := strVal(attrs["url"]); rawURL != "" {
						attrs["url"] = core.SanitizeSafeURL(rawURL, false)
					}
				}
			}
			if children := sliceVal(m["content"]); len(children) > 0 {
				m["content"] = walk(children)
			}
			out = append(out, m)
		}
		return out
	}

	if content := sliceVal(doc["content"]); content != nil {
		doc["content"] = walk(content)
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return bodyJSON, removed
	}
	return string(encoded), removed
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func mapVal(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func sliceVal(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

func intVal(v any, def int) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	default:
		return def
	}
}
