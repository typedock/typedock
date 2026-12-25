package content

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	xhtml "golang.org/x/net/html"
)

var (
	wpCommentRe = regexp.MustCompile(`(?s)<!--\s*/?wp:[^>]*-->`)
	cssWidthRe  = regexp.MustCompile(`(?i)(?:^|;)\s*width\s*:\s*(\d+)\s*px`)
)

// MarkdownToTiptapJSON converts Markdown content into a clean Tiptap 3 JSON document.
func MarkdownToTiptapJSON(md string) string {
	md = strings.TrimSpace(md)
	if md == "" {
		return ""
	}
	return HTMLToTiptapJSON(renderMarkdownFallback(md))
}

// HTMLToTiptapJSON converts WordPress / HTML content into a clean Tiptap 3 JSON document.
// Supported features include headings, paragraphs, lists, blockquotes, code blocks (with language),
// tables (with colspan/rowspan), images (with align/width/caption), Gutenberg embeds,
// inline marks (bold/italic/strike/underline/code/subscript/superscript/highlight/link),
// and bridge component elements (<div data-td-component="..." data-td-params='{...}'>).
func HTMLToTiptapJSON(rawHTML string) string {
	cleaned := wpCommentRe.ReplaceAllString(rawHTML, "")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return `{"type":"doc","content":[{"type":"paragraph"}]}`
	}

	root, err := xhtml.Parse(strings.NewReader("<html><body>" + cleaned + "</body></html>"))
	if err != nil {
		doc := map[string]any{
			"type": "doc",
			"content": []any{
				map[string]any{
					"type":    "paragraph",
					"content": []any{map[string]any{"type": "text", "text": cleaned}},
				},
			},
		}
		b, mErr := json.Marshal(doc)
		if mErr != nil {
			return `{"type":"doc","content":[{"type":"paragraph"}]}`
		}
		return string(b)
	}

	body := findHTMLBodyNode(root)
	if body == nil {
		body = root
	}
	blocks := convertHTMLBlockChildren(body)
	if len(blocks) == 0 {
		blocks = []any{map[string]any{"type": "paragraph"}}
	}
	doc := map[string]any{"type": "doc", "content": blocks}
	b, mErr := json.Marshal(doc)
	if mErr != nil {
		return `{"type":"doc","content":[{"type":"paragraph"}]}`
	}
	return string(b)
}

// CollectTiptapImageURLs returns the distinct image src URLs referenced in a Tiptap JSON document,
// preserving first-seen order.
func CollectTiptapImageURLs(bodyJSON string) []string {
	var doc map[string]any
	if err := json.Unmarshal([]byte(bodyJSON), &doc); err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	var walk func(nodes []any)
	walk = func(nodes []any) {
		for _, n := range nodes {
			m, ok := n.(map[string]any)
			if !ok {
				continue
			}
			if strVal(m["type"]) == "image" {
				if src := strings.TrimSpace(strVal(mapVal(m["attrs"])["src"])); src != "" && !seen[src] {
					seen[src] = true
					out = append(out, src)
				}
			}
			if children := sliceVal(m["content"]); len(children) > 0 {
				walk(children)
			}
		}
	}
	walk(sliceVal(doc["content"]))
	return out
}

// RewriteTiptapImageURLs rewrites image node src attributes in a Tiptap JSON document using rewrite.
// Returning "" or the same URL from rewrite leaves the attribute unchanged.
func RewriteTiptapImageURLs(bodyJSON string, rewrite func(string) string) (string, int) {
	if rewrite == nil || strings.TrimSpace(bodyJSON) == "" {
		return bodyJSON, 0
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(bodyJSON), &doc); err != nil {
		return bodyJSON, 0
	}
	changed := 0
	var walk func(nodes []any)
	walk = func(nodes []any) {
		for _, n := range nodes {
			m, ok := n.(map[string]any)
			if !ok {
				continue
			}
			if strVal(m["type"]) == "image" {
				attrs := mapVal(m["attrs"])
				src := strings.TrimSpace(strVal(attrs["src"]))
				if src != "" {
					if next := strings.TrimSpace(rewrite(src)); next != "" && next != src {
						attrs["src"] = next
						m["attrs"] = attrs
						changed++
					}
				}
			}
			if children := sliceVal(m["content"]); len(children) > 0 {
				walk(children)
			}
		}
	}
	walk(sliceVal(doc["content"]))
	if changed == 0 {
		return bodyJSON, 0
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return bodyJSON, 0
	}
	return string(b), changed
}

func findHTMLBodyNode(n *xhtml.Node) *xhtml.Node {
	if n.Type == xhtml.ElementNode && n.Data == "body" {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findHTMLBodyNode(c); found != nil {
			return found
		}
	}
	return nil
}

func convertHTMLBlockChildren(parent *xhtml.Node) []any {
	var blocks []any
	var pendingInline []any

	flushInline := func() {
		if len(pendingInline) > 0 {
			blocks = append(blocks, map[string]any{"type": "paragraph", "content": pendingInline})
			pendingInline = nil
		}
	}

	for c := parent.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == xhtml.TextNode {
			txt := strings.TrimSpace(c.Data)
			if txt != "" {
				pendingInline = append(pendingInline, map[string]any{"type": "text", "text": txt})
			}
			continue
		}
		if c.Type != xhtml.ElementNode {
			continue
		}
		tag := strings.ToLower(c.Data)

		// Bridge syntax for plugins / AI pipelines: <div data-td-component="..." data-td-params='{...}'>
		if compType := strings.TrimSpace(htmlAttrVal(c, "data-td-component")); compType != "" {
			flushInline()
			params := map[string]any{}
			if rawParams := strings.TrimSpace(htmlAttrVal(c, "data-td-params")); rawParams != "" {
				if err := json.Unmarshal([]byte(rawParams), &params); err != nil {
					params = map[string]any{}
				}
			}
			blocks = append(blocks, map[string]any{
				"type": "componentBlock",
				"attrs": map[string]any{
					"component": compType,
					"params":    params,
				},
			})
			continue
		}

		switch tag {
		case "script", "style", "noscript":
			continue
		case "p", "figcaption":
			flushInline()
			if findFirstDescendantTag(c, "img") != nil || findFirstDescendantTag(c, "iframe") != nil {
				blocks = append(blocks, convertHTMLParagraphWithMedia(c)...)
			} else {
				inlines := convertHTMLInline(c, nil)
				if len(inlines) > 0 {
					blocks = append(blocks, map[string]any{"type": "paragraph", "content": inlines})
				}
			}
		case "h1", "h2", "h3", "h4", "h5", "h6":
			flushInline()
			lvl := int(tag[1] - '0')
			inlines := convertHTMLInline(c, nil)
			if len(inlines) > 0 {
				blocks = append(blocks, map[string]any{
					"type":    "heading",
					"attrs":   map[string]any{"level": lvl},
					"content": inlines,
				})
			}
		case "ul", "ol":
			flushInline()
			listType := "bulletList"
			if tag == "ol" {
				listType = "orderedList"
			}
			var items []any
			for li := c.FirstChild; li != nil; li = li.NextSibling {
				if li.Type == xhtml.ElementNode && strings.ToLower(li.Data) == "li" {
					inner := convertHTMLBlockChildren(li)
					if len(inner) == 0 {
						inner = []any{map[string]any{"type": "paragraph"}}
					}
					items = append(items, map[string]any{"type": "listItem", "content": inner})
				}
			}
			if len(items) > 0 {
				blocks = append(blocks, map[string]any{"type": listType, "content": items})
			}
		case "blockquote":
			flushInline()
			inner := convertHTMLBlockChildren(c)
			if len(inner) > 0 {
				blocks = append(blocks, map[string]any{"type": "blockquote", "content": inner})
			}
		case "pre":
			flushInline()
			codeText := extractHTMLRawText(c)
			node := map[string]any{
				"type":    "codeBlock",
				"content": []any{map[string]any{"type": "text", "text": strings.TrimRight(codeText, "\n")}},
			}
			if lang := extractCodeBlockLang(c); lang != "" {
				node["attrs"] = map[string]any{"language": lang}
			}
			blocks = append(blocks, node)
		case "table":
			flushInline()
			if tbl := convertHTMLTable(c); tbl != nil {
				blocks = append(blocks, tbl)
			}
		case "hr":
			flushInline()
			blocks = append(blocks, map[string]any{"type": "horizontalRule"})
		case "img":
			flushInline()
			if imgNode := buildTiptapImageNode(c, "", ""); imgNode != nil {
				blocks = append(blocks, imgNode)
			}
		case "iframe":
			flushInline()
			if emb := buildTiptapEmbedFromIframe(c); emb != nil {
				blocks = append(blocks, emb)
			}
		case "figure":
			flushInline()
			if handled := convertHTMLFigure(c); len(handled) > 0 {
				blocks = append(blocks, handled...)
			} else {
				blocks = append(blocks, convertHTMLBlockChildren(c)...)
			}
		case "div", "section", "article":
			flushInline()
			blocks = append(blocks, convertHTMLBlockChildren(c)...)
		case "a":
			if findFirstDescendantTag(c, "img") != nil {
				flushInline()
				blocks = append(blocks, convertHTMLBlockChildren(c)...)
			} else {
				pendingInline = append(pendingInline, convertHTMLInlineNode(c, nil)...)
			}
		default:
			pendingInline = append(pendingInline, convertHTMLInlineNode(c, nil)...)
		}
	}
	flushInline()
	return blocks
}

func convertHTMLParagraphWithMedia(parent *xhtml.Node) []any {
	var blocks []any
	var pendingInline []any

	flushInline := func() {
		trimmed := trimInlineEdges(pendingInline)
		if len(trimmed) > 0 {
			blocks = append(blocks, map[string]any{"type": "paragraph", "content": trimmed})
		}
		pendingInline = nil
	}

	var walk func(n *xhtml.Node, marks []map[string]any)
	walk = func(n *xhtml.Node, marks []map[string]any) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == xhtml.ElementNode {
				tag := strings.ToLower(c.Data)
				switch tag {
				case "img":
					flushInline()
					if imgNode := buildTiptapImageNode(c, "", ""); imgNode != nil {
						blocks = append(blocks, imgNode)
					}
					continue
				case "iframe":
					flushInline()
					if emb := buildTiptapEmbedFromIframe(c); emb != nil {
						blocks = append(blocks, emb)
					}
					continue
				}
				if findFirstDescendantTag(c, "img") != nil || findFirstDescendantTag(c, "iframe") != nil {
					walk(c, marks)
					continue
				}
			}
			pendingInline = append(pendingInline, convertHTMLInlineNode(c, marks)...)
		}
	}

	walk(parent, nil)
	flushInline()
	return blocks
}

// trimInlineEdges trims leading whitespace from the first inline text node and trailing
// whitespace from the last inline text node while preserving spaces between inline nodes.
func trimInlineEdges(inlines []any) []any {
	out := make([]any, 0, len(inlines))
	out = append(out, inlines...)
	for len(out) > 0 {
		m, ok := out[0].(map[string]any)
		if !ok || strVal(m["type"]) != "text" {
			break
		}
		trimmed := strings.TrimLeft(strVal(m["text"]), " \t\r\n")
		if trimmed == "" {
			out = out[1:]
			continue
		}
		m["text"] = trimmed
		break
	}
	for len(out) > 0 {
		last := len(out) - 1
		m, ok := out[last].(map[string]any)
		if !ok || strVal(m["type"]) != "text" {
			break
		}
		trimmed := strings.TrimRight(strVal(m["text"]), " \t\r\n")
		if trimmed == "" {
			out = out[:last]
			continue
		}
		m["text"] = trimmed
		break
	}
	return out
}

func convertHTMLFigure(fig *xhtml.Node) []any {
	classes := htmlClassList(fig)
	// Gutenberg embed figure: <figure class="wp-block-embed ...">
	if hasClass(classes, "wp-block-embed") {
		if emb := buildTiptapEmbedFromFigure(fig); emb != nil {
			return []any{emb}
		}
	}
	// Table figures fall through to default child conversion so table + figcaption paragraph work cleanly.
	if findFirstDescendantTag(fig, "table") != nil {
		return nil
	}
	// Image figure: preserve align + figcaption on the image node itself.
	imgs := collectDescendantTags(fig, "img")
	if len(imgs) == 1 {
		align := extractAlignFromClasses(classes)
		if align == "" {
			align = extractAlignFromClasses(htmlClassList(imgs[0]))
		}
		caption := ""
		if capNode := findFirstDescendantTag(fig, "figcaption"); capNode != nil {
			caption = strings.TrimSpace(extractHTMLRawText(capNode))
		}
		if imgNode := buildTiptapImageNode(imgs[0], align, caption); imgNode != nil {
			return []any{imgNode}
		}
	}
	return nil
}

func buildTiptapImageNode(img *xhtml.Node, align, caption string) map[string]any {
	src := strings.TrimSpace(htmlAttrVal(img, "src"))
	if src == "" {
		return nil
	}
	attrs := map[string]any{
		"src": src,
		"alt": htmlAttrVal(img, "alt"),
	}
	if align == "" {
		align = extractAlignFromClasses(htmlClassList(img))
	}
	if align == "left" || align == "center" || align == "right" {
		attrs["align"] = align
	}
	if w := extractImageWidth(img); w > 0 {
		attrs["width"] = w
	}
	if caption != "" {
		attrs["caption"] = caption
	}
	return map[string]any{
		"type":  "image",
		"attrs": attrs,
	}
}

func buildTiptapEmbedFromIframe(iframe *xhtml.Node) map[string]any {
	src := strings.TrimSpace(htmlAttrVal(iframe, "src"))
	if src == "" {
		return nil
	}
	return map[string]any{
		"type": "embed",
		"attrs": map[string]any{
			"url":  src,
			"html": `<iframe src="` + src + `"></iframe>`,
		},
	}
}

func buildTiptapEmbedFromFigure(fig *xhtml.Node) map[string]any {
	if iframe := findFirstDescendantTag(fig, "iframe"); iframe != nil {
		return buildTiptapEmbedFromIframe(iframe)
	}
	rawURL := ""
	if a := findFirstDescendantTag(fig, "a"); a != nil {
		rawURL = strings.TrimSpace(htmlAttrVal(a, "href"))
	}
	if rawURL == "" {
		txt := strings.TrimSpace(extractHTMLRawText(fig))
		for _, line := range strings.Split(txt, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "https://") || strings.HasPrefix(line, "http://") {
				rawURL = line
				break
			}
		}
	}
	if rawURL == "" {
		return nil
	}
	attrs := map[string]any{
		"url": rawURL,
	}
	if provider, embedHTML := ResolveKnownEmbed(rawURL); embedHTML != "" {
		attrs["html"] = embedHTML
		if provider != "" {
			attrs["provider"] = provider
		}
	}
	return map[string]any{
		"type":  "embed",
		"attrs": attrs,
	}
}

func extractImageWidth(img *xhtml.Node) int {
	if raw := strings.TrimSpace(htmlAttrVal(img, "width")); raw != "" {
		raw = strings.TrimSuffix(strings.ToLower(raw), "px")
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 {
			return n
		}
	}
	if style := htmlAttrVal(img, "style"); style != "" {
		if m := cssWidthRe.FindStringSubmatch(style); len(m) >= 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func extractCodeBlockLang(pre *xhtml.Node) string {
	for _, cls := range htmlClassList(pre) {
		if strings.HasPrefix(cls, "language-") {
			return strings.TrimPrefix(cls, "language-")
		}
	}
	if code := findFirstDescendantTag(pre, "code"); code != nil {
		for _, cls := range htmlClassList(code) {
			if strings.HasPrefix(cls, "language-") {
				return strings.TrimPrefix(cls, "language-")
			}
		}
	}
	return ""
}

func htmlClassList(n *xhtml.Node) []string {
	return strings.Fields(strings.ToLower(htmlAttrVal(n, "class")))
}

func hasClass(classes []string, target string) bool {
	for _, c := range classes {
		if c == target {
			return true
		}
	}
	return false
}

func extractAlignFromClasses(classes []string) string {
	for _, c := range classes {
		switch c {
		case "alignleft", "align-left":
			return "left"
		case "aligncenter", "align-center":
			return "center"
		case "alignright", "align-right":
			return "right"
		}
	}
	return ""
}

func findFirstDescendantTag(n *xhtml.Node, tag string) *xhtml.Node {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == xhtml.ElementNode && strings.EqualFold(c.Data, tag) {
			return c
		}
		if found := findFirstDescendantTag(c, tag); found != nil {
			return found
		}
	}
	return nil
}

func collectDescendantTags(n *xhtml.Node, tag string) []*xhtml.Node {
	var out []*xhtml.Node
	var walk func(*xhtml.Node)
	walk = func(cur *xhtml.Node) {
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == xhtml.ElementNode && strings.EqualFold(c.Data, tag) {
				out = append(out, c)
			}
			walk(c)
		}
	}
	walk(n)
	return out
}

func convertHTMLTable(tableNode *xhtml.Node) map[string]any {
	var rows []any
	var collectRows func(parent *xhtml.Node)
	collectRows = func(parent *xhtml.Node) {
		for c := parent.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != xhtml.ElementNode {
				continue
			}
			tag := strings.ToLower(c.Data)
			switch tag {
			case "thead", "tbody", "tfoot":
				collectRows(c)
			case "tr":
				if row := convertHTMLTableRow(c); row != nil {
					rows = append(rows, row)
				}
			}
		}
	}
	collectRows(tableNode)
	if len(rows) == 0 {
		return nil
	}
	return map[string]any{
		"type":    "table",
		"content": rows,
	}
}

func convertHTMLTableRow(tr *xhtml.Node) map[string]any {
	var cells []any
	for c := tr.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != xhtml.ElementNode {
			continue
		}
		tag := strings.ToLower(c.Data)
		if tag != "th" && tag != "td" {
			continue
		}
		cellType := "tableCell"
		if tag == "th" {
			cellType = "tableHeader"
		}
		inner := convertHTMLBlockChildren(c)
		if len(inner) == 0 {
			inner = []any{map[string]any{"type": "paragraph"}}
		}
		cell := map[string]any{
			"type":    cellType,
			"content": inner,
		}
		attrs := map[string]any{}
		if cs := parseHTMLSpanAttr(c, "colspan"); cs > 1 {
			attrs["colspan"] = cs
		}
		if rs := parseHTMLSpanAttr(c, "rowspan"); rs > 1 {
			attrs["rowspan"] = rs
		}
		if len(attrs) > 0 {
			cell["attrs"] = attrs
		}
		cells = append(cells, cell)
	}
	if len(cells) == 0 {
		return nil
	}
	return map[string]any{
		"type":    "tableRow",
		"content": cells,
	}
}

func parseHTMLSpanAttr(n *xhtml.Node, key string) int {
	raw := strings.TrimSpace(htmlAttrVal(n, key))
	if raw == "" {
		return 1
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 {
		return 1
	}
	return v
}

func convertHTMLInline(n *xhtml.Node, marks []map[string]any) []any {
	var out []any
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		out = append(out, convertHTMLInlineNode(c, marks)...)
	}
	return out
}

func convertHTMLInlineNode(c *xhtml.Node, marks []map[string]any) []any {
	switch c.Type {
	case xhtml.TextNode:
		if c.Data == "" {
			return nil
		}
		node := map[string]any{"type": "text", "text": c.Data}
		if len(marks) > 0 {
			cp := make([]map[string]any, len(marks))
			copy(cp, marks)
			node["marks"] = cp
		}
		return []any{node}
	case xhtml.ElementNode:
		tag := strings.ToLower(c.Data)
		switch tag {
		case "script", "style", "noscript":
			return nil
		case "br":
			return []any{map[string]any{"type": "hardBreak"}}
		case "strong", "b":
			return convertHTMLInline(c, appendHTMLMark(marks, map[string]any{"type": "bold"}))
		case "em", "i":
			return convertHTMLInline(c, appendHTMLMark(marks, map[string]any{"type": "italic"}))
		case "s", "del", "strike":
			return convertHTMLInline(c, appendHTMLMark(marks, map[string]any{"type": "strike"}))
		case "u":
			return convertHTMLInline(c, appendHTMLMark(marks, map[string]any{"type": "underline"}))
		case "code":
			return convertHTMLInline(c, appendHTMLMark(marks, map[string]any{"type": "code"}))
		case "sub":
			return convertHTMLInline(c, appendHTMLMark(marks, map[string]any{"type": "subscript"}))
		case "sup":
			return convertHTMLInline(c, appendHTMLMark(marks, map[string]any{"type": "superscript"}))
		case "mark":
			color := normalizeHighlightColor(htmlAttrVal(c, "data-color"))
			return convertHTMLInline(c, appendHTMLMark(marks, map[string]any{
				"type":  "highlight",
				"attrs": map[string]any{"color": color},
			}))
		case "a":
			href := strings.TrimSpace(htmlAttrVal(c, "href"))
			if href != "" {
				linkAttrs := map[string]any{"href": href}
				if target := strings.TrimSpace(htmlAttrVal(c, "target")); target == "_blank" {
					linkAttrs["target"] = target
				}
				return convertHTMLInline(c, appendHTMLMark(marks, map[string]any{
					"type":  "link",
					"attrs": linkAttrs,
				}))
			}
			return convertHTMLInline(c, marks)
		default:
			return convertHTMLInline(c, marks)
		}
	}
	return nil
}

func normalizeHighlightColor(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "red", "green", "blue", "yellow":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "yellow"
	}
}

func appendHTMLMark(marks []map[string]any, m map[string]any) []map[string]any {
	next := make([]map[string]any, len(marks)+1)
	copy(next, marks)
	next[len(marks)] = m
	return next
}

func htmlAttrVal(n *xhtml.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func extractHTMLRawText(n *xhtml.Node) string {
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(cur *xhtml.Node) {
		if cur.Type == xhtml.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}
