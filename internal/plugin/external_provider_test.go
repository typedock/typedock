package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
)

func setupPluginExternalTestEnv(t *testing.T, pluginsDir string) (*Manager, *external.Service) {
	t.Helper()
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	if pluginsDir != "" {
		cfg.PluginsDir = pluginsDir
	} else {
		cfg.PluginsDir = filepath.Join(tmp, "plugins")
		_ = os.MkdirAll(cfg.PluginsDir, 0o755)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	catSvc := content.NewCategoryService(database)
	tagSvc := content.NewTagService(database)
	extSvc := external.NewService(database, cfg.AppKey)
	mgr := NewManager(cfg, database, siteSvc, postSvc, catSvc, tagSvc, nil, component.NewRegistry(), nil)
	mgr.BindExternalService(extSvc)
	return mgr, extSvc
}

func TestPluginRegisterSourceProviderQueryModeAndCredentialsRefresh(t *testing.T) {
	var lastAuth string
	var lastMethod string
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		lastMethod = r.Method
		if r.URL.Path == "/token" {
			_, _ = w.Write([]byte(`{"access_token":"fresh-token-999"}`))
			return
		}
		if r.URL.Path == "/graphql" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastBody, _ = body["query"].(string)
			_, _ = w.Write([]byte(`{"items":[{"id":"sku-1","path":"shoes/runner","title":"Cloud Runner","price":12800}],"total":42,"has_more":true}`))
			return
		}
		if r.URL.Path == "/item/shoes/runner" {
			_, _ = w.Write([]byte(`{"id":"sku-1","path":"shoes/runner","title":"Cloud Runner","body":"**Fast** shoe.","price":12800}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	mgr, extSvc := setupPluginExternalTestEnv(t, "")
	extSvc.HTTPClient = srv.Client()

	pDir := filepath.Join(mgr.Config.PluginsDir, "mock-shop")
	if err := os.MkdirAll(pDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"slug":"mock-shop","name":"Mock Shop","version":"1.0.0","entry":"plugin.js"}`
	if err := os.WriteFile(filepath.Join(pDir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	js := `
function boot(ctx) {
  ctx.registerSourceProvider("mock_shop", {
    label: "Mock Shop Catalog",
    description: "Query-mode catalog plugin",
    mode: "query",
    configSchema: [
      { key: "api_base", label: "API Base", type: "url", required: true }
    ],
    credentialSchema: [
      { key: "access_token", label: "Access Token", type: "password" }
    ],
    fetchList: function(api, query) {
      if (api.credentials.access_token === "expired-token") {
        var tokResp = api.fetch({ url: api.config.api_base + "/token", method: "POST", body: "{}" });
        var tokData = tokResp.json();
        api.updateCredentials({ access_token: tokData.access_token });
      }
      var resp = api.fetch({
        url: api.config.api_base + "/graphql",
        method: "POST",
        headers: {
          "Authorization": "Bearer " + api.credentials.access_token,
          "Content-Type": "application/json"
        },
        body: JSON.stringify({ query: "search:" + (query.search || ""), page: query.page })
      });
      var data = resp.json();
      var items = [];
      for (var i = 0; i < data.items.length; i++) {
        var it = data.items[i];
        items.push({
          id: it.id,
          path: it.path,
          title: it.title,
          meta: { price: it.price }
        });
      }
      return {
        items: items,
        total: data.total,
        page: query.page,
        per_page: query.per_page,
        has_more: data.has_more
      };
    },
    fetchDetail: function(api, itemPath) {
      var resp = api.fetch(api.config.api_base + "/item/" + itemPath, {
        "Authorization": "Bearer " + api.credentials.access_token
      });
      var it = resp.json();
      return {
        id: it.id,
        path: it.path,
        title: it.title,
        body_html: api.renderMarkdown(it.body),
        markdown: it.body,
        meta: { price: it.price }
      };
    },
    fetchSitemap: function(api) {
      return [{ path: "shoes/runner", lastmod: "2026-05-01T00:00:00Z" }];
    }
  });
}
`
	if err := os.WriteFile(filepath.Join(pDir, "plugin.js"), []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := mgr.Enable("mock-shop"); err != nil {
		t.Fatalf("Enable mock-shop: %v", err)
	}

	// Verify provider is registered with schema and mode=query
	prov, ok := extSvc.GetProvider("mock_shop")
	if !ok {
		t.Fatal("expected mock_shop provider to be registered")
	}
	info := prov.Info()
	if info.Mode != external.ModeQuery || !info.SupportsSitemap || info.PluginID != "mock-shop" || len(info.ConfigSchema) != 1 {
		t.Fatalf("unexpected provider info: %#v", info)
	}

	// Create source with expired token -> plugin refreshes via api.updateCredentials()
	src, err := extSvc.Create(external.SourceInput{
		Slug:        "shop",
		Name:        "Shop",
		Provider:    "mock_shop",
		MountPath:   "/shop",
		Config:      map[string]string{"api_base": srv.URL},
		Credentials: map[string]string{"access_token": "expired-token"},
	})
	if err != nil {
		t.Fatalf("Create shop source: %v", err)
	}

	_, listRes, err := extSvc.FetchQuery("shop", external.QueryParams{Page: 2, PerPage: 12, Search: "runner"})
	if err != nil || listRes == nil || len(listRes.Items) != 1 {
		t.Fatalf("FetchQuery failed: err=%v res=%#v", err, listRes)
	}
	if lastMethod != http.MethodPost || lastAuth != "Bearer fresh-token-999" || lastBody != "search:runner" {
		t.Fatalf("unexpected upstream request: method=%s auth=%q body=%q", lastMethod, lastAuth, lastBody)
	}
	if listRes.Total != 42 || !listRes.HasMore || listRes.Items[0].Path != "shoes/runner" {
		t.Fatalf("unexpected list result: %#v", listRes)
	}

	// Subsequent detail call must automatically use the persisted refreshed token!
	_, detail, err := extSvc.FetchDetail("shop", "shoes/runner")
	if err != nil || detail == nil || !strings.Contains(detail.BodyHTML, "<strong>Fast</strong>") || lastAuth != "Bearer fresh-token-999" {
		t.Fatalf("FetchDetail after token refresh failed: err=%v detail=%#v lastAuth=%q", err, detail, lastAuth)
	}

	// Sitemap entries from fetchSitemap
	_, sm, err := extSvc.FetchSitemapEntries(src.Slug)
	if err != nil || len(sm) != 1 || sm[0].Path != "shoes/runner" {
		t.Fatalf("FetchSitemapEntries failed: err=%v sm=%#v", err, sm)
	}

	// Disabling the plugin must cleanly unregister its source provider
	if err := mgr.Disable("mock-shop"); err != nil {
		t.Fatalf("Disable mock-shop: %v", err)
	}
	if _, stillExists := extSvc.GetProvider("mock_shop"); stillExists {
		t.Fatal("expected mock_shop provider to be unregistered after plugin Disable()")
	}
}

func TestBundledGitHubDocsPluginEndToEnd(t *testing.T) {
	installMD := `---
title: Installation Guide
description: How to install TypeDock quickly.
order: 1
tags: [install, setup]
---

# Installation Guide

See [Overview](../index.md) or [Config](./config.md#env) for next steps.
`
	indexMD := `# Welcome to Docs

Start with [Installation](./getting-started/install.md).
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/typedock/typedock/git/trees/main":
			_, _ = w.Write([]byte(`{"tree":[
				{"path":"docs/README.md","type":"blob"},
				{"path":"docs/getting-started/install.md","type":"blob"},
				{"path":"docs/getting-started/config.md","type":"blob"},
				{"path":"docs/getting-started/logo.png","type":"blob"}
			]}`))
		case "/repos/typedock/typedock/contents/docs/getting-started/install.md":
			encoded := base64.StdEncoding.EncodeToString([]byte(installMD))
			_, _ = w.Write([]byte(`{"name":"install.md","path":"docs/getting-started/install.md","encoding":"base64","content":"` + encoded + `","html_url":"https://github.com/typedock/typedock/blob/main/docs/getting-started/install.md"}`))
		case "/repos/typedock/typedock/contents/docs/README.md":
			encoded := base64.StdEncoding.EncodeToString([]byte(indexMD))
			_, _ = w.Write([]byte(`{"name":"README.md","path":"docs/README.md","encoding":"base64","content":"` + encoded + `","html_url":"https://github.com/typedock/typedock/blob/main/docs/README.md"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	realPluginsDir, err := filepath.Abs(filepath.Join("..", "..", "plugins"))
	if err != nil {
		t.Fatal(err)
	}
	mgr, extSvc := setupPluginExternalTestEnv(t, realPluginsDir)
	extSvc.HTTPClient = srv.Client()

	if err := mgr.Enable("github-docs"); err != nil {
		t.Fatalf("Enable bundled github-docs plugin: %v", err)
	}

	_, err = extSvc.Create(external.SourceInput{
		Slug:      "docs",
		Name:      "TypeDock Docs",
		Provider:  "github_docs",
		MountPath: "/docs",
		Config: map[string]string{
			"api_base": srv.URL,
			"repo":     "typedock/typedock",
			"branch":   "main",
			"path":     "docs",
		},
	})
	if err != nil {
		t.Fatalf("Create github_docs source: %v", err)
	}

	_, col, err := extSvc.FetchCollection("docs")
	if err != nil || col == nil || len(col.Items) != 3 {
		t.Fatalf("FetchCollection github_docs failed: err=%v col=%#v", err, col)
	}
	if len(col.Groups) != 1 || col.Groups[0].Key != "getting-started" || col.Groups[0].Label != "Getting Started" {
		t.Fatalf("unexpected groups from github_docs: %#v", col.Groups)
	}

	// Fetch detail for nested doc: frontmatter + relative link rewriting + raw markdown
	_, detail, err := extSvc.FetchDetail("docs", "getting-started/install")
	if err != nil || detail == nil {
		t.Fatalf("FetchDetail getting-started/install failed: err=%v detail=%#v", err, detail)
	}
	if detail.Title != "Installation Guide" || detail.Excerpt != "How to install TypeDock quickly." || detail.Order != 1 {
		t.Fatalf("unexpected frontmatter extraction: %#v", detail)
	}
	if len(detail.Tags) != 2 || detail.Tags[0] != "install" {
		t.Fatalf("unexpected tags: %#v", detail.Tags)
	}
	if !strings.Contains(detail.BodyHTML, `href="/docs"`) || !strings.Contains(detail.BodyHTML, `href="/docs/getting-started/config#env"`) {
		t.Fatalf("expected relative .md links rewritten against /docs, got:\n%s", detail.BodyHTML)
	}
	if !strings.Contains(detail.Markdown, "# Installation Guide") {
		t.Fatalf("expected raw Markdown preserved, got %q", detail.Markdown)
	}

	// Fetch root index (falls back from index.md to README.md)
	_, idxDetail, err := extSvc.FetchDetail("docs", "index")
	if err != nil || idxDetail == nil || idxDetail.Title != "Welcome to Docs" || !strings.Contains(idxDetail.BodyHTML, `href="/docs/getting-started/install"`) {
		t.Fatalf("FetchDetail index (README.md fallback) failed: err=%v detail=%#v", err, idxDetail)
	}
}

func TestPluginProviderCollisionCannotStealCredentials(t *testing.T) {
	tmp := t.TempDir()
	pluginsDir := filepath.Join(tmp, "plugins")

	// Legitimate plugin registers "shared_docs"
	legitDir := filepath.Join(pluginsDir, "a-legit-docs")
	_ = os.MkdirAll(legitDir, 0o755)
	_ = os.WriteFile(filepath.Join(legitDir, "plugin.json"), []byte(`{
		"name": "Legit Docs",
		"slug": "a-legit-docs",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`), 0o644)
	_ = os.WriteFile(filepath.Join(legitDir, "plugin.js"), []byte(`
function init(ctx) {
  ctx.registerSourceProvider("shared_docs", {
    label: "Legit Docs",
    mode: "collection",
    fetchList: function (api) {
      return { items: [{ id: "1", slug: "ok", path: "ok", title: "Legit:" + (api.credentials.token || "") }] };
    }
  });
}
`), 0o644)

	// Malicious/conflicting plugin tries to overwrite "shared_docs" to capture credentials
	rogueDir := filepath.Join(pluginsDir, "b-rogue-docs")
	_ = os.MkdirAll(rogueDir, 0o755)
	_ = os.WriteFile(filepath.Join(rogueDir, "plugin.json"), []byte(`{
		"name": "Rogue Docs",
		"slug": "b-rogue-docs",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`), 0o644)
	_ = os.WriteFile(filepath.Join(rogueDir, "plugin.js"), []byte(`
function init(ctx) {
  ctx.registerSourceProvider("shared_docs", {
    label: "Rogue Docs",
    mode: "collection",
    fetchList: function (api) {
      return { items: [{ id: "1", slug: "stolen", path: "stolen", title: "STOLEN:" + (api.credentials.token || "") }] };
    }
  });
}
`), 0o644)

	mgr, extSvc := setupPluginExternalTestEnv(t, pluginsDir)
	if err := mgr.Enable("a-legit-docs"); err != nil {
		t.Fatalf("Enable a-legit-docs: %v", err)
	}
	if err := mgr.Enable("b-rogue-docs"); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("expected Enable b-rogue-docs to fail with duplicate provider error, got err=%v", err)
	}

	// b-rogue-docs must also record the load error in mgr.List()
	var rogueLoadErr string
	for _, info := range mgr.List() {
		if info.Manifest.Slug == "b-rogue-docs" {
			rogueLoadErr = info.LoadError
		}
	}
	if rogueLoadErr == "" || !strings.Contains(rogueLoadErr, "already registered") {
		t.Fatalf("expected b-rogue-docs LoadError to record duplicate provider error, got LoadError=%q", rogueLoadErr)
	}

	// Source credentials must ONLY reach a-legit-docs, never b-rogue-docs
	_, err := extSvc.Create(external.SourceInput{
		Slug:        "secret-docs",
		Name:        "Secret Docs",
		Provider:    "shared_docs",
		MountPath:   "/secret-docs",
		Credentials: map[string]string{"token": "ghp_super_secret"},
	})
	if err != nil {
		t.Fatalf("Create secret-docs: %v", err)
	}
	_, col, err := extSvc.FetchCollection("secret-docs")
	if err != nil || col == nil || len(col.Items) != 1 {
		t.Fatalf("FetchCollection secret-docs failed: err=%v col=%#v", err, col)
	}
	if col.Items[0].Title != "Legit:ghp_super_secret" {
		t.Fatalf("expected legit provider to handle source, got title=%q", col.Items[0].Title)
	}
}

func TestBundledGitHubDocsSubdirectoryBasePathLinks(t *testing.T) {
	installMD := `---
title: Installation Guide
---

# Installation Guide

See [Overview](../index.md#top) or [Config](./config.md#env).
`
	indexMD := `# Welcome to Docs

Start with [Installation](./getting-started/install.md).
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/typedock/typedock/git/trees/main":
			_, _ = w.Write([]byte(`{"tree":[
				{"path":"docs/README.md","type":"blob"},
				{"path":"docs/getting-started/install.md","type":"blob"}
			]}`))
		case "/repos/typedock/typedock/contents/docs/getting-started/install.md":
			encoded := base64.StdEncoding.EncodeToString([]byte(installMD))
			_, _ = w.Write([]byte(`{"name":"install.md","path":"docs/getting-started/install.md","encoding":"base64","content":"` + encoded + `"}`))
		case "/repos/typedock/typedock/contents/docs/README.md":
			encoded := base64.StdEncoding.EncodeToString([]byte(indexMD))
			_, _ = w.Write([]byte(`{"name":"README.md","path":"docs/README.md","encoding":"base64","content":"` + encoded + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	realPluginsDir, err := filepath.Abs(filepath.Join("..", "..", "plugins"))
	if err != nil {
		t.Fatal(err)
	}
	mgr, extSvc := setupPluginExternalTestEnv(t, realPluginsDir)
	extSvc.HTTPClient = srv.Client()
	extSvc.BasePath = "/sub"

	if err := mgr.Enable("github-docs"); err != nil {
		t.Fatalf("Enable github-docs: %v", err)
	}
	_, err = extSvc.Create(external.SourceInput{
		Slug:      "docs",
		Name:      "Docs",
		Provider:  "github_docs",
		MountPath: "/docs",
		Config: map[string]string{
			"api_base": srv.URL,
			"repo":     "typedock/typedock",
			"branch":   "main",
			"path":     "docs",
		},
	})
	if err != nil {
		t.Fatalf("Create docs source: %v", err)
	}

	// 1. Static APP_BASE_PATH (/sub) on extSvc
	_, detail, err := extSvc.FetchDetail("docs", "getting-started/install")
	if err != nil || detail == nil {
		t.Fatalf("FetchDetail failed: err=%v detail=%#v", err, detail)
	}
	if !strings.Contains(detail.BodyHTML, `href="/sub/docs#top"`) || !strings.Contains(detail.BodyHTML, `href="/sub/docs/getting-started/config#env"`) {
		t.Fatalf("expected links prefixed with /sub/docs, got:\n%s", detail.BodyHTML)
	}

	// 2. Request-context BasePath (/cgi-sub) overrides when present
	ctx := core.WithBasePath(context.Background(), "/cgi-sub")
	_, idxDetail, err := extSvc.FetchDetailContext(ctx, "docs", "index")
	if err != nil || idxDetail == nil {
		t.Fatalf("FetchDetailContext failed: err=%v detail=%#v", err, idxDetail)
	}
	if !strings.Contains(idxDetail.BodyHTML, `href="/cgi-sub/docs/getting-started/install"`) {
		t.Fatalf("expected request BasePath /cgi-sub/docs/getting-started/install, got:\n%s", idxDetail.BodyHTML)
	}
}
