package state

import (
	"database/sql"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/content"
)

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }
func boolPtr(b bool) *bool    { return &b }

// Export serializes the current TypeDock database state into a round-trippable `typedock/v1` Document.
// Secrets and credentials are omitted or masked so exported files can be safely version-controlled.
func (e *Engine) Export() (*Document, error) {
	doc := &Document{
		APIVersion: APIVersion,
	}

	// 1. Site & SEO
	if e.Site != nil {
		info := e.Site.Info()
		hosts := content.ParseEmbedAllowedHosts(info.EmbedAllowedHosts)
		disallow := e.Site.GetString("seo.robots_disallow_all", "0") == "1"
		siteSpec := &SiteSpec{
			Name:              strPtr(info.Name),
			Description:       strPtr(info.Description),
			Language:          strPtr(info.Language),
			AdminLocale:       strPtr(info.AdminLocale),
			Timezone:          strPtr(info.Timezone),
			HomeMode:          strPtr(info.HomeMode),
			PostsArchiveSlug:  strPtr(info.PostsArchiveSlug),
			PostsArchiveLabel: strPtr(info.PostsArchiveLabel),
			PostPermalinkMode: strPtr(info.PostPermalinkMode),
			PostsPerPage:      intPtr(info.PostsPerPage),
			EmbedAllowedHosts: &hosts,
			SEO: &SEOSpec{
				DefaultRobots:     strPtr(e.Site.GetString("seo.default_robots", "index, follow")),
				RobotsDisallowAll: boolPtr(disallow),
				RobotsTxt:         strPtr(e.Site.GetString("seo.robots_txt", "")),
				TwitterHandle:     strPtr(e.Site.GetString("seo.twitter_handle", "")),
				DefaultOGImage:    strPtr(e.Site.GetString("seo.default_og_image", "")),
			},
		}
		if info.HomePageID != "" && e.Posts != nil {
			if p, err := e.Posts.GetByID(info.HomePageID); err == nil && p != nil {
				siteSpec.HomePageSlug = strPtr(p.Slug)
			}
		}
		doc.Site = siteSpec

		// 2. Theme
		themeSpec := &ThemeSpec{
			Slug: strPtr(info.ActiveTheme),
		}
		rawThemeSettings := e.Site.GetMap("theme.settings." + info.ActiveTheme)
		if len(rawThemeSettings) > 0 {
			settingsMap := map[string]map[string]any{}
			for gk, gv := range rawThemeSettings {
				if gm, ok := gv.(map[string]any); ok && len(gm) > 0 {
					cp := make(map[string]any, len(gm))
					for fk, fv := range gm {
						cp[fk] = fv
					}
					settingsMap[gk] = cp
				}
			}
			if len(settingsMap) > 0 {
				themeSpec.Settings = settingsMap
			}
		}
		doc.Theme = themeSpec
	}

	// 3. Plugins (discovered state + plugin.<slug>.* options with secret masking)
	if e.Plugins != nil {
		allOpts := map[string]any{}
		if e.Site != nil {
			allOpts = e.Site.All()
		}
		pluginSpecs := map[string]PluginSpec{}
		for _, m := range e.Plugins.Discover() {
			ps := PluginSpec{
				Enabled: boolPtr(e.Plugins.IsEnabled(m.Slug)),
			}
			prefix := "plugin." + m.Slug + "."
			settings := map[string]any{}
			for k, v := range allOpts {
				if strings.HasPrefix(k, prefix) {
					shortKey := strings.TrimPrefix(k, prefix)
					if IsSecretKey(shortKey) {
						settings[shortKey] = RedactedPlaceholder
					} else {
						settings[shortKey] = v
					}
				}
			}
			if len(settings) > 0 {
				ps.Settings = settings
			}
			pluginSpecs[m.Slug] = ps
		}
		if len(pluginSpecs) > 0 {
			doc.Plugins = pluginSpecs
		}
	}

	// 4. Taxonomies
	if e.Categories != nil && e.Tags != nil {
		cats, err := e.Categories.List()
		if err != nil {
			return nil, err
		}
		catSlugByID := map[string]string{}
		for _, c := range cats {
			catSlugByID[c.ID] = c.Slug
		}
		catSpecs := make([]CategorySpec, 0, len(cats))
		for _, c := range cats {
			catSpecs = append(catSpecs, CategorySpec{
				Name:        c.Name,
				Slug:        c.Slug,
				Description: c.Description,
				ParentSlug:  catSlugByID[c.ParentID],
				SortOrder:   c.SortOrder,
			})
		}
		catSpecs = sortCategoriesParentFirst(catSpecs)

		tags, err := e.Tags.List()
		if err != nil {
			return nil, err
		}
		tagSpecs := make([]TagSpec, 0, len(tags))
		for _, t := range tags {
			tagSpecs = append(tagSpecs, TagSpec{
				Name: t.Name,
				Slug: t.Slug,
			})
		}
		if len(catSpecs) > 0 || len(tagSpecs) > 0 {
			doc.Taxonomies = &TaxonomiesSpec{
				Categories: catSpecs,
				Tags:       tagSpecs,
			}
		}
	}

	// 5. Pages & Posts
	pageSlugByID := map[string]string{}
	if e.Posts != nil {
		extRefs, err := e.loadAllExternalRefs()
		if err != nil {
			return nil, err
		}

		pages, _, err := e.Posts.List(content.PostFilter{PostType: "page", Limit: 10000})
		if err != nil {
			return nil, err
		}
		for _, p := range pages {
			pageSlugByID[p.ID] = p.Slug
		}
		if len(pages) > 0 {
			items := make([]ContentItemSpec, 0, len(pages))
			for _, p := range pages {
				items = append(items, exportContentItem(p, extRefs[p.ID], pageSlugByID))
			}
			items = sortPagesParentFirst(items)
			doc.Pages = &ContentCollectionSpec{Items: items}
		}

		posts, _, err := e.Posts.List(content.PostFilter{PostType: "post", Limit: 10000})
		if err != nil {
			return nil, err
		}
		if len(posts) > 0 {
			items := make([]ContentItemSpec, 0, len(posts))
			for _, p := range posts {
				items = append(items, exportContentItem(p, extRefs[p.ID], nil))
			}
			doc.Posts = &ContentCollectionSpec{Items: items}
		}
	}

	// 6. Menus
	if e.Menus != nil {
		menus, err := e.Menus.List()
		if err != nil {
			return nil, err
		}
		if len(menus) > 0 {
			menuMap := map[string]MenuSpec{}
			for _, m := range menus {
				flat, err := e.Menus.ListFlatItems(m.ID)
				if err != nil {
					return nil, err
				}
				items := make([]MenuItemSpec, 0, len(flat))
				for _, it := range flat {
					mi := MenuItemSpec{
						Label:    it.Label,
						CSSClass: it.CSSClass,
						Icon:     it.Icon,
					}
					if it.TargetType == "page" && it.TargetID != "" {
						mi.Page = pageSlugByID[it.TargetID]
					} else {
						mi.URL = it.URL
					}
					items = append(items, mi)
				}
				menuMap[m.Location] = MenuSpec{
					Name:  m.Name,
					Items: items,
				}
			}
			doc.Menus = menuMap
		}
	}

	// 7. Slots
	if e.Slots != nil {
		allSlots, err := e.Slots.ListAll()
		if err != nil {
			return nil, err
		}
		if len(allSlots) > 0 {
			slotMap := map[string]SlotSpec{}
			for _, p := range allSlots {
				sp := slotMap[p.SlotName]
				item := SlotItemSpec{
					Component: p.ComponentType,
				}
				if len(p.Params) > 0 {
					item.Params = p.Params
				}
				if len(p.Conditions.PageTypes) > 0 || len(p.Conditions.ExcludePaths) > 0 || len(p.Conditions.IncludePaths) > 0 {
					cond := p.Conditions
					item.Conditions = &cond
				}
				sp.Items = append(sp.Items, item)
				slotMap[p.SlotName] = sp
			}
			doc.Slots = slotMap
		}
	}

	// 8. External Sources (credentials and revalidate_secret intentionally omitted)
	if e.External != nil {
		sources, err := e.External.List()
		if err != nil {
			return nil, err
		}
		if len(sources) > 0 {
			sort.Slice(sources, func(i, j int) bool { return sources[i].Slug < sources[j].Slug })
			items := make([]ExternalSourceSpec, 0, len(sources))
			for _, s := range sources {
				spec := ExternalSourceSpec{
					Slug:                   s.Slug,
					Name:                   s.Name,
					Description:            s.Description,
					Provider:               s.Provider,
					Status:                 s.Status,
					MountPath:              s.MountPath,
					IncludeInSitemap:       boolPtr(s.IncludeInSitemap),
					RefreshIntervalMinutes: intPtr(s.RefreshIntervalMinutes),
					CacheTTLSeconds:        intPtr(s.CacheTTLSeconds),
					DetailTemplate:         s.DetailTemplate,
				}
				if len(s.Config) > 0 {
					spec.Config = s.Config
				}
				if len(s.FieldMapping) > 0 {
					spec.FieldMapping = s.FieldMapping
				}
				items = append(items, spec)
			}
			doc.ExternalSources = &ExternalSourcesSpec{Items: items}
		}
	}

	return doc, nil
}

func (e *Engine) loadAllExternalRefs() (out map[string]string, err error) {
	out = map[string]string{}
	if e.DB == nil {
		return out, nil
	}
	rows, err := e.DB.Query(`SELECT id, external_id FROM posts WHERE external_id IS NOT NULL AND external_id != ''`)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		var id string
		var extID sql.NullString
		if err = rows.Scan(&id, &extID); err != nil {
			return nil, err
		}
		if extID.Valid && strings.TrimSpace(extID.String) != "" {
			out[id] = strings.TrimSpace(extID.String)
		}
	}
	return out, rows.Err()
}

func exportContentItem(p *content.Post, extID string, pageSlugByID map[string]string) ContentItemSpec {
	if extID == "" {
		extID = p.Slug
	}
	item := ContentItemSpec{
		ExternalID: extID,
		Slug:       p.Slug,
		Title:      p.Title,
		Status:     p.Status,
	}
	if p.Body != "" {
		item.Body = strPtr(p.Body)
	}
	if p.BodyMarkdown != "" {
		item.BodyMarkdown = strPtr(p.BodyMarkdown)
	}
	if p.Excerpt != "" {
		item.Excerpt = strPtr(p.Excerpt)
	}
	if p.PostType == "page" && p.ParentID != "" && pageSlugByID != nil {
		if ps := pageSlugByID[p.ParentID]; ps != "" {
			item.ParentSlug = strPtr(ps)
		}
	}
	if p.SortOrder != 0 {
		item.SortOrder = intPtr(p.SortOrder)
	}
	if p.Template != "" {
		item.Template = strPtr(p.Template)
	}
	if p.Layout != "" {
		item.Layout = strPtr(p.Layout)
	}
	if len(p.Categories) > 0 {
		cats := make([]string, 0, len(p.Categories))
		for _, c := range p.Categories {
			cats = append(cats, c.Slug)
		}
		item.Categories = cats
	}
	if len(p.Tags) > 0 {
		tags := make([]string, 0, len(p.Tags))
		for _, t := range p.Tags {
			tags = append(tags, t.Slug)
		}
		item.Tags = tags
	}
	if p.SEOTitle != "" {
		item.SEOTitle = strPtr(p.SEOTitle)
	}
	if p.MetaDescription != "" {
		item.MetaDescription = strPtr(p.MetaDescription)
	}
	if p.CanonicalURL != "" {
		item.CanonicalURL = strPtr(p.CanonicalURL)
	}
	if p.Robots != "" {
		item.Robots = strPtr(p.Robots)
	}
	return item
}
