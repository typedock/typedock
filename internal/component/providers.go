package component

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
)

// ProviderDeps bundles services required by the core TypeDock component providers.
type ProviderDeps struct {
	Posts            *content.PostService
	Categories       *content.CategoryService
	Tags             *content.TagService
	Menus            *content.MenuService
	Users            *auth.Service
	Site             *content.SiteService
	RenderReaderGate func(r *http.Request, post *content.Post, params map[string]any) string
}

// RegisterCoreComponents registers all core TypeDock providers plus custom_html, link_list, child_pages, and page_tree.
func RegisterCoreComponents(reg *Registry, deps ProviderDeps) {
	reg.Register(&Definition{
		Type:        "language_switcher",
		Label:       "Language Switcher",
		Description: "Links to alternate public site languages.",
		Placeable:   []string{"slot"},
		Template:    "language-switcher.html",
	})
	// 1. latest_posts
	reg.Register(&Definition{
		Type:        "latest_posts",
		Label:       "Latest Posts",
		Icon:        "📰",
		Description: "Displays the most recently published posts.",
		Template:    "latest-posts.html",
		Params: []ParamSpec{
			{Name: "title", Label: "Heading", Type: "text", Default: "Latest Posts"},
			{Name: "count", Label: "Number of posts", Type: "number", Default: 5},
			{Name: "category", Label: "Category slug (optional)", Type: "text", Default: "", Hint: "Filter by category slug (e.g. guide) for category hub pages."},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			limit := paramInt(params, "count", paramInt(params, "limit", 5))
			if limit <= 0 || limit > 50 {
				limit = 5
			}
			filter := content.PostFilter{
				Locale:   ctx.Locale,
				PostType: "post",
				Status:   "published",
				Limit:    limit,
			}
			if catSlug := strings.TrimSpace(paramString(params, "category", "")); catSlug != "" && deps.Categories != nil {
				if cat, cerr := deps.Categories.GetBySlugInLocale(ctx.Locale, catSlug); cerr == nil && cat != nil {
					filter.CategoryID = cat.ID
				} else {
					return map[string]any{
						"title": paramString(params, "title", "Latest Posts"),
						"posts": []map[string]any{},
					}, nil
				}
			}
			posts, _, err := deps.Posts.List(filter)
			if err != nil {
				return nil, err
			}
			title := paramString(params, "title", "Latest Posts")
			return map[string]any{
				"title": title,
				"posts": wrapPostSummaries(posts, ctx),
			}, nil
		},
	})

	// 2. related_posts
	reg.Register(&Definition{
		Type:        "related_posts",
		Label:       "Related Posts",
		Icon:        "🔗",
		Description: "Displays posts sharing categories or tags with the current post.",
		Template:    "related-posts.html",
		Params: []ParamSpec{
			{Name: "title", Label: "Heading", Type: "text", Default: "Related Posts"},
			{Name: "count", Label: "Number of posts", Type: "number", Default: 6},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			if ctx.Post == nil {
				return map[string]any{"title": paramString(params, "title", "Related Posts"), "posts": []map[string]any{}}, nil
			}
			limit := paramInt(params, "count", paramInt(params, "limit", 6))
			if limit <= 0 || limit > 20 {
				limit = 6
			}
			posts, err := deps.Posts.RelatedPosts(ctx.Post.ID, limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"title": paramString(params, "title", "Related Posts"),
				"posts": wrapPostSummaries(posts, ctx),
			}, nil
		},
	})

	// 3. category_list
	reg.Register(&Definition{
		Type:        "category_list",
		Label:       "Category List",
		Icon:        "🗂",
		Description: "Lists categories with optional post counts.",
		Template:    "category-list.html",
		Params: []ParamSpec{
			{Name: "title", Label: "Heading", Type: "text", Default: "Categories"},
			{Name: "show_count", Label: "Show post counts", Type: "boolean", Default: true},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			cats, err := deps.Categories.ListInLocale(ctx.Locale)
			if err != nil {
				return nil, err
			}
			items := make([]map[string]any, 0, len(cats))
			for _, c := range cats {
				items = append(items, map[string]any{
					"id":         c.ID,
					"name":       c.Name,
					"slug":       c.Slug,
					"post_count": c.PostCount,
					"url":        ctx.CategoryURL(c.Slug),
				})
			}
			return map[string]any{
				"title":      paramString(params, "title", "Categories"),
				"show_count": paramBool(params, "show_count", true),
				"categories": items,
			}, nil
		},
	})

	// 4. tag_cloud
	reg.Register(&Definition{
		Type:        "tag_cloud",
		Label:       "Tag Cloud",
		Icon:        "🏷",
		Description: "Displays tags linked to their archive pages.",
		Template:    "tag-cloud.html",
		Params: []ParamSpec{
			{Name: "title", Label: "Heading", Type: "text", Default: "Tags"},
			{Name: "limit", Label: "Max tags", Type: "number", Default: 20},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			tags, err := deps.Tags.ListInLocale(ctx.Locale)
			if err != nil {
				return nil, err
			}
			limit := paramInt(params, "limit", 20)
			if limit > 0 && len(tags) > limit {
				tags = tags[:limit]
			}
			items := make([]map[string]any, 0, len(tags))
			for _, t := range tags {
				items = append(items, map[string]any{
					"id":         t.ID,
					"name":       t.Name,
					"slug":       t.Slug,
					"post_count": t.PostCount,
					"url":        ctx.URL("/tag/" + content.EncodeSlugPath(t.Slug)),
				})
			}
			return map[string]any{
				"title": paramString(params, "title", "Tags"),
				"tags":  items,
			}, nil
		},
	})

	// 5. archive_list
	reg.Register(&Definition{
		Type:        "archive_list",
		Label:       "Archive List",
		Icon:        "📅",
		Description: "Monthly archive links for published posts.",
		Template:    "archive-list.html",
		Params: []ParamSpec{
			{Name: "title", Label: "Heading", Type: "text", Default: "Archives"},
			{Name: "limit", Label: "Months to show", Type: "number", Default: 12},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			limit := paramInt(params, "limit", 12)
			months, err := deps.Posts.ArchiveMonthsInLocale(ctx.Locale, limit)
			if err != nil {
				return nil, err
			}
			postsSlug := ctx.PostsArchiveSlug
			if postsSlug == "" {
				postsSlug = "posts"
			}
			items := make([]map[string]any, 0, len(months))
			for _, m := range months {
				items = append(items, map[string]any{
					"year_month": m.YearMonth,
					"year":       m.Year,
					"month":      m.Month,
					"count":      m.Count,
					"url":        ctx.URL("/" + postsSlug + "?month=" + m.YearMonth),
				})
			}
			return map[string]any{
				"title":    paramString(params, "title", "Archives"),
				"archives": items,
			}, nil
		},
	})

	// 6. author_profile
	reg.Register(&Definition{
		Type:        "author_profile",
		Label:       "Author Profile",
		Icon:        "👤",
		Description: "Displays the post author's bio and profile link.",
		Template:    "author-profile.html",
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			author := ctx.Author
			if author == nil && ctx.Post != nil && ctx.Post.AuthorID != "" && deps.Users != nil {
				if u, err := deps.Users.GetUserByID(ctx.Post.AuthorID); err == nil {
					author = u
				}
			}
			if author == nil {
				return map[string]any{"author": nil}, nil
			}
			authorURL := ""
			if author.Slug != "" {
				authorURL = ctx.URL("/author/" + content.EncodeSlugPath(author.Slug))
			}
			avatarURL := author.AvatarPath
			if avatarURL != "" && strings.HasPrefix(avatarURL, "/") {
				avatarURL = ctx.URL(avatarURL)
			}
			return map[string]any{
				"author": map[string]any{
					"id":          author.ID,
					"name":        author.EffectiveName(),
					"slug":        author.Slug,
					"bio":         author.Bio,
					"website_url": core.SanitizeSafeURL(author.WebsiteURL, false),
					"avatar_url":  avatarURL,
					"url":         authorURL,
				},
			}, nil
		},
	})

	// 7. menu
	reg.Register(&Definition{
		Type:        "menu",
		Label:       "Menu",
		Icon:        "☰",
		Description: "Renders a configured navigation menu.",
		Template:    "menu.html",
		Params: []ParamSpec{
			{
				Name:    "location",
				Label:   "Menu Location",
				Type:    "select",
				Default: "header",
				Options: []ParamOption{
					{Value: "header", Label: "Header"},
					{Value: "footer", Label: "Footer"},
					{Value: "sidebar", Label: "Sidebar"},
				},
			},
			{Name: "title", Label: "Heading (optional)", Type: "text", Default: ""},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			loc := paramString(params, "location", "header")
			m, err := deps.Menus.GetByLocationInLocale(ctx.Locale, loc)
			if err != nil {
				return nil, err
			}
			var items []*content.MenuItem
			title := paramString(params, "title", "")
			if m != nil {
				items = m.Items
				if title == "" {
					title = m.Name
				}
			}
			return map[string]any{
				"title": title,
				"items": wrapMenuItems(items, ctx),
			}, nil
		},
	})

	// 8. search_form
	reg.Register(&Definition{
		Type:        "search_form",
		Label:       "Search Form",
		Icon:        "🔍",
		Description: "Site search input form.",
		Template:    "search-form.html",
		Params: []ParamSpec{
			{Name: "placeholder", Label: "Placeholder", Type: "text", Default: "Search..."},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			return map[string]any{
				"action":      ctx.URL("/search"),
				"placeholder": paramString(params, "placeholder", "Search..."),
				"query":       ctx.Query,
			}, nil
		},
	})

	// 9. toc
	reg.Register(&Definition{
		Type:        "toc",
		Label:       "Table of Contents",
		Icon:        "📑",
		Description: "Automatically generated heading outline for the current post.",
		Template:    "toc.html",
		Params: []ParamSpec{
			{Name: "title", Label: "Heading", Type: "text", Default: "Table of Contents"},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			var headings []map[string]any
			if ctx.Post != nil {
				for _, h := range content.ExtractHeadingsWithOptions(ctx.Post.Body, ctx.AllowGated) {
					headings = append(headings, map[string]any{
						"level": h.Level,
						"id":    h.ID,
						"text":  h.Text,
					})
				}
			}
			return map[string]any{
				"title":    paramString(params, "title", "Table of Contents"),
				"headings": headings,
			}, nil
		},
	})

	// 10. link_list (used in kinari footer defaults and custom slots)
	reg.Register(&Definition{
		Type:        "link_list",
		Label:       "Link List",
		Icon:        "📎",
		Description: "Static list of labeled links.",
		Placeable:   []string{"slot"},
		Template:    "link-list.html",
		Params: []ParamSpec{
			{Name: "title", Label: "Heading (optional)", Type: "text", Default: ""},
			{
				Name:    "layout",
				Label:   "Layout",
				Type:    "select",
				Default: "vertical",
				Options: []ParamOption{
					{Value: "vertical", Label: "Vertical"},
					{Value: "horizontal", Label: "Horizontal"},
				},
			},
			{Name: "links", Label: "Links array ([{\"label\",\"url\"}])", Type: "json", Hint: "JSON array of {label, url} objects."},
		},
		DefaultParams: map[string]any{
			"title":  "",
			"layout": "vertical",
			"links": []map[string]any{
				{"label": "About", "url": "/about"},
				{"label": "Contact", "url": "/contact"},
			},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			var links []map[string]any
			if raw, ok := params["links"].([]any); ok {
				for _, item := range raw {
					if m, ok := item.(map[string]any); ok {
						u, _ := m["url"].(string)
						lbl, _ := m["label"].(string)
						safeU := core.SanitizeSafeURL(u, true)
						if lbl != "" && safeU != "" {
							links = append(links, map[string]any{
								"label": lbl,
								"url":   ctx.URL(safeU),
							})
						}
					}
				}
			}
			return map[string]any{
				"title":  paramString(params, "title", ""),
				"layout": paramString(params, "layout", "vertical"),
				"links":  links,
			}, nil
		},
	})

	// 11. custom_html (gated by content:unfiltered_html capability)
	reg.Register(&Definition{
		Type:               "custom_html",
		Label:              "Custom HTML",
		Icon:               "</>",
		Description:        "Renders raw HTML (Admin/Editor only).",
		Template:           "custom-html.html",
		RequiresCapability: "content:unfiltered_html",
		Params: []ParamSpec{
			{Name: "html", Label: "HTML Markup", Type: "textarea", Default: "", Hint: "Raw HTML snippet (Admin/Editor only)."},
		},
		Provider: func(ctx *RenderContext, params map[string]any) (map[string]any, error) {
			return map[string]any{
				"html": paramString(params, "html", ""),
			}, nil
		},
	})

	// 12 & 13. child_pages & page_tree (Knowledge Base / documentation components)
	registerPageComponents(reg, deps)

	// 14. reader_gate: paywall / passcode / member access boundary
	reg.Register(&Definition{
		Type:        content.ReaderGateComponentType,
		Label:       "Reader Gate",
		Icon:        "🔒",
		Description: "Restrict content after this block by passcode, form signup, or external scope. Place at line 1 to lock the entire post.",
		Placeable:   []string{"block"},
		Params: []ParamSpec{
			{Name: "scopes", Label: "Allowed Scopes", Type: "multiselect", Default: []string{}, Hint: "Select one or more Reader Scopes (OR condition). Manage scopes under Reader Scopes."},
			{Name: "scope_patterns", Label: "Additional Scope Patterns (optional)", Type: "text", Default: "", Hint: "Comma-separated scope IDs or wildcards (e.g. plan:*, lead:whitepapers)."},
			{Name: "passcode", Label: "Per-Post Passcode (optional)", Type: "password", Default: "", Hint: "Set a passcode for this post only (hashed on save). Leave blank to keep existing passcode."},
			{Name: "clear_passcode", Label: "Remove Existing Per-Post Passcode", Type: "boolean", Default: false},
			{Name: "heading", Label: "Custom Gate Heading (optional)", Type: "text", Default: "", Hint: "Auto-generated from selected conditions when left blank."},
			{Name: "description", Label: "Custom Gate Description (optional)", Type: "textarea", Default: ""},
		},
		RenderDirect: func(ctx *RenderContext, params map[string]any) (string, error) {
			if ctx != nil && ctx.AllowGated {
				return "", nil
			}
			if deps.RenderReaderGate != nil {
				var req *http.Request
				var post *content.Post
				if ctx != nil {
					req = ctx.Request
					post = ctx.Post
				}
				return deps.RenderReaderGate(req, post, params), nil
			}
			return `<section class="td-reader-gate"><p>This content is restricted.</p></section>`, nil
		},
	})
}

func wrapPostSummaries(posts []*content.Post, ctx *RenderContext) []map[string]any {

	out := make([]map[string]any, 0, len(posts))
	for _, p := range posts {
		pubDate := p.PublishedAt
		if pubDate == "" {
			pubDate = p.CreatedAt
		}
		shortDate := pubDate
		if len(shortDate) >= 10 {
			shortDate = shortDate[:10]
		}
		thumb := p.OGImageURL
		if thumb != "" && strings.HasPrefix(thumb, "/") && ctx != nil && ctx.BasePath != "" {
			thumb = ctx.URL(thumb)
		}
		out = append(out, map[string]any{
			"id":           p.ID,
			"title":        p.Title,
			"slug":         p.Slug,
			"excerpt":      p.Excerpt,
			"body_text":    content.PlainTextFromPost(p.Body, p.BodyMarkdown),
			"published_at": pubDate,
			"date":         shortDate,
			"author_name":  p.AuthorName,
			"thumbnail":    thumb,
			"url":          ctx.PostURL(p),
		})
	}
	return out
}

func wrapMenuItems(items []*content.MenuItem, ctx *RenderContext) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"id":        it.ID,
			"label":     it.Label,
			"url":       ctx.URL(it.URL),
			"css_class": it.CSSClass,
			"icon":      it.Icon,
			"children":  wrapMenuItems(it.Children, ctx),
		})
	}
	return out
}

func paramString(m map[string]any, key, def string) string {
	if v, ok := m[key]; ok && v != nil {
		if s, ok := v.(string); ok {
			if s != "" {
				return s
			}
			return def
		}
		return fmt.Sprint(v)
	}
	return def
}

func paramInt(m map[string]any, key string, def int) int {
	if v, ok := m[key]; ok && v != nil {
		switch x := v.(type) {
		case float64:
			return int(x)
		case int:
			return x
		case int64:
			return int(x)
		}
	}
	return def
}

func paramBool(m map[string]any, key string, def bool) bool {
	if v, ok := m[key]; ok && v != nil {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return def
}
