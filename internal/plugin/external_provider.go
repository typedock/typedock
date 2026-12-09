package plugin

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dop251/goja"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/external"
)

const (
	// SourceProviderJSTimeout is the CPU execution budget for JS source provider callbacks
	// (network I/O in api.fetch and DB writes in api.updateCredentials pause this timer).
	SourceProviderJSTimeout = 2 * time.Second
	// SourceProviderMaxWallTime is the hard total wall-clock ceiling for JS source provider callbacks.
	SourceProviderMaxWallTime = 60 * time.Second
)

type jsSourceProvider struct {
	rt            *JSRuntime
	info          external.ProviderInfo
	fetchListFn   goja.Callable
	fetchDetailFn goja.Callable
}

type jsSourceProviderWithSitemap struct {
	*jsSourceProvider
	fetchSitemapFn goja.Callable
}

func (p *jsSourceProvider) Info() external.ProviderInfo {
	return p.info
}

func (p *jsSourceProvider) FetchList(pctx *external.ProviderContext, q external.QueryParams) (*external.ListResult, error) {
	var result *external.ListResult
	err := p.rt.withBudgets(SourceProviderJSTimeout, SourceProviderMaxWallTime, func() error {
		apiObj := p.buildAPI(pctx)
		queryArg := map[string]any{
			"page":     q.Page,
			"per_page": q.PerPage,
			"perPage":  q.PerPage,
			"group":    q.Group,
			"tag":      q.Tag,
			"search":   q.Search,
			"sort":     q.Sort,
			"filters":  q.Filters,
		}
		val, callErr := p.fetchListFn(goja.Undefined(), p.rt.vm.ToValue(apiObj), p.rt.vm.ToValue(queryArg))
		if callErr != nil {
			return callErr
		}
		if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
			result = &external.ListResult{Items: []external.Item{}, Page: max(1, q.Page), PerPage: q.PerPage}
			return nil
		}
		result = parseJSListResult(val.Export(), q)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("plugin source provider %q fetchList: %w", p.info.Key, err)
	}
	return result, nil
}

func (p *jsSourceProvider) FetchDetail(pctx *external.ProviderContext, itemPath string) (*external.Item, error) {
	if p.fetchDetailFn == nil {
		res, err := p.FetchList(pctx, external.QueryParams{Page: 1, PerPage: 0})
		if err != nil || res == nil {
			return nil, err
		}
		clean := external.SanitizeItemPath(itemPath)
		for i := range res.Items {
			if res.Items[i].EffectivePath() == clean || res.Items[i].Slug == clean || res.Items[i].ID == clean {
				cp := res.Items[i]
				return &cp, nil
			}
		}
		return nil, nil
	}

	var item *external.Item
	err := p.rt.withBudgets(SourceProviderJSTimeout, SourceProviderMaxWallTime, func() error {
		apiObj := p.buildAPI(pctx)
		val, callErr := p.fetchDetailFn(goja.Undefined(), p.rt.vm.ToValue(apiObj), p.rt.vm.ToValue(itemPath))
		if callErr != nil {
			return callErr
		}
		if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
			return nil
		}
		if m, ok := val.Export().(map[string]any); ok {
			it := parseJSItem(m, 0)
			item = &it
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("plugin source provider %q fetchDetail: %w", p.info.Key, err)
	}
	return item, nil
}

func (p *jsSourceProviderWithSitemap) FetchSitemap(pctx *external.ProviderContext) ([]external.SitemapEntry, error) {
	var entries []external.SitemapEntry
	err := p.rt.withBudgets(SourceProviderJSTimeout, SourceProviderMaxWallTime, func() error {
		apiObj := p.buildAPI(pctx)
		val, callErr := p.fetchSitemapFn(goja.Undefined(), p.rt.vm.ToValue(apiObj))
		if callErr != nil {
			return callErr
		}
		if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
			return nil
		}
		arr, ok := val.Export().([]any)
		if !ok {
			return nil
		}
		entries = make([]external.SitemapEntry, 0, len(arr))
		for _, el := range arr {
			switch v := el.(type) {
			case string:
				entries = append(entries, external.SitemapEntry{Path: external.SanitizeItemPath(v)})
			case map[string]any:
				entries = append(entries, external.SitemapEntry{
					Path:    external.SanitizeItemPath(jsStr(v, "path", "slug")),
					LastMod: jsStr(v, "lastmod", "updated_at"),
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("plugin source provider %q fetchSitemap: %w", p.info.Key, err)
	}
	return entries, nil
}

func (p *jsSourceProvider) buildAPI(pctx *external.ProviderContext) map[string]any {
	srcMap := map[string]any{}
	if pctx.Source != nil {
		srcMap = map[string]any{
			"id":         pctx.Source.ID,
			"slug":       pctx.Source.Slug,
			"name":       pctx.Source.Name,
			"provider":   pctx.Source.Provider,
			"mount_path": pctx.Source.MountPath,
		}
	}

	return map[string]any{
		"source":          srcMap,
		"basePath":        pctx.BasePath,
		"mountPath":       pctx.MountPath,
		"publicMountPath": pctx.PublicMountPath,
		"publicURL": func(path string) string {
			return external.JoinBasePath(pctx.BasePath, path)
		},
		"config":       pctx.Config,
		"credentials":  pctx.Credentials,
		"fieldMapping": pctx.FieldMapping,
		"fetch": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) < 1 || goja.IsUndefined(call.Arguments[0]) || goja.IsNull(call.Arguments[0]) {
				panic(p.rt.vm.NewTypeError("api.fetch requires a URL string or request options object"))
			}
			req := external.FetchRequest{
				Method:  http.MethodGet,
				Headers: map[string]string{},
			}
			first := call.Arguments[0].Export()
			switch v := first.(type) {
			case string:
				req.URL = strings.TrimSpace(v)
				if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
					if hm, ok := call.Arguments[1].Export().(map[string]any); ok {
						for hk, hv := range hm {
							if hv != nil {
								req.Headers[hk] = fmt.Sprint(hv)
							}
						}
					}
				}
			case map[string]any:
				req.URL = strings.TrimSpace(jsStr(v, "url"))
				if m := strings.TrimSpace(jsStr(v, "method")); m != "" {
					req.Method = strings.ToUpper(m)
				}
				req.Accept = strings.TrimSpace(jsStr(v, "accept"))
				if hm, ok := v["headers"].(map[string]any); ok {
					for hk, hv := range hm {
						if hv != nil {
							req.Headers[hk] = fmt.Sprint(hv)
						}
					}
				}
				if bodyVal, exists := v["body"]; exists && bodyVal != nil {
					switch bv := bodyVal.(type) {
					case string:
						req.Body = []byte(bv)
					default:
						if b, err := json.Marshal(bv); err == nil {
							req.Body = b
						}
					}
				}
			default:
				panic(p.rt.vm.NewTypeError("api.fetch first argument must be a URL string or options object"))
			}
			if req.URL == "" {
				panic(p.rt.vm.NewTypeError("api.fetch url is required"))
			}

			var (
				resp     *external.FetchResponse
				fetchErr error
			)
			p.rt.pauseTimerDuring(func() {
				resp, fetchErr = pctx.Fetch(req)
			})
			if fetchErr != nil {
				panic(p.rt.vm.NewGoError(fetchErr))
			}

			bodyStr := string(resp.Body)
			return p.rt.vm.ToValue(map[string]any{
				"status":    resp.Status,
				"ok":        resp.Status >= 200 && resp.Status < 300,
				"body":      bodyStr,
				"headers":   resp.Headers,
				"fromCache": resp.FromCache,
				"stale":     resp.Stale,
				"json": func() any {
					var parsed any
					if err := json.Unmarshal(resp.Body, &parsed); err != nil {
						panic(p.rt.vm.NewGoError(fmt.Errorf("api.fetch resp.json(): %w", err)))
					}
					return parsed
				},
			})
		},
		"updateCredentials": func(patch map[string]any) {
			if pctx.UpdateCredentials == nil || len(patch) == 0 {
				return
			}
			strPatch := make(map[string]string, len(patch))
			for k, v := range patch {
				if v == nil {
					strPatch[k] = ""
				} else {
					strPatch[k] = fmt.Sprint(v)
				}
			}
			var updErr error
			p.rt.pauseTimerDuring(func() {
				updErr = pctx.UpdateCredentials(strPatch)
			})
			if updErr != nil {
				panic(p.rt.vm.NewGoError(updErr))
			}
		},
		"renderMarkdown": func(md string) string {
			return external.RenderMarkdownHTML(md)
		},
		"slugify": func(text string, fallback ...string) string {
			fb := ""
			if len(fallback) > 0 {
				fb = fallback[0]
			}
			return content.Slugify(text, fb)
		},
		"base64Decode": func(s string) string {
			cleaned := strings.NewReplacer("\n", "", "\r", "", " ", "").Replace(s)
			b, err := base64.StdEncoding.DecodeString(cleaned)
			if err != nil {
				panic(p.rt.vm.NewGoError(err))
			}
			return string(b)
		},
		"base64Encode": func(s string) string {
			return base64.StdEncoding.EncodeToString([]byte(s))
		},
	}
}

// registerJSSourceProvider validates and registers a JS source provider from ctx.registerSourceProvider(key, spec).
func (rt *JSRuntime) registerJSSourceProvider(key string, specVal goja.Value) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("registerSourceProvider: key is required")
	}
	if specVal == nil || goja.IsUndefined(specVal) || goja.IsNull(specVal) {
		return errors.New("registerSourceProvider: spec object is required")
	}
	specObj := specVal.ToObject(rt.vm)
	fetchListVal := specObj.Get("fetchList")
	fetchListFn, ok := goja.AssertFunction(fetchListVal)
	if !ok {
		return fmt.Errorf("registerSourceProvider(%q): spec.fetchList function is required", key)
	}
	var fetchDetailFn goja.Callable
	if v := specObj.Get("fetchDetail"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		if fn, ok := goja.AssertFunction(v); ok {
			fetchDetailFn = fn
		}
	}
	var fetchSitemapFn goja.Callable
	if v := specObj.Get("fetchSitemap"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		if fn, ok := goja.AssertFunction(v); ok {
			fetchSitemapFn = fn
		}
	}

	specMap, _ := specVal.Export().(map[string]any)
	label := strings.TrimSpace(jsStr(specMap, "label"))
	if label == "" {
		label = key
	}
	mode := strings.ToLower(strings.TrimSpace(jsStr(specMap, "mode")))
	if mode != external.ModeQuery {
		mode = external.ModeCollection
	}

	info := external.ProviderInfo{
		Key:                  key,
		Label:                label,
		Description:          strings.TrimSpace(jsStr(specMap, "description")),
		Mode:                 mode,
		SupportsFieldMapping: jsBool(specMap, "supportsFieldMapping", "supports_field_mapping"),
		SupportsSitemap:      fetchSitemapFn != nil,
		PluginID:             rt.manifest.Slug,
		ConfigSchema:         parseJSFieldSchemas(firstNonNil(specMap["configSchema"], specMap["config_schema"])),
		CredentialSchema:     parseJSFieldSchemas(firstNonNil(specMap["credentialSchema"], specMap["credential_schema"])),
	}

	base := &jsSourceProvider{
		rt:            rt,
		info:          info,
		fetchListFn:   fetchListFn,
		fetchDetailFn: fetchDetailFn,
	}

	var prov external.Provider = base
	if fetchSitemapFn != nil {
		prov = &jsSourceProviderWithSitemap{
			jsSourceProvider: base,
			fetchSitemapFn:   fetchSitemapFn,
		}
	}
	return rt.manager.registerSourceProvider(rt.manifest.Slug, prov)
}

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

func parseJSFieldSchemas(raw any) []external.FieldSchema {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	out := make([]external.FieldSchema, 0, len(arr))
	for _, el := range arr {
		m, ok := el.(map[string]any)
		if !ok {
			continue
		}
		key := strings.TrimSpace(jsStr(m, "key"))
		if key == "" {
			continue
		}
		label := strings.TrimSpace(jsStr(m, "label"))
		if label == "" {
			label = key
		}
		fType := strings.TrimSpace(jsStr(m, "type"))
		if fType == "" {
			fType = "text"
		}
		fs := external.FieldSchema{
			Key:         key,
			Label:       label,
			Type:        fType,
			Required:    jsBool(m, "required"),
			Placeholder: jsStr(m, "placeholder"),
			Help:        jsStr(m, "help", "hint"),
			Default:     jsStr(m, "default"),
		}
		if optsRaw, ok := m["options"].([]any); ok {
			for _, o := range optsRaw {
				switch ov := o.(type) {
				case string:
					fs.Options = append(fs.Options, external.FieldOption{Value: ov, Label: ov})
				case map[string]any:
					val := jsStr(ov, "value")
					lbl := jsStr(ov, "label")
					if lbl == "" {
						lbl = val
					}
					fs.Options = append(fs.Options, external.FieldOption{Value: val, Label: lbl})
				}
			}
		}
		out = append(out, fs)
	}
	return out
}

func parseJSListResult(exported any, q external.QueryParams) *external.ListResult {
	switch v := exported.(type) {
	case []any:
		items := parseJSItems(v)
		return &external.ListResult{
			Items:   items,
			Total:   len(items),
			Page:    max(1, q.Page),
			PerPage: len(items),
			HasMore: false,
		}
	case map[string]any:
		rawItems, _ := v["items"].([]any)
		items := parseJSItems(rawItems)
		total := jsInt(v, "total")
		if total < len(items) {
			total = len(items)
		}
		page := jsInt(v, "page")
		if page <= 0 {
			page = max(1, q.Page)
		}
		perPage := jsInt(v, "per_page", "perPage")
		if perPage <= 0 {
			perPage = q.PerPage
		}
		hasMore := jsBool(v, "has_more", "hasMore")
		if !hasMore && perPage > 0 && page*perPage < total {
			hasMore = true
		}
		var groups []external.GroupSummary
		if rawGroups, ok := v["groups"].([]any); ok {
			for _, g := range rawGroups {
				if gm, ok := g.(map[string]any); ok {
					k := external.SanitizeItemPath(jsStr(gm, "key", "slug"))
					if k == "" {
						continue
					}
					lbl := jsStr(gm, "label", "name")
					if lbl == "" {
						lbl = k
					}
					groups = append(groups, external.GroupSummary{
						Key:   k,
						Label: lbl,
						Count: jsInt(gm, "count"),
					})
				}
			}
		}
		return &external.ListResult{
			Items:   items,
			Total:   total,
			Page:    page,
			PerPage: perPage,
			HasMore: hasMore,
			Groups:  groups,
		}
	default:
		return &external.ListResult{Items: []external.Item{}, Page: max(1, q.Page)}
	}
}

func parseJSItems(arr []any) []external.Item {
	items := make([]external.Item, 0, len(arr))
	for i, el := range arr {
		m, ok := el.(map[string]any)
		if !ok {
			continue
		}
		items = append(items, parseJSItem(m, i))
	}
	return items
}

func parseJSItem(m map[string]any, idx int) external.Item {
	id := jsStr(m, "id")
	slug := jsStr(m, "slug")
	path := jsStr(m, "path")
	title := jsStr(m, "title")
	if id == "" {
		if path != "" {
			id = path
		} else if slug != "" {
			id = slug
		} else {
			id = strconv.Itoa(idx + 1)
		}
	}
	if slug == "" && path == "" {
		slug = content.Slugify(title, id)
	}

	var tags []string
	if rawTags, ok := m["tags"].([]any); ok {
		for _, t := range rawTags {
			if s := strings.TrimSpace(fmt.Sprint(t)); s != "" {
				tags = append(tags, s)
			}
		}
	}

	meta, _ := m["meta"].(map[string]any)
	raw, _ := m["raw"].(map[string]any)

	return external.NormalizeItem(external.Item{
		ID:          id,
		Slug:        slug,
		Path:        path,
		Title:       title,
		Excerpt:     jsStr(m, "excerpt"),
		BodyHTML:    jsStr(m, "body_html", "bodyHtml"),
		Markdown:    jsStr(m, "markdown"),
		URL:         jsStr(m, "url"),
		Author:      jsStr(m, "author"),
		PublishedAt: jsStr(m, "published_at", "publishedAt"),
		UpdatedAt:   jsStr(m, "updated_at", "updatedAt"),
		ImageURL:    jsStr(m, "image_url", "imageUrl"),
		Group:       jsStr(m, "group"),
		GroupLabel:  jsStr(m, "group_label", "groupLabel"),
		Order:       jsInt(m, "order"),
		Tags:        tags,
		Meta:        meta,
		Raw:         raw,
	})
}

func jsStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s, ok := v.(string); ok {
				return s
			}
			return fmt.Sprint(v)
		}
	}
	return ""
}

func jsInt(m map[string]any, keys ...string) int {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case int:
			return n
		case int64:
			return int(n)
		case float64:
			return int(n)
		case string:
			if p, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
				return p
			}
		}
	}
	return 0
}

func jsBool(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch b := v.(type) {
		case bool:
			return b
		case int:
			return b != 0
		case int64:
			return b != 0
		case float64:
			return b != 0
		case string:
			ls := strings.ToLower(strings.TrimSpace(b))
			return ls == "true" || ls == "1" || ls == "yes"
		}
	}
	return false
}
