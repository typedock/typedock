package embed

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
)

// Handler serves public embed endpoints:
//   - GET /embeds/typedock-embed.js
//   - GET /embeds/{slug}/iframe
type Handler struct {
	Config   *core.Config
	Service  *Service
	Renderer *Renderer
	Auth     *auth.Service
}

// Register mounts public embed routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /embeds/typedock-embed.js", h.handleEmbedScript)
	mux.HandleFunc("GET /embeds/{slug}/iframe", h.handleIframe)
}

var embedScriptETag = func() string {
	sum := sha256.Sum256([]byte(embedScriptBody))
	return `"` + hex.EncodeToString(sum[:12]) + `"`
}()

func (h *Handler) handleEmbedScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	w.Header().Set("ETag", embedScriptETag)

	if matchETag(r.Header.Get("If-None-Match"), embedScriptETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(embedScriptBody))
}

func (h *Handler) handleIframe(w http.ResponseWriter, r *http.Request) {
	if h.Service == nil || h.Renderer == nil {
		http.NotFound(w, r)
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		http.NotFound(w, r)
		return
	}

	e, err := h.Service.GetBySlug(slug)
	if err != nil || e == nil {
		http.NotFound(w, r)
		return
	}

	isPreview := r.URL.Query().Get("preview") == "1" && h.isAuthenticatedAdminPreview(r)
	if e.Status != "active" && !isPreview {
		http.NotFound(w, r)
		return
	}

	res, err := h.Renderer.Render(e, RenderOptions{
		Origin:      h.resolveOrigin(r),
		BasePath:    core.BasePath(r.Context()),
		BypassCache: isPreview,
	})
	if err != nil {
		http.Error(w, "Failed to render embed", http.StatusInternalServerError)
		return
	}

	// Override global clickjacking headers for this embed iframe endpoint.
	w.Header().Del("X-Frame-Options")
	frameAncestors := FrameAncestorsDirective(e.AllowedOrigins)
	w.Header().Set("Content-Security-Policy", buildEmbedCSP(frameAncestors))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")

	if isPreview || e.CacheTTLSeconds <= 0 {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-TypeDock-Embed-Cache", "BYPASS")
	} else {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", e.CacheTTLSeconds))
		if res.ETag != "" {
			w.Header().Set("ETag", res.ETag)
			if matchETag(r.Header.Get("If-None-Match"), res.ETag) {
				w.Header().Set("X-TypeDock-Embed-Cache", "HIT")
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		if res.CacheHit {
			w.Header().Set("X-TypeDock-Embed-Cache", "HIT")
		} else {
			w.Header().Set("X-TypeDock-Embed-Cache", "MISS")
		}
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.HTML)
}

func (h *Handler) isAuthenticatedAdminPreview(r *http.Request) bool {
	if h.Auth == nil {
		return false
	}
	u, _, twoFAVerified, err := h.Auth.AuthenticateRequestFull(r)
	if err != nil || u == nil {
		return false
	}
	if u.TwoFactorEnabled && !twoFAVerified {
		return false
	}
	return auth.Can(u, "embeds:manage")
}

func (h *Handler) resolveOrigin(r *http.Request) string {
	if h.Config != nil && strings.TrimSpace(h.Config.AppURL) != "" {
		raw := strings.TrimRight(strings.TrimSpace(h.Config.AppURL), "/")
		// Strip BasePath suffix if AppURL includes it so makeAbsoluteURL won't duplicate BasePath.
		bp := core.BasePath(r.Context())
		if bp != "" && strings.HasSuffix(raw, bp) {
			raw = strings.TrimSuffix(raw, bp)
		}
		if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
			return strings.TrimRight(raw, "/")
		}
	}
	scheme := "http"
	if core.IsHTTPS(r) {
		scheme = "https"
	}
	if host := strings.TrimSpace(r.Host); host != "" {
		return scheme + "://" + host
	}
	return ""
}

func buildEmbedCSP(frameAncestors string) string {
	if strings.TrimSpace(frameAncestors) == "" {
		frameAncestors = "*"
	}
	return "default-src 'none'; " +
		"style-src 'unsafe-inline' https:; " +
		"script-src 'unsafe-inline'; " +
		"img-src 'self' https: http: data:; " +
		"font-src 'self' https: data:; " +
		"base-uri 'none'; " +
		"form-action 'none'; " +
		"object-src 'none'; " +
		"frame-ancestors " + frameAncestors
}

func matchETag(ifNoneMatch, etag string) bool {
	if strings.TrimSpace(ifNoneMatch) == "" || etag == "" {
		return false
	}
	for _, part := range strings.Split(ifNoneMatch, ",") {
		p := strings.TrimSpace(part)
		p = strings.TrimPrefix(p, "W/")
		if p == etag || p == "*" {
			return true
		}
	}
	return false
}

const embedScriptBody = `(function () {
  'use strict';

  var currentScript = document.currentScript;
  if (!currentScript) {
    var scripts = document.getElementsByTagName('script');
    for (var i = scripts.length - 1; i >= 0; i--) {
      if (scripts[i].src && scripts[i].src.indexOf('typedock-embed.js') !== -1) {
        currentScript = scripts[i];
        break;
      }
    }
  }

  function resolveBase(scriptEl) {
    if (!scriptEl || !scriptEl.src) {
      return { origin: window.location.origin, baseUrl: window.location.origin };
    }
    try {
      var u = new URL(scriptEl.src, window.location.href);
      var suffix = '/embeds/typedock-embed.js';
      var idx = u.pathname.lastIndexOf(suffix);
      var basePath = idx >= 0 ? u.pathname.slice(0, idx) : '';
      return { origin: u.origin, baseUrl: u.origin + basePath };
    } catch (e) {
      return { origin: window.location.origin, baseUrl: window.location.origin };
    }
  }

  var resolved = resolveBase(currentScript);
  var registry = (window.__typedockEmbedRegistry = window.__typedockEmbedRegistry || {});
  var seq = (window.__typedockEmbedSeq = window.__typedockEmbedSeq || 0);

  if (!window.__typedockEmbedListenerBound) {
    window.__typedockEmbedListenerBound = true;
    window.addEventListener('message', function (event) {
      var data = event && event.data;
      if (!data || data.type !== 'typedock:embed:resize') return;
      var id = typeof data.id === 'string' ? data.id : '';
      var entry = id ? registry[id] : null;
      if (!entry || !entry.iframe) return;
      if (event.origin !== entry.origin) return;
      if (event.source !== entry.iframe.contentWindow) return;
      var h = Number(data.height);
      if (!isFinite(h) || h < 0) return;
      if (h > 20000) h = 20000;
      entry.iframe.style.height = Math.ceil(h) + 'px';
    });
  }

  function mountContainer(el, originInfo) {
    if (!el || el.getAttribute('data-typedock-embed-mounted') === '1') return;
    var slug = (el.getAttribute('data-typedock-embed') || '').trim();
    if (!slug) return;

    el.setAttribute('data-typedock-embed-mounted', '1');
    seq = ++window.__typedockEmbedSeq;
    var eid = 'td-' + seq + '-' + Math.random().toString(36).slice(2, 8);

    var iframe = document.createElement('iframe');
    iframe.src = originInfo.baseUrl + '/embeds/' + encodeURIComponent(slug) + '/iframe?eid=' + encodeURIComponent(eid);
    iframe.title = el.getAttribute('data-typedock-embed-title') || ('TypeDock Embed: ' + slug);
    iframe.setAttribute('scrolling', 'no');
    iframe.setAttribute('loading', el.getAttribute('data-typedock-embed-loading') || 'lazy');
    iframe.style.width = '100%';
    iframe.style.border = '0';
    iframe.style.display = 'block';
    iframe.style.overflow = 'hidden';
    iframe.style.background = 'transparent';
    var minH = el.getAttribute('data-typedock-embed-min-height');
    if (minH && /^\d+$/.test(minH)) {
      iframe.style.height = minH + 'px';
    } else {
      iframe.style.height = '120px';
    }

    registry[eid] = { iframe: iframe, origin: originInfo.origin };
    el.innerHTML = '';
    el.appendChild(iframe);
  }

  function mountAll(root) {
    var scope = root && root.querySelectorAll ? root : document;
    var nodes = scope.querySelectorAll('[data-typedock-embed]');
    for (var i = 0; i < nodes.length; i++) {
      mountContainer(nodes[i], resolved);
    }
  }

  window.TypeDockEmbed = {
    mount: mountAll
  };

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', function () { mountAll(document); });
  } else {
    mountAll(document);
  }
})();
`
