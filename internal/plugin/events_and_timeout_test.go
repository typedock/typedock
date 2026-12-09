package plugin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/queue"
)

func TestSandboxHTTPTimeoutPausedDuringDNSAndSlowIO(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)

	// Mimic Google Apps Script: POST runs ~300ms, returns 302 redirect to echo endpoint, GET returns 200 JSON.
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exec":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			time.Sleep(300 * time.Millisecond)
			http.Redirect(w, r, srv.URL+"/echo", http.StatusFound)
		case "/echo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"result":"written"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	// Simulate slow DNS lookup (> DefaultJSTimeout 200ms) inside ValidateExternalURL.
	mgr.urlValidator = func(ctx context.Context, rawURL string) error {
		time.Sleep(300 * time.Millisecond)
		return nil
	}
	mgr.httpClientFactory = func(timeout time.Duration) *http.Client {
		return srv.Client()
	}

	writeJSPlugin(t, cfg.PluginsDir, "gas-test", `{
		"slug": "gas-test",
		"name": "GAS Test",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.setOption("gas_url", "`+srv.URL+`/exec");
			ctx.registerAdminRoute("POST", "/test", function(req) {
				var target = ctx.getOption("gas_url", "");
				var res = ctx.http().post(target, JSON.stringify({ hello: "world" }), { "Content-Type": "application/json" });
				return { status: 200, json: { ok: res.ok, status: res.status, body: res.body } };
			});
		}
	`)

	if err := mgr.Enable("gas-test"); err != nil {
		t.Fatalf("Enable gas-test: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/plugins/gas-test/_frame/test", nil)
	rec := httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from slow DNS + slow 302 GAS POST, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK     bool   `json:"ok"`
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v (%s)", err, rec.Body.String())
	}
	if !resp.OK || resp.Status != http.StatusOK || !strings.Contains(resp.Body, `"written"`) {
		t.Fatalf("expected GAS echo body in response, got: %#v", resp)
	}
}

func TestSandboxTimeoutStillCatchesInfiniteLoopAfterIO(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	mgr.urlValidator = func(context.Context, string) error { return nil }
	mgr.httpClientFactory = func(time.Duration) *http.Client { return srv.Client() }

	writeJSPlugin(t, cfg.PluginsDir, "loop-after-io", `{
		"slug": "loop-after-io",
		"name": "Loop After IO",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.registerRoute("GET", "/spin-after-http", function(req) {
				ctx.http().get("`+srv.URL+`");
				while (true) {}
			});
			ctx.registerRoute("GET", "/spin-with-opt", function(req) {
				while (true) {
					ctx.getOption("k", "v");
				}
			});
		}
	`)

	if err := mgr.Enable("loop-after-io"); err != nil {
		t.Fatalf("Enable loop-after-io: %v", err)
	}

	for _, path := range []string{"/plugins/loop-after-io/spin-after-http", "/plugins/loop-after-io/spin-with-opt"} {
		start := time.Now()
		rec := httptest.NewRecorder()
		mgr.HandlePublicRoute(rec, httptest.NewRequest(http.MethodGet, path, nil))
		elapsed := time.Since(start)
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "timeout") {
			t.Fatalf("path %s: expected 500 timeout, got %d: %s", path, rec.Code, rec.Body.String())
		}
		if elapsed > 3*time.Second {
			t.Fatalf("path %s: took too long to interrupt: %v", path, elapsed)
		}
	}
}

func TestEventBusMultipleSubscribersAndIsolation(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)

	writeJSPlugin(t, cfg.PluginsDir, "ev-emitter", `{
		"slug": "ev-emitter",
		"name": "Event Emitter",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			// Self-listener must be skipped to prevent recursive deadlock
			ctx.on("demo.event", function(ev) {
				ctx.setOption("self_called", "yes");
			});
			ctx.registerRoute("GET", "/fire", function(req) {
				var listeners = ctx.listListeners("demo.event");
				var results = ctx.emit("demo.event", { count: 42, nested: { v: "orig" } });
				return { status: 200, json: { listeners: listeners, results: results } };
			});
		}
	`)

	writeJSPlugin(t, cfg.PluginsDir, "ev-sub-a", `{
		"slug": "ev-sub-a",
		"name": "Subscriber A",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.on("demo.event", function(ev) {
				ev.nested.v = "mutated-by-a";
				ctx.setOption("got", String(ev.count));
				return { ok: true, handledBy: "a" };
			});
		}
	`)

	writeJSPlugin(t, cfg.PluginsDir, "ev-sub-fail", `{
		"slug": "ev-sub-fail",
		"name": "Subscriber Failing",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.on("demo.event", function(ev) {
				throw new Error("subscriber boom");
			});
		}
	`)

	writeJSPlugin(t, cfg.PluginsDir, "ev-sub-c", `{
		"slug": "ev-sub-c",
		"name": "Subscriber C",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.on("demo.event", function(ev) {
				ctx.setOption("nested_seen", String(ev.nested && ev.nested.v));
				return { ok: true, handledBy: "c" };
			});
		}
	`)

	for _, slug := range []string{"ev-emitter", "ev-sub-a", "ev-sub-fail", "ev-sub-c"} {
		if err := mgr.Enable(slug); err != nil {
			t.Fatalf("Enable %s: %v", slug, err)
		}
	}

	rec := httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, httptest.NewRequest(http.MethodGet, "/plugins/ev-emitter/fire", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Listeners []EventListenerInfo `json:"listeners"`
		Results   []EventResult       `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v (%s)", err, rec.Body.String())
	}
	if len(resp.Results) != 3 {
		t.Fatalf("expected 3 listener results (excluding self), got %d: %#v", len(resp.Results), resp.Results)
	}
	if !resp.Results[0].OK || resp.Results[0].Plugin != "ev-sub-a" {
		t.Fatalf("unexpected result[0]: %#v", resp.Results[0])
	}
	if resp.Results[1].OK || !strings.Contains(resp.Results[1].Error, "subscriber boom") {
		t.Fatalf("expected failing result[1], got: %#v", resp.Results[1])
	}
	if !resp.Results[2].OK || resp.Results[2].Plugin != "ev-sub-c" {
		t.Fatalf("expected result[2] to succeed after earlier failure: %#v", resp.Results[2])
	}
	if got := mgr.Site.GetString("plugin.ev-sub-c.nested_seen", ""); got != "orig" {
		t.Fatalf("expected isolated payload for subscriber C ('orig'), got %q", got)
	}
	if got := mgr.Site.GetString("plugin.ev-emitter.self_called", ""); got != "" {
		t.Fatalf("self listener should have been skipped, got %q", got)
	}
}

func TestFormPluginWebhookSyncQueueTestButtonAndSubmittedEvent(t *testing.T) {
	mgr, cfg, database := setupPluginTestEnv(t)

	// Copy real bundled plugins/form into the test PluginsDir so we can add custom listener plugins alongside it.
	repoFormDir, err := filepath.Abs(filepath.Join("..", "..", "plugins", "form"))
	if err != nil {
		t.Fatalf("abs form dir: %v", err)
	}
	destFormDir := filepath.Join(cfg.PluginsDir, "form")
	if err := os.MkdirAll(destFormDir, 0o755); err != nil {
		t.Fatalf("mkdir form dir: %v", err)
	}
	for _, fname := range []string{"plugin.json", "plugin.js"} {
		data, err := os.ReadFile(filepath.Join(repoFormDir, fname))
		if err != nil {
			t.Fatalf("read %s: %v", fname, err)
		}
		if err := os.WriteFile(filepath.Join(destFormDir, fname), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", fname, err)
		}
	}

	type receivedReq struct {
		EventHeader string
		TestHeader  string
		Body        map[string]any
	}
	var mu sync.Mutex
	var received []receivedReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Delay > 200ms to confirm form webhook POST never hits the 200ms JS CPU timeout.
		time.Sleep(250 * time.Millisecond)
		b, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(b, &parsed)
		mu.Lock()
		received = append(received, receivedReq{
			EventHeader: r.Header.Get("X-TypeDock-Event"),
			TestHeader:  r.Header.Get("X-TypeDock-Test"),
			Body:        parsed,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	t.Cleanup(srv.Close)

	q := queue.New(database, nil)
	q.RegisterDefaults(nil, nil)
	q.HTTPClient = srv.Client()
	mgr.BindQueue(q)
	mgr.urlValidator = func(context.Context, string) error { return nil }
	mgr.httpClientFactory = func(time.Duration) *http.Client { return srv.Client() }

	// Add two independent plugins subscribing to "form.submitted"
	writeJSPlugin(t, cfg.PluginsDir, "gas-sheets", `{
		"slug": "gas-sheets",
		"name": "GAS Sheets Sync",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.on("form.submitted", function(ev) {
				ctx.setOption("last_name", String(ev.data && ev.data.name || ""));
				ctx.setOption("last_form", String(ev.form && ev.form.slug || ""));
				return { ok: true };
			});
		}
	`)
	writeJSPlugin(t, cfg.PluginsDir, "slack-notify", `{
		"slug": "slack-notify",
		"name": "Slack Notify",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.on("form.submitted", function(ev) {
				ctx.setOption("last_email", String(ev.data && ev.data.email || ""));
				return { ok: true };
			});
		}
	`)

	for _, slug := range []string{"form", "gas-sheets", "slack-notify"} {
		if err := mgr.Enable(slug); err != nil {
			t.Fatalf("Enable %s: %v", slug, err)
		}
	}

	// Admin overview should display both active form.submitted listeners
	rec := httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/form/_frame/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "GAS Sheets Sync") || !strings.Contains(rec.Body.String(), "Slack Notify") {
		t.Fatalf("expected active form.submitted listeners banner, got %d: %s", rec.Code, rec.Body.String())
	}

	// 1. Configure sync webhook URL on contact form
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/form/_frame/forms/update", url.Values{
		"name":            {"contact"},
		"title":           {"Contact Us"},
		"success_message": {"Thanks!"},
		"webhook_url":     {srv.URL + "/hook"},
		"webhook_mode":    {"sync"},
		"fields_json":     {`[{"name":"name","label":"Name","type":"text","required":true},{"name":"email","label":"Email","type":"email","required":true}]`},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("forms/update failed: %d", rec.Code)
	}

	// 2. Click "Send Test Webhook" button
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/form/_frame/forms/test-webhook", url.Values{
		"name": {"contact"},
	}))
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "wh_test=ok") {
		t.Fatalf("expected test webhook redirect with wh_test=ok, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	mu.Lock()
	if len(received) != 1 || received[0].TestHeader != "true" || received[0].Body["test"] != true {
		mu.Unlock()
		t.Fatalf("unexpected test webhook payload: %#v", received)
	}
	mu.Unlock()

	// 3. Real submission in sync mode -> webhook sent + both form.submitted listeners called
	subReq := postForm("/plugins/form/submit", url.Values{
		"form_name": {"contact"},
		"name":      {"Alice"},
		"email":     {"alice@example.com"},
	})
	subReq.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, subReq)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"webhook_status":"sent"`) {
		t.Fatalf("expected 201 with webhook_status=sent, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := mgr.Site.GetString("plugin.gas-sheets.last_name", ""); got != "Alice" {
		t.Fatalf("gas-sheets listener did not receive submission: got %q", got)
	}
	if got := mgr.Site.GetString("plugin.slack-notify.last_email", ""); got != "alice@example.com" {
		t.Fatalf("slack-notify listener did not receive submission: got %q", got)
	}

	// 4. Switch to queue mode -> submission returns webhook_status="queued", delivered on queue Tick
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, postForm("/admin/plugins/form/_frame/forms/update", url.Values{
		"name":            {"contact"},
		"title":           {"Contact Us"},
		"success_message": {"Thanks!"},
		"webhook_url":     {srv.URL + "/hook"},
		"webhook_mode":    {"queue"},
		"fields_json":     {`[{"name":"name","label":"Name","type":"text","required":true},{"name":"email","label":"Email","type":"email","required":true}]`},
	}))
	if rec.Code != http.StatusFound {
		t.Fatalf("forms/update queue mode failed: %d", rec.Code)
	}

	subReq2 := postForm("/plugins/form/submit", url.Values{
		"form_name": {"contact"},
		"name":      {"Bob"},
		"email":     {"bob@example.com"},
	})
	subReq2.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, subReq2)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"webhook_status":"queued"`) {
		t.Fatalf("expected 201 with webhook_status=queued, got %d: %s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	beforeTick := len(received)
	mu.Unlock()
	if beforeTick != 2 {
		t.Fatalf("expected 2 webhook calls before queue tick (test + sync), got %d", beforeTick)
	}

	tickRes, err := q.Tick(context.Background(), 10)
	if err != nil || tickRes.Succeeded != 1 {
		t.Fatalf("queue Tick failed: res=%#v err=%v", tickRes, err)
	}

	mu.Lock()
	afterTick := len(received)
	var bobBody map[string]any
	if afterTick == 3 {
		bobBody = received[2].Body
	}
	mu.Unlock()
	if afterTick != 3 {
		t.Fatalf("expected 3 webhook calls after queue tick, got %d", afterTick)
	}
	dataMap, _ := bobBody["data"].(map[string]any)
	if dataMap["name"] != "Bob" {
		t.Fatalf("expected queued webhook data.name=Bob, got %#v", bobBody)
	}

	// 5. CSV export includes Webhook Status
	rec = httptest.NewRecorder()
	mgr.HandleAdminFrame(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/form/_frame/submissions/export.csv?name=contact", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Webhook Status") || !strings.Contains(rec.Body.String(), "queued") || !strings.Contains(rec.Body.String(), "sent") {
		t.Fatalf("CSV export missing webhook status: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSandboxWallClockCeilingBoundsHTTPAndDNS(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow-step":
			select {
			case <-time.After(180 * time.Millisecond):
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("step"))
			case <-r.Context().Done():
			}
		case "/hang":
			select {
			case <-time.After(5 * time.Second):
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	mgr.urlValidator = func(ctx context.Context, rawURL string) error {
		if strings.Contains(rawURL, "/hang-dns") {
			select {
			case <-time.After(5 * time.Second):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	mgr.httpClientFactory = func(timeout time.Duration) *http.Client {
		c := srv.Client()
		cp := *c
		cp.Timeout = timeout
		return &cp
	}

	writeJSPlugin(t, cfg.PluginsDir, "wall-cap-http", `{
		"slug": "wall-cap-http",
		"name": "Wall Cap HTTP",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			ctx.registerRoute("GET", "/chain", function(req) {
				for (var i = 0; i < 10; i++) {
					try {
						ctx.http().get("`+srv.URL+`/slow-step");
					} catch (e) {}
				}
				return { status: 200, body: "finished" };
			});
			ctx.registerRoute("GET", "/hang", function(req) {
				ctx.http().get("`+srv.URL+`/hang");
				return { status: 200, body: "finished" };
			});
			ctx.registerRoute("GET", "/hang-dns", function(req) {
				ctx.http().get("`+srv.URL+`/hang-dns");
				return { status: 200, body: "finished" };
			});
		}
	`)

	if err := mgr.Enable("wall-cap-http"); err != nil {
		t.Fatalf("Enable wall-cap-http: %v", err)
	}
	mgr.mu.Lock()
	mgr.activeJS["wall-cap-http"].maxWall = 350 * time.Millisecond
	mgr.mu.Unlock()

	for _, path := range []string{
		"/plugins/wall-cap-http/chain",
		"/plugins/wall-cap-http/hang",
		"/plugins/wall-cap-http/hang-dns",
	} {
		start := time.Now()
		rec := httptest.NewRecorder()
		mgr.HandlePublicRoute(rec, httptest.NewRequest(http.MethodGet, path, nil))
		elapsed := time.Since(start)
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "wall-clock timeout") {
			t.Fatalf("path %s: expected 500 wall-clock timeout, got %d: %s", path, rec.Code, rec.Body.String())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("path %s: wall-clock cap took too long to fire: %v", path, elapsed)
		}
	}
}

func TestSandboxWallClockCeilingBoundsRepeatedDBQueries(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)

	writeJSPlugin(t, cfg.PluginsDir, "wall-cap-db", `{
		"slug": "wall-cap-db",
		"name": "Wall Cap DB",
		"version": "1.0.0",
		"entry": "plugin.js"
	}`, `
		function boot(ctx) {
			var tbl = ctx.db().table("items");
			ctx.db().exec("CREATE TABLE IF NOT EXISTS " + tbl + " (id TEXT PRIMARY KEY, val TEXT)");
			ctx.db().exec("INSERT INTO " + tbl + " (id, val) VALUES (?, ?)", "1", "ok");
			ctx.registerRoute("GET", "/spin-db", function(req) {
				while (true) {
					ctx.db().query("SELECT id, val FROM " + tbl + " WHERE id = ?", "1");
				}
			});
		}
	`)

	if err := mgr.Enable("wall-cap-db"); err != nil {
		t.Fatalf("Enable wall-cap-db: %v", err)
	}
	// Give generous CPU timeout so only the wall-clock ceiling triggers.
	mgr.mu.Lock()
	mgr.activeJS["wall-cap-db"].timeout = 5 * time.Second
	mgr.activeJS["wall-cap-db"].maxWall = 200 * time.Millisecond
	mgr.mu.Unlock()

	start := time.Now()
	rec := httptest.NewRecorder()
	mgr.HandlePublicRoute(rec, httptest.NewRequest(http.MethodGet, "/plugins/wall-cap-db/spin-db", nil))
	elapsed := time.Since(start)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "wall-clock timeout") {
		t.Fatalf("expected 500 wall-clock timeout for DB loop, got %d: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("DB loop took too long to hit wall-clock cap: %v", elapsed)
	}

	// Verify ScopedDB.QueryContext respects already-canceled contexts directly.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	scoped := NewScopedDB(mgr.DB, "wall-cap-db")
	if _, err := scoped.QueryContext(canceledCtx, "SELECT id FROM "+scoped.Table("items")); err == nil {
		t.Fatalf("expected error from canceled QueryContext, got nil")
	}
}
