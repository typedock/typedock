package component

import (
	"html"
	"strings"

	"github.com/typedock/typedock/internal/content"
)

func registerPageComponents(reg *Registry, deps ProviderDeps) {
	// 12. child_pages
	reg.Register(&Definition{
		Type:        "child_pages",
		Label:       "Child Pages",
		Icon:        "📂",
		Description: "Lists published direct child pages as cards or a compact list.",
		Template:    "child-pages.html",
		Params: []ParamSpec{
			{Name: "title", Label: "Heading (optional)", Type: "text", Default: ""},
			{Name: "parent_slug", Label: "Parent Page Slug (optional)", Type: "text", Default: "", Hint: "Leave blank to list children of the current page. Use '/' for top-level pages."},
			{
				Name:    "layout",
				Label:   "Layout",
				Type:    "select",
				Default: "cards",
				Options: []ParamOption{
					{Value: "cards", Label: "Cards"},
					{Value: "list", Label: "List"},
				},
			},
			{
				Name:    "order",
				Label:   "Sort Order",
				Type:    "select",
				Default: "title",
				Options: []ParamOption{
					{Value: "sort_order", Label: "Sort Order"},
					{Value: "title", Label: "Title (A-Z)"},
					{Value: "created_asc", Label: "Oldest first"},
					{Value: "created_desc", Label: "Newest first"},
					{Value: "slug", Label: "Slug"},
				},
			},
			{Name: "show_excerpt", Label: "Show excerpt", Type: "boolean", Default: true},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			title := paramString(params, "title", "")
			layout := paramString(params, "layout", "cards")
			if layout != "list" {
				layout = "cards"
			}
			order := paramString(params, "order", "title")
			showExcerpt := paramBool(params, "show_excerpt", true)

			empty := map[string]any{
				"title":        title,
				"layout":       layout,
				"show_excerpt": showExcerpt,
				"pages":        []map[string]any{},
			}
			if deps.Posts == nil {
				return empty, nil
			}

			locale := ""
			if ctx != nil {
				locale = ctx.Locale
			}
			if locale == "" && deps.Site != nil {
				locale = deps.Site.Info().Language
			}
			parentSlug := strings.TrimSpace(paramString(params, "parent_slug", ""))
			var parentID string
			if parentSlug == "/" {
				parentID = ""
			} else if parentSlug != "" {
				parentPage, err := deps.Posts.GetBySlugInLocale(locale, strings.Trim(parentSlug, "/"), "page", true)
				if err != nil {
					return nil, err
				}
				if parentPage == nil {
					return empty, nil
				}
				parentID = parentPage.ID
			} else if ctx != nil && ctx.Post != nil && ctx.Post.PostType == "page" {
				parentID = ctx.Post.ID
			} else {
				return empty, nil
			}

			children, err := deps.Posts.ListChildPagesInLocale(locale, parentID, order)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"title":        title,
				"layout":       layout,
				"show_excerpt": showExcerpt,
				"pages":        wrapPostSummaries(children, ctx),
			}, nil
		},
		FallbackRender: func(_ *RenderContext, data map[string]any) (string, error) {
			pages, _ := data["pages"].([]map[string]any)
			if len(pages) == 0 {
				return "", nil
			}
			title, _ := data["title"].(string)
			layout, _ := data["layout"].(string)
			showExcerpt, _ := data["show_excerpt"].(bool)
			var b strings.Builder
			b.WriteString(`<section class="td-c-child-pages td-c-child-pages--` + html.EscapeString(layout) + `">`)
			if title != "" {
				b.WriteString(`<h2 class="td-c-child-pages-title">` + html.EscapeString(title) + `</h2>`)
			}
			b.WriteString(`<ul class="td-c-child-pages-list">`)
			for _, p := range pages {
				pTitle, _ := p["title"].(string)
				pURL, _ := p["url"].(string)
				pExcerpt, _ := p["excerpt"].(string)
				if pExcerpt == "" {
					if bt, ok := p["body_text"].(string); ok && bt != "" {
						pExcerpt = content.TruncatePlainText(bt, 120)
					}
				}
				b.WriteString(`<li class="td-c-child-pages-item"><a href="` + html.EscapeString(pURL) + `">` + html.EscapeString(pTitle) + `</a>`)
				if showExcerpt && pExcerpt != "" {
					b.WriteString(`<p>` + html.EscapeString(pExcerpt) + `</p>`)
				}
				b.WriteString(`</li>`)
			}
			b.WriteString(`</ul></section>`)
			return b.String(), nil
		},
	})

	// 13. page_tree
	reg.Register(&Definition{
		Type:        "page_tree",
		Label:       "Page Tree",
		Icon:        "🗂",
		Description: "Displays a nested navigation tree of pages for documentation and knowledge bases.",
		Template:    "page-tree.html",
		Params: []ParamSpec{
			{Name: "title", Label: "Heading (optional)", Type: "text", Default: ""},
			{Name: "root_slug", Label: "Root Page Slug (optional)", Type: "text", Default: "", Hint: "Leave blank to use the top-level ancestor of the current page. Use '/' for all top-level pages."},
			{
				Name:    "order",
				Label:   "Sort Order",
				Type:    "select",
				Default: "title",
				Options: []ParamOption{
					{Value: "sort_order", Label: "Sort Order"},
					{Value: "title", Label: "Title (A-Z)"},
					{Value: "created_asc", Label: "Oldest first"},
					{Value: "created_desc", Label: "Newest first"},
					{Value: "slug", Label: "Slug"},
				},
			},
			{Name: "max_depth", Label: "Max Depth", Type: "number", Default: 4},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			title := paramString(params, "title", "")
			order := paramString(params, "order", "title")
			maxDepth := paramInt(params, "max_depth", 4)
			if maxDepth < 1 || maxDepth > 10 {
				maxDepth = 4
			}

			empty := map[string]any{
				"title":     title,
				"root":      nil,
				"items":     []map[string]any{},
				"tree_html": "",
			}
			if deps.Posts == nil {
				return empty, nil
			}

			locale := ""
			if ctx != nil {
				locale = ctx.Locale
			}
			allPages, err := deps.Posts.ListPublishedPages(locale, order)
			if err != nil {
				return nil, err
			}
			if len(allPages) == 0 {
				return empty, nil
			}

			byID := make(map[string]*content.Post, len(allPages))
			bySlug := make(map[string]*content.Post, len(allPages))
			childrenByParent := make(map[string][]*content.Post)
			for _, p := range allPages {
				byID[p.ID] = p
				bySlug[p.Slug] = p
				childrenByParent[p.ParentID] = append(childrenByParent[p.ParentID], p)
			}

			currentID := ""
			inTrail := map[string]bool{}
			if ctx != nil && ctx.Post != nil && ctx.Post.PostType == "page" {
				currentID = ctx.Post.ID
				inTrail[currentID] = true
				for _, anc := range deps.Posts.PageAncestors(ctx.Post) {
					inTrail[anc.ID] = true
				}
			}

			rootSlug := strings.TrimSpace(paramString(params, "root_slug", ""))
			var rootPage *content.Post
			allTopLevel := false
			if rootSlug == "/" {
				allTopLevel = true
			} else if rootSlug != "" {
				rootPage = bySlug[strings.Trim(rootSlug, "/")]
				if rootPage == nil {
					return empty, nil
				}
			} else if ctx != nil && ctx.Post != nil && ctx.Post.PostType == "page" {
				ancestors := deps.Posts.PageAncestors(ctx.Post)
				for _, anc := range ancestors {
					if pub, ok := byID[anc.ID]; ok {
						rootPage = pub
						break
					}
				}
				if rootPage == nil {
					if pub, ok := byID[ctx.Post.ID]; ok {
						rootPage = pub
					} else {
						// Preview of unpublished page: still use ctx.Post as root anchor
						rootPage = ctx.Post
					}
				}
			} else {
				allTopLevel = true
			}

			var rootMap map[string]any
			var topChildren []*content.Post
			if allTopLevel {
				topChildren = childrenByParent[""]
			} else if rootPage != nil {
				rootMap = map[string]any{
					"id":       rootPage.ID,
					"title":    rootPage.Title,
					"slug":     rootPage.Slug,
					"url":      ctx.PostURL(rootPage),
					"active":   rootPage.ID == currentID,
					"in_trail": inTrail[rootPage.ID],
				}
				topChildren = childrenByParent[rootPage.ID]
			}

			var flatItems []map[string]any
			var htmlBuf strings.Builder
			visited := map[string]bool{}
			if rootPage != nil {
				visited[rootPage.ID] = true
			}

			var renderLevel func(nodes []*content.Post, depth int)
			renderLevel = func(nodes []*content.Post, depth int) {
				if len(nodes) == 0 || depth > maxDepth {
					return
				}
				htmlBuf.WriteString(`<ul class="td-page-tree-list td-page-tree-depth-`)
				htmlBuf.WriteString(itoaSimple(depth))
				htmlBuf.WriteString(`">`)
				for _, node := range nodes {
					if visited[node.ID] {
						continue
					}
					visited[node.ID] = true
					nodeURL := ctx.PostURL(node)
					active := node.ID == currentID
					trail := inTrail[node.ID]
					kids := childrenByParent[node.ID]
					hasKids := len(kids) > 0 && depth < maxDepth

					flatItems = append(flatItems, map[string]any{
						"id":           node.ID,
						"title":        node.Title,
						"slug":         node.Slug,
						"url":          nodeURL,
						"depth":        depth,
						"active":       active,
						"in_trail":     trail,
						"has_children": hasKids,
					})

					cls := "td-page-tree-item"
					if active {
						cls += " is-active"
					} else if trail {
						cls += " is-in-trail"
					}
					htmlBuf.WriteString(`<li class="` + cls + `">`)
					htmlBuf.WriteString(`<a href="` + html.EscapeString(nodeURL) + `"`)
					if active {
						htmlBuf.WriteString(` aria-current="page"`)
					}
					htmlBuf.WriteString(`>` + html.EscapeString(node.Title) + `</a>`)
					if hasKids {
						renderLevel(kids, depth+1)
					}
					htmlBuf.WriteString(`</li>`)
				}
				htmlBuf.WriteString(`</ul>`)
			}

			renderLevel(topChildren, 1)

			return map[string]any{
				"title":     title,
				"root":      rootMap,
				"items":     flatItems,
				"tree_html": htmlBuf.String(),
			}, nil
		},
		FallbackRender: func(_ *RenderContext, data map[string]any) (string, error) {
			rootMap, _ := data["root"].(map[string]any)
			treeHTML, _ := data["tree_html"].(string)
			title, _ := data["title"].(string)
			if rootMap == nil && treeHTML == "" {
				return "", nil
			}
			var b strings.Builder
			b.WriteString(`<nav class="td-c-page-tree" aria-label="` + html.EscapeString(defaultStr(title, "Documentation")) + `">`)
			if title != "" {
				b.WriteString(`<p class="td-c-page-tree-title">` + html.EscapeString(title) + `</p>`)
			}
			if rootMap != nil {
				rTitle, _ := rootMap["title"].(string)
				rURL, _ := rootMap["url"].(string)
				rActive, _ := rootMap["active"].(bool)
				b.WriteString(`<div class="td-page-tree-root`)
				if rActive {
					b.WriteString(` is-active`)
				}
				b.WriteString(`"><a href="` + html.EscapeString(rURL) + `"`)
				if rActive {
					b.WriteString(` aria-current="page"`)
				}
				b.WriteString(`>` + html.EscapeString(rTitle) + `</a></div>`)
			}
			b.WriteString(treeHTML)
			b.WriteString(`</nav>`)
			return b.String(), nil
		},
	})
}

func itoaSimple(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [12]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

func defaultStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
