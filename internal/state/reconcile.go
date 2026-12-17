package state

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/theme"
)

// Engine reconciles and exports TypeDock declarative site state documents.
type Engine struct {
	DB            *db.DB
	Config        *core.Config
	Site          *content.SiteService
	Posts         *content.PostService
	Categories    *content.CategoryService
	Tags          *content.TagService
	Menus         *content.MenuService
	Slots         *component.SlotService
	ThemeLoader   *theme.Loader
	ThemeSettings *theme.SettingsService
	Plugins       *plugin.Manager
	External      *external.Service
	LookupEnv     func(string) (string, bool)
	OnAudit       func(rec ChangeRecord)
}

func (e *Engine) lookupEnv() func(string) (string, bool) {
	if e != nil && e.LookupEnv != nil {
		return e.LookupEnv
	}
	return os.LookupEnv
}

func (e *Engine) recordAudit(dryRun bool, rec ChangeRecord) {
	if dryRun || e == nil || e.OnAudit == nil {
		return
	}
	if rec.Action == ActionCreate || rec.Action == ActionUpdate || rec.Action == ActionDelete {
		e.OnAudit(rec)
	}
}

// Plan computes the changes required to reach doc without mutating the database.
func (e *Engine) Plan(doc *Document, baseDir string) (*Result, error) {
	return e.Apply(doc, baseDir, true)
}

// Apply reconciles doc against the current database state. When dryRun is true, no writes occur.
// Partial failures are captured in Result.Changes so retries remain idempotent and converge.
func (e *Engine) Apply(doc *Document, baseDir string, dryRun bool) (*Result, error) {
	if doc == nil {
		return nil, errors.New("state document is nil")
	}
	if doc.APIVersion != APIVersion {
		return nil, fmt.Errorf("unsupported apiVersion %q (expected %q)", doc.APIVersion, APIVersion)
	}
	res := &Result{
		APIVersion: APIVersion,
		DryRun:     dryRun,
		Changes:    []ChangeRecord{},
	}

	// Track planned slug -> ID maps so dry-run validates cross-resource references
	// (e.g., pages -> home_page_slug, pages -> menus, taxonomies -> posts) even on an empty DB.
	plannedCats := map[string]string{}
	plannedTags := map[string]string{}
	plannedPages := map[string]string{}

	if doc.Site != nil {
		e.reconcileSite(doc.Site, dryRun, res)
	}
	if doc.Theme != nil {
		e.reconcileTheme(doc.Theme, dryRun, res)
	}
	if len(doc.Plugins) > 0 {
		e.reconcilePlugins(doc.Plugins, dryRun, res)
	}
	if doc.Taxonomies != nil {
		e.reconcileTaxonomies(doc.Taxonomies, dryRun, plannedCats, plannedTags, res)
	}
	if doc.Pages != nil {
		e.reconcileContent("page", doc.Pages, baseDir, dryRun, plannedCats, plannedTags, plannedPages, res)
	}
	if doc.Site != nil && doc.Site.HomePageSlug != nil {
		e.reconcileSiteHomePage(*doc.Site.HomePageSlug, dryRun, plannedPages, res)
	}
	if doc.Posts != nil {
		e.reconcileContent("post", doc.Posts, baseDir, dryRun, plannedCats, plannedTags, plannedPages, res)
	}
	if len(doc.Menus) > 0 {
		e.reconcileMenus(doc.Menus, dryRun, plannedPages, res)
	}
	if len(doc.Slots) > 0 {
		e.reconcileSlots(doc.Slots, dryRun, res)
	}
	if doc.ExternalSources != nil {
		e.reconcileExternalSources(doc.ExternalSources, dryRun, res)
	}

	if res.HasErrors {
		return res, fmt.Errorf("apply finished with %d error(s)", res.Summary.Errors)
	}
	return res, nil
}

func (e *Engine) reconcileSite(spec *SiteSpec, dryRun bool, res *Result) {
	if e.Site == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "site", Key: "general", Error: "site service unavailable"})
		return
	}
	info := e.Site.Info()
	generalDiff := map[string]any{}
	var generalOpts []content.Option

	checkStr := func(field, key, current string, want *string) {
		if want == nil {
			return
		}
		v := strings.TrimSpace(*want)
		if current != v {
			generalDiff[field] = map[string]any{"from": current, "to": v}
			generalOpts = append(generalOpts, content.Option{Key: key, Value: v})
		}
	}

	checkStr("name", "site.name", info.Name, spec.Name)
	checkStr("description", "site.description", info.Description, spec.Description)
	checkStr("language", "site.language", info.Language, spec.Language)
	checkStr("admin_locale", "site.admin_locale", info.AdminLocale, spec.AdminLocale)
	checkStr("timezone", "site.timezone", info.Timezone, spec.Timezone)
	if spec.HomeMode != nil {
		mode := strings.TrimSpace(*spec.HomeMode)
		if mode != "archive" && mode != "page" {
			res.add(ChangeRecord{Action: ActionError, Resource: "site", Key: "general", Error: fmt.Sprintf("invalid home_mode %q (expected archive or page)", mode)})
			return
		}
		if info.HomeMode != mode {
			generalDiff["home_mode"] = map[string]any{"from": info.HomeMode, "to": mode}
			generalOpts = append(generalOpts, content.Option{Key: "site.home_mode", Value: mode})
		}
	}
	if spec.PostsArchiveSlug != nil {
		slug := strings.Trim(strings.TrimSpace(*spec.PostsArchiveSlug), "/")
		if slug == "" {
			slug = "posts"
		}
		if info.PostsArchiveSlug != slug {
			generalDiff["posts_archive_slug"] = map[string]any{"from": info.PostsArchiveSlug, "to": slug}
			generalOpts = append(generalOpts, content.Option{Key: "site.posts_archive_slug", Value: slug})
		}
	}
	checkStr("posts_archive_label", "site.posts_archive_label", info.PostsArchiveLabel, spec.PostsArchiveLabel)
	if spec.PostPermalinkMode != nil {
		pm := content.NormalizePermalinkMode(*spec.PostPermalinkMode)
		if info.PostPermalinkMode != pm {
			generalDiff["post_permalink_mode"] = map[string]any{"from": info.PostPermalinkMode, "to": pm}
			generalOpts = append(generalOpts, content.Option{Key: "site.post_permalink_mode", Value: pm})
		}
	}
	if spec.PostsPerPage != nil {
		ppp := *spec.PostsPerPage
		if ppp < 1 || ppp > 100 {
			res.add(ChangeRecord{Action: ActionError, Resource: "site", Key: "general", Error: fmt.Sprintf("posts_per_page must be between 1 and 100, got %d", ppp)})
			return
		}
		if info.PostsPerPage != ppp {
			generalDiff["posts_per_page"] = map[string]any{"from": info.PostsPerPage, "to": ppp}
			generalOpts = append(generalOpts, content.Option{Key: "site.posts_per_page", Value: ppp})
		}
	}
	var embedOpt *content.Option
	if spec.EmbedAllowedHosts != nil {
		curHosts := content.ParseEmbedAllowedHosts(info.EmbedAllowedHosts)
		wantHosts := content.ParseEmbedAllowedHosts(strings.Join(*spec.EmbedAllowedHosts, "\n"))
		if !slices.Equal(curHosts, wantHosts) {
			generalDiff["embed_allowed_hosts"] = map[string]any{"from": curHosts, "to": wantHosts}
			embedOpt = &content.Option{Key: "content.embed_allowed_hosts", Value: strings.Join(wantHosts, "\n")}
		}
	}

	if len(generalDiff) == 0 {
		res.add(ChangeRecord{Action: ActionNoop, Resource: "site", Key: "general"})
	} else {
		if !dryRun {
			if len(generalOpts) > 0 {
				if err := e.Site.SetMany("general", generalOpts); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "site", Key: "general", Error: err.Error()})
					return
				}
			}
			if embedOpt != nil {
				if err := e.Site.Set(embedOpt.Key, embedOpt.Value, "content"); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "site", Key: "general", Error: err.Error()})
					return
				}
			}
		}
		rec := ChangeRecord{Action: ActionUpdate, Resource: "site", Key: "general", Diff: generalDiff}
		res.add(rec)
		e.recordAudit(dryRun, rec)
	}

	if spec.SEO != nil {
		seoDiff := map[string]any{}
		var seoOpts []content.Option
		checkSEO := func(field, key, current string, want *string) {
			if want == nil {
				return
			}
			v := strings.TrimSpace(*want)
			if current != v {
				seoDiff[field] = map[string]any{"from": current, "to": v}
				seoOpts = append(seoOpts, content.Option{Key: key, Value: v})
			}
		}
		checkSEO("default_robots", "seo.default_robots", e.Site.GetString("seo.default_robots", "index, follow"), spec.SEO.DefaultRobots)
		checkSEO("robots_txt", "seo.robots_txt", e.Site.GetString("seo.robots_txt", ""), spec.SEO.RobotsTxt)
		checkSEO("twitter_handle", "seo.twitter_handle", e.Site.GetString("seo.twitter_handle", ""), spec.SEO.TwitterHandle)
		checkSEO("default_og_image", "seo.default_og_image", e.Site.GetString("seo.default_og_image", ""), spec.SEO.DefaultOGImage)
		if spec.SEO.RobotsDisallowAll != nil {
			cur := e.Site.GetString("seo.robots_disallow_all", "0") == "1"
			if cur != *spec.SEO.RobotsDisallowAll {
				seoDiff["robots_disallow_all"] = map[string]any{"from": cur, "to": *spec.SEO.RobotsDisallowAll}
				val := "0"
				if *spec.SEO.RobotsDisallowAll {
					val = "1"
				}
				seoOpts = append(seoOpts, content.Option{Key: "seo.robots_disallow_all", Value: val})
			}
		}
		if len(seoDiff) == 0 {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "site.seo", Key: "seo"})
		} else {
			if !dryRun {
				if err := e.Site.SetMany("seo", seoOpts); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "site.seo", Key: "seo", Error: err.Error()})
					return
				}
			}
			rec := ChangeRecord{Action: ActionUpdate, Resource: "site.seo", Key: "seo", Diff: seoDiff}
			res.add(rec)
			e.recordAudit(dryRun, rec)
		}
	}
}

func (e *Engine) reconcileSiteHomePage(rawSlug string, dryRun bool, plannedPages map[string]string, res *Result) {
	slug := strings.Trim(strings.TrimSpace(rawSlug), "/")
	curID := e.Site.Info().HomePageID
	curSlug := ""
	if curID != "" && e.Posts != nil {
		if curPage, err := e.Posts.GetByID(curID); err == nil && curPage != nil {
			curSlug = curPage.Slug
		}
	}
	if slug == "" {
		if curID == "" {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "site.home_page", Key: "home_page_slug"})
			return
		}
		if !dryRun {
			if err := e.Site.Set("site.home_page_id", "", "general"); err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: "site.home_page", Key: "home_page_slug", Error: err.Error()})
				return
			}
		}
		rec := ChangeRecord{
			Action:   ActionUpdate,
			Resource: "site.home_page",
			Key:      "home_page_slug",
			Diff:     map[string]any{"home_page_slug": map[string]any{"from": curSlug, "to": ""}},
		}
		res.add(rec)
		e.recordAudit(dryRun, rec)
		return
	}

	targetID, ok := plannedPages[slug]
	if !ok && e.Posts != nil {
		p, err := e.Posts.GetBySlug(slug, "page", false)
		if err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "site.home_page", Key: slug, Error: err.Error()})
			return
		}
		if p != nil {
			targetID = p.ID
			ok = true
		}
	}
	if !ok {
		res.add(ChangeRecord{Action: ActionError, Resource: "site.home_page", Key: slug, Error: fmt.Sprintf("home_page_slug %q not found", slug)})
		return
	}
	if curSlug == slug && curID != "" {
		res.add(ChangeRecord{Action: ActionNoop, Resource: "site.home_page", Key: slug})
		return
	}
	if !dryRun {
		if err := e.Site.Set("site.home_page_id", targetID, "general"); err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "site.home_page", Key: slug, Error: err.Error()})
			return
		}
	}
	rec := ChangeRecord{
		Action:   ActionUpdate,
		Resource: "site.home_page",
		Key:      slug,
		Diff:     map[string]any{"home_page_slug": map[string]any{"from": curSlug, "to": slug}},
	}
	res.add(rec)
	e.recordAudit(dryRun, rec)
}

func (e *Engine) reconcileTheme(spec *ThemeSpec, dryRun bool, res *Result) {
	if e.ThemeLoader == nil || e.Site == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "theme", Key: "active", Error: "theme loader unavailable"})
		return
	}
	targetSlug := e.Site.Info().ActiveTheme
	if spec.Slug != nil {
		wantSlug := strings.TrimSpace(*spec.Slug)
		if _, err := e.ThemeLoader.Load(wantSlug); err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "theme", Key: wantSlug, Error: err.Error()})
			return
		}
		if targetSlug != wantSlug {
			if !dryRun {
				if _, err := e.ThemeLoader.Activate(wantSlug, false); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "theme", Key: wantSlug, Error: err.Error()})
					return
				}
			}
			rec := ChangeRecord{
				Action:   ActionUpdate,
				Resource: "theme",
				Key:      wantSlug,
				Diff:     map[string]any{"active_theme": map[string]any{"from": targetSlug, "to": wantSlug}},
			}
			res.add(rec)
			e.recordAudit(dryRun, rec)
		} else {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "theme", Key: wantSlug})
		}
		targetSlug = wantSlug
	}

	if len(spec.Settings) > 0 {
		if e.ThemeSettings == nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "theme.settings", Key: targetSlug, Error: "theme settings service unavailable"})
			return
		}
		rawExisting := e.Site.GetMap("theme.settings." + targetSlug)
		merged := map[string]map[string]any{}
		for gk, gv := range rawExisting {
			if gm, ok := gv.(map[string]any); ok {
				cp := make(map[string]any, len(gm))
				for fk, fv := range gm {
					cp[fk] = fv
				}
				merged[gk] = cp
			}
		}
		diff := map[string]any{}
		for gk, wantGroup := range spec.Settings {
			if merged[gk] == nil {
				merged[gk] = map[string]any{}
			}
			for fk, fv := range wantGroup {
				curVal := merged[gk][fk]
				if !canonicalEqual(curVal, fv) {
					diff[gk+"."+fk] = map[string]any{"from": curVal, "to": fv}
					merged[gk][fk] = fv
				}
			}
		}
		if len(diff) == 0 {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "theme.settings", Key: targetSlug})
		} else {
			if !dryRun {
				if err := e.ThemeSettings.Save(targetSlug, merged); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "theme.settings", Key: targetSlug, Error: err.Error()})
					return
				}
			}
			rec := ChangeRecord{Action: ActionUpdate, Resource: "theme.settings", Key: targetSlug, Diff: diff}
			res.add(rec)
			e.recordAudit(dryRun, rec)
		}
	}
}

func (e *Engine) reconcilePlugins(specs map[string]PluginSpec, dryRun bool, res *Result) {
	if e.Plugins == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "plugin", Key: "*", Error: "plugin manager unavailable"})
		return
	}
	discovered := map[string]*plugin.Manifest{}
	for _, m := range e.Plugins.Discover() {
		discovered[m.Slug] = m
	}

	slugs := make([]string, 0, len(specs))
	for s := range specs {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)

	lookup := e.lookupEnv()
	for _, slug := range slugs {
		spec := specs[slug]
		if _, ok := discovered[slug]; !ok {
			res.add(ChangeRecord{Action: ActionError, Resource: "plugin", Key: slug, Error: fmt.Sprintf("plugin %q not found", slug)})
			continue
		}
		diff := map[string]any{}
		wantEnabled := spec.Enabled
		curEnabled := e.Plugins.IsEnabled(slug)
		toggleChanged := wantEnabled != nil && *wantEnabled != curEnabled
		if toggleChanged {
			diff["enabled"] = map[string]any{"from": curEnabled, "to": *wantEnabled}
		}

		type pendingOpt struct {
			optKey string
			val    any
		}
		var pendingOpts []pendingOpt
		optErr := false
		if len(spec.Settings) > 0 {
			keys := make([]string, 0, len(spec.Settings))
			for k := range spec.Settings {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				rawVal := spec.Settings[k]
				optKey := "plugin." + slug + "." + k
				curVal, _ := e.Site.Get(optKey)
				if IsSecretKey(k) {
					strVal, ok := rawVal.(string)
					if !ok {
						res.add(ChangeRecord{Action: ActionError, Resource: "plugin", Key: slug, Error: fmt.Sprintf("plugin %q secret setting %q must be a ${env:VAR_NAME} string", slug, k)})
						optErr = true
						break
					}
					if strings.TrimSpace(strVal) == RedactedPlaceholder {
						continue
					}
					resolved, err := RequireEnvRef(fmt.Sprintf("plugins.%s.settings.%s", slug, k), strVal, lookup)
					if err != nil {
						res.add(ChangeRecord{Action: ActionError, Resource: "plugin", Key: slug, Error: err.Error()})
						optErr = true
						break
					}
					curStr, _ := curVal.(string)
					if subtle.ConstantTimeCompare([]byte(curStr), []byte(resolved)) != 1 {
						diff["settings."+k] = map[string]any{"from": RedactedPlaceholder, "to": RedactedPlaceholder}
						pendingOpts = append(pendingOpts, pendingOpt{optKey: optKey, val: resolved})
					}
					continue
				}
				val := rawVal
				if s, ok := rawVal.(string); ok {
					resolved, _, err := ResolveEnvString(fmt.Sprintf("plugins.%s.settings.%s", slug, k), s, lookup)
					if err != nil {
						res.add(ChangeRecord{Action: ActionError, Resource: "plugin", Key: slug, Error: err.Error()})
						optErr = true
						break
					}
					val = resolved
				}
				if !canonicalEqual(curVal, val) {
					diff["settings."+k] = map[string]any{"from": curVal, "to": val}
					pendingOpts = append(pendingOpts, pendingOpt{optKey: optKey, val: val})
				}
			}
		}
		if optErr {
			continue
		}
		if len(diff) == 0 {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "plugin", Key: slug})
			continue
		}
		if !dryRun {
			for _, po := range pendingOpts {
				if err := e.Site.Set(po.optKey, po.val, "plugin"); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "plugin", Key: slug, Error: err.Error()})
					optErr = true
					break
				}
			}
			if optErr {
				continue
			}
			if toggleChanged {
				var err error
				if *wantEnabled {
					err = e.Plugins.Enable(slug)
				} else {
					err = e.Plugins.Disable(slug)
				}
				if err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "plugin", Key: slug, Error: err.Error()})
					continue
				}
			}
		}
		rec := ChangeRecord{Action: ActionUpdate, Resource: "plugin", Key: slug, Diff: diff}
		res.add(rec)
		e.recordAudit(dryRun, rec)
	}
}

func (e *Engine) reconcileTaxonomies(spec *TaxonomiesSpec, dryRun bool, plannedCats, plannedTags map[string]string, res *Result) {
	if e.Categories == nil || e.Tags == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "taxonomies", Key: "*", Error: "taxonomy services unavailable"})
		return
	}

	// Pre-populate existing categories & tags into planned maps for downstream post references.
	existingCats, err := e.Categories.List()
	if err != nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "category", Key: "*", Error: err.Error()})
		return
	}
	catBySlug := map[string]*content.Category{}
	catByID := map[string]*content.Category{}
	for _, c := range existingCats {
		catBySlug[c.Slug] = c
		catByID[c.ID] = c
		plannedCats[c.Slug] = c.ID
	}

	if spec.Categories != nil {
		ordered := sortCategoriesParentFirst(spec.Categories)
		desiredSlugs := map[string]bool{}
		for _, item := range ordered {
			slug := content.Slugify(item.Slug, content.Slugify(item.Name, "category"))
			desiredSlugs[slug] = true

			parentID := ""
			parentSlug := strings.TrimSpace(item.ParentSlug)
			if parentSlug != "" {
				parentSlug = content.Slugify(parentSlug, parentSlug)
				pid, ok := plannedCats[parentSlug]
				if !ok {
					res.add(ChangeRecord{Action: ActionError, Resource: "category", Key: slug, Error: fmt.Sprintf("parent category slug %q not found", parentSlug)})
					continue
				}
				parentID = pid
			}

			existing := catBySlug[slug]
			if existing == nil {
				if !dryRun {
					created, err := e.Categories.Create(item.Name, slug, item.Description, parentID, item.SortOrder)
					if err != nil {
						res.add(ChangeRecord{Action: ActionError, Resource: "category", Key: slug, Error: err.Error()})
						continue
					}
					plannedCats[slug] = created.ID
					catBySlug[slug] = created
					catByID[created.ID] = created
				} else {
					plannedCats[slug] = "planned:category:" + slug
				}
				rec := ChangeRecord{
					Action:   ActionCreate,
					Resource: "category",
					Key:      slug,
					Diff:     map[string]any{"name": item.Name, "slug": slug},
				}
				res.add(rec)
				e.recordAudit(dryRun, rec)
				continue
			}

			diff := map[string]any{}
			if existing.Name != strings.TrimSpace(item.Name) {
				diff["name"] = map[string]any{"from": existing.Name, "to": strings.TrimSpace(item.Name)}
			}
			if existing.Description != strings.TrimSpace(item.Description) {
				diff["description"] = map[string]any{"from": existing.Description, "to": strings.TrimSpace(item.Description)}
			}
			if existing.ParentID != parentID {
				curParentSlug := ""
				if p := catByID[existing.ParentID]; p != nil {
					curParentSlug = p.Slug
				}
				diff["parent_slug"] = map[string]any{"from": curParentSlug, "to": parentSlug}
			}
			if existing.SortOrder != item.SortOrder {
				diff["sort_order"] = map[string]any{"from": existing.SortOrder, "to": item.SortOrder}
			}

			if len(diff) == 0 {
				res.add(ChangeRecord{Action: ActionNoop, Resource: "category", Key: slug})
				continue
			}
			if !dryRun {
				if err := e.Categories.Update(existing.ID, item.Name, slug, item.Description, parentID, item.SortOrder); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "category", Key: slug, Error: err.Error()})
					continue
				}
			}
			rec := ChangeRecord{Action: ActionUpdate, Resource: "category", Key: slug, Diff: diff}
			res.add(rec)
			e.recordAudit(dryRun, rec)
		}

		if spec.Prune {
			// Delete children before parents
			var toDelete []*content.Category
			for _, c := range existingCats {
				if !desiredSlugs[c.Slug] {
					toDelete = append(toDelete, c)
				}
			}
			sort.Slice(toDelete, func(i, j int) bool {
				if (toDelete[i].ParentID != "") != (toDelete[j].ParentID != "") {
					return toDelete[i].ParentID != ""
				}
				return toDelete[i].Slug < toDelete[j].Slug
			})
			for _, c := range toDelete {
				if !dryRun {
					if err := e.Categories.Delete(c.ID); err != nil {
						res.add(ChangeRecord{Action: ActionError, Resource: "category", Key: c.Slug, Error: err.Error()})
						continue
					}
				}
				delete(plannedCats, c.Slug)
				rec := ChangeRecord{Action: ActionDelete, Resource: "category", Key: c.Slug}
				res.add(rec)
				e.recordAudit(dryRun, rec)
			}
		}
	}

	existingTags, err := e.Tags.List()
	if err != nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "tag", Key: "*", Error: err.Error()})
		return
	}
	tagBySlug := map[string]*content.Tag{}
	for _, t := range existingTags {
		tagBySlug[t.Slug] = t
		plannedTags[t.Slug] = t.ID
	}

	if spec.Tags != nil {
		desiredSlugs := map[string]bool{}
		for _, item := range spec.Tags {
			slug := content.Slugify(item.Slug, content.Slugify(item.Name, "tag"))
			desiredSlugs[slug] = true
			existing := tagBySlug[slug]
			if existing == nil {
				if !dryRun {
					created, err := e.Tags.Create(item.Name, slug)
					if err != nil {
						res.add(ChangeRecord{Action: ActionError, Resource: "tag", Key: slug, Error: err.Error()})
						continue
					}
					plannedTags[slug] = created.ID
					tagBySlug[slug] = created
				} else {
					plannedTags[slug] = "planned:tag:" + slug
				}
				rec := ChangeRecord{
					Action:   ActionCreate,
					Resource: "tag",
					Key:      slug,
					Diff:     map[string]any{"name": item.Name, "slug": slug},
				}
				res.add(rec)
				e.recordAudit(dryRun, rec)
				continue
			}
			if existing.Name == strings.TrimSpace(item.Name) {
				res.add(ChangeRecord{Action: ActionNoop, Resource: "tag", Key: slug})
				continue
			}
			diff := map[string]any{"name": map[string]any{"from": existing.Name, "to": strings.TrimSpace(item.Name)}}
			if !dryRun {
				if err := e.Tags.Update(existing.ID, item.Name, slug); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "tag", Key: slug, Error: err.Error()})
					continue
				}
			}
			rec := ChangeRecord{Action: ActionUpdate, Resource: "tag", Key: slug, Diff: diff}
			res.add(rec)
			e.recordAudit(dryRun, rec)
		}

		if spec.Prune {
			for _, t := range existingTags {
				if !desiredSlugs[t.Slug] {
					if !dryRun {
						if err := e.Tags.Delete(t.ID); err != nil {
							res.add(ChangeRecord{Action: ActionError, Resource: "tag", Key: t.Slug, Error: err.Error()})
							continue
						}
					}
					delete(plannedTags, t.Slug)
					rec := ChangeRecord{Action: ActionDelete, Resource: "tag", Key: t.Slug}
					res.add(rec)
					e.recordAudit(dryRun, rec)
				}
			}
		}
	}
}

func (e *Engine) reconcileContent(
	postType string,
	spec *ContentCollectionSpec,
	baseDir string,
	dryRun bool,
	plannedCats map[string]string,
	plannedTags map[string]string,
	plannedPages map[string]string,
	res *Result,
) {
	if e.Posts == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: "*", Error: "post service unavailable"})
		return
	}

	// Ensure category/tag maps are seeded if taxonomies section wasn't present in this apply.
	if len(plannedCats) == 0 && e.Categories != nil {
		if cats, err := e.Categories.List(); err == nil {
			for _, c := range cats {
				plannedCats[c.Slug] = c.ID
			}
		}
	}
	if len(plannedTags) == 0 && e.Tags != nil {
		if tags, err := e.Tags.List(); err == nil {
			for _, t := range tags {
				plannedTags[t.Slug] = t.ID
			}
		}
	}

	existingList, _, err := e.Posts.List(content.PostFilter{PostType: postType, Limit: 10000})
	if err != nil {
		res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: "*", Error: err.Error()})
		return
	}
	byID := map[string]*content.Post{}
	bySlug := map[string]*content.Post{}
	for _, p := range existingList {
		byID[p.ID] = p
		bySlug[p.Slug] = p
		if postType == "page" {
			plannedPages[p.Slug] = p.ID
		}
	}

	items := spec.Items
	if postType == "page" {
		items = sortPagesParentFirst(items)
	}

	keptIDs := map[string]bool{}
	for _, item := range items {
		extID := strings.TrimSpace(item.ExternalID)
		if extID == "" {
			res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: item.Slug, Error: "external_id is required"})
			continue
		}
		if strings.TrimSpace(item.Title) == "" {
			res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: "title is required"})
			continue
		}
		if item.BodyMarkdown != nil && strings.TrimSpace(item.BodyMarkdownFile) != "" {
			res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: "specify either body_markdown or body_markdown_file, not both"})
			continue
		}

		var bodyMD *string
		if strings.TrimSpace(item.BodyMarkdownFile) != "" {
			loaded, err := LoadRelativeMarkdown(baseDir, item.BodyMarkdownFile)
			if err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: err.Error()})
				continue
			}
			bodyMD = &loaded
		} else if item.BodyMarkdown != nil {
			v := *item.BodyMarkdown
			bodyMD = &v
		}

		// Resolve parent for pages.
		parentID := ""
		parentSpecified := item.ParentSlug != nil
		var parentSlug string
		if postType == "page" && parentSpecified {
			parentSlug = strings.Trim(strings.TrimSpace(*item.ParentSlug), "/")
			if parentSlug != "" {
				pid, ok := plannedPages[parentSlug]
				if !ok {
					res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: fmt.Sprintf("parent_slug %q not found", parentSlug)})
					continue
				}
				parentID = pid
			}
		}

		// Compute desired slug.
		wantSlug := strings.Trim(strings.TrimSpace(item.Slug), "/")
		if wantSlug == "" {
			wantSlug = content.Slugify(item.Title, postType)
		} else if postType == "page" {
			wantSlug = content.SlugifyPath(wantSlug, content.Slugify(item.Title, "page"))
		} else {
			wantSlug = content.Slugify(wantSlug, "post")
		}
		if postType == "page" && parentSlug != "" && !strings.HasPrefix(wantSlug, parentSlug+"/") {
			parts := strings.Split(wantSlug, "/")
			wantSlug = parentSlug + "/" + parts[len(parts)-1]
		}

		// Resolve categories & tags.
		var catIDs []string
		if item.Categories != nil {
			catIDs = make([]string, 0, len(item.Categories))
			missingCat := ""
			for _, cs := range item.Categories {
				norm := content.Slugify(cs, cs)
				cid, ok := plannedCats[norm]
				if !ok {
					missingCat = cs
					break
				}
				catIDs = append(catIDs, cid)
			}
			if missingCat != "" {
				res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: fmt.Sprintf("category slug %q not found", missingCat)})
				continue
			}
		}
		var tagIDs []string
		if item.Tags != nil {
			tagIDs = make([]string, 0, len(item.Tags))
			missingTag := ""
			for _, ts := range item.Tags {
				norm := content.Slugify(ts, ts)
				tid, ok := plannedTags[norm]
				if !ok {
					missingTag = ts
					break
				}
				tagIDs = append(tagIDs, tid)
			}
			if missingTag != "" {
				res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: fmt.Sprintf("tag slug %q not found", missingTag)})
				continue
			}
		}

		// Lookup existing by (external_source="state", external_id), falling back to untagged same-slug adoption.
		existing, err := e.Posts.GetByExternalID(ExternalSourceName, extID)
		if err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: err.Error()})
			continue
		}
		adoptedBySlug := false
		if existing != nil && existing.PostType != postType {
			res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: fmt.Sprintf("external_id %q already belongs to a %s", extID, existing.PostType)})
			continue
		}
		if existing == nil {
			if candidate, ok := bySlug[wantSlug]; ok {
				curExtSrc, curExtID, err := e.getPostExternalRef(candidate.ID)
				if err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: err.Error()})
					continue
				}
				if curExtSrc == "" && curExtID == "" {
					existing = candidate
					adoptedBySlug = true
				}
			}
		}

		status := strings.TrimSpace(item.Status)
		if status == "" {
			if existing != nil {
				status = existing.Status
			} else {
				status = "draft"
			}
		}

		if existing == nil {
			in := content.PostInput{
				PostType:       postType,
				Title:          strings.TrimSpace(item.Title),
				Slug:           wantSlug,
				Status:         status,
				ParentID:       parentID,
				CategoryIDs:    catIDs,
				TagIDs:         tagIDs,
				ExternalSource: ExternalSourceName,
				ExternalID:     extID,
				SaveRevision:   true,
			}
			if item.Body != nil {
				in.Body = *item.Body
			}
			if bodyMD != nil {
				in.BodyMarkdown = *bodyMD
			}
			if item.Excerpt != nil {
				in.Excerpt = *item.Excerpt
			}
			if item.SortOrder != nil {
				in.SortOrder = *item.SortOrder
			}
			if item.Template != nil {
				in.Template = strings.TrimSpace(*item.Template)
			}
			if item.Layout != nil {
				in.Layout = strings.TrimSpace(*item.Layout)
			}
			if item.SEOTitle != nil {
				in.SEOTitle = strings.TrimSpace(*item.SEOTitle)
			}
			if item.MetaDescription != nil {
				in.MetaDescription = strings.TrimSpace(*item.MetaDescription)
			}
			if item.CanonicalURL != nil {
				in.CanonicalURL = core.SanitizeLinkURL(*item.CanonicalURL)
			}
			if item.Robots != nil {
				in.Robots = strings.TrimSpace(*item.Robots)
			}

			if !dryRun {
				created, err := e.Posts.Create(in)
				if err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: err.Error()})
					continue
				}
				keptIDs[created.ID] = true
				byID[created.ID] = created
				bySlug[created.Slug] = created
				if postType == "page" {
					plannedPages[created.Slug] = created.ID
				}
			} else if postType == "page" {
				plannedPages[wantSlug] = "planned:page:" + wantSlug
			}
			rec := ChangeRecord{
				Action:   ActionCreate,
				Resource: postType,
				Key:      extID,
				Diff:     map[string]any{"slug": wantSlug, "title": in.Title, "status": status},
			}
			res.add(rec)
			e.recordAudit(dryRun, rec)
			continue
		}

		keptIDs[existing.ID] = true
		if postType == "page" {
			plannedPages[wantSlug] = existing.ID
		}

		// Preserve unspecified fields on update.
		in := content.PostInput{
			PostType:        postType,
			Title:           strings.TrimSpace(item.Title),
			Slug:            existing.Slug,
			Body:            existing.Body,
			BodyMarkdown:    existing.BodyMarkdown,
			Excerpt:         existing.Excerpt,
			Status:          status,
			ParentID:        existing.ParentID,
			SortOrder:       existing.SortOrder,
			Template:        existing.Template,
			Layout:          existing.Layout,
			OGImageID:       existing.OGImageID,
			SEOTitle:        existing.SEOTitle,
			MetaDescription: existing.MetaDescription,
			CanonicalURL:    existing.CanonicalURL,
			Robots:          existing.Robots,
			SaveRevision:    true,
		}
		diff := map[string]any{}

		if in.Title != existing.Title {
			diff["title"] = map[string]any{"from": existing.Title, "to": in.Title}
		}
		if item.Slug != "" && wantSlug != existing.Slug {
			in.Slug = wantSlug
			diff["slug"] = map[string]any{"from": existing.Slug, "to": wantSlug}
		}
		if status != existing.Status {
			diff["status"] = map[string]any{"from": existing.Status, "to": status}
		}
		if item.Body != nil && *item.Body != existing.Body {
			in.Body = *item.Body
			diff["body"] = map[string]any{"changed": true}
		}
		if bodyMD != nil && *bodyMD != existing.BodyMarkdown {
			in.BodyMarkdown = *bodyMD
			diff["body_markdown"] = map[string]any{"changed": true}
		}
		if item.Excerpt != nil && strings.TrimSpace(*item.Excerpt) != existing.Excerpt {
			in.Excerpt = strings.TrimSpace(*item.Excerpt)
			diff["excerpt"] = map[string]any{"from": existing.Excerpt, "to": in.Excerpt}
		}
		if postType == "page" && parentSpecified && parentID != existing.ParentID {
			in.ParentID = parentID
			curParentSlug := ""
			if p := byID[existing.ParentID]; p != nil {
				curParentSlug = p.Slug
			}
			diff["parent_slug"] = map[string]any{"from": curParentSlug, "to": parentSlug}
			// Parent change also updates path slug when slug is explicitly set or derived.
			if item.Slug != "" {
				in.Slug = wantSlug
			}
		}
		if item.SortOrder != nil && *item.SortOrder != existing.SortOrder {
			in.SortOrder = *item.SortOrder
			diff["sort_order"] = map[string]any{"from": existing.SortOrder, "to": in.SortOrder}
		}
		if item.Template != nil && strings.TrimSpace(*item.Template) != existing.Template {
			in.Template = strings.TrimSpace(*item.Template)
			diff["template"] = map[string]any{"from": existing.Template, "to": in.Template}
		}
		if item.Layout != nil && strings.TrimSpace(*item.Layout) != existing.Layout {
			in.Layout = strings.TrimSpace(*item.Layout)
			diff["layout"] = map[string]any{"from": existing.Layout, "to": in.Layout}
		}
		if item.SEOTitle != nil && strings.TrimSpace(*item.SEOTitle) != existing.SEOTitle {
			in.SEOTitle = strings.TrimSpace(*item.SEOTitle)
			diff["seo_title"] = map[string]any{"from": existing.SEOTitle, "to": in.SEOTitle}
		}
		if item.MetaDescription != nil && strings.TrimSpace(*item.MetaDescription) != existing.MetaDescription {
			in.MetaDescription = strings.TrimSpace(*item.MetaDescription)
			diff["meta_description"] = map[string]any{"from": existing.MetaDescription, "to": in.MetaDescription}
		}
		if item.CanonicalURL != nil {
			san := core.SanitizeLinkURL(*item.CanonicalURL)
			if san != existing.CanonicalURL {
				in.CanonicalURL = san
				diff["canonical_url"] = map[string]any{"from": existing.CanonicalURL, "to": san}
			}
		}
		if item.Robots != nil && strings.TrimSpace(*item.Robots) != existing.Robots {
			in.Robots = strings.TrimSpace(*item.Robots)
			diff["robots"] = map[string]any{"from": existing.Robots, "to": in.Robots}
		}
		if item.Categories != nil {
			curCatSlugs := make([]string, 0, len(existing.Categories))
			for _, c := range existing.Categories {
				curCatSlugs = append(curCatSlugs, c.Slug)
			}
			wantCatSlugs := make([]string, 0, len(item.Categories))
			for _, cs := range item.Categories {
				wantCatSlugs = append(wantCatSlugs, content.Slugify(cs, cs))
			}
			sort.Strings(curCatSlugs)
			sort.Strings(wantCatSlugs)
			if !slices.Equal(curCatSlugs, wantCatSlugs) {
				in.CategoryIDs = catIDs
				diff["categories"] = map[string]any{"from": curCatSlugs, "to": wantCatSlugs}
			}
		}
		if item.Tags != nil {
			curTagSlugs := make([]string, 0, len(existing.Tags))
			for _, t := range existing.Tags {
				curTagSlugs = append(curTagSlugs, t.Slug)
			}
			wantTagSlugs := make([]string, 0, len(item.Tags))
			for _, ts := range item.Tags {
				wantTagSlugs = append(wantTagSlugs, content.Slugify(ts, ts))
			}
			sort.Strings(curTagSlugs)
			sort.Strings(wantTagSlugs)
			if !slices.Equal(curTagSlugs, wantTagSlugs) {
				in.TagIDs = tagIDs
				diff["tags"] = map[string]any{"from": curTagSlugs, "to": wantTagSlugs}
			}
		}

		if len(diff) == 0 {
			if adoptedBySlug && !dryRun {
				if err := e.Posts.SetExternalRef(existing.ID, ExternalSourceName, extID, ""); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: err.Error()})
					continue
				}
			}
			res.add(ChangeRecord{Action: ActionNoop, Resource: postType, Key: extID})
			continue
		}

		if !dryRun {
			updated, err := e.Posts.Update(existing.ID, in)
			if err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: err.Error()})
				continue
			}
			if adoptedBySlug {
				if err := e.Posts.SetExternalRef(existing.ID, ExternalSourceName, extID, ""); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: extID, Error: err.Error()})
					continue
				}
			}
			byID[updated.ID] = updated
			bySlug[updated.Slug] = updated
			if postType == "page" {
				plannedPages[updated.Slug] = updated.ID
			}
		}
		rec := ChangeRecord{Action: ActionUpdate, Resource: postType, Key: extID, Diff: diff}
		res.add(rec)
		e.recordAudit(dryRun, rec)
	}

	if spec.Prune {
		var toDelete []*content.Post
		for _, p := range existingList {
			if !keptIDs[p.ID] {
				toDelete = append(toDelete, p)
			}
		}
		// Delete deeper child pages first.
		sort.Slice(toDelete, func(i, j int) bool {
			di := strings.Count(toDelete[i].Slug, "/")
			dj := strings.Count(toDelete[j].Slug, "/")
			if di != dj {
				return di > dj
			}
			return toDelete[i].Slug < toDelete[j].Slug
		})
		for _, p := range toDelete {
			if !dryRun {
				if err := e.Posts.Delete(p.ID); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: postType, Key: p.Slug, Error: err.Error()})
					continue
				}
			}
			if postType == "page" {
				delete(plannedPages, p.Slug)
			}
			rec := ChangeRecord{Action: ActionDelete, Resource: postType, Key: p.Slug}
			res.add(rec)
			e.recordAudit(dryRun, rec)
		}
	}
}

func (e *Engine) reconcileMenus(specs map[string]MenuSpec, dryRun bool, plannedPages map[string]string, res *Result) {
	if e.Menus == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: "*", Error: "menu service unavailable"})
		return
	}
	existingMenus, err := e.Menus.List()
	if err != nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: "*", Error: err.Error()})
		return
	}
	byLocation := map[string]*content.Menu{}
	for _, m := range existingMenus {
		byLocation[m.Location] = m
	}

	// Build page ID -> slug lookup for comparing existing page menu items cleanly.
	pageSlugByID := map[string]string{}
	if e.Posts != nil {
		if pages, _, err := e.Posts.List(content.PostFilter{PostType: "page", Limit: 10000}); err == nil {
			for _, p := range pages {
				pageSlugByID[p.ID] = p.Slug
				if _, ok := plannedPages[p.Slug]; !ok {
					plannedPages[p.Slug] = p.ID
				}
			}
		}
	}

	locations := make([]string, 0, len(specs))
	for loc := range specs {
		locations = append(locations, loc)
	}
	sort.Strings(locations)

	type normMenuItem struct {
		Label    string `json:"label"`
		Page     string `json:"page,omitempty"`
		URL      string `json:"url,omitempty"`
		CSSClass string `json:"css_class,omitempty"`
		Icon     string `json:"icon,omitempty"`
	}

	for _, loc := range locations {
		spec := specs[loc]
		wantName := strings.TrimSpace(spec.Name)
		if wantName == "" {
			wantName = strings.ToUpper(loc[:1]) + loc[1:]
		}

		// Resolve desired items.
		var resolvedItems []*content.MenuItem
		var wantNorm []normMenuItem
		itemErr := false
		for _, it := range spec.Items {
			label := strings.TrimSpace(it.Label)
			if label == "" {
				res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: "menu item label is required"})
				itemErr = true
				break
			}
			mi := &content.MenuItem{
				Label:    label,
				CSSClass: strings.TrimSpace(it.CSSClass),
				Icon:     strings.TrimSpace(it.Icon),
			}
			nm := normMenuItem{
				Label:    label,
				CSSClass: mi.CSSClass,
				Icon:     mi.Icon,
			}
			if pageSlug := strings.Trim(strings.TrimSpace(it.Page), "/"); pageSlug != "" {
				pid, ok := plannedPages[pageSlug]
				if !ok {
					res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: fmt.Sprintf("menu item %q references unknown page slug %q", label, pageSlug)})
					itemErr = true
					break
				}
				mi.TargetType = "page"
				mi.TargetID = pid
				nm.Page = pageSlug
			} else {
				mi.TargetType = "custom"
				mi.URL = strings.TrimSpace(it.URL)
				nm.URL = mi.URL
			}
			resolvedItems = append(resolvedItems, mi)
			wantNorm = append(wantNorm, nm)
		}
		if itemErr {
			continue
		}

		existing := byLocation[loc]
		if existing == nil {
			if !dryRun {
				created, err := e.Menus.Create(wantName, loc)
				if err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
					continue
				}
				if len(resolvedItems) > 0 {
					if err := e.Menus.ReplaceItems(created.ID, resolvedItems); err != nil {
						res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
						continue
					}
				}
			}
			rec := ChangeRecord{
				Action:   ActionCreate,
				Resource: "menu",
				Key:      loc,
				Diff:     map[string]any{"name": wantName, "items": len(resolvedItems)},
			}
			res.add(rec)
			e.recordAudit(dryRun, rec)
			continue
		}

		curFlat, err := e.Menus.ListFlatItems(existing.ID)
		if err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
			continue
		}
		curNorm := make([]normMenuItem, 0, len(curFlat))
		for _, it := range curFlat {
			nm := normMenuItem{
				Label:    it.Label,
				CSSClass: it.CSSClass,
				Icon:     it.Icon,
			}
			if it.TargetType == "page" && it.TargetID != "" {
				nm.Page = pageSlugByID[it.TargetID]
			} else {
				nm.URL = it.URL
			}
			curNorm = append(curNorm, nm)
		}

		diff := map[string]any{}
		nameChanged := spec.Name != "" && existing.Name != wantName
		if nameChanged {
			diff["name"] = map[string]any{"from": existing.Name, "to": wantName}
		}

		shouldSyncItems := len(spec.Items) > 0 || spec.Prune
		itemsChanged := shouldSyncItems && !canonicalEqual(curNorm, wantNorm)
		if itemsChanged {
			diff["items"] = map[string]any{"from_count": len(curNorm), "to_count": len(wantNorm)}
		}

		if len(diff) == 0 {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "menu", Key: loc})
			continue
		}
		if !dryRun {
			if nameChanged {
				if err := e.Menus.Update(existing.ID, wantName, loc); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
					continue
				}
			}
			if itemsChanged {
				if err := e.Menus.ReplaceItems(existing.ID, resolvedItems); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
					continue
				}
			}
		}
		rec := ChangeRecord{Action: ActionUpdate, Resource: "menu", Key: loc, Diff: diff}
		res.add(rec)
		e.recordAudit(dryRun, rec)
	}
}

func (e *Engine) reconcileSlots(specs map[string]SlotSpec, dryRun bool, res *Result) {
	if e.Slots == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "slot", Key: "*", Error: "slot service unavailable"})
		return
	}
	slotNames := make([]string, 0, len(specs))
	for k := range specs {
		slotNames = append(slotNames, k)
	}
	sort.Strings(slotNames)

	type normPlacement struct {
		Component  string                   `json:"component"`
		Params     map[string]any           `json:"params"`
		Conditions component.SlotConditions `json:"conditions"`
	}

	for _, slotName := range slotNames {
		spec := specs[slotName]
		if len(spec.Items) == 0 && !spec.Prune {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "slot", Key: slotName})
			continue
		}
		existing, err := e.Slots.ListBySlot(slotName)
		if err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "slot", Key: slotName, Error: err.Error()})
			continue
		}
		curNorm := make([]normPlacement, 0, len(existing))
		for _, p := range existing {
			params := p.Params
			if params == nil {
				params = map[string]any{}
			}
			curNorm = append(curNorm, normPlacement{
				Component:  p.ComponentType,
				Params:     params,
				Conditions: p.Conditions,
			})
		}

		wantNorm := make([]normPlacement, 0, len(spec.Items))
		for _, it := range spec.Items {
			params := it.Params
			if params == nil {
				params = map[string]any{}
			}
			var cond component.SlotConditions
			if it.Conditions != nil {
				cond = *it.Conditions
			}
			wantNorm = append(wantNorm, normPlacement{
				Component:  strings.TrimSpace(it.Component),
				Params:     params,
				Conditions: cond,
			})
		}

		if canonicalEqual(curNorm, wantNorm) {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "slot", Key: slotName})
			continue
		}

		if !dryRun {
			if err := e.Slots.ClearSlot(slotName); err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: "slot", Key: slotName, Error: err.Error()})
				continue
			}
			addFailed := false
			for i, item := range wantNorm {
				if _, err := e.Slots.Add(slotName, item.Component, item.Params, i, item.Conditions); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "slot", Key: slotName, Error: err.Error()})
					addFailed = true
					break
				}
			}
			if addFailed {
				continue
			}
		}

		action := ActionUpdate
		if len(curNorm) == 0 && len(wantNorm) > 0 {
			action = ActionCreate
		} else if len(curNorm) > 0 && len(wantNorm) == 0 {
			action = ActionDelete
		}
		rec := ChangeRecord{
			Action:   action,
			Resource: "slot",
			Key:      slotName,
			Diff:     map[string]any{"from_count": len(curNorm), "to_count": len(wantNorm)},
		}
		res.add(rec)
		e.recordAudit(dryRun, rec)
	}
}

func (e *Engine) reconcileExternalSources(spec *ExternalSourcesSpec, dryRun bool, res *Result) {
	if e.External == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: "*", Error: "external source service unavailable"})
		return
	}
	existingList, err := e.External.List()
	if err != nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: "*", Error: err.Error()})
		return
	}
	bySlug := map[string]*external.Source{}
	for _, s := range existingList {
		bySlug[s.Slug] = s
	}

	postsArchiveSlug := "posts"
	if e.Site != nil {
		postsArchiveSlug = e.Site.Info().PostsArchiveSlug
	}
	lookup := e.lookupEnv()
	desiredSlugs := map[string]bool{}

	for _, item := range spec.Items {
		slug := content.Slugify(item.Slug, content.Slugify(item.Name, "source"))
		desiredSlugs[slug] = true

		// Validate provider and mount path upfront (even in dry-run).
		if _, ok := e.External.GetProvider(strings.TrimSpace(item.Provider)); !ok {
			res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: slug, Error: fmt.Sprintf("unsupported provider %q", item.Provider)})
			continue
		}
		normMount, err := external.NormalizeMountPath(item.MountPath)
		if err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: slug, Error: err.Error()})
			continue
		}
		if err := external.ValidateMountPath(normMount, postsArchiveSlug); err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: slug, Error: err.Error()})
			continue
		}

		// Resolve credentials (must use ${env:VAR_NAME}).
		resolvedCreds := map[string]string{}
		credErr := false
		for ck, cv := range item.Credentials {
			val, err := RequireEnvRef(fmt.Sprintf("external_sources.%s.credentials.%s", slug, ck), cv, lookup)
			if err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: slug, Error: err.Error()})
				credErr = true
				break
			}
			if val != "" {
				resolvedCreds[ck] = val
			}
		}
		if credErr {
			continue
		}

		resolvedReval := ""
		hasRevalSpec := item.RevalidateSecret != nil
		if hasRevalSpec && strings.TrimSpace(*item.RevalidateSecret) != "" {
			val, err := RequireEnvRef(fmt.Sprintf("external_sources.%s.revalidate_secret", slug), *item.RevalidateSecret, lookup)
			if err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: slug, Error: err.Error()})
				continue
			}
			resolvedReval = val
		}

		// Interpolate non-secret config values if they reference env vars.
		resolvedCfg := map[string]string{}
		cfgErr := false
		for k, v := range item.Config {
			out, _, err := ResolveEnvString(fmt.Sprintf("external_sources.%s.config.%s", slug, k), v, lookup)
			if err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: slug, Error: err.Error()})
				cfgErr = true
				break
			}
			resolvedCfg[k] = out
		}
		if cfgErr {
			continue
		}

		status := strings.TrimSpace(item.Status)
		if status == "" {
			status = "active"
		}
		ttl := 0
		if item.CacheTTLSeconds != nil {
			ttl = *item.CacheTTLSeconds
		}
		refreshMins := 0
		if item.RefreshIntervalMinutes != nil {
			refreshMins = *item.RefreshIntervalMinutes
		}

		existing := bySlug[slug]
		if existing == nil {
			in := external.SourceInput{
				Slug:                   slug,
				Name:                   strings.TrimSpace(item.Name),
				Description:            strings.TrimSpace(item.Description),
				Provider:               strings.TrimSpace(item.Provider),
				Status:                 status,
				MountPath:              normMount,
				IncludeInSitemap:       item.IncludeInSitemap,
				RefreshIntervalMinutes: refreshMins,
				RevalidateSecret:       resolvedReval,
				Config:                 resolvedCfg,
				FieldMapping:           item.FieldMapping,
				Credentials:            resolvedCreds,
				DetailTemplate:         strings.TrimSpace(item.DetailTemplate),
				CacheTTLSeconds:        ttl,
				PostsArchiveSlug:       postsArchiveSlug,
			}
			if !dryRun {
				created, err := e.External.Create(in)
				if err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: slug, Error: err.Error()})
					continue
				}
				bySlug[slug] = created
			}
			rec := ChangeRecord{
				Action:   ActionCreate,
				Resource: "external_source",
				Key:      slug,
				Diff:     map[string]any{"name": in.Name, "provider": in.Provider},
			}
			res.add(rec)
			e.recordAudit(dryRun, rec)
			continue
		}

		diff := map[string]any{}
		if existing.Name != strings.TrimSpace(item.Name) {
			diff["name"] = map[string]any{"from": existing.Name, "to": strings.TrimSpace(item.Name)}
		}
		if existing.Description != strings.TrimSpace(item.Description) {
			diff["description"] = map[string]any{"from": existing.Description, "to": strings.TrimSpace(item.Description)}
		}
		if existing.Provider != strings.TrimSpace(item.Provider) {
			diff["provider"] = map[string]any{"from": existing.Provider, "to": strings.TrimSpace(item.Provider)}
		}
		if existing.Status != status {
			diff["status"] = map[string]any{"from": existing.Status, "to": status}
		}
		if existing.MountPath != normMount {
			diff["mount_path"] = map[string]any{"from": existing.MountPath, "to": normMount}
		}
		if item.IncludeInSitemap != nil && existing.IncludeInSitemap != *item.IncludeInSitemap {
			diff["include_in_sitemap"] = map[string]any{"from": existing.IncludeInSitemap, "to": *item.IncludeInSitemap}
		}
		if item.RefreshIntervalMinutes != nil && existing.RefreshIntervalMinutes != refreshMins {
			diff["refresh_interval_minutes"] = map[string]any{"from": existing.RefreshIntervalMinutes, "to": refreshMins}
		}
		if item.CacheTTLSeconds != nil && ttl > 0 && existing.CacheTTLSeconds != ttl {
			diff["cache_ttl_seconds"] = map[string]any{"from": existing.CacheTTLSeconds, "to": ttl}
		}
		if existing.DetailTemplate != strings.TrimSpace(item.DetailTemplate) {
			diff["detail_template"] = map[string]any{"from": existing.DetailTemplate, "to": strings.TrimSpace(item.DetailTemplate)}
		}
		if !stringMapEqual(existing.Config, resolvedCfg) {
			diff["config"] = map[string]any{"from": existing.Config, "to": resolvedCfg}
		}
		if !stringMapEqual(existing.FieldMapping, item.FieldMapping) {
			diff["field_mapping"] = map[string]any{"from": existing.FieldMapping, "to": item.FieldMapping}
		}
		if len(resolvedCreds) > 0 {
			same, err := e.External.CredentialsEqual(existing.ID, resolvedCreds)
			if err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: slug, Error: err.Error()})
				continue
			}
			if !same {
				diff["credentials"] = map[string]any{"changed": true}
			}
		}
		if hasRevalSpec {
			if subtle.ConstantTimeCompare([]byte(existing.RevalidateSecret), []byte(resolvedReval)) != 1 {
				diff["revalidate_secret"] = map[string]any{"changed": true}
			}
		}

		if len(diff) == 0 {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "external_source", Key: slug})
			continue
		}

		in := external.SourceInput{
			Slug:                    slug,
			Name:                    strings.TrimSpace(item.Name),
			Description:             strings.TrimSpace(item.Description),
			Provider:                strings.TrimSpace(item.Provider),
			Status:                  status,
			MountPath:               normMount,
			IncludeInSitemap:        item.IncludeInSitemap,
			RefreshIntervalMinutes:  existing.RefreshIntervalMinutes,
			Config:                  resolvedCfg,
			FieldMapping:            item.FieldMapping,
			DetailTemplate:          strings.TrimSpace(item.DetailTemplate),
			CacheTTLSeconds:         existing.CacheTTLSeconds,
			PostsArchiveSlug:        postsArchiveSlug,
			KeepExistingCredentials: len(resolvedCreds) == 0,
			KeepRevalidateSecret:    !hasRevalSpec,
		}
		if item.RefreshIntervalMinutes != nil {
			in.RefreshIntervalMinutes = refreshMins
		}
		if item.CacheTTLSeconds != nil && ttl > 0 {
			in.CacheTTLSeconds = ttl
		}
		if len(resolvedCreds) > 0 {
			in.Credentials = resolvedCreds
		}
		if hasRevalSpec {
			if resolvedReval == "" {
				in.ClearRevalidateSecret = true
			} else {
				in.RevalidateSecret = resolvedReval
			}
		}

		if !dryRun {
			if _, err := e.External.Update(existing.ID, in); err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: slug, Error: err.Error()})
				continue
			}
		}
		rec := ChangeRecord{Action: ActionUpdate, Resource: "external_source", Key: slug, Diff: diff}
		res.add(rec)
		e.recordAudit(dryRun, rec)
	}

	if spec.Prune {
		for _, s := range existingList {
			if !desiredSlugs[s.Slug] {
				if !dryRun {
					if err := e.External.Delete(s.ID); err != nil {
						res.add(ChangeRecord{Action: ActionError, Resource: "external_source", Key: s.Slug, Error: err.Error()})
						continue
					}
				}
				rec := ChangeRecord{Action: ActionDelete, Resource: "external_source", Key: s.Slug}
				res.add(rec)
				e.recordAudit(dryRun, rec)
			}
		}
	}
}

func (e *Engine) getPostExternalRef(postID string) (string, string, error) {
	if e.DB == nil {
		return "", "", nil
	}
	var src, id sql.NullString
	err := e.DB.QueryRow(`SELECT external_source, external_id FROM posts WHERE id = ? LIMIT 1`, postID).Scan(&src, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return src.String, id.String, nil
}

func canonicalEqual(a, b any) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return string(ab) == string(bb)
}

func stringMapEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func sortCategoriesParentFirst(items []CategorySpec) []CategorySpec {
	remaining := append([]CategorySpec(nil), items...)
	var out []CategorySpec
	seen := map[string]bool{}
	for len(remaining) > 0 {
		progressed := false
		var next []CategorySpec
		for _, item := range remaining {
			slug := content.Slugify(item.Slug, content.Slugify(item.Name, "category"))
			ps := strings.TrimSpace(item.ParentSlug)
			if ps == "" || seen[content.Slugify(ps, ps)] {
				out = append(out, item)
				seen[slug] = true
				progressed = true
			} else {
				next = append(next, item)
			}
		}
		if !progressed {
			out = append(out, next...)
			break
		}
		remaining = next
	}
	return out
}

func sortPagesParentFirst(items []ContentItemSpec) []ContentItemSpec {
	remaining := append([]ContentItemSpec(nil), items...)
	var out []ContentItemSpec
	seen := map[string]bool{}
	for len(remaining) > 0 {
		progressed := false
		var next []ContentItemSpec
		for _, item := range remaining {
			slug := strings.Trim(strings.TrimSpace(item.Slug), "/")
			if slug == "" {
				slug = content.Slugify(item.Title, "page")
			}
			ps := ""
			if item.ParentSlug != nil {
				ps = strings.Trim(strings.TrimSpace(*item.ParentSlug), "/")
			}
			if ps == "" || seen[ps] {
				out = append(out, item)
				if ps != "" && !strings.HasPrefix(slug, ps+"/") {
					parts := strings.Split(slug, "/")
					seen[ps+"/"+parts[len(parts)-1]] = true
				}
				seen[slug] = true
				progressed = true
			} else {
				next = append(next, item)
			}
		}
		if !progressed {
			out = append(out, next...)
			break
		}
		remaining = next
	}
	return out
}
