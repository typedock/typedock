package frontend

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/external"
)

func (h *Handler) externalSourceErrorMessage(err error) string {
	fallback := "External source temporarily unavailable"
	if external.IsResponseFormatError(err) {
		fallback = "External source item mapping error (check Items JSON Path or Field Mapping in Admin)"
	}
	return core.PublicError(h.Config, fallback, err)
}

// tryServeExternalSource attempts to dispatch reqPath (leading slash, e.g. "/docs/install")
// to a mounted External Source v2. Returns true if the request was handled (including 404/502
// under a matched mount_path), or false if no mounted source matches reqPath.
func (h *Handler) tryServeExternalSource(w http.ResponseWriter, r *http.Request, reqPath string) bool {
	if h.External == nil {
		return false
	}
	src, remainder, err := h.External.MatchMountPath(reqPath)
	if err != nil || src == nil || !src.IsMounted() {
		return false
	}

	// 1. Raw Markdown endpoint: {mount_path}/{path...}.md
	if strings.HasSuffix(strings.ToLower(remainder), ".md") {
		rawItemPath := remainder[:len(remainder)-3]
		h.serveExternalSourceMarkdown(w, r, src, rawItemPath)
		return true
	}

	mode := h.External.ProviderMode(src.Provider)
	q, hasFilters := parseExternalQueryParams(r)

	// 2. Mount root: {mount_path}
	if remainder == "" {
		if mode == external.ModeCollection && !hasFilters {
			_, col, colErr := h.External.FetchCollectionContext(r.Context(), src.Slug)
			if colErr != nil {
				http.Error(w, h.externalSourceErrorMessage(colErr), http.StatusBadGateway)
				return true
			}
			if col != nil {
				if idxItem := findCollectionItem(col.Items, "index"); idxItem != nil {
					h.serveExternalSourceDetailFromCollection(w, r, src, col, idxItem)
					return true
				}
			}
			h.renderExternalSourceList(w, r, src, q, "", col)
			return true
		}
		h.renderExternalSourceList(w, r, src, q, "", nil)
		return true
	}

	// 3. Subpath: {mount_path}/{remainder}
	cleanRem := external.SanitizeItemPath(remainder)
	if cleanRem == "" {
		h.render404(w, r)
		return true
	}

	if mode == external.ModeCollection {
		_, col, colErr := h.External.FetchCollectionContext(r.Context(), src.Slug)
		if colErr != nil {
			http.Error(w, h.externalSourceErrorMessage(colErr), http.StatusBadGateway)
			return true
		}
		if col != nil {
			// 3a. Exact item match in collection
			if matched := findCollectionItem(col.Items, cleanRem); matched != nil {
				h.serveExternalSourceDetailFromCollection(w, r, src, col, matched)
				return true
			}
			// 3b. Group archive match in collection
			if collectionHasGroup(col.Items, cleanRem) {
				q.Group = cleanRem
				h.renderExternalSourceList(w, r, src, q, cleanRem, col)
				return true
			}
		}
		// 3c. Fallback to direct FetchDetail (e.g. provider serves unlisted paths)
		_, detail, detErr := h.External.FetchDetailContext(r.Context(), src.Slug, cleanRem)
		if detErr != nil {
			http.Error(w, h.externalSourceErrorMessage(detErr), http.StatusBadGateway)
			return true
		}
		if detail == nil {
			h.render404(w, r)
			return true
		}
		h.renderExternalSourceDetail(w, r, src, detail, col)
		return true
	}

	// Query mode subpath -> on-demand FetchDetail
	_, detail, detErr := h.External.FetchDetailContext(r.Context(), src.Slug, cleanRem)
	if detErr != nil {
		http.Error(w, h.externalSourceErrorMessage(detErr), http.StatusBadGateway)
		return true
	}
	if detail == nil {
		h.render404(w, r)
		return true
	}
	h.renderExternalSourceDetail(w, r, src, detail, nil)
	return true
}

func (h *Handler) serveExternalSourceMarkdown(w http.ResponseWriter, r *http.Request, src *external.Source, itemPath string) {
	clean := external.SanitizeItemPath(itemPath)
	if clean == "" {
		clean = "index"
	}
	_, item, err := h.External.FetchDetailContext(r.Context(), src.Slug, clean)
	if err != nil {
		http.Error(w, h.externalSourceErrorMessage(err), http.StatusBadGateway)
		return
	}
	if item == nil || strings.TrimSpace(item.Markdown) == "" {
		h.render404(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(item.Markdown))
}

func (h *Handler) serveExternalSourceDetailFromCollection(w http.ResponseWriter, r *http.Request, src *external.Source, col *external.ListResult, colItem *external.Item) {
	_, detail, err := h.External.FetchDetailContext(r.Context(), src.Slug, colItem.EffectivePath())
	if err != nil {
		http.Error(w, h.externalSourceErrorMessage(err), http.StatusBadGateway)
		return
	}
	if detail == nil {
		cp := *colItem
		detail = &cp
	} else {
		// Merge fallback collection metadata if FetchDetail left fields empty
		if detail.Group == "" {
			detail.Group = colItem.Group
		}
		if detail.GroupLabel == "" {
			detail.GroupLabel = colItem.GroupLabel
		}
		if detail.Order == 0 {
			detail.Order = colItem.Order
		}
		if detail.Path == "" {
			detail.Path = colItem.EffectivePath()
		}
		if detail.Title == "" {
			detail.Title = colItem.Title
		}
	}
	h.renderExternalSourceDetail(w, r, src, detail, col)
}

func (h *Handler) renderExternalSourceList(w http.ResponseWriter, r *http.Request, src *external.Source, q external.QueryParams, currentGroup string, preloadedCol *external.ListResult) {
	if q.PerPage <= 0 {
		siteInfo := h.Site.Info()
		if siteInfo.PostsPerPage > 0 {
			q.PerPage = siteInfo.PostsPerPage
		} else {
			q.PerPage = 24
		}
	}
	if currentGroup != "" && q.Group == "" {
		q.Group = currentGroup
	}

	_, res, err := h.External.FetchQueryContext(r.Context(), src.Slug, q)
	if err != nil {
		http.Error(w, h.externalSourceErrorMessage(err), http.StatusBadGateway)
		return
	}
	if res == nil {
		res = &external.ListResult{Items: []external.Item{}, Page: 1, PerPage: q.PerPage}
	}

	rc := h.newRenderContext(r, "archive", nil, nil)
	rc.Query = q.Search

	sourceView := buildSourceView(src, h.External.ProviderMode(src.Provider), rc)
	itemViews := make([]map[string]any, 0, len(res.Items))
	for _, it := range res.Items {
		itemViews = append(itemViews, buildSourceItemView(src, it, rc))
	}

	var allCollectionItems []external.Item
	if preloadedCol != nil {
		allCollectionItems = preloadedCol.Items
	} else if h.External.ProviderMode(src.Provider) == external.ModeCollection {
		if _, c, cerr := h.External.FetchCollectionContext(r.Context(), src.Slug); cerr == nil && c != nil {
			allCollectionItems = c.Items
		}
	}
	groupsView := buildSourceGroupsView(src, allCollectionItems, res.Groups, currentGroup, "", rc)

	archiveTitle := src.Name
	archiveDesc := src.Description
	crumbs := []map[string]any{
		{"label": "Home", "url": rc.URL("/")},
	}
	basePath := src.MountPath
	if currentGroup != "" {
		groupLabel := resolveGroupLabel(currentGroup, groupsView)
		archiveTitle = groupLabel + " — " + src.Name
		crumbs = append(crumbs,
			map[string]any{"label": src.Name, "url": rc.URL(src.MountPath)},
			map[string]any{"label": groupLabel, "url": ""},
		)
		basePath = src.GroupPublicPath(currentGroup)
	} else {
		crumbs = append(crumbs, map[string]any{"label": src.Name, "url": ""})
	}

	paginationBase := buildSourcePaginationBase(rc.URL(basePath), r.URL.Query())
	layout := h.resolveSourceListLayout(src)

	h.renderLayout(w, r, layout, map[string]any{
		"body_class":          "archive external-source external-source-" + src.Slug,
		"archive_title":       archiveTitle,
		"archive_description": archiveDesc,
		"source":              sourceView,
		"items":               itemViews,
		"posts":               itemViews,
		"groups":              groupsView,
		"current_group":       currentGroup,
		"query": map[string]any{
			"page":     res.Page,
			"per_page": res.PerPage,
			"group":    q.Group,
			"tag":      q.Tag,
			"search":   q.Search,
			"sort":     q.Sort,
			"filters":  q.Filters,
			"total":    res.Total,
			"has_more": res.HasMore,
		},
		"breadcrumbs": crumbs,
		"pagination":  buildPaginationQuery(res.Page, max(res.PerPage, 1), res.Total, paginationBase),
	}, rc, http.StatusOK)
}

func (h *Handler) renderExternalSourceDetail(w http.ResponseWriter, r *http.Request, src *external.Source, item *external.Item, col *external.ListResult) {
	rc := h.newRenderContext(r, "page", nil, nil)
	sourceView := buildSourceView(src, h.External.ProviderMode(src.Provider), rc)
	itemView := buildSourceItemView(src, *item, rc)

	var (
		groupsView []map[string]any
		prevItem   map[string]any
		nextItem   map[string]any
	)
	if col != nil {
		groupsView = buildSourceGroupsView(src, col.Items, col.Groups, item.Group, item.EffectivePath(), rc)
		prev, next := findPrevNextItems(col.Items, item.EffectivePath())
		if prev != nil {
			prevItem = buildSourceItemView(src, *prev, rc)
		}
		if next != nil {
			nextItem = buildSourceItemView(src, *next, rc)
		}
	}

	crumbs := []map[string]any{
		{"label": "Home", "url": rc.URL("/")},
		{"label": src.Name, "url": rc.URL(src.MountPath)},
	}
	if g := external.SanitizeItemPath(item.Group); g != "" {
		gLabel := item.GroupLabel
		if gLabel == "" {
			gLabel = resolveGroupLabel(g, groupsView)
		}
		crumbs = append(crumbs, map[string]any{"label": gLabel, "url": rc.URL(src.GroupPublicPath(g))})
	}
	if !strings.EqualFold(item.EffectivePath(), "index") {
		crumbs = append(crumbs, map[string]any{"label": item.Title, "url": ""})
	}

	// Provide a synthetic Post on rc so SEO meta picks up item title/excerpt/image cleanly
	rc.Post = &content.Post{
		Title:       item.Title,
		Excerpt:     item.Excerpt,
		PublishedAt: item.PublishedAt,
		UpdatedAt:   item.UpdatedAt,
		OGImageURL:  item.ImageURL,
		AuthorName:  item.Author,
	}

	layout := h.resolveSourceDetailLayout(src)
	h.renderLayout(w, r, layout, map[string]any{
		"body_class":          "page external-source-detail external-source-" + src.Slug,
		"archive_title":       item.Title,
		"archive_description": item.Excerpt,
		"source":              sourceView,
		"item":                itemView,
		"page":                itemView,
		"post":                itemView,
		"groups":              groupsView,
		"current_group":       item.Group,
		"prev_item":           prevItem,
		"next_item":           nextItem,
		"breadcrumbs":         crumbs,
	}, rc, http.StatusOK)
}

func (h *Handler) resolveSourceListLayout(src *external.Source) string {
	candidates := []string{
		"source-" + src.Slug + "-list.html",
		"source-" + src.Provider + "-list.html",
		"source-list.html",
	}
	for _, cand := range candidates {
		if h.Engine.HasLayout(cand) {
			return cand
		}
	}
	return "archive.html"
}

func (h *Handler) resolveSourceDetailLayout(src *external.Source) string {
	if custom := sanitizeDetailTemplateName(src.DetailTemplate); custom != "" && h.Engine.HasLayout(custom) {
		return custom
	}
	candidates := []string{
		"source-" + src.Slug + "-detail.html",
		"source-" + src.Provider + "-detail.html",
		"source-detail.html",
	}
	for _, cand := range candidates {
		if h.Engine.HasLayout(cand) {
			return cand
		}
	}
	return "page.html"
}

func sanitizeDetailTemplateName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Contains(s, "/") || strings.Contains(s, "\\") || strings.Contains(s, "..") {
		return ""
	}
	if !strings.HasSuffix(strings.ToLower(s), ".html") {
		s += ".html"
	}
	return s
}

func parseExternalQueryParams(r *http.Request) (external.QueryParams, bool) {
	vals := r.URL.Query()
	page := parsePageQuery(r)
	perPage := 0
	if rawPP := strings.TrimSpace(vals.Get("per_page")); rawPP != "" {
		if n, err := strconv.Atoi(rawPP); err == nil && n > 0 {
			perPage = min(n, 100)
		}
	}
	group := strings.TrimSpace(vals.Get("group"))
	tag := strings.TrimSpace(vals.Get("tag"))
	search := strings.TrimSpace(vals.Get("q"))
	if search == "" {
		search = strings.TrimSpace(vals.Get("search"))
	}
	sortBy := strings.TrimSpace(vals.Get("sort"))

	filters := map[string]string{}
	for k, vs := range vals {
		if strings.HasPrefix(k, "f_") && len(vs) > 0 && strings.TrimSpace(vs[0]) != "" {
			filters[strings.TrimPrefix(k, "f_")] = strings.TrimSpace(vs[0])
		}
	}

	hasFilters := page > 1 || group != "" || tag != "" || search != "" || sortBy != "" || len(filters) > 0
	return external.QueryParams{
		Page:    page,
		PerPage: perPage,
		Group:   group,
		Tag:     tag,
		Search:  search,
		Sort:    sortBy,
		Filters: filters,
	}, hasFilters
}

func buildSourcePaginationBase(baseURL string, origQuery url.Values) string {
	q := url.Values{}
	for k, vs := range origQuery {
		if k == "page" {
			continue
		}
		for _, v := range vs {
			if strings.TrimSpace(v) != "" {
				q.Add(k, v)
			}
		}
	}
	if encoded := q.Encode(); encoded != "" {
		return baseURL + "?" + encoded
	}
	return baseURL
}

func buildSourceView(src *external.Source, mode string, rc *component.RenderContext) map[string]any {
	return map[string]any{
		"id":          src.ID,
		"slug":        src.Slug,
		"name":        src.Name,
		"description": src.Description,
		"provider":    src.Provider,
		"mode":        mode,
		"mount_path":  src.MountPath,
		"url":         rc.URL(src.MountPath),
	}
}

func buildSourceItemView(src *external.Source, it external.Item, rc *component.RenderContext) map[string]any {
	shortDate := it.PublishedAt
	if len(shortDate) >= 10 {
		shortDate = shortDate[:10]
	}
	pubPath := src.ItemPublicPath(it)
	mdPath := src.ItemMarkdownPath(it)
	mdURL := ""
	if mdPath != "" {
		mdURL = rc.URL(mdPath)
	}
	return map[string]any{
		"id":            it.ID,
		"title":         it.Title,
		"slug":          it.Slug,
		"path":          it.EffectivePath(),
		"excerpt":       it.Excerpt,
		"body_html":     it.BodyHTML,
		"rendered_body": it.BodyHTML,
		"markdown":      it.Markdown,
		"markdown_url":  mdURL,
		"published_at":  it.PublishedAt,
		"updated_at":    it.UpdatedAt,
		"date":          shortDate,
		"author":        it.Author,
		"author_name":   it.Author,
		"image_url":     core.SanitizeSafeURL(it.ImageURL, false),
		"thumbnail":     core.SanitizeSafeURL(it.ImageURL, false),
		"url":           rc.URL(pubPath),
		"external_url":  core.SanitizeSafeURL(it.URL, false),
		"group":         it.Group,
		"group_label":   it.GroupLabel,
		"order":         it.Order,
		"tags":          it.Tags,
		"meta":          it.Meta,
	}
}

func buildSourceGroupsView(src *external.Source, allItems []external.Item, summaries []external.GroupSummary, activeGroup, activeItemPath string, rc *component.RenderContext) []map[string]any {
	if len(allItems) == 0 && len(summaries) == 0 {
		return nil
	}
	if len(summaries) == 0 && len(allItems) > 0 {
		summaries = external.BuildGroupSummaries(allItems)
	}
	itemsByGroup := map[string][]map[string]any{}
	for _, it := range allItems {
		g := external.SanitizeItemPath(it.Group)
		if g == "" {
			continue
		}
		iv := buildSourceItemView(src, it, rc)
		iv["active"] = activeItemPath != "" && it.EffectivePath() == activeItemPath
		itemsByGroup[g] = append(itemsByGroup[g], iv)
	}

	out := make([]map[string]any, 0, len(summaries))
	for _, s := range summaries {
		gItems := itemsByGroup[s.Key]
		cnt := s.Count
		if cnt == 0 {
			cnt = len(gItems)
		}
		out = append(out, map[string]any{
			"key":    s.Key,
			"label":  s.Label,
			"count":  cnt,
			"url":    rc.URL(src.GroupPublicPath(s.Key)),
			"active": activeGroup != "" && (s.Key == activeGroup || strings.HasPrefix(activeGroup, s.Key+"/")),
			"items":  gItems,
		})
	}
	return out
}

func resolveGroupLabel(groupKey string, groupsView []map[string]any) string {
	for _, g := range groupsView {
		if k, _ := g["key"].(string); k == groupKey {
			if lbl, _ := g["label"].(string); lbl != "" {
				return lbl
			}
		}
	}
	parts := strings.Split(strings.Trim(groupKey, "/"), "/")
	last := parts[len(parts)-1]
	last = strings.ReplaceAll(strings.ReplaceAll(last, "-", " "), "_", " ")
	words := strings.Fields(last)
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

func findCollectionItem(items []external.Item, targetPath string) *external.Item {
	clean := external.SanitizeItemPath(targetPath)
	for i := range items {
		if items[i].EffectivePath() == clean {
			return &items[i]
		}
	}
	for i := range items {
		if items[i].Slug == clean || items[i].ID == clean {
			return &items[i]
		}
	}
	return nil
}

func collectionHasGroup(items []external.Item, groupPath string) bool {
	clean := external.SanitizeItemPath(groupPath)
	for _, it := range items {
		ig := external.SanitizeItemPath(it.Group)
		if ig == clean || strings.HasPrefix(ig, clean+"/") {
			return true
		}
	}
	return false
}

func findPrevNextItems(items []external.Item, currentPath string) (*external.Item, *external.Item) {
	idx := -1
	for i := range items {
		if items[i].EffectivePath() == currentPath {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, nil
	}
	var prev, next *external.Item
	if idx > 0 {
		cp := items[idx-1]
		prev = &cp
	}
	if idx+1 < len(items) {
		cp := items[idx+1]
		next = &cp
	}
	return prev, next
}
