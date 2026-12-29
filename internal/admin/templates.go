package admin

import (
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"github.com/flosch/pongo2/v6"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
)

//go:embed templates/*.html
var embeddedTemplates embed.FS

type templateEngine struct {
	set   *pongo2.TemplateSet
	mu    sync.RWMutex
	cache map[string]*pongo2.Template
}

func newTemplateEngine() (*templateEngine, error) {
	sub, err := fs.Sub(embeddedTemplates, "templates")
	if err != nil {
		return nil, err
	}
	set := pongo2.NewSet("admin", pongo2.NewFSLoader(sub))
	return &templateEngine{
		set:   set,
		cache: make(map[string]*pongo2.Template),
	}, nil
}

func (te *templateEngine) get(name string) (*pongo2.Template, error) {
	te.mu.RLock()
	tpl, ok := te.cache[name]
	te.mu.RUnlock()
	if ok {
		return tpl, nil
	}
	tpl, err := te.set.FromFile(name)
	if err != nil {
		return nil, err
	}
	te.mu.Lock()
	te.cache[name] = tpl
	te.mu.Unlock()
	return tpl, nil
}

func splitFormattedTime(formatted string) (string, string) {
	parts := strings.SplitN(strings.TrimSpace(formatted), " ", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return formatted, ""
}

func formatBytesHuman(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		kb := (n + 512) / 1024
		return fmt.Sprintf("%d KB", kb)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	default:
		return fmt.Sprintf("%.1f GB", float64(n)/(1024*1024*1024))
	}
}

func truncateFilenameMiddle(name string, maxRunes int) string {
	if maxRunes <= 6 {
		return name
	}
	runes := []rune(name)
	if len(runes) <= maxRunes {
		return name
	}
	ext := filepath.Ext(name)
	extRunes := []rune(ext)
	if len(extRunes) > 0 && len(extRunes) < maxRunes-4 {
		baseRunes := runes[:len(runes)-len(extRunes)]
		avail := maxRunes - len(extRunes) - 1 // 1 for ellipsis
		head := (avail * 2) / 3
		if head < 2 {
			head = 2
		}
		tail := avail - head
		if tail < 1 {
			tail = 1
			head = avail - tail
		}
		if head+tail < len(baseRunes) {
			return string(baseRunes[:head]) + "…" + string(baseRunes[len(baseRunes)-tail:]) + ext
		}
	}
	head := (maxRunes - 1) / 2
	tail := maxRunes - 1 - head
	return string(runes[:head]) + "…" + string(runes[len(runes)-tail:])
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, tplName, activeNav string, data map[string]any) {
	h.renderStatus(w, r, http.StatusOK, tplName, activeNav, data)
}

func (h *Handler) renderStatus(w http.ResponseWriter, r *http.Request, status int, tplName, activeNav string, data map[string]any) {
	tpl, err := h.tpl.get(tplName)
	if err != nil {
		http.Error(w, fmt.Sprintf("admin template error: %v", err), http.StatusInternalServerError)
		return
	}

	siteInfo := h.Site.Info()
	supported := h.locales.languages()
	adminLocale := resolveAdminLocale(r, siteInfo.AdminLocale, supported)
	translate := h.locales.translator(adminLocale)
	user := auth.CurrentUser(r.Context())
	preferredLocale := ""
	if user != nil {
		preferredLocale = user.AdminLocale
		if preferredLocale == "" && supported[siteInfo.AdminLocale] != "" {
			preferredLocale = siteInfo.AdminLocale
		}
	}
	initial := "A"
	if user != nil && user.Name != "" {
		initial = strings.ToUpper(string([]rune(user.Name)[0:1]))
	}
	flashSuccess, flashError := popFlash(w, r)
	hideSidebar, _ := data["hide_sidebar"].(bool)
	canManageUpdates := !hideSidebar && user != nil && auth.Can(user, "settings:manage") && (!user.TwoFactorEnabled || auth.TwoFactorVerified(r.Context()))
	updateCheckOnLogin := false
	if canManageUpdates {
		updateCheckOnLogin = popUpdateCheckPendingCookie(w, r)
	}

	var pluginAdminMenu any
	if h.Plugins != nil {
		pluginAdminMenu = h.Plugins.AdminMenu()
	}

	currentURI := core.URL(r.Context(), r.URL.Path)
	if r.URL.RawQuery != "" {
		currentURI += "?" + r.URL.RawQuery
	}

	publicDir := ""
	if h.Config != nil {
		publicDir = h.Config.PublicDir
	}

	ctx := pongo2.Context{
		"site": map[string]any{
			"name":                siteInfo.Name,
			"description":         siteInfo.Description,
			"locale":              siteInfo.Language,
			"timezone":            siteInfo.Timezone,
			"home_mode":           siteInfo.HomeMode,
			"home_page_id":        siteInfo.HomePageID,
			"posts_archive_slug":  siteInfo.PostsArchiveSlug,
			"posts_archive_label": siteInfo.PostsArchiveLabel,
			"post_permalink_mode": siteInfo.PostPermalinkMode,
			"posts_per_page":      siteInfo.PostsPerPage,
			"favicon_media_id":    siteInfo.FaviconMediaID,
			"favicon_url":         siteInfo.FaviconURL,
			"embed_allowed_hosts": siteInfo.EmbedAllowedHosts,
		},
		"base_path":               core.BasePath(r.Context()),
		"admin_locale":            adminLocale,
		"supported_admin_locales": localeOptions(supported),
		"preferred_admin_locale":  preferredLocale,
		"current_uri":             currentURI,
		"current_user":            user,
		"current_user_initial":    initial,
		"csrf_token":              auth.CSRFToken(r.Context()),
		"active_nav":              activeNav,
		"flash_success":           flashSuccess,
		"flash_error":             flashError,
		"can_manage_updates":      canManageUpdates,
		"update_check_on_login":   updateCheckOnLogin,
		"current_version":         core.Version,
		"plugin_admin_menu":       pluginAdminMenu,
		"can": func(perm string) bool {
			return auth.Can(user, perm)
		},
		"url": func(p string) string {
			return core.URL(r.Context(), p)
		},
		"asset": func(p string) string {
			u := core.URL(r.Context(), p)
			if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") || strings.HasPrefix(p, "//") {
				return u
			}
			return core.AppendVersionQuery(u, core.SafeAssetVersion(publicDir, p))
		},
		"t": func(key string) string {
			return translate.Text(key, nil)
		},
		"status_label": func(status string) string {
			switch status {
			case "published":
				return translate.Text("list.published", nil)
			case "draft":
				return translate.Text("list.draft", nil)
			case "scheduled":
				return translate.Text("list.scheduled", nil)
			case "trash":
				return translate.Text("list.trash", nil)
			default:
				return status
			}
		},
		"format_time": func(utcStr string) string {
			return core.FormatInZone(utcStr, siteInfo.Timezone)
		},
		"format_date": func(utcStr string) string {
			d, _ := splitFormattedTime(core.FormatInZone(utcStr, siteInfo.Timezone))
			return d
		},
		"format_clock": func(utcStr string) string {
			_, c := splitFormattedTime(core.FormatInZone(utcStr, siteInfo.Timezone))
			return c
		},
		"format_bytes": func(n int64) string {
			return formatBytesHuman(n)
		},
		"truncate_filename": func(name string) string {
			return truncateFilenameMiddle(name, 26)
		},
	}
	for k, v := range data {
		ctx[k] = v
	}

	out, err := tpl.Execute(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("admin template execute error: %v", err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Cookie")
	w.Header().Add("Vary", "Accept-Language")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(out))
}
