package core

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNormalizeBasePath(t *testing.T) {
	cases := map[string]string{
		"":         "",
		"/":        "",
		"blog":     "/blog",
		"/blog/":   "/blog",
		"/a/b/c/":  "/a/b/c",
		"  /sub/ ": "/sub",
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

	// Standalone HTTP mode must NOT strip /app.fcgi or /app.cgi (prevents reverse-proxy ACL bypass)
	t.Setenv("GATEWAY_INTERFACE", "")
	reqStandalone := httptest.NewRequest(http.MethodGet, "/blog/app.fcgi/admin/posts", nil)
	handler.ServeHTTP(httptest.NewRecorder(), reqStandalone)
	if gotPath != "/app.fcgi/admin/posts" {
		t.Errorf("standalone /blog/app.fcgi/admin/posts = %q, want /app.fcgi/admin/posts", gotPath)
	}

	// Under CGI mode, direct /blog/app.fcgi and /blog/app.cgi invocations normalize to "/"
	t.Setenv("GATEWAY_INTERFACE", "CGI/1.1")
	for _, script := range []string{"/blog/app.fcgi", "/blog/app.cgi"} {
		reqScript := httptest.NewRequest(http.MethodGet, script, nil)
		recScript := httptest.NewRecorder()
		handler.ServeHTTP(recScript, reqScript)
		if gotPath != "/" {
			t.Errorf("stripped %s path = %q, want /", script, gotPath)
		}
	}

	// Direct /blog/app.cgi/admin/posts invocation should strip script prefix in CGI mode
	reqSub := httptest.NewRequest(http.MethodGet, "/blog/app.cgi/admin/posts", nil)
	recSub := httptest.NewRecorder()
	handler.ServeHTTP(recSub, reqSub)
	if gotPath != "/admin/posts" {
		t.Errorf("stripped /blog/app.cgi/admin/posts path = %q, want /admin/posts", gotPath)
	}
}

func TestIsCGIAndEnvFallback(t *testing.T) {
	t.Setenv("GATEWAY_INTERFACE", "")
	if IsCGI() {
		t.Fatal("expected IsCGI() == false when GATEWAY_INTERFACE is empty")
	}

	t.Setenv("GATEWAY_INTERFACE", "CGI/1.1")
	if !IsCGI() {
		t.Fatal("expected IsCGI() == true for GATEWAY_INTERFACE=CGI/1.1")
	}

	t.Setenv("DOCUMENT_ROOT", "/home/user/public_html")
	t.Setenv("SCRIPT_FILENAME", "/home/user/public_html/blog/app.cgi")
	t.Setenv("SCRIPT_NAME", "/blog/app.cgi")
	t.Setenv("HTTPS", "on")
	t.Setenv("REDIRECT_HTTP_AUTHORIZATION", "Bearer cgi-secret-token")

	req := httptest.NewRequest(http.MethodGet, "http://example.com/blog/posts", nil)
	if got := DetectBasePath(req, ""); got != "/blog" {
		t.Fatalf("DetectBasePath CGI = %q, want /blog", got)
	}
	if !IsHTTPS(req) {
		t.Fatal("expected IsHTTPS(req) == true under CGI HTTPS=on")
	}
	if got := AuthorizationHeader(req); got != "Bearer cgi-secret-token" {
		t.Fatalf("AuthorizationHeader CGI = %q, want Bearer cgi-secret-token", got)
	}

	// Fallback to SCRIPT_NAME when DOCUMENT_ROOT is absent
	t.Setenv("DOCUMENT_ROOT", "")
	t.Setenv("SCRIPT_FILENAME", "")
	if got := DetectBasePath(req, ""); got != "/blog" {
		t.Fatalf("DetectBasePath CGI SCRIPT_NAME fallback = %q, want /blog", got)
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

func TestTwoTierSplitConfig(t *testing.T) {
	base := t.TempDir()
	webroot := filepath.Join(base, "public_html", "blog")
	extStorage := filepath.Join(base, "blog-storage")
	_ = os.MkdirAll(webroot, 0o755)
	_ = os.WriteFile(filepath.Join(webroot, "app.fcgi"), []byte("bin"), 0o755)

	cfg := DefaultConfig(webroot)
	cfg.DataDir = extStorage
	cfg.DBDriver = "mysql"
	cfg.DBPassword = "super-secret-db-pass"
	cfg.DBAuthToken = "tok-secret"
	cfg.AppKey = GenerateKey()
	cfg.SessionSecret = GenerateKey()

	if err := WriteSplitConfig(webroot, cfg); err != nil {
		t.Fatalf("WriteSplitConfig: %v", err)
	}

	// Root config.json must NOT contain any secrets
	rootBytes, err := os.ReadFile(filepath.Join(webroot, "config.json"))
	if err != nil {
		t.Fatalf("read root config.json: %v", err)
	}
	rootStr := string(rootBytes)
	for _, secret := range []string{"super-secret-db-pass", "tok-secret", cfg.AppKey, cfg.SessionSecret} {
		if strings.Contains(rootStr, secret) {
			t.Fatalf("root config.json leaked secret %q", secret)
		}
	}
	if cfg.HasExposedRootSecrets() {
		t.Fatal("HasExposedRootSecrets should be false after WriteSplitConfig")
	}

	// Reloading from webroot must transparently recover full config from extStorage/config.json
	loaded, err := LoadConfig(webroot, "")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if loaded.DBDriver != "mysql" || loaded.DBPassword != "super-secret-db-pass" || loaded.DBAuthToken != "tok-secret" {
		t.Fatalf("reloaded split config missing fields: %+v", loaded)
	}
	if loaded.AppKey != cfg.AppKey || loaded.SessionSecret != cfg.SessionSecret {
		t.Fatalf("reloaded split config missing keys")
	}
}

func TestFlatLayoutAppCGI(t *testing.T) {
	tmp := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmp, "app.cgi"), []byte("bin"), 0o755)

	cfg, err := LoadConfig(tmp, "")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.PublicDir != tmp {
		t.Fatalf("expected flat PublicDir=%q when app.cgi is present, got %q", tmp, cfg.PublicDir)
	}
}

func TestLoadConfigSkipStartupInit(t *testing.T) {
	tmp := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmp, "config.json"), []byte(`{"skip_startup_init": true}`), 0o600)

	cfg, err := LoadConfig(tmp, "")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.SkipStartupInit {
		t.Fatal("expected SkipStartupInit=true from config.json")
	}

	t.Setenv("TYPEDOCK_SKIP_STARTUP_INIT", "false")
	cfg2, err := LoadConfig(tmp, "")
	if err != nil {
		t.Fatalf("LoadConfig with env override: %v", err)
	}
	if cfg2.SkipStartupInit {
		t.Fatal("expected TYPEDOCK_SKIP_STARTUP_INIT=false to override config.json")
	}
}

func TestIsHTTPSAndTrustedProxies(t *testing.T) {
	ConfigureTrustedProxies(nil)
	defer ConfigureTrustedProxies(nil)

	r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	r.RemoteAddr = "127.0.0.1:54321"
	if IsHTTPS(r) {
		t.Error("plain HTTP should not be HTTPS")
	}

	r2 := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	r2.RemoteAddr = "127.0.0.1:54321"
	r2.Header.Set("Cf-Visitor", `{"scheme":"https"}`)
	if !IsHTTPS(r2) {
		t.Error("Cf-Visitor https from trusted loopback proxy should be detected as HTTPS")
	}

	r3 := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	r3.RemoteAddr = "10.0.0.5:54321"
	r3.Header.Set("X-Forwarded-Proto", "https")
	if !IsHTTPS(r3) {
		t.Error("X-Forwarded-Proto https from private proxy should be detected as HTTPS")
	}

	r4 := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	r4.RemoteAddr = "127.0.0.1:54321"
	r4.Header.Set("X-Forwarded-Ssl", "on")
	if !IsHTTPS(r4) {
		t.Error("X-Forwarded-Ssl on from loopback proxy should be detected as HTTPS")
	}

	r5 := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	r5.TLS = &tls.ConnectionState{}
	if !IsHTTPS(r5) {
		t.Error("r.TLS non-nil should be detected as HTTPS")
	}

	// Untrusted public peer must NOT be able to spoof X-Forwarded-Proto or CF-Connecting-IP
	rSpoof := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	rSpoof.RemoteAddr = "198.51.100.77:55555"
	rSpoof.Header.Set("X-Forwarded-Proto", "https")
	rSpoof.Header.Set("CF-Connecting-IP", "1.2.3.4")
	if IsHTTPS(rSpoof) {
		t.Error("untrusted public IP must not spoof HTTPS via X-Forwarded-Proto")
	}
	if got := ClientIP(rSpoof); got != "198.51.100.77" {
		t.Errorf("ClientIP from untrusted peer = %q, want 198.51.100.77", got)
	}
}

func TestValidateExternalURL(t *testing.T) {
	blocked := []string{
		"file:///etc/passwd",
		"javascript:alert(1)",
		"http://127.0.0.1/admin",
		"http://localhost:8080/",
		"http://localhost./",
		"http://169.254.169.254/latest/meta-data/",
		"http://192.0.0.192/opc/v2/instance/",
		"http://198.18.0.1/",
		"http://240.0.0.1/",
		"http://255.255.255.255/",
		"http://10.0.0.1/secret",
		"http://192.168.1.1/",
		"http://[::1]/",
		"http://[::127.0.0.1]/",
		"http://[64:ff9b::127.0.0.1]/",
	}
	for _, u := range blocked {
		if _, err := ValidateExternalURL(u); err == nil {
			t.Errorf("ValidateExternalURL(%q) expected error, got nil", u)
		}
	}
}

func TestSanitizeHTMLAndURLs(t *testing.T) {
	if got := SanitizeSafeURL("java\tscript:alert(1)", true); got != "" {
		t.Fatalf("expected control-char javascript: rejected, got %q", got)
	}
	if got := SanitizeSafeURL("/\t/evil.com", false); got != "" {
		t.Fatalf("expected control-char protocol-relative rejected, got %q", got)
	}
	if got := SanitizeSafeURL("https://example.com/a?b=1", false); got != "https://example.com/a?b=1" {
		t.Fatalf("expected valid https URL preserved, got %q", got)
	}

	dirty := `<p>Hello</p><script>alert(1)</script><svg onload=alert(2)><a href="java&#x09;script:alert(3)" onclick="x()">link</a><img src="https://example.com/a.png" onerror="alert(4)">`
	clean := SanitizeHTML(dirty)
	if strings.Contains(strings.ToLower(clean), "script") || strings.Contains(strings.ToLower(clean), "onerror") || strings.Contains(strings.ToLower(clean), "onload") || strings.Contains(strings.ToLower(clean), "onclick") {
		t.Fatalf("SanitizeHTML leaked unsafe content: %s", clean)
	}
	if !strings.Contains(clean, "<p>Hello</p>") || !strings.Contains(clean, `src="https://example.com/a.png"`) {
		t.Fatalf("SanitizeHTML dropped safe content: %s", clean)
	}

	// SanitizeEmbedHTML allows whitelisted https iframe and strips scripts/disallowed hosts
	embedDirty := `<iframe src="https://www.youtube.com/embed/abc" onload="alert(1)"></iframe><iframe src="https://evil.example/x"></iframe><script>alert(2)</script>`
	embedClean := SanitizeEmbedHTML(embedDirty, []string{"youtube.com"})
	if !strings.Contains(embedClean, `src="https://www.youtube.com/embed/abc"`) {
		t.Fatalf("expected allowed youtube iframe preserved: %s", embedClean)
	}
	if strings.Contains(embedClean, "evil.example") || strings.Contains(embedClean, "<script") || strings.Contains(embedClean, "alert(2)") || strings.Contains(embedClean, "onload") {
		t.Fatalf("SanitizeEmbedHTML leaked unsafe embed markup: %s", embedClean)
	}
}

func TestRateLimiter(t *testing.T) {
	rl := NewRateLimiter(2, time.Minute)
	if !rl.Allow("1.2.3.4") {
		t.Fatal("1st request should be allowed")
	}
	if !rl.Allow("1.2.3.4") {
		t.Fatal("2nd request should be allowed")
	}
	if rl.Allow("1.2.3.4") {
		t.Fatal("3rd request should be rate-limited")
	}
	if !rl.Allow("5.6.7.8") {
		t.Fatal("distinct IP should be allowed")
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

func TestLoadConfigPreservesExplicitSQLitePath(t *testing.T) {
	root := t.TempDir()
	extDir := filepath.Join(root, "external")
	explicitDB := filepath.Join(root, "storage", "existing.db")

	// 1. Explicit DB_SQLITE_PATH under <root>/storage must NOT be overridden when TYPEDOCK_DATA_DIR differs.
	t.Run("env_explicit_path", func(t *testing.T) {
		t.Setenv("TYPEDOCK_DATA_DIR", extDir)
		t.Setenv("DB_SQLITE_PATH", explicitDB)
		cfg, err := LoadConfig(root, "")
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.DataDir != extDir {
			t.Fatalf("DataDir = %q, want %q", cfg.DataDir, extDir)
		}
		if cfg.DBSQLitePath != explicitDB {
			t.Fatalf("DBSQLitePath = %q, want %q (explicit DB_SQLITE_PATH was clobbered)", cfg.DBSQLitePath, explicitDB)
		}
	})

	// 2. Explicit db_sqlite_path in config.json must NOT be overridden when TYPEDOCK_DATA_DIR differs.
	t.Run("json_explicit_path", func(t *testing.T) {
		jsonRoot := t.TempDir()
		jsonExt := filepath.Join(jsonRoot, "external")
		if err := os.WriteFile(filepath.Join(jsonRoot, "config.json"), []byte(`{"db_sqlite_path":"storage/existing.db"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TYPEDOCK_DATA_DIR", jsonExt)
		t.Setenv("DB_SQLITE_PATH", "")
		cfg, err := LoadConfig(jsonRoot, "")
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		want := filepath.Join(jsonRoot, "storage", "existing.db")
		if cfg.DBSQLitePath != want {
			t.Fatalf("DBSQLitePath = %q, want %q (explicit JSON db_sqlite_path was clobbered)", cfg.DBSQLitePath, want)
		}
	})

	// 3. Implicit default SQLite path still relocates to <DataDir>/cms.db when TYPEDOCK_DATA_DIR is set.
	t.Run("implicit_default_relocates", func(t *testing.T) {
		t.Setenv("TYPEDOCK_DATA_DIR", extDir)
		t.Setenv("DB_SQLITE_PATH", "")
		cfg, err := LoadConfig(root, "")
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		want := filepath.Join(extDir, "cms.db")
		if cfg.DBSQLitePath != want {
			t.Fatalf("DBSQLitePath = %q, want %q", cfg.DBSQLitePath, want)
		}
	})
}
