package core

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

// BasePathMiddleware detects the request base path, stores it in the request context,
// and strips the base path prefix from r.URL.Path so internal routers match root-relative paths.
func BasePathMiddleware(configuredBasePath string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bp := DetectBasePath(r, configuredBasePath)
			r2 := r.Clone(WithBasePath(r.Context(), bp))

			if bp != "" {
				if r2.URL.Path == bp {
					r2.URL.Path = "/"
					if r2.URL.RawPath != "" {
						r2.URL.RawPath = "/"
					}
				} else if strings.HasPrefix(r2.URL.Path, bp+"/") {
					r2.URL.Path = strings.TrimPrefix(r2.URL.Path, bp)
					if r2.URL.RawPath != "" && strings.HasPrefix(r2.URL.RawPath, bp+"/") {
						r2.URL.RawPath = strings.TrimPrefix(r2.URL.RawPath, bp)
					}
				}
			}

			// Only strip /app.fcgi or /app.cgi gateway script prefixes when actually running
			// under FastCGI or CGI. In Standalone/Docker HTTP mode, stripping them unconditionally
			// could allow bypassing reverse-proxy path ACLs (e.g. /app.fcgi/admin).
			if IsFastCGI() || IsCGI() || requestEnv(r, "SCRIPT_NAME") != "" {
				for _, scriptPath := range []string{"/app.fcgi", "/app.cgi"} {
					if r2.URL.Path == scriptPath {
						r2.URL.Path = "/"
						if r2.URL.RawPath != "" {
							r2.URL.RawPath = "/"
						}
						break
					}
					if strings.HasPrefix(r2.URL.Path, scriptPath+"/") {
						r2.URL.Path = strings.TrimPrefix(r2.URL.Path, scriptPath)
						if r2.URL.RawPath != "" && strings.HasPrefix(r2.URL.RawPath, scriptPath+"/") {
							r2.URL.RawPath = strings.TrimPrefix(r2.URL.RawPath, scriptPath)
						}
						break
					}
				}
			}

			next.ServeHTTP(w, r2)
		})
	}
}

const (
	// adminDefaultCSP keeps the CMS admin UI tightly scoped to same-origin scripts.
	// Plugin iframe routes (/admin/plugins/{slug}/_frame/*) override this with their own CSP.
	adminDefaultCSP = "default-src 'self'; " +
		"script-src 'self' 'unsafe-inline'; " +
		"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; " +
		"font-src 'self' data: https://fonts.gstatic.com; " +
		"img-src 'self' data: blob: https: http:; " +
		"frame-src 'self'; " +
		"connect-src 'self'; " +
		"object-src 'none'; " +
		"base-uri 'self'; " +
		"form-action 'self'; " +
		"frame-ancestors 'self'"

	// publicDefaultCSP allows HTTPS third-party scripts, styles, fonts, and iframes
	// so widgets like Cloudflare Turnstile, analytics, embeds, and custom theme JS work cleanly
	// while still preventing clickjacking, object/embed injection, and plain-HTTP script loads.
	publicDefaultCSP = "default-src 'self' https:; " +
		"script-src 'self' 'unsafe-inline' https:; " +
		"style-src 'self' 'unsafe-inline' https:; " +
		"font-src 'self' data: https:; " +
		"img-src 'self' data: blob: https: http:; " +
		"media-src 'self' blob: https: http:; " +
		"frame-src 'self' https:; " +
		"connect-src 'self' https:; " +
		"object-src 'none'; " +
		"base-uri 'self'; " +
		"form-action 'self' https:; " +
		"frame-ancestors 'self'"
)

// SecurityHeadersMiddleware adds baseline HTTP security headers to every response.
func SecurityHeadersMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "SAMEORIGIN")
			h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
			h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
			if IsHTTPS(r) {
				h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}
			// Default CSP; handlers (e.g. plugin iframes) can override before WriteHeader.
			if h.Get("Content-Security-Policy") == "" {
				if r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/") {
					h.Set("Content-Security-Policy", adminDefaultCSP)
				} else {
					h.Set("Content-Security-Policy", publicDefaultCSP)
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RecoveryMiddleware prevents panics from terminating the HTTP, FastCGI, or CGI process.
func RecoveryMiddleware(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					if logger != nil {
						logger.Error("panic recovered",
							"panic", rec,
							"method", r.Method,
							"path", r.URL.Path,
							"stack", string(debug.Stack()),
						)
					}
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

// RequestLoggerMiddleware logs each HTTP request with duration and status code.
func RequestLoggerMiddleware(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			if logger != nil {
				logger.Info("http request",
					"method", r.Method,
					"path", r.URL.Path,
					"status", rec.status,
					"duration_ms", time.Since(start).Milliseconds(),
					"ip", ClientIP(r),
				)
			}
		})
	}
}
