package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
)

func TestExternalSourceV2FullStackEndToEnd(t *testing.T) {
	// Mock upstream serving:
	// - GitHub Docs Trees + Contents API for /docs and /docs/v2
	// - Generic JSON API for /shop
	// - Broken endpoint for /broken (must be skipped gracefully in /sitemap-sources.xml)
	var shopHits atomic.Int32
	var shopVersion atomic.Int32
	shopVersion.Store(1)

	installMD := `---
title: Quick Install
description: Install TypeDock in 1 minute.
order: 1
tags: [install, cli]
---

# Quick Install

Read [Overview](../index.md) next.
`
	readmeMD := `# Documentation Home

Welcome to our mounted docs!
`
	v2InstallMD := `# v2 Quick Install

This is version 2 documentation.
`

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/docs/git/trees/main":
			_, _ = w.Write([]byte(`{"tree":[
				{"path":"docs/README.md","type":"blob"},
				{"path":"docs/getting-started/install.md","type":"blob"}
			]}`))
		case "/repos/org/docs/contents/docs/README.md":
			enc := base64.StdEncoding.EncodeToString([]byte(readmeMD))
			_, _ = w.Write([]byte(`{"name":"README.md","path":"docs/README.md","encoding":"base64","content":"` + enc + `"}`))
		case "/repos/org/docs/contents/docs/getting-started/install.md":
			enc := base64.StdEncoding.EncodeToString([]byte(installMD))
			_, _ = w.Write([]byte(`{"name":"install.md","path":"docs/getting-started/install.md","encoding":"base64","content":"` + enc + `"}`))
		case "/repos/org/docs/git/trees/v2":
			_, _ = w.Write([]byte(`{"tree":[{"path":"docs/install.md","type":"blob"}]}`))
		case "/repos/org/docs/contents/docs/install.md":
			enc := base64.StdEncoding.EncodeToString([]byte(v2InstallMD))
			_, _ = w.Write([]byte(`{"name":"install.md","path":"docs/install.md","encoding":"base64","content":"` + enc + `"}`))
		case "/shop/items":
			shopHits.Add(1)
			v := shopVersion.Load()
			if v == 1 {
				_, _ = w.Write([]byte(`[{"id":"w1","slug":"widget-1","path":"widget-1","title":"Widget One v1","excerpt":"First version","body":"Great widget."}]`))
			} else {
				_, _ = w.Write([]byte(`[{"id":"w1","slug":"widget-1","path":"widget-1","title":"Widget One v2","excerpt":"Updated version","body":"Updated widget."}]`))
			}
		case "/broken/items":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"upstream failed"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	prevClient := externalHTTPClientOverride
	externalHTTPClientOverride = upstream.Client()
	t.Cleanup(func() { externalHTTPClientOverride = prevClient })

	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	// Copy default theme into a temp themes dir so we can also test custom source layout resolution!
	customThemesDir := filepath.Join(tmp, "themes")
	copyDirSimple(t, filepath.Join(wd, "themes", "default"), filepath.Join(customThemesDir, "default"))
	// Add custom layout for provider `github_docs`: source-github_docs-detail.html
	customLayout := `<!doctype html><html><body><main data-layout="source-github_docs-detail"><h1>{{ item.title }}</h1><div class="doc-body">{{ item.rendered_body|safe }}</div><nav>{% for g in groups %}<a href="{{ g.url }}">{{ g.label }}</a>{% endfor %}</nav>{% if item.markdown_url %}<a class="md-link" href="{{ item.markdown_url }}">Raw MD</a>{% endif %}</main></body></html>`
	if err := os.WriteFile(filepath.Join(customThemesDir, "default", "layouts", "source-github_docs-detail.html"), []byte(customLayout), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.ThemesDir = customThemesDir
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	adminID, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "External V2 Test",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
		WithDemo:      true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create a published static Hub/LP page at /shop to test exact-match static page override!
	postSvc := content.NewPostService(database)
	if _, err := postSvc.Create(content.PostInput{
		PostType: "page",
		Title:    "Custom Shop Hub Page",
		Slug:     "shop",
		Status:   "published",
		Body:     "Welcome to our handcrafted static Shop Hub!",
		AuthorID: adminID,
	}); err != nil {
		t.Fatalf("create /shop static page: %v", err)
	}

	// Enable bundled github-docs plugin before booting app
	siteSvc := content.NewSiteService(database)
	if err := siteSvc.Set("plugins.enabled", []string{"github-docs"}, "plugins"); err != nil {
		t.Fatal(err)
	}

	handler, qSvc, _, err := buildApp(cfg, database, nil, nil, true)
	if err != nil {
		t.Fatalf("buildApp: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// 1. Admin login
	resp, err := client.Get(ts.URL + "/admin/login")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/login: err=%v status=%d", err, resp.StatusCode)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(loginHTML))

	resp, err = client.PostForm(ts.URL+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/login: err=%v status=%d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 2. Open /admin/external-sources/new and verify github_docs schema is present!
	resp, err = client.Get(ts.URL + "/admin/external-sources/new")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/external-sources/new: err=%v status=%d", err, resp.StatusCode)
	}
	newFormHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(newFormHTML), `"key":"github_docs"`) || !strings.Contains(string(newFormHTML), `"key":"repo"`) {
		t.Fatalf("expected github_docs schema JSON in /admin/external-sources/new")
	}
	csrf = extractCSRF(t, string(newFormHTML))

	// 3. Create /docs (github_docs), /docs/v2 (github_docs), /shop (generic_json + webhook secret + refresh interval), and /broken
	createSource := func(vals url.Values) {
		t.Helper()
		vals.Set("_csrf_token", csrf)
		r, err := client.PostForm(ts.URL+"/admin/external-sources", vals)
		if err != nil || r.StatusCode != 200 {
			t.Fatalf("POST /admin/external-sources (%s): err=%v status=%d", vals.Get("slug"), err, r.StatusCode)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if !strings.HasSuffix(r.Request.URL.Path, "/edit") {
			t.Fatalf("expected create to stay on edit screen, got %s", r.Request.URL.Path)
		}
		if !strings.Contains(string(b), vals.Get("name")) {
			t.Fatalf("expected %q in edit screen after create", vals.Get("name"))
		}
		csrf = extractCSRF(t, string(b))
	}

	createSource(url.Values{
		"name":                       {"Docs"},
		"slug":                       {"docs"},
		"provider":                   {"github_docs"},
		"mount_path":                 {"/docs"},
		"include_in_sitemap_present": {"1"},
		"include_in_sitemap":         {"1"},
		"config[repo]":               {"org/docs"},
		"config[branch]":             {"main"},
		"config[path]":               {"docs"},
		"config[api_base]":           {upstream.URL},
		"cred[token]":                {"ghp-initial-secret"},
		"cache_ttl_seconds":          {"600"},
	})
	createSource(url.Values{
		"name":                       {"Docs v2"},
		"slug":                       {"docs-v2"},
		"provider":                   {"github_docs"},
		"mount_path":                 {"/docs/v2"},
		"include_in_sitemap_present": {"1"},
		"include_in_sitemap":         {"1"},
		"config[repo]":               {"org/docs"},
		"config[branch]":             {"v2"},
		"config[path]":               {"docs"},
		"config[api_base]":           {upstream.URL},
		"cache_ttl_seconds":          {"600"},
	})
	createSource(url.Values{
		"name":                       {"Shop Catalog"},
		"slug":                       {"shop"},
		"provider":                   {"generic_json"},
		"mount_path":                 {"/shop"},
		"include_in_sitemap_present": {"1"},
		"include_in_sitemap":         {"1"},
		"config[endpoint]":           {upstream.URL + "/shop/items"},
		"cache_ttl_seconds":          {"600"},
		"refresh_interval_minutes":   {"15"},
		"revalidate_secret":          {"whsec-12345"},
	})
	createSource(url.Values{
		"name":                       {"Broken Source"},
		"slug":                       {"broken"},
		"provider":                   {"generic_json"},
		"mount_path":                 {"/broken"},
		"include_in_sitemap_present": {"1"},
		"include_in_sitemap":         {"1"},
		"config[endpoint]":           {upstream.URL + "/broken/items"},
		"cache_ttl_seconds":          {"600"},
	})

	// 4. Test Admin Edit form preserves credentials when password field is left blank
	extSvc := external.NewService(database, cfg.AppKey)
	docsSrc, err := extSvc.GetBySlug("docs")
	if err != nil || docsSrc == nil || !docsSrc.HasCredentials {
		t.Fatalf("expected docs source with credentials, got %+v err=%v", docsSrc, err)
	}
	resp, err = client.Get(ts.URL + "/admin/external-sources/" + docsSrc.ID + "/edit")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET edit form: err=%v status=%d", err, resp.StatusCode)
	}
	editHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf = extractCSRF(t, string(editHTML))
	resp, err = client.PostForm(ts.URL+"/admin/external-sources/"+docsSrc.ID, url.Values{
		"_csrf_token":                {csrf},
		"name":                       {"Docs Updated"},
		"slug":                       {"docs"},
		"provider":                   {"github_docs"},
		"mount_path":                 {"/docs"},
		"include_in_sitemap_present": {"1"},
		"include_in_sitemap":         {"1"},
		"config[repo]":               {"org/docs"},
		"config[branch]":             {"main"},
		"config[path]":               {"docs"},
		"config[api_base]":           {upstream.URL},
		"cred[token]":                {""}, // blank -> keep existing!
		"cache_ttl_seconds":          {"600"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST edit source: err=%v status=%d", err, resp.StatusCode)
	}
	if !strings.HasSuffix(resp.Request.URL.Path, "/admin/external-sources/"+docsSrc.ID+"/edit") {
		t.Fatalf("expected update to stay on edit screen, got %s", resp.Request.URL.Path)
	}
	resp.Body.Close()
	docsAfterEdit, _ := extSvc.GetByID(docsSrc.ID)
	if docsAfterEdit == nil || docsAfterEdit.Name != "Docs Updated" || !docsAfterEdit.HasCredentials {
		t.Fatalf("expected edit to preserve credentials and update name, got %+v", docsAfterEdit)
	}

	// 5. Frontend Routing Checks:
	// 5a. Mount root /docs renders README.md index item using custom source-github_docs-detail.html layout
	getBody := func(p string, wantStatus int) (string, http.Header) {
		t.Helper()
		r, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		if r.StatusCode != wantStatus {
			t.Fatalf("GET %s status=%d, want %d; body=%s", p, r.StatusCode, wantStatus, string(b))
		}
		return string(b), r.Header
	}

	body, _ := getBody("/docs", 200)
	if !strings.Contains(body, `data-layout="source-github_docs-detail"`) || !strings.Contains(body, "Documentation Home") {
		t.Fatalf("expected /docs to render index item with source-github_docs-detail.html, got:\n%s", body)
	}

	// 5b. Nested item /docs/getting-started/install + rewritten link + groups nav + .md link
	body, _ = getBody("/docs/getting-started/install", 200)
	for _, want := range []string{"Quick Install", `href="/docs"`, `href="/docs/getting-started"`, `href="/docs/getting-started/install.md"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("/docs/getting-started/install missing %q:\n%s", want, body)
		}
	}

	// 5c. Raw Markdown endpoint /docs/getting-started/install.md
	mdBody, mdHdr := getBody("/docs/getting-started/install.md", 200)
	if !strings.Contains(mdHdr.Get("Content-Type"), "text/markdown") || !strings.Contains(mdBody, "# Quick Install") {
		t.Fatalf("unexpected .md endpoint response: ct=%q body=%q", mdHdr.Get("Content-Type"), mdBody)
	}

	// 5d. Group archive /docs/getting-started
	body, _ = getBody("/docs/getting-started", 200)
	if !strings.Contains(body, "Getting Started") {
		t.Fatalf("expected group archive /docs/getting-started to show group label:\n%s", body)
	}

	// 5e. Longest-prefix match: /docs/v2/install routes to docs-v2, NOT /docs
	body, _ = getBody("/docs/v2/install", 200)
	if !strings.Contains(body, "v2 Quick Install") {
		t.Fatalf("expected longest-prefix match /docs/v2/install to serve v2 doc:\n%s", body)
	}

	// 5f. Static page exact-match override at /shop, while /shop/widget-1 serves mounted external source item!
	body, _ = getBody("/shop", 200)
	if !strings.Contains(body, "handcrafted static Shop Hub") {
		t.Fatalf("expected static CMS page to override /shop exact path:\n%s", body)
	}
	body, _ = getBody("/shop/widget-1", 200)
	if !strings.Contains(body, "Widget One v1") {
		t.Fatalf("expected /shop/widget-1 to serve external source item:\n%s", body)
	}

	// 5g. Legacy /sources/docs route is removed (404)
	getBody("/sources/docs", 404)

	// 6. XML Sitemaps: /sitemap.xml includes /sitemap-sources.xml; /sitemap-sources.xml emits items, deduplicates /shop, skips /broken
	smIdx, _ := getBody("/sitemap.xml", 200)
	if !strings.Contains(smIdx, "/sitemap-sources.xml") {
		t.Fatalf("expected /sitemap.xml to reference /sitemap-sources.xml:\n%s", smIdx)
	}
	smSrc, _ := getBody("/sitemap-sources.xml", 200)
	for _, want := range []string{"/docs</loc>", "/docs/getting-started/install</loc>", "/docs/v2/install</loc>", "/shop/widget-1</loc>"} {
		if !strings.Contains(smSrc, want) {
			t.Fatalf("/sitemap-sources.xml missing %q:\n%s", want, smSrc)
		}
	}
	if strings.Contains(smSrc, "/shop</loc>") {
		t.Fatalf("/sitemap-sources.xml must NOT duplicate static Hub page /shop:\n%s", smSrc)
	}
	if strings.Contains(smSrc, "/broken") {
		t.Fatalf("/sitemap-sources.xml must gracefully skip broken upstream source:\n%s", smSrc)
	}

	// 7. Webhook Revalidate endpoint: POST /api/v1/sources/{slug}/revalidate
	// 7a. Source without secret -> unified 401 (prevents source slug/webhook enumeration)
	req401NoSecret, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/sources/docs/revalidate", nil)
	r401NoSecret, err := http.DefaultClient.Do(req401NoSecret)
	if err != nil || r401NoSecret.StatusCode != 401 {
		t.Fatalf("expected unified 401 for source without revalidate_secret, got %v %d", err, r401NoSecret.StatusCode)
	}
	r401NoSecret.Body.Close()

	// 7b. Wrong secret -> 401
	req401, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/sources/shop/revalidate", nil)
	req401.Header.Set("Authorization", "Bearer wrong-secret")
	r401, err := http.DefaultClient.Do(req401)
	if err != nil || r401.StatusCode != 401 {
		t.Fatalf("expected 401 for wrong revalidate_secret, got %v %d", err, r401.StatusCode)
	}
	r401.Body.Close()

	// 7c. Valid secret + ?warm=1 refreshes upstream v2 immediately!
	shopVersion.Store(2)
	reqOK, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/sources/shop/revalidate?warm=1", nil)
	reqOK.Header.Set("Authorization", "Bearer whsec-12345")
	rOK, err := http.DefaultClient.Do(reqOK)
	if err != nil || rOK.StatusCode != 200 {
		t.Fatalf("expected 200 for valid revalidate warm, got %v %d", err, rOK.StatusCode)
	}
	var revalResp map[string]any
	_ = json.NewDecoder(rOK.Body).Decode(&revalResp)
	rOK.Body.Close()
	if revalResp["ok"] != true || revalResp["warmed"] != true {
		t.Fatalf("unexpected revalidate response: %#v", revalResp)
	}

	// Frontend now serves v2 immediately!
	body, _ = getBody("/shop/widget-1", 200)
	if !strings.Contains(body, "Widget One v2") {
		t.Fatalf("expected /shop/widget-1 to serve updated v2 after webhook revalidate:\n%s", body)
	}

	// 8. Queue Tick scheduled refresh runs RefreshDueSources
	// Reset last_refreshed_at on shop so it is due for refresh
	_, _ = database.Exec(`UPDATE external_sources SET last_refreshed_at = NULL WHERE slug = 'shop'`)
	beforeTickHits := shopHits.Load()
	tickRes, err := qSvc.Tick(context.Background(), 10)
	if err != nil || tickRes.ExternalRefreshed != 1 || shopHits.Load() <= beforeTickHits {
		t.Fatalf("expected queue.Tick to refresh due external source: res=%+v err=%v hits=%d (before=%d)", tickRes, err, shopHits.Load(), beforeTickHits)
	}
}

func copyDirSimple(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		sp := filepath.Join(src, e.Name())
		dp := filepath.Join(dst, e.Name())
		if e.IsDir() {
			copyDirSimple(t, sp, dp)
		} else {
			b, err := os.ReadFile(sp)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dp, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}
