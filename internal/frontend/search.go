package frontend

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/search"
)

func (h *Handler) searchService() *search.Service {
	if h.Search != nil {
		return h.Search
	}
	return search.NewService(h.Posts, h.Categories, h.Tags, h.Site, h.External, nil, nil)
}

func parseSearchParams(r *http.Request, locale string, defaultLimit int, allowLimitParam bool) search.Params {
	vals := r.URL.Query()
	scope := strings.TrimSpace(vals.Get("scope"))
	if scope == "" {
		switch strings.ToLower(strings.TrimSpace(vals.Get("type"))) {
		case search.ScopePost:
			scope = search.ScopePost
		case search.ScopePage:
			scope = search.ScopePage
		}
	}
	limit := defaultLimit
	if limit <= 0 {
		limit = search.DefaultLimit
	}
	if allowLimitParam {
		if raw := strings.TrimSpace(vals.Get("limit")); raw != "" {
			if n, ok := parsePositiveInt(raw); ok {
				limit = n
			}
		}
	}
	params, _ := search.NormalizeParams(search.Params{
		Query:    vals.Get("q"),
		Scope:    scope,
		Category: vals.Get("category"),
		Tag:      vals.Get("tag"),
		Parent:   vals.Get("parent"),
		Group:    vals.Get("group"),
		Sort:     vals.Get("sort"),
		Page:     parsePageQuery(r),
		Limit:    limit,
		Locale:   locale,
		NoCount:  allowLimitParam,
	})
	return params
}

func parsePositiveInt(raw string) (int, bool) {
	n := 0
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		n = n*10 + int(ch-'0')
		if n > 1000 {
			return 1000, true
		}
	}
	return n, n > 0
}

func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	locale := i18n.Locale(r.Context())
	if locale == "" {
		locale = h.Site.Info().Language
	}
	perPage := h.Site.Info().PostsPerPage
	if perPage <= 0 {
		perPage = 10
	}
	params := parseSearchParams(r, locale, perPage, false)
	svc := h.searchService()
	res, err := svc.Search(r.Context(), params)
	if err != nil {
		if errors.Is(err, search.ErrBusy) {
			http.Error(w, "Search is busy. Please retry shortly.", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, core.PublicError(h.Config, "Failed to search content", err), http.StatusInternalServerError)
		return
	}
	if res.Source == nil {
		if slug := params.SourceSlug(); slug != "" && h.External != nil {
			if src, gerr := h.External.GetBySlug(slug); gerr == nil {
				res.Source = src
			}
		}
	}

	rc := h.newRenderContext(r, "search", nil, nil)
	rc.Query = params.Query

	itemViews := make([]map[string]any, 0, len(res.Items))
	for _, item := range res.Items {
		itemViews = append(itemViews, searchItemView(item, rc))
	}

	searchableSources := []map[string]any{}
	if h.External != nil {
		if sources, lerr := h.External.ListSearchable(); lerr == nil {
			for _, src := range sources {
				searchableSources = append(searchableSources, h.searchSourceView(src, params, rc))
			}
		}
	}

	sourceResults := []map[string]any{}
	if params.Scope == search.ScopeAll && res.Meta.Provider == "core" {
		groups := svc.SearchSourceGroups(r.Context(), params, 5)
		for _, group := range groups {
			if group.Source == nil {
				continue
			}
			groupItems := make([]map[string]any, 0, len(group.Items))
			for _, item := range group.Items {
				groupItems = append(groupItems, searchItemView(item, rc))
			}
			sourceResults = append(sourceResults, map[string]any{
				"source":   h.searchSourceView(group.Source, params, rc),
				"items":    groupItems,
				"has_more": group.HasMore,
				"total":    group.Total,
				"more_url": searchMoreURL(params, group.Source.Slug, rc),
			})
		}
	}

	activeSource := map[string]any(nil)
	sourceItems := []map[string]any{}
	if params.SourceSlug() != "" {
		if res.Source != nil {
			activeSource = h.searchSourceView(res.Source, params, rc)
		}
		sourceItems = itemViews
	}

	total := res.Total
	if total == 0 && len(res.Items) > 0 {
		total = (params.Page-1)*params.Limit + len(res.Items)
		if res.HasMore {
			total++
		}
	}

	searchType := "all"
	if params.Scope == search.ScopePost || params.Scope == search.ScopePage {
		searchType = params.Scope
	}

	categories := []map[string]any{}
	if h.Categories != nil {
		if list, cerr := h.Categories.ListInLocale(locale); cerr == nil {
			for _, c := range list {
				categories = append(categories, map[string]any{"name": c.Name, "slug": c.Slug})
			}
		}
	}
	tags := []map[string]any{}
	if h.Tags != nil {
		if list, terr := h.Tags.ListInLocale(locale); terr == nil {
			for _, t := range list {
				tags = append(tags, map[string]any{"name": t.Name, "slug": t.Slug})
			}
		}
	}

	baseURL := rc.URL(params.MoreURL(0))
	hasCriteria := params.Query != "" || params.HasNativeFacets() || params.SourceSlug() != ""
	h.renderLayout(w, r, "search.html", map[string]any{
		"body_class":         "search",
		"has_criteria":       hasCriteria,
		"query":              params.Query,
		"query_escaped":      url.QueryEscape(params.Query),
		"search_type":        searchType,
		"scope":              params.Scope,
		"selected_category":  params.Category,
		"selected_tag":       params.Tag,
		"selected_parent":    params.Parent,
		"selected_group":     params.Group,
		"sort":               params.Sort,
		"categories":         categories,
		"tags":               tags,
		"total_items":        total,
		"posts":              itemViews,
		"searchable_sources": searchableSources,
		"source_results":     sourceResults,
		"active_source":      activeSource,
		"source_items":       sourceItems,
		"search_provider":    svc.ProviderName(),
		"breadcrumbs": []map[string]any{
			{"label": "Home", "url": rc.URL("/")},
			{"label": "Search", "url": ""},
		},
		"pagination": buildSearchPagination(params.Page, params.Limit, total, baseURL),
	}, rc, http.StatusOK)
}

func buildSearchPagination(current, perPage, total int, baseURL string) map[string]any {
	if perPage <= 0 {
		perPage = 1
	}
	if current > search.MaxPage {
		current = search.MaxPage
	}
	maxItems := search.MaxPage * perPage
	if total > maxItems {
		total = maxItems
	}
	return buildPaginationQuery(current, perPage, total, baseURL)
}

func searchMoreURL(params search.Params, sourceSlug string, rc *component.RenderContext) string {
	p := params
	p.Scope = search.ScopeSource + sourceSlug
	p.Category = ""
	p.Parent = ""
	return rc.URL(p.MoreURL(0))
}

func (h *Handler) searchSourceView(src *external.Source, params search.Params, rc *component.RenderContext) map[string]any {
	mode := "collection"
	if h.External != nil {
		mode = h.External.ProviderMode(src.Provider)
	}
	vals := params.QueryValues()
	vals.Set("scope", search.ScopeSource+src.Slug)
	vals.Del("category")
	vals.Del("parent")
	encoded := search.EncodeQuery(vals)
	searchURL := rc.URL("/search?" + encoded)
	apiVals := params.QueryValues()
	apiVals.Set("scope", search.ScopeSource+src.Slug)
	apiVals.Del("category")
	apiVals.Del("parent")
	if params.Locale != "" {
		apiVals.Set("locale", params.Locale)
	}
	apiURL := basePathURL(rc, "/api/public/search?"+search.EncodeQuery(apiVals))
	return map[string]any{
		"slug":       src.Slug,
		"name":       src.Name,
		"provider":   src.Provider,
		"mode":       mode,
		"mount_path": src.MountPath,
		"url":        basePathURL(rc, src.MountPath),
		"search_url": searchURL,
		"api_url":    apiURL,
	}
}

func searchItemView(item search.Item, rc *component.RenderContext) map[string]any {
	excerpt := item.Excerpt
	if excerpt == "" {
		excerpt = item.Snippet
	}
	bodyText := item.BodyText
	if bodyText == "" {
		bodyText = item.Snippet
	}
	return map[string]any{
		"id":             item.ID,
		"title":          item.Title,
		"slug":           item.Slug,
		"post_type":      item.Type,
		"type":           item.Type,
		"source_slug":    item.SourceSlug,
		"source_name":    item.SourceName,
		"url":            searchItemURL(item, rc),
		"excerpt":        excerpt,
		"body_text":      bodyText,
		"search_snippet": item.Snippet,
		"date":           item.Date,
		"published_at":   item.Date,
		"group":          item.Group,
		"categories":     item.Categories,
		"tags":           item.Tags,
		"external_url":   item.ExternalURL,
	}
}

func localizeSearchURL(rc *component.RenderContext, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return core.SanitizeSafeURL(raw, false)
	}
	if strings.HasPrefix(raw, "//") {
		return ""
	}
	return rc.URL(raw)
}

func basePathURL(rc *component.RenderContext, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return core.SanitizeSafeURL(raw, false)
	}
	if strings.HasPrefix(raw, "//") {
		return ""
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	bp := ""
	if rc != nil {
		bp = strings.TrimRight(strings.TrimSpace(rc.BasePath), "/")
	}
	if bp == "" || raw == bp || strings.HasPrefix(raw, bp+"/") || strings.HasPrefix(raw, bp+"?") {
		return raw
	}
	return bp + raw
}

func searchItemURL(item search.Item, rc *component.RenderContext) string {
	if item.ResolvedURL {
		raw := strings.TrimSpace(item.URL)
		if raw == "" || strings.HasPrefix(raw, "//") {
			return ""
		}
		return core.SanitizeSafeURL(raw, false)
	}
	if item.Type == "source" {
		return basePathURL(rc, item.URL)
	}
	return localizeSearchURL(rc, item.URL)
}

func (h *Handler) resolvePublicSearchLocale(r *http.Request) (string, bool) {
	def := h.Site.Info().Language
	raw := strings.TrimSpace(r.URL.Query().Get("locale"))
	if raw == "" {
		if loc := i18n.Locale(r.Context()); loc != "" {
			return loc, true
		}
		return def, true
	}
	code := i18n.Normalize(raw)
	if code == "" {
		return "", false
	}
	if code == def {
		return def, true
	}
	locales, err := h.Site.PublicLocales()
	if err != nil {
		return "", false
	}
	for _, loc := range locales {
		if loc.Code == code && loc.Active {
			return code, true
		}
	}
	return "", false
}

func (h *Handler) publicURLForLocale(r *http.Request, path, locale string) string {
	return core.URL(r.Context(), content.LocalizedPath(path, locale, h.Site.Info().Language))
}

func (h *Handler) handlePublicSearchAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Cache-Control", "public, max-age=60")

	if !h.allowPublicSearchRequest(r) {
		w.WriteHeader(http.StatusForbidden)
		if err := json.NewEncoder(w).Encode(map[string]any{"error": "forbidden"}); err != nil {
			slog.Debug("write public search forbidden response failed", "err", err)
		}
		return
	}

	locale, ok := h.resolvePublicSearchLocale(r)
	if !ok {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusBadRequest)
		if encErr := json.NewEncoder(w).Encode(map[string]any{"error": "invalid_locale"}); encErr != nil {
			slog.Debug("write public search invalid locale response failed", "err", encErr)
		}
		return
	}
	params := parseSearchParams(r, locale, search.DefaultLimit, true)
	params.NoCount = true
	res, err := h.searchService().Search(r.Context(), params)
	if err != nil {
		if errors.Is(err, search.ErrBusy) {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			if encErr := json.NewEncoder(w).Encode(map[string]any{"error": "search_busy"}); encErr != nil {
				slog.Debug("write public search busy response failed", "err", encErr)
			}
			return
		}
		slog.Warn("public search API failed", "err", err)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusInternalServerError)
		if encErr := json.NewEncoder(w).Encode(map[string]any{"error": "search_failed"}); encErr != nil {
			slog.Debug("write public search error response failed", "err", encErr)
		}
		return
	}

	rc := h.newRenderContext(r, "search", nil, nil)
	rc.Locale = locale
	rc.Query = params.Query
	items := make([]map[string]any, 0, len(res.Items))
	for _, item := range res.Items {
		categories := item.Categories
		if categories == nil {
			categories = []string{}
		}
		tags := item.Tags
		if tags == nil {
			tags = []string{}
		}
		items = append(items, map[string]any{
			"id":          item.ID,
			"type":        item.Type,
			"source_slug": item.SourceSlug,
			"source_name": item.SourceName,
			"title":       item.Title,
			"url":         searchItemURL(item, rc),
			"snippet":     item.Snippet,
			"date":        item.Date,
			"group":       item.Group,
			"categories":  categories,
			"tags":        tags,
		})
	}
	response := map[string]any{
		"query":    res.Query,
		"scope":    res.Scope,
		"page":     res.Page,
		"limit":    res.Limit,
		"has_more": res.HasMore,
		"more_url": h.publicURLForLocale(r, params.MoreURL(0), locale),
		"meta":     res.Meta,
		"items":    items,
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		slog.Debug("write public search response failed", "err", err)
	}
}

func (h *Handler) allowPublicSearchRequest(r *http.Request) bool {
	if h.Site != nil && h.Site.GetBool("search.public_api_allow_cross_origin", false) {
		return true
	}
	if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site != "" {
		return site == "same-origin"
	}
	hostMatches := func(raw string) (matched, present bool) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return false, false
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return false, true
		}
		return strings.EqualFold(u.Host, r.Host), true
	}
	if matched, present := hostMatches(r.Header.Get("Origin")); present {
		return matched
	}
	if matched, present := hostMatches(r.Header.Get("Referer")); present {
		return matched
	}
	return false
}
