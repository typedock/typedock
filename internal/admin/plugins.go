package admin

import (
	"bytes"
	"io"
	"net/http"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/plugin"
)

func (h *Handler) registerPluginRoutes(
	mux *http.ServeMux,
	requirePerm func(perm string, fn http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/plugins", requirePerm("modules:manage", h.handlePluginsIndex))
	mux.Handle("POST /admin/plugins/upload", requirePerm("modules:manage", h.handlePluginUpload))
	mux.Handle("POST /admin/plugins/{slug}/enable", requirePerm("modules:manage", h.handlePluginEnable))
	mux.Handle("POST /admin/plugins/{slug}/disable", requirePerm("modules:manage", h.handlePluginDisable))
	mux.Handle("GET /admin/plugins/{slug}", requirePerm("modules:manage", h.handlePluginShell))
	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		mux.Handle(method+" /admin/plugins/{slug}/_frame", requirePerm("modules:manage", h.handlePluginFrame))
		mux.Handle(method+" /admin/plugins/{slug}/_frame/{sub...}", requirePerm("modules:manage", h.handlePluginFrame))
	}
}

func (h *Handler) handlePluginsIndex(w http.ResponseWriter, r *http.Request) {
	var all []plugin.PluginInfo
	var modules []plugin.PluginInfo
	var dropins []plugin.PluginInfo
	if h.Plugins != nil {
		all = h.Plugins.List()
		for _, item := range all {
			if item.Manifest.Native {
				modules = append(modules, item)
			} else {
				dropins = append(dropins, item)
			}
		}
	}
	h.render(w, r, "plugins_index.html", "plugins", map[string]any{
		"plugins":         all,
		"builtin_modules": modules,
		"dropin_plugins":  dropins,
	})
}

func (h *Handler) handlePluginEnable(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	slug := r.PathValue("slug")
	kind := "Plugin"
	if man := h.Plugins.ManifestBySlug(slug); man != nil && man.Native {
		kind = "Module"
	}
	if err := h.Plugins.Enable(slug); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", kind+" \""+slug+"\" enabled.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
}

func (h *Handler) handlePluginDisable(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	slug := r.PathValue("slug")
	kind := "Plugin"
	if man := h.Plugins.ManifestBySlug(slug); man != nil && man.Native {
		kind = "Module"
	}
	if err := h.Plugins.Disable(slug); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", kind+" \""+slug+"\" disabled.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
}

func (h *Handler) handlePluginUpload(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	const maxUpload = 20 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		setFlash(w, r, "error", "Failed to parse upload: "+err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	f, hdr, err := r.FormFile("plugin_zip")
	if err != nil {
		setFlash(w, r, "error", "Please select a plugin .zip archive.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
		return
	}
	defer f.Close()

	if !strings.HasSuffix(strings.ToLower(hdr.Filename), ".zip") {
		setFlash(w, r, "error", "Only .zip plugin archives are supported.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
		return
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxUpload+1))
	if err != nil || int64(len(raw)) > maxUpload {
		setFlash(w, r, "error", "Plugin archive exceeds 20 MB limit.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
		return
	}

	man, err := h.Plugins.InstallZip(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		setFlash(w, r, "error", "Plugin install failed: "+err.Error())
	} else {
		setFlash(w, r, "success", "Plugin \""+man.Name+"\" ("+man.Slug+") installed. Enable it below to activate.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
}

func (h *Handler) handlePluginShell(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	slug := r.PathValue("slug")
	man := h.Plugins.ManifestBySlug(slug)
	if man == nil || !h.Plugins.IsEnabled(slug) {
		setFlash(w, r, "error", "Module/Plugin \""+slug+"\" is not enabled.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
		return
	}
	frameURL := core.URL(r.Context(), "/admin/plugins/"+slug+"/_frame/")
	h.render(w, r, "plugin_shell.html", "plugin:"+slug, map[string]any{
		"plugin":    man,
		"frame_url": frameURL,
	})
}

func (h *Handler) handlePluginFrame(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Cookie")
	w.Header().Add("Vary", "Accept-Language")
	locale := h.adminLanguage(r)
	ctx := i18n.WithLocale(r.Context(), locale)
	ctx = i18n.WithTranslator(ctx, h.locales.translator(locale))
	h.Plugins.HandleAdminFrame(w, r.WithContext(ctx))
}
