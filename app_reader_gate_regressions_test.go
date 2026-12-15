package main

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestReaderGatePluginGrantContextReentrancyAndMultiGrantE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	pluginsDir := filepath.Join(tmp, "plugins")

	// Plugin 1: calls ctx.reader.grant() twice in one route AND subscribes to reader.unlocked.
	issuerDir := filepath.Join(pluginsDir, "grant-issuer")
	if err := os.MkdirAll(issuerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(issuerDir, "plugin.json"), []byte(`{
  "slug": "grant-issuer",
  "name": "Grant Issuer",
  "version": "1.0.0",
  "description": "Calls ctx.reader.grant twice and subscribes to reader.unlocked",
  "reader_scopes": ["plan:*"]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	issuerJS := `
function init(ctx) {
  ctx.on("reader.unlocked", function (ev) {
    var n = Number(ctx.kv.get("self_events") || "0");
    ctx.kv.set("self_events", String(n + 1));
  });

  ctx.registerRoute("POST", "/grant-bundle", function () {
    var r1 = ctx.reader.grant(["plan:pro"], 3600, {
      member_id: "mem_77",
      nickname: "Bob",
      attributes: { tier: "pro" }
    });
    var r2 = ctx.reader.grant(["plan:plus"], 3600, {
      attributes: { addon: "plus" }
    });
    return { status: 200, json: { r1: r1, r2: r2 } };
  });

  ctx.registerRoute("GET", "/stats", function () {
    return { status: 200, json: { self_events: Number(ctx.kv.get("self_events") || "0") } };
  });
}
`
	if err := os.WriteFile(filepath.Join(issuerDir, "plugin.js"), []byte(issuerJS), 0o644); err != nil {
		t.Fatal(err)
	}

	// Plugin 2: separate observer subscribed to reader.unlocked.
	auditDir := filepath.Join(pluginsDir, "audit-listener")
	if err := os.MkdirAll(auditDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auditDir, "plugin.json"), []byte(`{
  "slug": "audit-listener",
  "name": "Audit Listener",
  "version": "1.0.0",
  "description": "Records reader.unlocked events"
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	auditJS := `
function init(ctx) {
  ctx.on("reader.unlocked", function (ev) {
    var list = JSON.parse(ctx.kv.get("events") || "[]");
    list.push(ev);
    ctx.kv.set("events", JSON.stringify(list));
  });

  ctx.registerRoute("GET", "/events", function () {
    return { status: 200, json: { events: JSON.parse(ctx.kv.get("events") || "[]") } };
  });
}
`
	if err := os.WriteFile(filepath.Join(auditDir, "plugin.js"), []byte(auditJS), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	cfg.PluginsDir = pluginsDir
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
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Reentrancy Test",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
		WithDemo:      false,
	}); err != nil {
		t.Fatal(err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// Enable both plugins via Admin UI
	adminJar, _ := cookiejar.New(nil)
	adminClient := &http.Client{Jar: adminJar}
	resp, err := adminClient.Get(ts.URL + "/admin/login")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/login: %v %d", err, resp.StatusCode)
	}
	csrf := extractCSRF(t, readBody(t, resp))
	resp, err = adminClient.PostForm(ts.URL+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/login: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = adminClient.Get(ts.URL + "/admin/plugins")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/plugins: %v %d", err, resp.StatusCode)
	}
	csrf = extractCSRF(t, readBody(t, resp))
	for _, slug := range []string{"grant-issuer", "audit-listener"} {
		resp, err = adminClient.PostForm(ts.URL+"/admin/plugins/"+slug+"/enable", url.Values{"_csrf_token": {csrf}})
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("enable %s: %v %d", slug, err, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// Call POST /plugins/grant-issuer/grant-bundle (must NOT deadlock and must preserve BOTH scopes!)
	readerJar, _ := cookiejar.New(nil)
	readerClient := &http.Client{Jar: readerJar}
	resp, err = readerClient.Post(ts.URL+"/plugins/grant-issuer/grant-bundle", "application/json", strings.NewReader("{}"))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /plugins/grant-issuer/grant-bundle: err=%v status=%d", err, resp.StatusCode)
	}
	readBody(t, resp)

	// Verify /api/reader/me has both plan:pro and plan:plus plus merged metadata
	resp, err = readerClient.Get(ts.URL + "/api/reader/me")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /api/reader/me: %v %d", err, resp.StatusCode)
	}
	var me struct {
		Authenticated bool           `json:"authenticated"`
		MemberID      string         `json:"member_id"`
		Nickname      string         `json:"nickname"`
		Scopes        []string       `json:"scopes"`
		Attributes    map[string]any `json:"attributes"`
	}
	if err := json.Unmarshal([]byte(readBody(t, resp)), &me); err != nil {
		t.Fatalf("decode /api/reader/me: %v", err)
	}
	if !me.Authenticated || me.MemberID != "mem_77" || me.Nickname != "Bob" {
		t.Fatalf("unexpected reader identity: %+v", me)
	}
	scopeSet := map[string]bool{}
	for _, s := range me.Scopes {
		scopeSet[s] = true
	}
	if !scopeSet["plan:pro"] || !scopeSet["plan:plus"] {
		t.Fatalf("expected both plan:pro and plan:plus in /api/reader/me, got %v", me.Scopes)
	}
	if me.Attributes["tier"] != "pro" || me.Attributes["addon"] != "plus" {
		t.Fatalf("expected merged attributes in /api/reader/me, got %+v", me.Attributes)
	}

	// Verify re-entrancy guard skipped grant-issuer's own listener while audit-listener received both events
	resp, err = http.Get(ts.URL + "/plugins/grant-issuer/stats")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET issuer stats: %v %d", err, resp.StatusCode)
	}
	var issuerStats struct {
		SelfEvents int `json:"self_events"`
	}
	if err := json.Unmarshal([]byte(readBody(t, resp)), &issuerStats); err != nil {
		t.Fatal(err)
	}
	if issuerStats.SelfEvents != 0 {
		t.Fatalf("expected active plugin re-entrancy guard to skip self-event, got %d", issuerStats.SelfEvents)
	}

	resp, err = http.Get(ts.URL + "/plugins/audit-listener/events")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET audit events: %v %d", err, resp.StatusCode)
	}
	var auditStats struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal([]byte(readBody(t, resp)), &auditStats); err != nil {
		t.Fatal(err)
	}
	if len(auditStats.Events) != 2 {
		t.Fatalf("expected audit-listener to receive 2 reader.unlocked events, got %d (%+v)", len(auditStats.Events), auditStats.Events)
	}
}

func TestReaderGateBasePathUnlockRedirectE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	cfg.AppBasePath = "/blog"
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
		SiteName:      "Subdir Blog",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
		WithDemo:      false,
	})
	if err != nil {
		t.Fatal(err)
	}

	postSvc := content.NewPostService(database)
	p, err := postSvc.Create(content.PostInput{
		Title:    "Subdir Entry",
		Slug:     "entry",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body:     makeGatedPostBody("Subdir teaser", map[string]any{"passcode": "subdir-pass"}, "", "SUBDIR_SECRET_CONTENT", false),
	})
	if err != nil {
		t.Fatalf("create post: %v", err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	noRedir := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	client := &http.Client{Jar: jar}

	resp, err := client.Get(ts.URL + "/blog/posts/entry?lang=en")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /blog/posts/entry: err=%v status=%d", err, resp.StatusCode)
	}
	html := readBody(t, resp)
	if !strings.Contains(html, `action="/blog/_reader/unlock"`) {
		t.Fatalf("expected /blog/_reader/unlock form action, got: %s", html)
	}
	if !strings.Contains(html, `name="return_to" value="/blog/posts/entry?lang=en"`) {
		t.Fatalf("expected return_to=/blog/posts/entry?lang=en, got: %s", html)
	}

	resp, err = noRedir.PostForm(ts.URL+"/blog/_reader/unlock", url.Values{
		"post_id":   {p.ID},
		"passcode":  {"subdir-pass"},
		"return_to": {"/blog/posts/entry?lang=en"},
	})
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /blog/_reader/unlock: err=%v status=%d", err, resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/blog/posts/entry?lang=en" {
		t.Fatalf("expected redirect to /blog/posts/entry?lang=en, got %q", loc)
	}
	resp.Body.Close()

	resp, err = client.Get(ts.URL + "/blog/posts/entry?lang=en")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET unlocked /blog/posts/entry: err=%v status=%d", err, resp.StatusCode)
	}
	if !strings.Contains(readBody(t, resp), "SUBDIR_SECRET_CONTENT") {
		t.Fatal("expected unlocked content under /blog base path")
	}
}
