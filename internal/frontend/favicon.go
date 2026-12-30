package frontend

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/typedock/typedock/internal/core"
)

// serveFavicon handles /favicon.ico and /favicon.svg.
// If the site has a custom favicon configured, it serves that upload directly
// (or redirects to a remote storage URL). Otherwise it serves the built-in
// TypeDock SVG favicon (from disk when present, or the embedded fallback).
func (h *Handler) serveFavicon(w http.ResponseWriter, r *http.Request) {
	if h.Site != nil {
		favURL := strings.TrimSpace(h.Site.Info().FaviconURL)
		if favURL != "" {
			if strings.HasPrefix(favURL, "http://") || strings.HasPrefix(favURL, "https://") {
				w.Header().Set("Cache-Control", "public, max-age=3600")
				http.Redirect(w, r, favURL, http.StatusFound)
				return
			}
			if h.Config != nil {
				if idx := strings.Index(favURL, "/uploads/"); idx >= 0 {
					rel := favURL[idx+len("/uploads/"):]
					rel, _, _ = strings.Cut(rel, "?")
					rel, _, _ = strings.Cut(rel, "#")
					if rel != "" && !strings.Contains(rel, "..") {
						if h.Config.UsesObjectMedia() && h.Media != nil {
							h.Media.ServeUploadProxy(w, r, rel)
							return
						}
						base := h.Config.UploadsDir()
						full := filepath.Join(base, filepath.FromSlash(rel))
						if tryServeSafeFile(w, r, base, full, "public, max-age=3600") {
							return
						}
					}
				}
			}
		}
	}

	h.serveDefaultFavicon(w, r)
}

func (h *Handler) serveDefaultFavicon(w http.ResponseWriter, r *http.Request) {
	if h.Config != nil && h.Config.PublicDir != "" {
		base := filepath.Join(h.Config.PublicDir, "admin")
		full := filepath.Join(h.Config.PublicDir, filepath.FromSlash(strings.TrimPrefix(core.DefaultFaviconPath, "/")))
		if tryServeSafeFile(w, r, base, full, "public, max-age=86400") {
			return
		}
	}
	core.ServeDefaultFavicon(w, r)
}

func tryServeSafeFile(w http.ResponseWriter, r *http.Request, allowedRoot, fullPath, cacheControl string) bool {
	absRoot, err1 := filepath.Abs(allowedRoot)
	absFull, err2 := filepath.Abs(fullPath)
	if err1 != nil || err2 != nil || !strings.HasPrefix(absFull, absRoot+string(filepath.Separator)) {
		return false
	}
	fi, err := os.Stat(absFull)
	if err != nil || fi.IsDir() {
		return false
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	http.ServeFile(w, r, absFull)
	return true
}
