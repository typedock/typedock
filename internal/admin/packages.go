package admin

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/embed"
	"github.com/typedock/typedock/internal/pkgstore"
)

func (h *Handler) usesPackageStore() bool {
	return h != nil && h.Config != nil && h.Config.UsesPackageStore()
}

func (h *Handler) allowsWebInstaller() bool {
	return h == nil || h.Config == nil || h.Config.AllowsWebInstaller()
}

func (h *Handler) allowsLocalBackup() bool {
	return h == nil || h.Config == nil || h.Config.AllowsLocalBackup()
}

func (h *Handler) allowsSelfUpdate() bool {
	return h == nil || h.Config == nil || h.Config.AllowsSelfUpdate()
}

func (h *Handler) allowsFileRecovery() bool {
	return h == nil || h.Config == nil || h.Config.AllowsFileRecovery()
}

func (h *Handler) runtimeModeName() string {
	if h == nil || h.Config == nil {
		return string(core.ModeStandard)
	}
	return string(h.Config.EffectiveMode())
}

func (h *Handler) readUploadedZip(w http.ResponseWriter, r *http.Request, fieldName string) (raw []byte, err error) {
	maxUpload := pkgstore.MaxZipBytes
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		return nil, fmt.Errorf("failed to parse upload: %w", err)
	}
	if r.MultipartForm != nil {
		defer func() {
			if rmErr := r.MultipartForm.RemoveAll(); rmErr != nil {
				slog.Debug("remove multipart temp files failed", "err", rmErr)
			}
		}()
	}
	f, hdr, err := r.FormFile(fieldName)
	if err != nil {
		return nil, fmt.Errorf("please select a .zip archive")
	}
	defer func() {
		err = errors.Join(err, f.Close())
	}()
	if !strings.HasSuffix(strings.ToLower(hdr.Filename), ".zip") {
		return nil, fmt.Errorf("only .zip archives are supported")
	}
	raw, err = io.ReadAll(io.LimitReader(f, maxUpload+1))
	if err != nil {
		return nil, fmt.Errorf("read uploaded archive: %w", err)
	}
	if int64(len(raw)) > maxUpload {
		return nil, fmt.Errorf("archive exceeds %d MB limit", maxUpload>>20)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("uploaded archive is empty")
	}
	return raw, nil
}

func currentUserID(r *http.Request) string {
	if u := auth.CurrentUser(r.Context()); u != nil {
		return u.ID
	}
	return ""
}

func (h *Handler) runPackageReleaseAction(
	w http.ResponseWriter,
	r *http.Request,
	redirectPath string,
	errPrefix string,
	bumpSync bool,
	clearEmbedCache bool,
	fn func(slug string) (string, error),
) {
	slug := r.PathValue("slug")
	successMsg, err := fn(slug)
	if err != nil {
		setFlash(w, r, "error", errPrefix+": "+err.Error())
	} else {
		if bumpSync && h.Site != nil && h.usesPackageStore() {
			h.Site.BumpSyncGen("packages")
		}
		if clearEmbedCache && h.Embeds != nil {
			h.Embeds.ClearCache()
		}
		setFlash(w, r, "success", successMsg)
	}
	http.Redirect(w, r, core.URL(r.Context(), redirectPath), http.StatusFound)
}

// --- Theme ZIP handlers (shared across FastCGI/traditional and stateless modes) ---

func (h *Handler) handleThemeUpload(w http.ResponseWriter, r *http.Request) {
	if h.ThemeLoader == nil {
		http.NotFound(w, r)
		return
	}
	raw, err := h.readUploadedZip(w, r, "theme_zip")
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/themes"), http.StatusFound)
		return
	}
	slug := strings.TrimSpace(r.FormValue("slug"))
	m, warnings, err := h.ThemeLoader.InstallZip(raw, slug, false, currentUserID(r))
	if err != nil {
		setFlash(w, r, "error", "Theme install failed: "+err.Error())
	} else {
		msg := fmt.Sprintf("Theme %q (%s) installed.", m.Name, m.Slug)
		if len(warnings) > 0 {
			msg += " Warnings: " + strings.Join(warnings, "; ")
		}
		setFlash(w, r, "success", msg)
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/themes"), http.StatusFound)
}

func (h *Handler) handleThemeReplace(w http.ResponseWriter, r *http.Request) {
	if h.ThemeLoader == nil {
		http.NotFound(w, r)
		return
	}
	slug := r.PathValue("slug")
	raw, err := h.readUploadedZip(w, r, "theme_zip")
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/themes"), http.StatusFound)
		return
	}
	m, warnings, err := h.ThemeLoader.InstallZip(raw, slug, true, currentUserID(r))
	if err != nil {
		setFlash(w, r, "error", "Theme replace failed: "+err.Error())
	} else {
		if h.Embeds != nil {
			h.Embeds.ClearCache()
		}
		msg := fmt.Sprintf("Theme %q (%s) updated to v%s.", m.Name, m.Slug, m.Version)
		if len(warnings) > 0 {
			msg += " Warnings: " + strings.Join(warnings, "; ")
		}
		setFlash(w, r, "success", msg)
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/themes"), http.StatusFound)
}

func (h *Handler) handleThemeRollback(w http.ResponseWriter, r *http.Request) {
	if h.ThemeLoader == nil {
		http.NotFound(w, r)
		return
	}
	h.runPackageReleaseAction(w, r, "/admin/themes", "Theme rollback failed", false, true, func(slug string) (string, error) {
		m, err := h.ThemeLoader.Rollback(slug)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Theme %q reverted to previous release (v%s).", m.Slug, m.Version), nil
	})
}

func (h *Handler) handleThemeRestoreBundled(w http.ResponseWriter, r *http.Request) {
	if h.ThemeLoader == nil {
		http.NotFound(w, r)
		return
	}
	h.runPackageReleaseAction(w, r, "/admin/themes", "Restore bundled theme failed", false, true, func(slug string) (string, error) {
		m, err := h.ThemeLoader.RestoreBundled(slug)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Theme %q restored to bundled version (v%s).", m.Slug, m.Version), nil
	})
}

// --- Embed Template ZIP handlers (shared across FastCGI/traditional and stateless modes) ---

func (h *Handler) listExistingEmbeds() ([]*embed.Embed, error) {
	if h.Embeds == nil {
		return nil, nil
	}
	return h.Embeds.List()
}

func (h *Handler) handleEmbedTemplateUpload(w http.ResponseWriter, r *http.Request) {
	if h.EmbedLoader == nil {
		http.NotFound(w, r)
		return
	}
	raw, err := h.readUploadedZip(w, r, "embed_zip")
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
		return
	}
	slug := strings.TrimSpace(r.FormValue("slug"))
	existing, listErr := h.listExistingEmbeds()
	if listErr != nil {
		setFlash(w, r, "error", "Failed to verify existing embeds: "+listErr.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
		return
	}
	m, err := h.EmbedLoader.InstallZip(raw, slug, false, currentUserID(r), existing)
	if err != nil {
		setFlash(w, r, "error", "Embed template install failed: "+err.Error())
	} else {
		if h.Site != nil && h.usesPackageStore() {
			h.Site.BumpSyncGen("packages")
		}
		if h.Embeds != nil {
			h.Embeds.ClearCache()
		}
		setFlash(w, r, "success", fmt.Sprintf("Embed template %q (%s) installed.", m.Name, m.Slug))
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
}

func (h *Handler) handleEmbedTemplateReplace(w http.ResponseWriter, r *http.Request) {
	if h.EmbedLoader == nil {
		http.NotFound(w, r)
		return
	}
	slug := r.PathValue("slug")
	raw, err := h.readUploadedZip(w, r, "embed_zip")
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
		return
	}
	existing, listErr := h.listExistingEmbeds()
	if listErr != nil {
		setFlash(w, r, "error", "Failed to verify existing embeds: "+listErr.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
		return
	}
	m, err := h.EmbedLoader.InstallZip(raw, slug, true, currentUserID(r), existing)
	if err != nil {
		setFlash(w, r, "error", "Embed template replace failed: "+err.Error())
	} else {
		if h.Site != nil && h.usesPackageStore() {
			h.Site.BumpSyncGen("packages")
		}
		if h.Embeds != nil {
			h.Embeds.ClearCache()
		}
		setFlash(w, r, "success", fmt.Sprintf("Embed template %q (%s) updated.", m.Name, m.Slug))
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
}

func (h *Handler) handleEmbedTemplateRollback(w http.ResponseWriter, r *http.Request) {
	if h.EmbedLoader == nil {
		http.NotFound(w, r)
		return
	}
	h.runPackageReleaseAction(w, r, "/admin/embeds", "Embed template rollback failed", true, true, func(slug string) (string, error) {
		m, err := h.EmbedLoader.Rollback(slug)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Embed template %q reverted to previous release.", m.Slug), nil
	})
}

func (h *Handler) handleEmbedTemplateRestoreBundled(w http.ResponseWriter, r *http.Request) {
	if h.EmbedLoader == nil {
		http.NotFound(w, r)
		return
	}
	h.runPackageReleaseAction(w, r, "/admin/embeds", "Restore bundled embed template failed", true, true, func(slug string) (string, error) {
		m, err := h.EmbedLoader.RestoreBundled(slug)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Embed template %q restored to bundled version.", m.Slug), nil
	})
}

// --- Plugin release rollback / restore handlers (stateless mode) ---

func (h *Handler) handlePluginRollback(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	h.runPackageReleaseAction(w, r, "/admin/plugins", "Plugin rollback failed", false, false, func(slug string) (string, error) {
		if _, err := h.Plugins.RollbackPlugin(slug); err != nil {
			return "", err
		}
		return fmt.Sprintf("Plugin %q reverted to previous release.", slug), nil
	})
}

func (h *Handler) handlePluginRestoreBundled(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	h.runPackageReleaseAction(w, r, "/admin/plugins", "Restore bundled plugin failed", false, false, func(slug string) (string, error) {
		if _, err := h.Plugins.RestoreBundledPlugin(slug); err != nil {
			return "", err
		}
		return fmt.Sprintf("Plugin %q restored to bundled version.", slug), nil
	})
}
