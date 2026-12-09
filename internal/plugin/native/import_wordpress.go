package native

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	xhtml "golang.org/x/net/html"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/plugin"
)

// WordPressImportReport summarizes a WXR import run.
type WordPressImportReport struct {
	BatchID  string
	Imported int
	Skipped  int
	Errors   []string
}

// WordPressImportPlugin imports WordPress WXR XML exports into TypeDock posts/pages/taxonomies.
type WordPressImportPlugin struct {
	ctx *plugin.NativeContext
}

func NewWordPressImportPlugin() *WordPressImportPlugin { return &WordPressImportPlugin{} }

func (p *WordPressImportPlugin) Manifest() *plugin.Manifest {
	return &plugin.Manifest{
		Slug:        "import-wordpress",
		Name:        "WordPress WXR Importer",
		Version:     "1.0.0",
		Description: "Streaming WXR XML importer converting WordPress HTML into Tiptap 3 JSON with duplicate protection.",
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
	Title       string
	Slug        string
	PostID      string
	PostType    string
	Status      string
	PublishedAt string
	ContentHTML string
	Excerpt     string
	Categories  []string
	Tags        []string
}

// ImportWXR parses a WordPress WXR XML stream and inserts posts/pages/categories/tags.
func (p *WordPressImportPlugin) ImportWXR(r io.Reader, authorID string) (*WordPressImportReport, error) {
	if p.ctx == nil || p.ctx.DB == nil {
		return nil, fmt.Errorf("import-wordpress plugin not initialized")
	}
	report := &WordPressImportReport{BatchID: core.NewID()}
	dec := xml.NewDecoder(r)

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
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
		if item.PostType != "post" && item.PostType != "page" {
			continue
		}

		// Duplicate guard via (external_source, external_id)
		if item.PostID != "" {
			var existingID string
			err := p.ctx.DB.QueryRow(
				`SELECT id FROM posts WHERE external_source = 'wordpress' AND external_id = ? LIMIT 1`,
				item.PostID,
			).Scan(&existingID)
			if err == nil && existingID != "" {
				report.Skipped++
				continue
			}
		}

		status := mapWPStatus(item.Status)
		bodyJSON := HTMLToTiptapJSON(item.ContentHTML)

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

		post, err := p.ctx.Posts.Create(content.PostInput{
			PostType:    item.PostType,
			Title:       item.Title,
			Slug:        item.Slug,
			Body:        bodyJSON,
			Excerpt:     strings.TrimSpace(item.Excerpt),
			Status:      status,
			AuthorID:    authorID,
			PublishedAt: normalizeWPDate(item.PublishedAt),
			CategoryIDs: catIDs,
			TagIDs:      tagIDs,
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
			_, _ = p.ctx.DB.Exec(
				`UPDATE posts SET external_source = 'wordpress', external_id = ?, import_batch_id = ? WHERE id = ?`,
				item.PostID, report.BatchID, postID,
			)
		}
		report.Imported++
	}
	return report, nil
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
			var text string
			if err := dec.DecodeElement(&text, &t); err != nil {
				continue
			}
			text = strings.TrimSpace(text)
			switch {
			case local == "title" && space == "":
				item.Title = text
			case local == "post_id":
				item.PostID = text
			case local == "post_name":
				item.Slug = text
			case local == "post_type":
				item.PostType = text
			case local == "status":
				item.Status = text
			case local == "post_date_gmt":
				item.PublishedAt = text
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

var wpCommentRe = regexp.MustCompile(`(?s)<!--\s*/?wp:[^>]*-->`)

// HTMLToTiptapJSON converts WordPress / HTML content into a clean Tiptap 3 JSON document.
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
		b, _ := json.Marshal(doc)
		return string(b)
	}

	body := findBodyNode(root)
	if body == nil {
		body = root
	}
	blocks := convertBlockChildren(body)
	if len(blocks) == 0 {
		blocks = []any{map[string]any{"type": "paragraph"}}
	}
	doc := map[string]any{"type": "doc", "content": blocks}
	b, _ := json.Marshal(doc)
	return string(b)
}

func findBodyNode(n *xhtml.Node) *xhtml.Node {
	if n.Type == xhtml.ElementNode && n.Data == "body" {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findBodyNode(c); found != nil {
			return found
		}
	}
	return nil
}

func convertBlockChildren(parent *xhtml.Node) []any {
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
		switch tag {
		case "p", "figcaption":
			flushInline()
			inlines := convertInline(c, nil)
			if len(inlines) > 0 {
				blocks = append(blocks, map[string]any{"type": "paragraph", "content": inlines})
			}
		case "h1", "h2", "h3", "h4", "h5", "h6":
			flushInline()
			lvl := int(tag[1] - '0')
			inlines := convertInline(c, nil)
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
					inner := convertBlockChildren(li)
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
			inner := convertBlockChildren(c)
			if len(inner) > 0 {
				blocks = append(blocks, map[string]any{"type": "blockquote", "content": inner})
			}
		case "pre":
			flushInline()
			codeText := extractRawText(c)
			blocks = append(blocks, map[string]any{
				"type":    "codeBlock",
				"content": []any{map[string]any{"type": "text", "text": strings.TrimRight(codeText, "\n")}},
			})
		case "table":
			flushInline()
			if tbl := convertTable(c); tbl != nil {
				blocks = append(blocks, tbl)
			}
		case "hr":
			flushInline()
			blocks = append(blocks, map[string]any{"type": "horizontalRule"})
		case "img":
			flushInline()
			src := attrVal(c, "src")
			if src != "" {
				blocks = append(blocks, map[string]any{
					"type":  "image",
					"attrs": map[string]any{"src": src, "alt": attrVal(c, "alt")},
				})
			}
		case "div", "figure", "section", "article":
			flushInline()
			blocks = append(blocks, convertBlockChildren(c)...)
		default:
			pendingInline = append(pendingInline, convertInlineNode(c, nil)...)
		}
	}
	flushInline()
	return blocks
}

func convertTable(tableNode *xhtml.Node) map[string]any {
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
				if row := convertTableRow(c); row != nil {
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

func convertTableRow(tr *xhtml.Node) map[string]any {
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
		inner := convertBlockChildren(c)
		if len(inner) == 0 {
			inner = []any{map[string]any{"type": "paragraph"}}
		}
		cell := map[string]any{
			"type":    cellType,
			"content": inner,
		}
		attrs := map[string]any{}
		if cs := parseSpanAttr(c, "colspan"); cs > 1 {
			attrs["colspan"] = cs
		}
		if rs := parseSpanAttr(c, "rowspan"); rs > 1 {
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

func parseSpanAttr(n *xhtml.Node, key string) int {
	raw := strings.TrimSpace(attrVal(n, key))
	if raw == "" {
		return 1
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 {
		return 1
	}
	return v
}

func convertInline(n *xhtml.Node, marks []map[string]any) []any {
	var out []any
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		out = append(out, convertInlineNode(c, marks)...)
	}
	return out
}

func convertInlineNode(c *xhtml.Node, marks []map[string]any) []any {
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
		case "br":
			return []any{map[string]any{"type": "hardBreak"}}
		case "strong", "b":
			return convertInline(c, appendMark(marks, map[string]any{"type": "bold"}))
		case "em", "i":
			return convertInline(c, appendMark(marks, map[string]any{"type": "italic"}))
		case "s", "del", "strike":
			return convertInline(c, appendMark(marks, map[string]any{"type": "strike"}))
		case "u":
			return convertInline(c, appendMark(marks, map[string]any{"type": "underline"}))
		case "code":
			return convertInline(c, appendMark(marks, map[string]any{"type": "code"}))
		case "a":
			href := attrVal(c, "href")
			if href != "" {
				return convertInline(c, appendMark(marks, map[string]any{
					"type":  "link",
					"attrs": map[string]any{"href": href},
				}))
			}
			return convertInline(c, marks)
		default:
			return convertInline(c, marks)
		}
	}
	return nil
}

func appendMark(marks []map[string]any, m map[string]any) []map[string]any {
	next := make([]map[string]any, len(marks)+1)
	copy(next, marks)
	next[len(marks)] = m
	return next
}

func attrVal(n *xhtml.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func extractRawText(n *xhtml.Node) string {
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

func (p *WordPressImportPlugin) handleIndex(w http.ResponseWriter, r *http.Request) {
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

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>
body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}
h2{margin:0 0 12px;font-size:18px}p{font-size:13px;color:#475569;max-width:560px;line-height:1.6}
button{margin-top:14px;background:#0f172a;color:#fff;border:0;padding:9px 16px;border-radius:6px;cursor:pointer;font-size:13px}
.ok{background:#dcfce7;color:#166534;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.err{background:#fee2e2;color:#991b1b;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
</style></head><body><h2>WordPress WXR Importer</h2>%s
<p>Upload a WordPress export file (<code>.xml</code>). Posts, pages, categories, and tags will be imported and converted to Tiptap 3 JSON. Previously imported items are skipped automatically.</p>
<form method="post" action="%s/import" enctype="multipart/form-data">
<input type="hidden" name="_csrf_token" value="%s">
<div><input type="file" name="wxr_file" accept=".xml,text/xml,application/xml" required></div>
<button type="submit">Import WXR XML</button></form></body></html>`,
		banner, html.EscapeString(base), csrf)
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
	f, _, err := r.FormFile("wxr_file")
	if err != nil {
		redirectWithMsg(w, r, base, "err", "Select a WXR XML file")
		return
	}
	defer f.Close()

	authorID := ""
	if u := auth.CurrentUser(r.Context()); u != nil {
		authorID = u.ID
	}
	report, err := p.ImportWXR(f, authorID)
	if err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	summary := fmt.Sprintf("Imported %d items (%d skipped, %d errors)", report.Imported, report.Skipped, len(report.Errors))
	redirectWithMsg(w, r, base, "msg", summary)
}
