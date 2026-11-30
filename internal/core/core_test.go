package core

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeBasePath(t *testing.T) {
	cases := map[string]string{
		"":          "",
		"/":         "",
		"blog":      "/blog",
		"/blog/":    "/blog",
		"/a/b/c/":   "/a/b/c",
		"  /sub/  ": "/sub",
	}
	for in, want := range cases {
		if got := NormalizeBasePath(in); got != want {
			t.Errorf("NormalizeBasePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBasePathMiddleware(t *testing.T) {
	var gotPath, gotBase, gotURL string
	handler := BasePathMiddleware("/blog")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBase = BasePath(r.Context())
		gotURL = URL(r.Context(), "/admin/posts")
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/blog/admin/posts", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if gotPath != "/admin/posts" {
		t.Errorf("stripped path = %q, want /admin/posts", gotPath)
	}
	if gotBase != "/blog" {
		t.Errorf("base path = %q, want /blog", gotBase)
	}
	if gotURL != "/blog/admin/posts" {
		t.Errorf("URL() = %q, want /blog/admin/posts", gotURL)
	}

	// Direct /blog/app.fcgi invocation should normalize to "/"
	req2 := httptest.NewRequest(http.MethodGet, "/blog/app.fcgi", nil)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if gotPath != "/" {
		t.Errorf("stripped /blog/app.fcgi path = %q, want /", gotPath)
	}
}

func TestFlatLayoutAndPersistedSecrets(t *testing.T) {
	tmp := t.TempDir()
	// Simulate flat shared hosting deployment (public_html/blog/ with admin/, themes/, app.fcgi)
	_ = os.MkdirAll(filepath.Join(tmp, "admin"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmp, "themes"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, "app.fcgi"), []byte("bin"), 0o755)

	cfg1, err := LoadConfig(tmp, "")
	if err != nil {
		t.Fatalf("LoadConfig 1: %v", err)
	}
	if cfg1.PublicDir != tmp {
		t.Fatalf("expected flat PublicDir=%q, got %q", tmp, cfg1.PublicDir)
	}
	if cfg1.AppKey == "" || cfg1.SessionSecret == "" {
		t.Fatalf("expected auto-generated keys")
	}

	// Second LoadConfig (simulating FastCGI worker recycle) must reuse persisted keys
	cfg2, err := LoadConfig(tmp, "")
	if err != nil {
		t.Fatalf("LoadConfig 2: %v", err)
	}
	if cfg2.AppKey != cfg1.AppKey || cfg2.SessionSecret != cfg1.SessionSecret {
		t.Fatalf("secrets did not persist across reloads")
	}
}

func TestIsHTTPS(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	if IsHTTPS(r) {
		t.Error("plain HTTP should not be HTTPS")
	}

	r2 := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	r2.Header.Set("Cf-Visitor", `{"scheme":"https"}`)
	if !IsHTTPS(r2) {
		t.Error("Cf-Visitor https should be detected as HTTPS")
	}

	r3 := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	r3.Header.Set("X-Forwarded-Proto", "https")
	if !IsHTTPS(r3) {
		t.Error("X-Forwarded-Proto https should be detected as HTTPS")
	}

	r4 := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	r4.Header.Set("X-Forwarded-Ssl", "on")
	if !IsHTTPS(r4) {
		t.Error("X-Forwarded-Ssl on should be detected as HTTPS")
	}

	r5 := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	r5.TLS = &tls.ConnectionState{}
	if !IsHTTPS(r5) {
		t.Error("r.TLS non-nil should be detected as HTTPS")
	}
}

func TestValidateExternalURL(t *testing.T) {
	blocked := []string{
		"file:///etc/passwd",
		"javascript:alert(1)",
		"http://127.0.0.1/admin",
		"http://localhost:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/secret",
		"http://192.168.1.1/",
		"http://[::1]/",
	}
	for _, u := range blocked {
		if _, err := ValidateExternalURL(u); err == nil {
			t.Errorf("ValidateExternalURL(%q) expected error, got nil", u)
		}
	}
}

func TestSecurityHeadersCSPSplit(t *testing.T) {
	mw := SecurityHeadersMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Public route allows HTTPS scripts/frames (e.g. Cloudflare Turnstile, theme custom JS)
	recPub := httptest.NewRecorder()
	mw.ServeHTTP(recPub, httptest.NewRequest(http.MethodGet, "/posts/hello", nil))
	pubCSP := recPub.Header().Get("Content-Security-Policy")
	if !strings.Contains(pubCSP, "script-src 'self' 'unsafe-inline' https:") || !strings.Contains(pubCSP, "frame-src 'self' https:") {
		t.Fatalf("expected public CSP to allow https scripts/frames, got: %s", pubCSP)
	}
	if !strings.Contains(pubCSP, "frame-ancestors 'self'") || !strings.Contains(pubCSP, "object-src 'none'") {
		t.Fatalf("expected baseline protections in public CSP, got: %s", pubCSP)
	}

	// Admin route keeps strict same-origin script CSP
	recAdm := httptest.NewRecorder()
	mw.ServeHTTP(recAdm, httptest.NewRequest(http.MethodGet, "/admin/posts", nil))
	admCSP := recAdm.Header().Get("Content-Security-Policy")
	if !strings.Contains(admCSP, "script-src 'self' 'unsafe-inline';") {
		t.Fatalf("expected strict admin CSP, got: %s", admCSP)
	}
}
