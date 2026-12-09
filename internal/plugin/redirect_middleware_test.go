package plugin

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRedirectMiddlewareSkipsStaticAndSystemPaths(t *testing.T) {
	mgr := &Manager{}
	var calls atomic.Int32
	mgr.redirects = append(mgr.redirects, registeredRedirect{
		pluginSlug: "test-redirect",
		fn: func(path string, r *http.Request) *RedirectMatch {
			calls.Add(1)
			if path == "/old-page" {
				return &RedirectMatch{Target: "/new-page", Status: http.StatusMovedPermanently}
			}
			return nil
		},
	})

	mw := mgr.RedirectMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Static and system paths must bypass plugin redirect resolvers completely.
	for _, p := range []string{
		"/themes/default/assets/css/style.css",
		"/uploads/2026/photo.png",
		"/favicon.ico",
		"/favicon.svg",
		"/healthz",
		"/admin/posts",
		"/api/v1/posts",
	} {
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", p, rec.Code)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("redirect resolver called %d times for static/system paths, want 0", calls.Load())
	}

	// Normal public path must still invoke resolver and redirect.
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/old-page", nil))
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/new-page" {
		t.Fatalf("GET /old-page = %d loc=%q, want 301 /new-page", rec.Code, rec.Header().Get("Location"))
	}
	if calls.Load() != 1 {
		t.Fatalf("redirect resolver calls = %d, want 1", calls.Load())
	}
}
