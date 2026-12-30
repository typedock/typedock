package state

import (
	"database/sql"
	"errors"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/plugin"
)

const redactedKeysOption = "state.redacted_keys"

type externalRef struct {
	Source string
	ID     string
}

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }
func boolPtr(b bool) *bool    { return &b }

func (e *Engine) loadRedactedKeys() map[string]bool {
	out := map[string]bool{}
	if e == nil || e.Site == nil {
		return out
	}
	raw, ok := e.Site.Get(redactedKeysOption)
	if !ok || raw == nil {
		return out
	}
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out[s] = true
			}
		}
	case []string:
		for _, s := range v {
			if strings.TrimSpace(s) != "" {
				out[s] = true
			}
		}
	}
	return out
}

func (e *Engine) saveRedactedKeys(keys map[string]bool) error {
	if e == nil || e.Site == nil {
		return nil
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		if strings.TrimSpace(k) != "" {
			sorted = append(sorted, k)
		}
	}
	sort.Strings(sorted)
	return e.Site.Set(redactedKeysOption, sorted, "internal")
}

// Export serializes the default-language site state into a `typedock/v1` Document.
// Secrets and credentials are omitted or masked so exported files can be safely version-controlled.
func (e *Engine) Export() (*Document, error) {
	doc := &Document{
		APIVersion: APIVersion,
	}
	redactedKeys := e.loadRedactedKeys()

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

	// 3. Plugins (discovered JS plugins + legacy core module plugin.<slug>.* options with secret masking)
	if e.Plugins != nil || e.Site != nil {
		allOpts := map[string]any{}
		if e.Site != nil {
			allOpts = e.Site.All()
		}
		pluginSpecs := map[string]PluginSpec{}
		if e.Plugins != nil {
			for _, m := range e.Plugins.Discover() {
				ps := PluginSpec{
					Enabled: boolPtr(e.Plugins.IsEnabled(m.Slug)),
				}
				prefix := "plugin." + m.Slug + "."
				settings := collectExportedPluginSettings(allOpts, prefix, redactedKeys)
				if len(settings) > 0 {
					ps.Settings = settings
				}
				pluginSpecs[m.Slug] = ps
			}
		}
		for _, slug := range plugin.ReservedNativeSlugs() {
			if _, exists := pluginSpecs[slug]; exists {
				continue
			}
			prefix := "plugin." + slug + "."
			settings := collectExportedPluginSettings(allOpts, prefix, redactedKeys)
			if slug == "image-optimizer" || slug == "cloud-storage" {
				if rawEnabled, hasExplicit := settings["enabled"]; !hasExplicit || strings.TrimSpace(rawEnabledString(rawEnabled)) == "" {
					if isLegacyCoreSlugEnabled(allOpts, slug) {
						settings["enabled"] = "1"
					}
				}
			}
			if len(settings) > 0 {
				pluginSpecs[slug] = PluginSpec{Settings: settings}
			}
		}
		if len(pluginSpecs) > 0 {
			doc.Plugins = pluginSpecs
		}
	}

	// 4. Taxonomies
	catSlugByID := map[string]string{}
	if e.Categories != nil && e.Tags != nil {
		cats, err := e.Categories.ListInLocale(e.Site.Info().Language)
		if err != nil {
			return nil, err
		}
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

		tags, err := e.Tags.ListInLocale(e.Site.Info().Language)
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
	postSlugByID := map[string]string{}
	if e.Posts != nil {
		extRefs, err := e.loadAllExternalRefs()
		if err != nil {
			return nil, err
		}

		pages, err := e.Posts.ListAll(content.PostFilter{Locale: e.Site.Info().Language, PostType: "page"})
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

		posts, err := e.Posts.ListAll(content.PostFilter{Locale: e.Site.Info().Language, PostType: "post"})
		if err != nil {
			return nil, err
		}
		for _, p := range posts {
			postSlugByID[p.ID] = p.Slug
		}
		if len(posts) > 0 {
			items := make([]ContentItemSpec, 0, len(posts))
			for _, p := range posts {
				items = append(items, exportContentItem(p, extRefs[p.ID], nil))
			}
			doc.Posts = &ContentCollectionSpec{Items: items}
		}
	}

	// 6. Menus (preserving nested hierarchy and dynamic target types)
	if e.Menus != nil {
		menus, err := e.Menus.ListInLocale(e.Site.Info().Language)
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
				items := exportMenuTree(flat, pageSlugByID, postSlugByID, catSlugByID)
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

	// 8. External Sources (credentials and revalidate_secret intentionally omitted; sensitive config masked)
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
					Searchable:             boolPtr(s.Searchable),
					IncludeInSitemap:       boolPtr(s.IncludeInSitemap),
					RefreshIntervalMinutes: intPtr(s.RefreshIntervalMinutes),
					CacheTTLSeconds:        intPtr(s.CacheTTLSeconds),
					DetailTemplate:         s.DetailTemplate,
				}
				if len(s.Config) > 0 {
					cfgCopy := make(map[string]string, len(s.Config))
					for ck, cv := range s.Config {
						redactKey := externalConfigRedactKey(s.Slug, ck)
						if IsSecretKey(ck) || redactedKeys[redactKey] {
							cfgCopy[ck] = RedactedPlaceholder
						} else {
							cfgCopy[ck] = cv
						}
					}
					spec.Config = cfgCopy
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

func rawEnabledString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return "set"
}

func isLegacyCoreSlugEnabled(allOpts map[string]any, slug string) bool {
	raw, ok := allOpts["plugins.enabled"]
	if !ok || raw == nil {
		return false
	}
	switch list := raw.(type) {
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok && s == slug {
				return true
			}
		}
	case []string:
		for _, s := range list {
			if s == slug {
				return true
			}
		}
	}
	return false
}

func collectExportedPluginSettings(allOpts map[string]any, prefix string, redactedKeys map[string]bool) map[string]any {
	settings := map[string]any{}
	for k, v := range allOpts {
		if strings.HasPrefix(k, prefix) {
			shortKey := strings.TrimPrefix(k, prefix)
			if IsSecretKey(shortKey) || redactedKeys[k] {
				settings[shortKey] = RedactedPlaceholder
			} else {
				settings[shortKey] = v
			}
		}
	}
	return settings
}

func externalConfigRedactKey(slug, key string) string {
	return "external_source." + slug + ".config." + key
}

func (e *Engine) loadAllExternalRefs() (out map[string]externalRef, err error) {
	out = map[string]externalRef{}
	if e.DB == nil {
		return out, nil
	}
	rows, err := e.DB.Query(`SELECT id, external_source, external_id FROM posts WHERE external_id IS NOT NULL AND external_id != ''`)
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
		var extSrc, extID sql.NullString
		if err = rows.Scan(&id, &extSrc, &extID); err != nil {
			return nil, err
		}
		if extID.Valid && strings.TrimSpace(extID.String) != "" {
			out[id] = externalRef{
				Source: strings.TrimSpace(extSrc.String),
				ID:     strings.TrimSpace(extID.String),
			}
		}
	}
	return out, rows.Err()
}

func exportMenuTree(flat []*content.MenuItem, pageSlugByID, postSlugByID, catSlugByID map[string]string) []MenuItemSpec {
	return normMenuItemsToSpec(buildNormMenuTree(flat, pageSlugByID, postSlugByID, catSlugByID))
}

func normMenuItemsToSpec(items []normMenuItem) []MenuItemSpec {
	if len(items) == 0 {
		return nil
	}
	out := make([]MenuItemSpec, 0, len(items))
	for _, it := range items {
		out = append(out, MenuItemSpec{
			Label:    it.Label,
			Page:     it.Page,
			Post:     it.Post,
			Category: it.Category,
			URL:      it.URL,
			CSSClass: it.CSSClass,
			Icon:     it.Icon,
			Children: normMenuItemsToSpec(it.Children),
		})
	}
	return out
}

func exportContentItem(p *content.Post, ref externalRef, pageSlugByID map[string]string) ContentItemSpec {
	extID := ref.ID
	if extID == "" {
		extID = p.Slug
	}
	item := ContentItemSpec{
		ExternalID: extID,
		Slug:       p.Slug,
		Title:      p.Title,
		Status:     p.Status,
	}
	if ref.Source != "" && ref.Source != ExternalSourceName {
		item.ExternalSource = ref.Source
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
	if p.PublishedAt != "" {
		item.PublishedAt = strPtr(p.PublishedAt)
	}
	if p.ScheduledAt != "" {
		item.ScheduledAt = strPtr(p.ScheduledAt)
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

// ExportOmitsLocales reports whether export excludes language configuration or translated resources.
func (e *Engine) ExportOmitsLocales() (bool, error) {
	if e.Site == nil {
		return false, nil
	}
	locales, err := e.Site.PublicLocales()
	if err != nil || len(locales) > 1 {
		return len(locales) > 1, err
	}
	if e.DB == nil {
		return false, nil
	}
	locale := e.Site.Info().Language
	for _, table := range []string{"posts", "categories", "tags", "menus"} {
		var found int
		err := e.DB.QueryRow(`SELECT 1 FROM `+table+` WHERE locale <> ? LIMIT 1`, locale).Scan(&found)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	return false, nil
}
