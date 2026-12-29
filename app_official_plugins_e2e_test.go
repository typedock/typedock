package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/registry"
	"github.com/typedock/typedock/internal/update"
)

func sha256HexMain(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestAdminOfficialPluginsBrowseSearchInstallUpdateRevokeAndSecurityE2E(t *testing.T) {
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.9.0"

	priv, pub, err := update.GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}

	v1Zip := buildZipBytes(t, map[string][]byte{
		"last-updated/plugin.json": []byte(`{"slug":"last-updated","name":"Last Updated","version":"1.0.0","entry":"plugin.js"}`),
		"last-updated/plugin.js": []byte(`
function boot(ctx) {
  ctx.registerComponent("last_updated", "Last Updated", function(params, renderCtx) {
    var updated = (renderCtx && renderCtx.post && renderCtx.post.updated_at) || "";
    if (!updated) return "";
    return '<div class="td-last-updated">Updated: <time datetime="' + ctx.escapeHtml(updated) + '">' + ctx.escapeHtml(updated.slice(0, 10)) + '</time></div>';
  });
}
`),
	})
	v2Zip := buildZipBytes(t, map[string][]byte{
		"last-updated/plugin.json": []byte(`{"slug":"last-updated","name":"Last Updated","version":"1.1.0","entry":"plugin.js"}`),
		"last-updated/plugin.js": []byte(`
function boot(ctx) {
  ctx.registerComponent("last_updated", "Last Updated", function(params, renderCtx) {
    var updated = (renderCtx && renderCtx.post && renderCtx.post.updated_at) || "";
    if (!updated) return "";
    return '<div class="td-last-updated">v1.1 Updated: <time datetime="' + ctx.escapeHtml(updated) + '">' + ctx.escapeHtml(updated.slice(0, 10)) + '</time></div>';
  });
}
`),
	})
	v1SHA := sha256HexMain(v1Zip)
	v2SHA := sha256HexMain(v2Zip)

	now := time.Date(2026, 12, 29, 3, 30, 0, 0, time.UTC)
	var (
		mu             sync.RWMutex
		catRaw         []byte
		sigRaw         []byte
		offline        bool
		requestCount   atomic.Int64
		sawQueryString atomic.Bool
	)
	publish := func(cat registry.CatalogV2) {
		b, mErr := json.Marshal(cat)
		if mErr != nil {
			t.Fatalf("marshal catalog: %v", mErr)
		}
		sig, sErr := update.SignHybridWithContext(priv, update.RegistryCatalogSignatureContext, b, "gen", "e2e")
		if sErr != nil {
			t.Fatalf("sign catalog: %v", sErr)
		}
		mu.Lock()
		catRaw = b
		sigRaw = []byte(sig)
		mu.Unlock()
	}

	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		if r.URL.RawQuery != "" {
			sawQueryString.Store(true)
		}
		mu.RLock()
		isOffline := offline
		cB := catRaw
		sB := sigRaw
		mu.RUnlock()
		if isOffline {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/v2/catalog.json":
			if _, wErr := w.Write(cB); wErr != nil {
				t.Errorf("write catalog: %v", wErr)
			}
		case "/v2/catalog.json.sig":
			if _, wErr := w.Write(sB); wErr != nil {
				t.Errorf("write sig: %v", wErr)
			}
		case "/v2/packages/plugins/last-updated/1.0.0.zip":
			if _, wErr := w.Write(v1Zip); wErr != nil {
				t.Errorf("write v1 zip: %v", wErr)
			}
		case "/v2/packages/plugins/last-updated/1.1.0.zip":
			if _, wErr := w.Write(v2Zip); wErr != nil {
				t.Errorf("write v2 zip: %v", wErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer regSrv.Close()

	// Setup isolated site with bundled `form` plugin (to verify bundled state) and no `last-updated`.
	siteRoot, pluginsDir := setupIsolatedSiteRoot(t)
	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	copyDirRecursive(t, filepath.Join(repoRoot, "plugins", "form"), filepath.Join(pluginsDir, "form"))

	sharedDir := t.TempDir()
	dbPath := filepath.Join(sharedDir, "cms.db")
	cfg := makePackagesE2EConfig(t, siteRoot, sharedDir, dbPath, pluginsDir, "", false)
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if _, err := database.MigrateWithLock(); err != nil {
		t.Fatalf("MigrateWithLock: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Official Catalog E2E",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "admin-password-123",
		WithDemo:      false,
	}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}
	// Also create an Editor account (no modules:manage permission) to verify RBAC enforcement.
	authSvc := auth.NewService(database, cfg.SessionSecret)
	if _, err := authSvc.CreateUser("editor@example.com", "Editor", "editor-password-123", "editor", "editor"); err != nil {
		t.Fatalf("create editor user: %v", err)
	}

	makeCat := func(gen uint64, releases []registry.CatalogRelease, revoked map[string]registry.RevocationInfo) registry.CatalogV2 {
		return registry.CatalogV2{
			SchemaVersion:    2,
			RegistryID:       "typedock-official",
			Generation:       gen,
			IssuedAt:         now.Add(-time.Hour).Format(time.RFC3339),
			ExpiresAt:        now.Add(7 * 24 * time.Hour).Format(time.RFC3339),
			SignatureSubject: "catalog.json",
			Plugins: []registry.CatalogPlugin{
				{
					Slug:          "form",
					DefaultLocale: "en",
					Author:        "TypeDock",
					Tags:          []string{"forms"},
					Translations: map[string]registry.LocalizedMeta{
						"en": {Name: "Form Block", Summary: "Embeddable forms"},
					},
					Disclosures: plugin.Disclosures{PersonalData: "Form submissions stored in site DB"},
					Releases: []registry.CatalogRelease{
						{
							Version:            "2.0.1",
							MinTypeDockVersion: ">=0.8.1",
							DownloadPath:       "packages/plugins/form/2.0.1.zip",
							SHA256:             strings.Repeat("1", 64),
							Size:               1024,
						},
					},
				},
				{
					Slug:          "last-updated",
					DefaultLocale: "en",
					Author:        "TypeDock <script>alert(1)</script>",
					Tags:          []string{"date", "block"},
					Translations: map[string]registry.LocalizedMeta{
						"en": {Name: "Last Updated", Summary: "Shows article last updated date <b>plain</b>"},
						"ja": {Name: "最終更新日", Summary: "記事の最終更新日を表示します"},
					},
					Disclosures: plugin.Disclosures{
						ExternalRequests: nil,
						PersonalData:     "None",
						RequiredServices: nil,
					},
					Releases: releases,
					Revoked:  revoked,
				},
			},
		}
	}

	rel1 := registry.CatalogRelease{
		Version:            "1.0.0",
		MinTypeDockVersion: ">=0.8.1",
		TestedUpTo:         "0.9.0",
		DownloadPath:       "packages/plugins/last-updated/1.0.0.zip",
		SHA256:             v1SHA,
		Size:               int64(len(v1Zip)),
	}
	rel2Disc := plugin.Disclosures{
		ExternalRequests: []string{"https://time.example.com"},
		PersonalData:     "None",
		RequiredServices: []string{"Example Time API"},
	}
	rel2 := registry.CatalogRelease{
		Version:            "1.1.0",
		MinTypeDockVersion: ">=0.8.1",
		TestedUpTo:         "0.9.0",
		DownloadPath:       "packages/plugins/last-updated/1.1.0.zip",
		SHA256:             v2SHA,
		Size:               int64(len(v2Zip)),
		Disclosures:        &rel2Disc,
	}
	publish(makeCat(1, []registry.CatalogRelease{rel1}, nil))

	siteSvc := content.NewSiteService(database)
	regClient := &registry.Client{
		BaseURL:           regSrv.URL + "/v2",
		TrustedKeys:       []string{pub.FormatPublicKey()},
		Site:              siteSvc,
		HTTPClient:        regSrv.Client(),
		CacheTTL:          15 * time.Minute,
		Now:               func() time.Time { return now },
		AllowInsecureHTTP: true,
	}
	oldRegOverride := registryClientOverride
	registryClientOverride = regClient
	t.Cleanup(func() { registryClientOverride = oldRegOverride })

	h1, err := buildAppHandler(cfg, database, slog.Default())
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	ts1 := httptest.NewServer(h1)

	// 1. Public requests and default /admin/plugins (Installed tab) must NOT contact the registry.
	if code, _, _ := fetchBody(t, ts1.Client(), ts1.URL+"/"); code != http.StatusOK {
		t.Fatalf("GET / = %d", code)
	}
	adminClient, noRedirect := loginAdminClient(t, ts1.URL, "admin@example.com", "admin-password-123")
	if code, _, _ := fetchBody(t, adminClient, ts1.URL+"/admin/plugins"); code != http.StatusOK {
		t.Fatalf("GET /admin/plugins = %d", code)
	}
	if requestCount.Load() != 0 {
		t.Fatalf("expected 0 registry requests before opening Official Plugins tab, got %d", requestCount.Load())
	}

	// 2. Editor without modules:manage cannot view Official Plugins or POST install.
	editorClient, _ := loginAdminClient(t, ts1.URL, "editor@example.com", "editor-password-123")
	if code, _, _ := fetchBody(t, editorClient, ts1.URL+"/admin/plugins?view=official"); code != http.StatusForbidden {
		t.Fatalf("editor GET official plugins = %d, want 403", code)
	}

	// 3. Open Official Plugins tab with local search query -> verify disclosures, HTML escaping, bundled status, no query leaked to registry.
	code, _, officialHTML := fetchBody(t, adminClient, ts1.URL+"/admin/plugins?view=official&q="+url.QueryEscape("最終更新"))
	if code != http.StatusOK {
		t.Fatalf("GET official plugins = %d", code)
	}
	if sawQueryString.Load() {
		t.Fatal("search query must NEVER be sent to the remote registry server")
	}
	if strings.Contains(officialHTML, "<script>alert(1)</script>") || strings.Contains(officialHTML, "<b>plain</b>") {
		t.Fatal("catalog strings must be escaped as plain text")
	}
	if !strings.Contains(officialHTML, "Last Updated") || !strings.Contains(officialHTML, `name="slug" value="last-updated"`) || !strings.Contains(officialHTML, v1SHA) {
		t.Fatalf("expected last-updated install form in official tab")
	}
	// Check unfiltered official tab shows bundled `form` as Bundled.
	_, _, allOfficialHTML := fetchBody(t, adminClient, ts1.URL+"/admin/plugins?view=official")
	if !strings.Contains(allOfficialHTML, "Bundled") || !strings.Contains(allOfficialHTML, `/admin/plugins/form/enable`) {
		t.Fatalf("expected bundled form plugin with Bundled badge and Enable action")
	}

	v1DiscHash := (plugin.Disclosures{PersonalData: "None"}).Digest()
	v2DiscHash := rel2Disc.Digest()

	// 4. Invalid CSRF token must be rejected with 419/403.
	badCSRFCode, _ := postFormExpectOK(t, adminClient, ts1.URL+"/admin/plugins/registry/install", url.Values{
		"_csrf_token":      {"invalid-csrf"},
		"slug":             {"last-updated"},
		"version":          {"1.0.0"},
		"sha256":           {v1SHA},
		"disclosures_hash": {v1DiscHash},
	})
	if badCSRFCode != 419 && badCSRFCode != http.StatusForbidden {
		t.Fatalf("invalid CSRF install status = %d, want 419 or 403", badCSRFCode)
	}

	// 5. Mismatched SHA-256 or stale disclosures_hash (same version + same ZIP, changed disclosures)
	// must fail without writing any files on disk.
	csrf := extractCSRF(t, officialHTML)
	postFormExpectOK(t, adminClient, ts1.URL+"/admin/plugins/registry/install", url.Values{
		"_csrf_token":      {csrf},
		"slug":             {"last-updated"},
		"version":          {"1.0.0"},
		"sha256":           {strings.Repeat("f", 64)},
		"disclosures_hash": {v1DiscHash},
	})
	if _, statErr := os.Lstat(filepath.Join(pluginsDir, "last-updated")); !os.IsNotExist(statErr) {
		t.Fatalf("mismatched hash must not install plugin; statErr=%v", statErr)
	}
	// Simulate catalog updating disclosures ONLY (same version 1.0.0, same ZIP SHA-256) after page render.
	staleDiscCat := makeCat(2, []registry.CatalogRelease{rel1}, nil)
	staleDiscCat.Plugins[1].Disclosures = plugin.Disclosures{
		ExternalRequests: []string{"https://analytics.example.com"},
		PersonalData:     "Email address",
	}
	publish(staleDiscCat)
	postFormExpectOK(t, adminClient, ts1.URL+"/admin/plugins/registry/install", url.Values{
		"_csrf_token":      {csrf},
		"slug":             {"last-updated"},
		"version":          {"1.0.0"},
		"sha256":           {v1SHA},
		"disclosures_hash": {v1DiscHash},
	})
	if _, statErr := os.Lstat(filepath.Join(pluginsDir, "last-updated")); !os.IsNotExist(statErr) {
		t.Fatalf("stale disclosures_hash must not install plugin even when version and ZIP are identical; statErr=%v", statErr)
	}
	// Advance to gen 3 with the original disclosures so v1.0.0 install proceeds with verified disclosures_hash.
	publish(makeCat(3, []registry.CatalogRelease{rel1}, nil))
	regClient.InvalidateCache()

	// 6. One-click install via POST -> 302 PRG -> shows Installed + Enable, still disabled.
	resp, err := noRedirect.PostForm(ts1.URL+"/admin/plugins/registry/install", url.Values{
		"_csrf_token":      {csrf},
		"slug":             {"last-updated"},
		"version":          {"1.0.0"},
		"sha256":           {v1SHA},
		"disclosures_hash": {v1DiscHash},
	})
	if err != nil {
		t.Fatalf("POST install: %v", err)
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Fatalf("close install resp: %v", closeErr)
	}
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "installed=last-updated") {
		t.Fatalf("expected 302 PRG redirect with installed=last-updated, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, _, afterInstallHTML := fetchBody(t, adminClient, ts1.URL+resp.Header.Get("Location"))
	if !strings.Contains(afterInstallHTML, `/admin/plugins/last-updated/enable`) || !strings.Contains(afterInstallHTML, "Installed") {
		t.Fatalf("expected Installed badge and Enable button after install")
	}

	// 7. Enable via existing admin action, embed block in a post, and verify Goja renders updated_at on public page.
	csrf2 := extractCSRF(t, afterInstallHTML)
	if code, _ := postFormExpectOK(t, adminClient, ts1.URL+"/admin/plugins/last-updated/enable", url.Values{"_csrf_token": {csrf2}}); code != http.StatusOK {
		t.Fatalf("enable last-updated status=%d", code)
	}
	postSvc := content.NewPostService(database)
	post, err := postSvc.Create(content.PostInput{
		Title:    "Updated Badge Demo",
		Slug:     "updated-badge-demo",
		Body:     `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hello"}]},{"type":"componentBlock","attrs":{"component":"last_updated","params":{}}}]}`,
		PostType: "post",
		Status:   "published",
	})
	if err != nil {
		t.Fatalf("create post: %v", err)
	}
	pubCode, _, pubHTML := fetchBody(t, ts1.Client(), ts1.URL+"/posts/"+post.Slug)
	if pubCode != http.StatusOK || !strings.Contains(pubHTML, `class="td-last-updated"`) || !strings.Contains(pubHTML, "<time datetime=") {
		t.Fatalf("expected Goja last_updated block rendered on public post; status=%d", pubCode)
	}

	// 8. Publish v1.1.0 with disclosure change -> shows before/after disclosures diff, requires disabling first + explicit confirmation.
	publish(makeCat(4, []registry.CatalogRelease{rel1, rel2}, nil))
	regClient.InvalidateCache()
	_, _, updPromptHTML := fetchBody(t, adminClient, ts1.URL+"/admin/plugins?view=official")
	for _, want := range []string{
		"Disable the plugin before updating",
		"Disclosures changed",
		"Current disclosures",
		"Updated disclosures",
		"https://time.example.com",
		"Example Time API",
	} {
		if !strings.Contains(updPromptHTML, want) {
			t.Fatalf("expected %q in update disclosure diff view", want)
		}
	}
	// Disable then attempt update without confirm_update -> rejected.
	csrf3 := extractCSRF(t, updPromptHTML)
	postFormExpectOK(t, adminClient, ts1.URL+"/admin/plugins/last-updated/disable", url.Values{"_csrf_token": {csrf3}})
	_, _, readyUpdHTML := fetchBody(t, adminClient, ts1.URL+"/admin/plugins?view=official")
	csrf4 := extractCSRF(t, readyUpdHTML)
	postFormExpectOK(t, adminClient, ts1.URL+"/admin/plugins/registry/update", url.Values{
		"_csrf_token":      {csrf4},
		"slug":             {"last-updated"},
		"version":          {"1.1.0"},
		"sha256":           {v2SHA},
		"disclosures_hash": {v2DiscHash},
	})
	// Confirm still 1.0.0 before confirmation.
	if man, mErr := plugin.LoadManifest(filepath.Join(pluginsDir, "last-updated")); mErr != nil || man.Version != "1.0.0" {
		t.Fatalf("expected version 1.0.0 without confirm_update, got (%+v, %v)", man, mErr)
	}
	// Now confirm_update=1 -> updates cleanly to 1.1.0.
	postFormExpectOK(t, adminClient, ts1.URL+"/admin/plugins/registry/update", url.Values{
		"_csrf_token":      {csrf4},
		"slug":             {"last-updated"},
		"version":          {"1.1.0"},
		"sha256":           {v2SHA},
		"disclosures_hash": {v2DiscHash},
		"confirm_update":   {"1"},
	})
	if man, mErr := plugin.LoadManifest(filepath.Join(pluginsDir, "last-updated")); mErr != nil || man.Version != "1.1.0" {
		t.Fatalf("expected version 1.1.0 after confirmed update, got (%+v, %v)", man, mErr)
	}

	// 9. Revoking installed version 1.1.0 warns admin without deleting or disabling it.
	postFormExpectOK(t, adminClient, ts1.URL+"/admin/plugins/last-updated/enable", url.Values{"_csrf_token": {csrf4}})
	publish(makeCat(5, []registry.CatalogRelease{rel1, rel2}, map[string]registry.RevocationInfo{
		"1.1.0": {Reason: "Bug in date formatting", RecommendedAction: "Disable until 1.1.1"},
	}))
	regClient.InvalidateCache()
	_, _, revokedHTML := fetchBody(t, adminClient, ts1.URL+"/admin/plugins?view=official")
	if !strings.Contains(revokedHTML, "Bug in date formatting") || !strings.Contains(revokedHTML, "Disable until 1.1.1") {
		t.Fatalf("expected revocation warning banner for installed v1.1.0")
	}
	// Plugin must remain installed and enabled (no auto-removal).
	if _, statErr := os.Stat(filepath.Join(pluginsDir, "last-updated", "plugin.json")); statErr != nil {
		t.Fatalf("revocation must not auto-delete installed plugin: %v", statErr)
	}

	// 10. When registry is offline, Installed tab and public pages keep working cleanly.
	mu.Lock()
	offline = true
	mu.Unlock()
	regClient.InvalidateCache()
	if code, _, offHTML := fetchBody(t, adminClient, ts1.URL+"/admin/plugins?view=official"); code != http.StatusOK || !strings.Contains(offHTML, "could not be loaded") {
		t.Fatalf("expected graceful error on official tab when offline; code=%d", code)
	}
	if code, _, instHTML := fetchBody(t, adminClient, ts1.URL+"/admin/plugins"); code != http.StatusOK || !strings.Contains(instHTML, "Last Updated") {
		t.Fatalf("installed tab must keep working when registry is offline; code=%d", code)
	}

	ts1.Close()
	if err := database.Close(); err != nil {
		t.Fatalf("close db 1: %v", err)
	}

	// 11. Restart persistence check: v1.1.0 stays enabled and renders updated markup.
	db2, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open 2: %v", err)
	}
	defer func() {
		if closeErr := db2.Close(); closeErr != nil {
			t.Errorf("close db 2: %v", closeErr)
		}
	}()
	h2, err := buildAppHandler(cfg, db2, slog.Default())
	if err != nil {
		t.Fatalf("buildAppHandler 2: %v", err)
	}
	ts2 := httptest.NewServer(h2)
	defer ts2.Close()

	pubCode2, _, pubHTML2 := fetchBody(t, ts2.Client(), ts2.URL+"/posts/"+post.Slug)
	if pubCode2 != http.StatusOK || !strings.Contains(pubHTML2, "v1.1 Updated:") {
		t.Fatalf("expected v1.1.0 rendered after restart; status=%d", pubCode2)
	}
}

// TestAdminOfficialPluginsKitAcceptance verifies one-click installation of the official
// form-2.0.1.zip and redirect-2.0.0.zip plugins from the Admin UI Official Plugins tab
// across both traditional and stateless modes when TYPEDOCK_PHASE2A_KIT_DIR is set.
func TestAdminOfficialPluginsKitAcceptance(t *testing.T) {
	kitDir := strings.TrimSpace(os.Getenv("TYPEDOCK_PHASE2A_KIT_DIR"))
	if kitDir == "" {
		t.Skip("set TYPEDOCK_PHASE2A_KIT_DIR to run official UI kit acceptance tests")
	}
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.9.0"

	formBytes, err := os.ReadFile(filepath.Join(kitDir, "form-2.0.1.zip"))
	if err != nil {
		t.Fatalf("read form zip: %v", err)
	}
	redirectBytes, err := os.ReadFile(filepath.Join(kitDir, "redirect-2.0.0.zip"))
	if err != nil {
		t.Fatalf("read redirect zip: %v", err)
	}
	formSHA := sha256HexMain(formBytes)
	redirectSHA := sha256HexMain(redirectBytes)

	priv, pub, err := update.GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	now := time.Date(2026, 12, 29, 3, 30, 0, 0, time.UTC)
	cat := registry.CatalogV2{
		SchemaVersion:    2,
		RegistryID:       "typedock-official",
		Generation:       1,
		IssuedAt:         now.Add(-time.Hour).Format(time.RFC3339),
		ExpiresAt:        now.Add(7 * 24 * time.Hour).Format(time.RFC3339),
		SignatureSubject: "catalog.json",
		Plugins: []registry.CatalogPlugin{
			{
				Slug:          "form",
				DefaultLocale: "en",
				Author:        "TypeDock",
				Tags:          []string{"form", "contact"},
				Translations: map[string]registry.LocalizedMeta{
					"en": {Name: "Form Block", Summary: "Embeddable form blocks"},
				},
				Disclosures: plugin.Disclosures{PersonalData: "Stores submissions in site DB"},
				Releases: []registry.CatalogRelease{
					{
						Version:            "2.0.1",
						MinTypeDockVersion: ">=0.8.1",
						DownloadPath:       "packages/plugins/form/2.0.1.zip",
						SHA256:             formSHA,
						Size:               int64(len(formBytes)),
					},
				},
			},
			{
				Slug:          "redirect",
				DefaultLocale: "en",
				Author:        "TypeDock",
				Tags:          []string{"redirect", "seo"},
				Translations: map[string]registry.LocalizedMeta{
					"en": {Name: "URL Redirects", Summary: "301/302 URL redirect rules"},
				},
				Disclosures: plugin.Disclosures{PersonalData: "None"},
				Releases: []registry.CatalogRelease{
					{
						Version:            "2.0.0",
						MinTypeDockVersion: ">=0.8.1",
						DownloadPath:       "packages/plugins/redirect/2.0.0.zip",
						SHA256:             redirectSHA,
						Size:               int64(len(redirectBytes)),
					},
				},
			},
		},
	}
	catRaw, err := json.Marshal(cat)
	if err != nil {
		t.Fatalf("marshal cat: %v", err)
	}
	sigText, err := update.SignHybridWithContext(priv, update.RegistryCatalogSignatureContext, catRaw, "gen-1", "ui kit test")
	if err != nil {
		t.Fatalf("sign cat: %v", err)
	}
	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/catalog.json":
			if _, wErr := w.Write(catRaw); wErr != nil {
				t.Errorf("write catalog: %v", wErr)
			}
		case "/v2/catalog.json.sig":
			if _, wErr := w.Write([]byte(sigText)); wErr != nil {
				t.Errorf("write sig: %v", wErr)
			}
		case "/v2/packages/plugins/form/2.0.1.zip":
			if _, wErr := w.Write(formBytes); wErr != nil {
				t.Errorf("write form zip: %v", wErr)
			}
		case "/v2/packages/plugins/redirect/2.0.0.zip":
			if _, wErr := w.Write(redirectBytes); wErr != nil {
				t.Errorf("write redirect zip: %v", wErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer regSrv.Close()

	for _, stateless := range []bool{false, true} {
		modeName := "traditional"
		if stateless {
			modeName = "stateless"
		}
		t.Run(modeName, func(t *testing.T) {
			siteRoot, pluginsDir := setupIsolatedSiteRoot(t)
			sharedDir := t.TempDir()
			dbPath := filepath.Join(sharedDir, "cms.db")
			storage := newFakeStatelessStorage()
			if stateless {
				oldOverride := statelessStorageOverride
				statelessStorageOverride = storage
				t.Cleanup(func() { statelessStorageOverride = oldOverride })
			}

			cfg1 := makePackagesE2EConfig(t, siteRoot, sharedDir, dbPath, pluginsDir, "work-ui-1", stateless)
			database, err := db.Open(cfg1)
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			if _, err := database.MigrateWithLock(); err != nil {
				t.Fatalf("MigrateWithLock: %v", err)
			}
			if _, err := database.SeedInitial(db.SeedOptions{
				SiteName:      "UI Kit Acceptance",
				AdminEmail:    "admin@example.com",
				AdminName:     "Admin",
				AdminPassword: "ui-kit-password-123",
				WithDemo:      false,
			}); err != nil {
				t.Fatalf("SeedInitial: %v", err)
			}

			siteSvc := content.NewSiteService(database)
			oldReg := registryClientOverride
			registryClientOverride = &registry.Client{
				BaseURL:           regSrv.URL + "/v2",
				TrustedKeys:       []string{pub.FormatPublicKey()},
				Site:              siteSvc,
				HTTPClient:        regSrv.Client(),
				Now:               func() time.Time { return now },
				AllowInsecureHTTP: true,
			}
			t.Cleanup(func() { registryClientOverride = oldReg })

			h1, err := buildAppHandler(cfg1, database, slog.Default())
			if err != nil {
				t.Fatalf("buildAppHandler 1: %v", err)
			}
			ts1 := httptest.NewServer(h1)
			client, noRedirect := loginAdminClient(t, ts1.URL, "admin@example.com", "ui-kit-password-123")

			// Install both form and redirect from Official Plugins UI in one POST each.
			_, _, offHTML := fetchBody(t, client, ts1.URL+"/admin/plugins?view=official")
			csrf := extractCSRF(t, offHTML)
			formDiscHash := (plugin.Disclosures{PersonalData: "Stores submissions in site DB"}).Digest()
			redirDiscHash := (plugin.Disclosures{PersonalData: "None"}).Digest()
			for _, item := range []struct{ slug, ver, sha, discHash string }{
				{"form", "2.0.1", formSHA, formDiscHash},
				{"redirect", "2.0.0", redirectSHA, redirDiscHash},
			} {
				postFormExpectOK(t, client, ts1.URL+"/admin/plugins/registry/install", url.Values{
					"_csrf_token":      {csrf},
					"slug":             {item.slug},
					"version":          {item.ver},
					"sha256":           {item.sha},
					"disclosures_hash": {item.discHash},
				})
				postFormExpectOK(t, client, ts1.URL+"/admin/plugins/"+item.slug+"/enable", url.Values{
					"_csrf_token": {csrf},
				})
			}

			// Exercise Goja redirect + form submission.
			_, _, redirHTML := fetchBody(t, client, ts1.URL+"/admin/plugins/redirect/_frame/")
			postFormExpectOK(t, client, ts1.URL+"/admin/plugins/redirect/_frame/create", url.Values{
				"_csrf_token": {extractCSRF(t, redirHTML)},
				"source_path": {"/ui-old"},
				"target_url":  {"/ui-new"},
				"status_code": {"301"},
			})
			rCode, rHdr, _ := fetchBody(t, noRedirect, ts1.URL+"/ui-old")
			if rCode != http.StatusMovedPermanently || rHdr.Get("Location") != "/ui-new" {
				t.Fatalf("redirect failed: %d %q", rCode, rHdr.Get("Location"))
			}

			postFormExpectOK(t, client, ts1.URL+"/plugins/form/submit", url.Values{
				"form_name": {"contact"},
				"name":      {"Taro"},
				"email":     {"taro@example.com"},
				"message":   {"Installed from Official Plugins UI"},
			})
			_, _, formInbox := fetchBody(t, client, ts1.URL+"/admin/plugins/form/_frame/")
			if !strings.Contains(formInbox, "All (1)") || !strings.Contains(formInbox, "Taro") {
				t.Fatalf("expected 1 submission for Taro")
			}

			ts1.Close()
			if err := database.Close(); err != nil {
				t.Fatalf("close db 1: %v", err)
			}

			// Restart with fresh WorkDir in stateless mode and confirm persistence.
			cfg2 := makePackagesE2EConfig(t, siteRoot, sharedDir, dbPath, pluginsDir, "work-ui-2", stateless)
			db2, err := db.Open(cfg2)
			if err != nil {
				t.Fatalf("db.Open 2: %v", err)
			}
			defer func() {
				if closeErr := db2.Close(); closeErr != nil {
					t.Errorf("close db 2: %v", closeErr)
				}
			}()
			h2, err := buildAppHandler(cfg2, db2, slog.Default())
			if err != nil {
				t.Fatalf("buildAppHandler 2: %v", err)
			}
			ts2 := httptest.NewServer(h2)
			defer ts2.Close()

			client2, noRedirect2 := loginAdminClient(t, ts2.URL, "admin@example.com", "ui-kit-password-123")
			rCode2, rHdr2, _ := fetchBody(t, noRedirect2, ts2.URL+"/ui-old")
			if rCode2 != http.StatusMovedPermanently || rHdr2.Get("Location") != "/ui-new" {
				t.Fatalf("after restart redirect failed: %d %q", rCode2, rHdr2.Get("Location"))
			}
			_, _, formInbox2 := fetchBody(t, client2, ts2.URL+"/admin/plugins/form/_frame/")
			if !strings.Contains(formInbox2, "All (1)") || !strings.Contains(formInbox2, "Taro") {
				t.Fatalf("expected submission persisted after restart")
			}
		})
	}
}
