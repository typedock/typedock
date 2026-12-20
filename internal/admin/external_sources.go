package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/external"
)

func (h *Handler) registerExternalSourceRoutes(
	mux *http.ServeMux,
	requirePerm func(string, http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/external-sources", requirePerm("external_sources:manage", h.handleExternalSourcesIndex))
	mux.Handle("GET /admin/external-sources/new", requirePerm("external_sources:manage", h.handleExternalSourceNew))
	mux.Handle("POST /admin/external-sources", requirePerm("external_sources:manage", h.handleExternalSourceCreate))
	mux.Handle("POST /admin/external-sources/test-draft", requirePerm("external_sources:manage", h.handleExternalSourceTestDraft))
	mux.Handle("GET /admin/external-sources/{id}/edit", requirePerm("external_sources:manage", h.handleExternalSourceEdit))
	mux.Handle("POST /admin/external-sources/{id}", requirePerm("external_sources:manage", h.handleExternalSourceUpdate))
	mux.Handle("POST /admin/external-sources/{id}/test", requirePerm("external_sources:manage", h.handleExternalSourceTest))
	mux.Handle("POST /admin/external-sources/{id}/warm", requirePerm("external_sources:manage", h.handleExternalSourceWarm))
	mux.Handle("POST /admin/external-sources/{id}/clear-cache", requirePerm("external_sources:manage", h.handleExternalSourceClearCache))
	mux.Handle("POST /admin/external-sources/{id}/delete", requirePerm("external_sources:manage", h.handleExternalSourceDelete))
}

func (h *Handler) handleExternalSourcesIndex(w http.ResponseWriter, r *http.Request) {
	type sourceRow struct {
		Source            *external.Source
		ProviderLabel     string
		ProviderMode      string
		ProviderPluginID  string
		ProviderMissing   bool
		HasRevalidateAuth bool
	}

	var (
		rows      []sourceRow
		providers []external.ProviderInfo
	)
	if h.External != nil {
		providers = h.External.ProviderInfos()
		infoByKey := make(map[string]external.ProviderInfo, len(providers))
		for _, p := range providers {
			infoByKey[p.Key] = p
		}
		sources, _ := h.External.List()
		for _, src := range sources {
			row := sourceRow{
				Source:            src,
				ProviderLabel:     src.Provider,
				ProviderMode:      external.ModeCollection,
				HasRevalidateAuth: src.HasRevalidateSecret(),
			}
			if info, ok := infoByKey[src.Provider]; ok {
				row.ProviderLabel = info.Label
				row.ProviderMode = info.Mode
				row.ProviderPluginID = info.PluginID
			} else {
				row.ProviderMissing = true
			}
			rows = append(rows, row)
		}
	}

	h.render(w, r, "external_sources_index.html", "external-sources", map[string]any{
		"source_rows": rows,
		"providers":   providers,
	})
}

func (h *Handler) renderExternalSourceForm(w http.ResponseWriter, r *http.Request, src *external.Source) {
	var providers []external.ProviderInfo
	if h.External != nil {
		providers = h.External.ProviderInfos()
	}
	providersJSON, _ := json.Marshal(providers)

	cfgJSON := "{}"
	mapJSON := "{}"
	if src != nil {
		if b, err := json.Marshal(src.Config); err == nil {
			cfgJSON = string(b)
		}
		if b, err := json.Marshal(src.FieldMapping); err == nil {
			mapJSON = string(b)
		}
	}

	revalidateURL := ""
	if src != nil && src.Slug != "" {
		revalidateURL = core.RequestOrigin(r) + core.URL(r.Context(), "/api/v1/sources/"+src.Slug+"/revalidate")
	}

	h.render(w, r, "external_sources_form.html", "external-sources", map[string]any{
		"source":              src,
		"is_edit":             src != nil,
		"providers":           providers,
		"providers_json":      string(providersJSON),
		"source_config_json":  cfgJSON,
		"source_mapping_json": mapJSON,
		"revalidate_url":      revalidateURL,
	})
}

func (h *Handler) handleExternalSourceNew(w http.ResponseWriter, r *http.Request) {
	h.renderExternalSourceForm(w, r, nil)
}

func (h *Handler) handleExternalSourceEdit(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		setFlash(w, r, "error", "External source service is not enabled.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}
	src, err := h.External.GetByID(r.PathValue("id"))
	if err != nil || src == nil {
		setFlash(w, r, "error", "External source not found.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}
	h.renderExternalSourceForm(w, r, src)
}

func (h *Handler) parseExternalSourceForm(r *http.Request, isEdit bool) (external.SourceInput, error) {
	_ = r.ParseForm()
	provider := strings.TrimSpace(r.FormValue("provider"))

	// 1. Parse optional raw JSON config, then overlay schema-driven config[key] fields
	cfgMap := map[string]string{}
	if raw := strings.TrimSpace(r.FormValue("config_json")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfgMap); err != nil {
			return external.SourceInput{}, fmt.Errorf("invalid config JSON: %w", err)
		}
	}
	for k, vals := range r.Form {
		if strings.HasPrefix(k, "config[") && strings.HasSuffix(k, "]") && len(vals) > 0 {
			fieldKey := strings.TrimSpace(k[len("config[") : len(k)-1])
			if fieldKey == "" {
				continue
			}
			val := strings.TrimSpace(vals[0])
			if val == "" {
				delete(cfgMap, fieldKey)
			} else {
				cfgMap[fieldKey] = val
			}
		}
	}
	// Convenience fallback for legacy/simple form submissions
	if ep := strings.TrimSpace(r.FormValue("endpoint_url")); ep != "" {
		switch provider {
		case "generic_json":
			if cfgMap["endpoint"] == "" {
				cfgMap["endpoint"] = ep
			}
		case "github_docs":
			if cfgMap["repo"] == "" {
				cfgMap["repo"] = ep
			}
		default:
			if cfgMap["url"] == "" {
				cfgMap["url"] = ep
			}
		}
	}

	// 2. Field mapping JSON
	mapFields := map[string]string{}
	if raw := strings.TrimSpace(r.FormValue("mapping_json")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &mapFields); err != nil {
			return external.SourceInput{}, fmt.Errorf("invalid field mapping JSON: %w", err)
		}
	}

	// 3. Schema-driven cred[key] inputs (+ legacy credential_token fallback)
	creds := map[string]string{}
	for k, vals := range r.Form {
		if strings.HasPrefix(k, "cred[") && strings.HasSuffix(k, "]") && len(vals) > 0 {
			fieldKey := strings.TrimSpace(k[len("cred[") : len(k)-1])
			val := strings.TrimSpace(vals[0])
			if fieldKey != "" && val != "" {
				creds[fieldKey] = val
			}
		}
	}
	if tok := strings.TrimSpace(r.FormValue("credential_token")); tok != "" {
		if creds["bearer_token"] == "" {
			creds["bearer_token"] = tok
		}
		if creds["token"] == "" {
			creds["token"] = tok
		}
	}

	ttl, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("cache_ttl_seconds")))
	if ttl <= 0 {
		ttl = 600
	}
	refreshInterval, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("refresh_interval_minutes")))
	if refreshInterval < 0 {
		refreshInterval = 0
	}

	var includeSitemap *bool
	if r.Form.Has("include_in_sitemap_present") || r.Form.Has("include_in_sitemap") {
		rawSM := strings.ToLower(strings.TrimSpace(r.FormValue("include_in_sitemap")))
		v := rawSM == "1" || rawSM == "true" || rawSM == "on" || rawSM == "yes"
		includeSitemap = &v
	}
	var searchable *bool
	if r.Form.Has("searchable_present") || r.Form.Has("searchable") {
		rawSearchable := strings.ToLower(strings.TrimSpace(r.FormValue("searchable")))
		v := rawSearchable == "1" || rawSearchable == "true" || rawSearchable == "on" || rawSearchable == "yes"
		searchable = &v
	}

	status := strings.TrimSpace(r.FormValue("status"))
	if status != "disabled" {
		status = "active"
	}

	postsArchiveSlug := ""
	if h.Site != nil {
		postsArchiveSlug = h.Site.Info().PostsArchiveSlug
	}

	clearCreds := r.FormValue("clear_credentials") == "1"
	clearSecret := r.FormValue("clear_revalidate_secret") == "1"

	return external.SourceInput{
		Name:                    strings.TrimSpace(r.FormValue("name")),
		Slug:                    strings.TrimSpace(r.FormValue("slug")),
		Description:             strings.TrimSpace(r.FormValue("description")),
		Provider:                provider,
		Status:                  status,
		MountPath:               strings.TrimSpace(r.FormValue("mount_path")),
		Searchable:              searchable,
		IncludeInSitemap:        includeSitemap,
		RefreshIntervalMinutes:  refreshInterval,
		RevalidateSecret:        strings.TrimSpace(r.FormValue("revalidate_secret")),
		KeepRevalidateSecret:    isEdit && !clearSecret,
		ClearRevalidateSecret:   clearSecret,
		Config:                  cfgMap,
		FieldMapping:            mapFields,
		Credentials:             creds,
		KeepExistingCredentials: isEdit && !clearCreds,
		ClearCredentials:        clearCreds,
		DetailTemplate:          strings.TrimSpace(r.FormValue("detail_template")),
		CacheTTLSeconds:         ttl,
		PostsArchiveSlug:        postsArchiveSlug,
	}, nil
}

func (h *Handler) handleExternalSourceCreate(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		setFlash(w, r, "error", "External source service is not enabled.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}

	in, err := h.parseExternalSourceForm(r, false)
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources/new"), http.StatusFound)
		return
	}

	src, err := h.External.Create(in)
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Failed to create external source: %v", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources/new"), http.StatusFound)
		return
	}

	if src.IsMounted() {
		setFlash(w, r, "success", fmt.Sprintf("External source %q created (mounted at %s).", src.Name, src.MountPath))
	} else {
		setFlash(w, r, "success", fmt.Sprintf("External source %q created (component-only, slug: %s).", src.Name, src.Slug))
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources/"+src.ID+"/edit"), http.StatusFound)
}

func (h *Handler) handleExternalSourceUpdate(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		setFlash(w, r, "error", "External source service is not enabled.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}
	id := r.PathValue("id")
	in, err := h.parseExternalSourceForm(r, true)
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources/"+id+"/edit"), http.StatusFound)
		return
	}

	src, err := h.External.Update(id, in)
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Failed to update external source: %v", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources/"+id+"/edit"), http.StatusFound)
		return
	}

	setFlash(w, r, "success", fmt.Sprintf("External source %q updated.", src.Name))
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources/"+src.ID+"/edit"), http.StatusFound)
}

func (h *Handler) handleExternalSourceTestDraft(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":         false,
			"error_kind": "config",
			"error":      "External source service is not enabled.",
		})
		return
	}
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":         false,
			"error_kind": "config",
			"error":      "Invalid form data: " + err.Error(),
		})
		return
	}
	existingID := strings.TrimSpace(r.FormValue("source_id"))
	in, err := h.parseExternalSourceForm(r, existingID != "")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":         false,
			"error_kind": "config",
			"error":      err.Error(),
		})
		return
	}
	res, err := h.External.TestDraft(r.Context(), existingID, in)
	if err != nil {
		kind := "connection"
		if external.IsResponseFormatError(err) {
			kind = "mapping"
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":         false,
			"error_kind": kind,
			"error":      err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"count":        res.Count,
		"sample_title": res.SampleTitle,
		"sample_slug":  res.SampleSlug,
		"sample_keys":  res.SampleKeys,
		"warning":      res.Warning,
	})
}

func (h *Handler) handleExternalSourceTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	count, err := h.External.TestSource(id)
	if err != nil {
		prefix := "Connection test failed"
		if external.IsResponseFormatError(err) {
			prefix = "Item mapping / format test failed"
		}
		setFlash(w, r, "error", fmt.Sprintf("%s: %v", prefix, err))
	} else {
		setFlash(w, r, "success", fmt.Sprintf("Connection succeeded! Fetched %d item(s).", count))
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
}

func (h *Handler) handleExternalSourceWarm(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}
	src, err := h.External.GetByID(r.PathValue("id"))
	if err != nil || src == nil {
		setFlash(w, r, "error", "External source not found.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}
	count, err := h.External.WarmSource(src.Slug)
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Cache refresh failed: %v", err))
	} else {
		setFlash(w, r, "success", fmt.Sprintf("Refreshed %q (%d item(s) cached).", src.Name, count))
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
}

func (h *Handler) handleExternalSourceClearCache(w http.ResponseWriter, r *http.Request) {
	if h.External != nil {
		if id := r.PathValue("id"); id != "" {
			if src, err := h.External.GetByID(id); err == nil && src != nil {
				h.External.ClearSourceCache(src.Slug)
			} else {
				h.External.ClearCache()
			}
		} else {
			h.External.ClearCache()
		}
	}
	setFlash(w, r, "success", "External source cache cleared.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
}

func (h *Handler) handleExternalSourceDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.External.Delete(id); err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Delete failed: %v", err))
	} else {
		setFlash(w, r, "success", "External source deleted.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
}
