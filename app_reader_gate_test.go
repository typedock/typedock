package main

import (
	"crypto/hmac"
	"crypto/sha256"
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
	"testing"
	"time"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func makeGatedPostBody(teaser string, gateParams map[string]any, secretHeading string, secretText string, includeTOC bool) string {
	nodes := []map[string]any{}
	if includeTOC {
		nodes = append(nodes, map[string]any{
			"type": "componentBlock",
			"attrs": map[string]any{
				"component": "toc",
				"params":    map[string]any{"max_depth": 3},
			},
		})
	}
	if teaser != "" {
		nodes = append(nodes,
			map[string]any{
				"type":    "heading",
				"attrs":   map[string]any{"level": 2},
				"content": []map[string]any{{"type": "text", "text": "Public Intro"}},
			},
			map[string]any{
				"type":    "paragraph",
				"content": []map[string]any{{"type": "text", "text": teaser}},
			},
		)
	}
	nodes = append(nodes, map[string]any{
		"type": "componentBlock",
		"attrs": map[string]any{
			"component": content.ReaderGateComponentType,
			"params":    gateParams,
		},
	})
	if secretHeading != "" {
		nodes = append(nodes, map[string]any{
			"type":    "heading",
			"attrs":   map[string]any{"level": 2},
			"content": []map[string]any{{"type": "text", "text": secretHeading}},
		})
	}
	nodes = append(nodes, map[string]any{
		"type":    "paragraph",
		"content": []map[string]any{{"type": "text", "text": secretText}},
	})

	doc := map[string]any{
		"type":    "doc",
		"content": nodes,
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

func makeHS256Token(secret string, payload map[string]any) string {
	hdrJSON, _ := json.Marshal(map[string]any{"alg": "HS256", "typ": "JWT"})
	payJSON, _ := json.Marshal(payload)
	h := base64.RawURLEncoding.EncodeToString(hdrJSON)
	p := base64.RawURLEncoding.EncodeToString(payJSON)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(h + "." + p))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return h + "." + p + "." + sig
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

func TestReaderGatePasscodeLeakPreventionAndSharedScopesE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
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
		SiteName:      "Reader Gate Test",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
		WithDemo:      false,
	})
	if err != nil {
		t.Fatal(err)
	}

	postSvc := content.NewPostService(database)

	// 1. Create a mid-article per-post passcode post
	midPost, err := postSvc.Create(content.PostInput{
		Title:    "Per-Post Paywall Article",
		Slug:     "per-post-paywall",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body: makeGatedPostBody(
			"This teaser is visible to everyone.",
			map[string]any{"passcode": "open-sesame-42"},
			"Secret Chapter Heading",
			"TOP_SECRET_SINGLE_POST_PAYLOAD",
			true,
		),
	})
	if err != nil {
		t.Fatalf("create midPost: %v", err)
	}
	if !midPost.HasReaderGate {
		t.Fatalf("expected midPost.HasReaderGate = true")
	}
	if strings.Contains(midPost.Body, "open-sesame-42") {
		t.Fatalf("plaintext passcode leaked into stored post body")
	}
	if strings.Contains(midPost.PublicText, "TOP_SECRET_SINGLE_POST_PAYLOAD") {
		t.Fatalf("secret leaked into public_text: %q", midPost.PublicText)
	}

	// 2. Create a line-1 full-hide passcode post
	fullPost, err := postSvc.Create(content.PostInput{
		Title:    "Line-1 Full Lock Article",
		Slug:     "full-lock-post",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body: makeGatedPostBody(
			"",
			map[string]any{"passcode": "full-secret-99"},
			"",
			"ENTIRE_POST_IS_LOCKED_SECRET",
			false,
		),
	})
	if err != nil {
		t.Fatalf("create fullPost: %v", err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// Anonymous client (reader)
	readerJar, _ := cookiejar.New(nil)
	readerClient := &http.Client{Jar: readerJar}
	readerNoRedir := &http.Client{
		Jar: readerJar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Anonymous GET /posts/per-post-paywall: teaser shown, secret & secret TOC hidden, no-store & paywall JSON-LD present
	resp, err := readerClient.Get(ts.URL + "/posts/per-post-paywall")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET gated post: err=%v status=%d", err, resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "private") || !strings.Contains(cc, "no-store") {
		t.Errorf("expected Cache-Control private, no-store on gated post, got %q", cc)
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Vary")), "cookie") {
		t.Errorf("expected Vary: Cookie on gated post, got %q", resp.Header.Get("Vary"))
	}
	html := readBody(t, resp)
	if !strings.Contains(html, "This teaser is visible to everyone.") {
		t.Errorf("expected teaser in locked response")
	}
	if !strings.Contains(html, "td-reader-gate") {
		t.Errorf("expected reader gate UI in locked response")
	}
	if strings.Contains(html, "TOP_SECRET_SINGLE_POST_PAYLOAD") {
		t.Fatalf("SECURITY: gated content leaked to anonymous reader")
	}
	if strings.Contains(html, "Secret Chapter Heading") {
		t.Fatalf("SECURITY: gated heading leaked into TOC/HTML")
	}
	if !strings.Contains(html, `"isAccessibleForFree":false`) || !strings.Contains(html, `.typedock-paywall-content`) {
		t.Errorf("expected Google paywall JSON-LD markup on gated post")
	}

	// Leak checks across Markdown, RSS feed, and public Search
	resp, err = readerClient.Get(ts.URL + "/posts/per-post-paywall.md")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET gated markdown: err=%v status=%d", err, resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("expected no-store on gated markdown, got %q", cc)
	}
	md := readBody(t, resp)
	if strings.Contains(md, "TOP_SECRET_SINGLE_POST_PAYLOAD") {
		t.Fatalf("SECURITY: gated content leaked via .md endpoint")
	}

	resp, err = readerClient.Get(ts.URL + "/feed")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /feed: err=%v status=%d", err, resp.StatusCode)
	}
	feed := readBody(t, resp)
	if strings.Contains(feed, "TOP_SECRET_SINGLE_POST_PAYLOAD") || strings.Contains(feed, "ENTIRE_POST_IS_LOCKED_SECRET") {
		t.Fatalf("SECURITY: gated content leaked via RSS feed")
	}

	resp, err = readerClient.Get(ts.URL + "/search?q=TOP_SECRET_SINGLE_POST_PAYLOAD")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /search: err=%v status=%d", err, resp.StatusCode)
	}
	searchHTML := readBody(t, resp)
	if strings.Contains(searchHTML, "Per-Post Paywall Article") || strings.Contains(searchHTML, "per-post-paywall") {
		t.Fatalf("SECURITY: gated post matched secret keyword in public /search")
	}

	// Line-1 full lock hides entire post
	resp, err = readerClient.Get(ts.URL + "/posts/full-lock-post")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET full-lock-post: err=%v status=%d", err, resp.StatusCode)
	}
	fullLocked := readBody(t, resp)
	if strings.Contains(fullLocked, "ENTIRE_POST_IS_LOCKED_SECRET") {
		t.Fatalf("SECURITY: line-1 full lock leaked body")
	}

	// Wrong passcode fails
	resp, err = readerNoRedir.PostForm(ts.URL+"/_reader/unlock", url.Values{
		"post_id":   {midPost.ID},
		"passcode":  {"wrong-pass"},
		"return_to": {"/posts/per-post-paywall"},
	})
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("wrong passcode expected 303, got err=%v status=%d", err, resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Location"), "gate_error=invalid") {
		t.Fatalf("expected gate_error=invalid redirect, got %q", resp.Header.Get("Location"))
	}
	resp.Body.Close()

	// Correct passcode unlocks post + sets td_reader_pass (HttpOnly) & td_reader_hint=1
	resp, err = readerNoRedir.PostForm(ts.URL+"/_reader/unlock", url.Values{
		"post_id":   {midPost.ID},
		"passcode":  {"open-sesame-42"},
		"return_to": {"/posts/per-post-paywall"},
	})
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("valid passcode expected 303, got err=%v status=%d", err, resp.StatusCode)
	}
	var gotPassCookie, gotHintCookie bool
	for _, c := range resp.Cookies() {
		if c.Name == "td_reader_pass" && c.HttpOnly {
			gotPassCookie = true
		}
		if c.Name == "td_reader_hint" && !c.HttpOnly && c.Value == "1" {
			gotHintCookie = true
		}
	}
	resp.Body.Close()
	if !gotPassCookie || !gotHintCookie {
		t.Fatalf("expected both td_reader_pass (HttpOnly) and td_reader_hint=1 cookies, got pass=%v hint=%v", gotPassCookie, gotHintCookie)
	}

	// Now midPost HTML & Markdown reveal gated content wrapped in .typedock-paywall-content
	resp, err = readerClient.Get(ts.URL + "/posts/per-post-paywall")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET unlocked post: err=%v status=%d", err, resp.StatusCode)
	}
	unlockedHTML := readBody(t, resp)
	if !strings.Contains(unlockedHTML, "TOP_SECRET_SINGLE_POST_PAYLOAD") || !strings.Contains(unlockedHTML, "Secret Chapter Heading") {
		t.Fatalf("expected unlocked body and secret TOC heading")
	}
	if !strings.Contains(unlockedHTML, `class="typedock-paywall-content"`) {
		t.Fatalf("expected .typedock-paywall-content wrapper around gated nodes")
	}
	if strings.Contains(unlockedHTML, `class="td-reader-gate"`) {
		t.Fatalf("expected gate UI to disappear once unlocked")
	}

	resp, err = readerClient.Get(ts.URL + "/posts/per-post-paywall.md")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET unlocked md: err=%v status=%d", err, resp.StatusCode)
	}
	unlockedMD := readBody(t, resp)
	if !strings.Contains(unlockedMD, "TOP_SECRET_SINGLE_POST_PAYLOAD") {
		t.Fatalf("expected unlocked markdown to contain gated content")
	}

	// Still does NOT unlock fullPost (separate post:<id> scope)
	resp, err = readerClient.Get(ts.URL + "/posts/full-lock-post")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET full-lock-post after unlocking midPost: %v %d", err, resp.StatusCode)
	}
	if strings.Contains(readBody(t, resp), "ENTIRE_POST_IS_LOCKED_SECRET") {
		t.Fatalf("unlocking midPost should NOT unlock fullPost")
	}

	// Unlock fullPost too (multi-scope merge in cookie)
	resp, err = readerNoRedir.PostForm(ts.URL+"/_reader/unlock", url.Values{
		"post_id":   {fullPost.ID},
		"passcode":  {"full-secret-99"},
		"return_to": {"/posts/full-lock-post"},
	})
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unlock fullPost: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = readerClient.Get(ts.URL + "/posts/full-lock-post")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET unlocked fullPost: %v %d", err, resp.StatusCode)
	}
	if !strings.Contains(readBody(t, resp), "ENTIRE_POST_IS_LOCKED_SECRET") {
		t.Fatalf("expected fullPost to be unlocked")
	}

	// Logout clears cookies and re-locks posts
	resp, err = readerNoRedir.PostForm(ts.URL+"/_reader/logout", url.Values{"return_to": {"/"}})
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /_reader/logout: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = readerClient.Get(ts.URL + "/posts/per-post-paywall")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET post after logout: %v %d", err, resp.StatusCode)
	}
	if strings.Contains(readBody(t, resp), "TOP_SECRET_SINGLE_POST_PAYLOAD") {
		t.Fatalf("expected post to be locked again after /_reader/logout")
	}

	// --- Admin CRUD for Shared Scope + Passcode Rotation + Form Integration ---
	adminJar, _ := cookiejar.New(nil)
	adminClient := &http.Client{Jar: adminJar}

	resp, err = adminClient.Get(ts.URL + "/admin/login")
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

	// Create shared passcode scope `vip:club` via Admin UI
	resp, err = adminClient.Get(ts.URL + "/admin/reader-scopes")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/reader-scopes: %v %d", err, resp.StatusCode)
	}
	csrf = extractCSRF(t, readBody(t, resp))

	resp, err = adminClient.PostForm(ts.URL+"/admin/reader-scopes", url.Values{
		"_csrf_token": {csrf},
		"name":        {"VIP Club"},
		"scope":       {"vip:club"},
		"unlock_type": {"passcode"},
		"passcode":    {"vip-v1"},
		"ttl_days":    {"7"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create vip:club scope: %v %d", err, resp.StatusCode)
	}
	scopePageHTML := readBody(t, resp)
	if !strings.Contains(scopePageHTML, "vip:club") || !strings.Contains(scopePageHTML, "VIP Club") {
		t.Fatalf("expected newly created vip:club scope in /admin/reader-scopes list")
	}

	// Verify /admin/posts/new dynamically injects vip:club into reader_gate component schema
	resp, err = adminClient.Get(ts.URL + "/admin/posts/new")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/posts/new: %v %d", err, resp.StatusCode)
	}
	editorHTML := readBody(t, resp)
	if !strings.Contains(editorHTML, "reader_gate") || !strings.Contains(editorHTML, "vip:club") {
		t.Fatalf("expected reader_gate schema with dynamic vip:club option in post editor")
	}

	// Create 2 posts sharing vip:club
	vipPost1, err := postSvc.Create(content.PostInput{
		Title:    "VIP Article 1",
		Slug:     "vip-1",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body:     makeGatedPostBody("VIP 1 teaser", map[string]any{"scopes": []string{"vip:club"}}, "", "VIP_SHARED_SECRET_ONE", false),
	})
	if err != nil {
		t.Fatalf("create vipPost1: %v", err)
	}
	_, err = postSvc.Create(content.PostInput{
		Title:    "VIP Article 2",
		Slug:     "vip-2",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body:     makeGatedPostBody("VIP 2 teaser", map[string]any{"scopes": []string{"vip:club"}}, "", "VIP_SHARED_SECRET_TWO", false),
	})
	if err != nil {
		t.Fatalf("create vipPost2: %v", err)
	}

	// Unlock vipPost1 -> vipPost2 automatically unlocked too
	resp, err = readerNoRedir.PostForm(ts.URL+"/_reader/unlock", url.Values{
		"post_id":   {vipPost1.ID},
		"passcode":  {"vip-v1"},
		"return_to": {"/posts/vip-1"},
	})
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unlock vip-1: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = readerClient.Get(ts.URL + "/posts/vip-2")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET vip-2: %v %d", err, resp.StatusCode)
	}
	if !strings.Contains(readBody(t, resp), "VIP_SHARED_SECRET_TWO") {
		t.Fatalf("expected vip-2 to be unlocked by shared scope vip:club")
	}

	// Rotate vip:club passcode via Admin UI -> existing cookie immediately invalidated
	var vipScopeID string
	if err := database.QueryRow(`SELECT id FROM reader_scopes WHERE scope = 'vip:club'`).Scan(&vipScopeID); err != nil {
		t.Fatalf("lookup vip:club id: %v", err)
	}
	resp, err = adminClient.PostForm(ts.URL+"/admin/reader-scopes/"+vipScopeID, url.Values{
		"_csrf_token": {csrf},
		"name":        {"VIP Club"},
		"scope":       {"vip:club"},
		"unlock_type": {"passcode"},
		"passcode":    {"vip-v2-rotated"},
		"ttl_days":    {"7"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("rotate vip:club passcode: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = readerClient.Get(ts.URL + "/posts/vip-2")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET vip-2 after rotation: %v %d", err, resp.StatusCode)
	}
	if strings.Contains(readBody(t, resp), "VIP_SHARED_SECRET_TWO") {
		t.Fatalf("SECURITY: old cookie still unlocked vip-2 after passcode rotation")
	}

	// --- Built-in plugins/form auto-grant integration ---
	resp, err = adminClient.Get(ts.URL + "/admin/plugins")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/plugins: %v %d", err, resp.StatusCode)
	}
	csrf = extractCSRF(t, readBody(t, resp))
	resp, err = adminClient.PostForm(ts.URL+"/admin/plugins/form/enable", url.Values{"_csrf_token": {csrf}})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("enable form plugin: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Create form-linked scope `lead:whitepapers` linked to seeded `contact` form
	resp, err = adminClient.PostForm(ts.URL+"/admin/reader-scopes", url.Values{
		"_csrf_token": {csrf},
		"name":        {"ホワイトペーパー登録者"},
		"scope":       {"lead:whitepapers"},
		"unlock_type": {"form"},
		"form_slug":   {"contact"},
		"ttl_days":    {"30"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create form-linked scope: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	_, err = postSvc.Create(content.PostInput{
		Title:    "Whitepaper 1",
		Slug:     "wp-1",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body:     makeGatedPostBody("WP1 teaser", map[string]any{"scopes": []string{"lead:whitepapers"}}, "", "WHITEPAPER_ONE_BODY", false),
	})
	if err != nil {
		t.Fatalf("create wp-1: %v", err)
	}
	_, err = postSvc.Create(content.PostInput{
		Title:    "Whitepaper 2",
		Slug:     "wp-2",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body:     makeGatedPostBody("WP2 teaser", map[string]any{"scopes": []string{"lead:whitepapers"}}, "", "WHITEPAPER_TWO_BODY", false),
	})
	if err != nil {
		t.Fatalf("create wp-2: %v", err)
	}

	leadJar, _ := cookiejar.New(nil)
	leadClient := &http.Client{Jar: leadJar}

	// Gate embeds the form markup directly
	resp, err = leadClient.Get(ts.URL + "/posts/wp-1")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET wp-1 locked: %v %d", err, resp.StatusCode)
	}
	wp1Locked := readBody(t, resp)
	if !strings.Contains(wp1Locked, "/plugins/form/submit") || strings.Contains(wp1Locked, "WHITEPAPER_ONE_BODY") {
		t.Fatalf("expected embedded form in wp-1 gate and hidden body")
	}

	// Submit form -> Go core listener on form.submitted automatically sets td_reader_pass cookie!
	formReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/plugins/form/submit", strings.NewReader(url.Values{
		"form_name": {"contact"},
		"name":      {"Lead Reader"},
		"email":     {"lead@example.com"},
		"message":   {"Please unlock whitepapers"},
	}.Encode()))
	formReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	formReq.Header.Set("Accept", "application/json")
	resp, err = leadClient.Do(formReq)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /plugins/form/submit: err=%v status=%d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Both whitepapers are now unlocked automatically!
	for _, tc := range []struct{ path, secret string }{
		{"/posts/wp-1", "WHITEPAPER_ONE_BODY"},
		{"/posts/wp-2", "WHITEPAPER_TWO_BODY"},
	} {
		resp, err = leadClient.Get(ts.URL + tc.path)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s after form submit: %v %d", tc.path, err, resp.StatusCode)
		}
		if !strings.Contains(readBody(t, resp), tc.secret) {
			t.Fatalf("expected %s to be unlocked after form submission", tc.path)
		}
	}
}

func TestReaderGatePluginTier2Tier3CeilingAndCAPIE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	pluginsDir := filepath.Join(tmp, "plugins")
	plugDir := filepath.Join(pluginsDir, "member-auth")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}

	manifestJSON := `{
  "slug": "member-auth",
  "name": "Member Auth Test",
  "version": "1.0.0",
  "description": "Tier 2 & Tier 3 reader resolver and CAPI listener",
  "reader_scopes": ["lead:*", "plan:*"]
}`
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.json"), []byte(manifestJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	pluginJS := `
function init(ctx) {
  var SECRET = "hs256-jwt-test-secret-0123456789";

  ctx.registerReaderResolver(function (req) {
    // Tier 2: Order ID parity check + cookie promotion + clean redirect
    if (req.query && req.query.order_id === "ORD-1234-OK") {
      return {
        authenticated: true,
        grant_scopes: ["lead:buyer", "post:hijack", "admin:root"],
        grant_ttl_seconds: 3600,
        redirect_url: req.path,
        unlock_method: "order_id",
        attributes: { plan_tier: "buyer", amount: 9800, email: "pii@example.com" }
      };
    }

    // Tier 3: External JWT verification via Go core crypto primitive
    var authz = (req.headers && req.headers.authorization) || "";
    if (authz.indexOf("Bearer ") === 0) {
      var token = authz.slice(7);
      var res = ctx.crypto.verifyJWT(token, {
        alg: "HS256",
        secret: SECRET,
        issuer: "https://idp.example.com",
        audience: "typedock"
      });
      if (res && res.ok && res.claims) {
        return {
          authenticated: true,
          member_id: String(res.claims.sub || ""),
          nickname: String(res.claims.nickname || ""),
          scopes: ["plan:pro", "post:forged", "vip:unauthorized"],
          attributes: {
            plan_tier: "pro",
            currency: "JPY",
            email: "secret-pii@example.com"
          }
        };
      }
    }
    return null;
  });

  // Capture CAPI events into plugin KVS for verification
  ctx.on("reader.unlocked", function (ev) {
    ctx.kv.set("last_unlocked", ev);
  });
  ctx.on("reader.viewed", function (ev) {
    ctx.kv.set("last_viewed", ev);
  });

  // Public inspection route for test assertions
  ctx.registerRoute("GET", "/debug-events", function () {
    return {
      status: 200,
      json: {
        unlocked: JSON.parse(ctx.kv.get("last_unlocked") || "null"),
        viewed: JSON.parse(ctx.kv.get("last_viewed") || "null")
      }
    };
  });
}
`
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.js"), []byte(pluginJS), 0o644); err != nil {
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
	adminID, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "Plugin Reader Gate Test",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
		WithDemo:      false,
	})
	if err != nil {
		t.Fatal(err)
	}

	postSvc := content.NewPostService(database)
	_, err = postSvc.Create(content.PostInput{
		Title:    "Buyer Bonus Guide",
		Slug:     "buyer-bonus",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body:     makeGatedPostBody("Buyer teaser", map[string]any{"scope_patterns": "lead:*"}, "", "BUYER_BONUS_SECRET", false),
	})
	if err != nil {
		t.Fatalf("create buyer-bonus: %v", err)
	}
	_, err = postSvc.Create(content.PostInput{
		Title:    "Pro Member Deep Dive",
		Slug:     "pro-deep-dive",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body:     makeGatedPostBody("Pro teaser", map[string]any{"scope_patterns": "plan:*"}, "", "PRO_MEMBER_DEEP_SECRET", false),
	})
	if err != nil {
		t.Fatalf("create pro-deep-dive: %v", err)
	}
	_, err = postSvc.Create(content.PostInput{
		Title:    "Unauthorized VIP Scope Post",
		Slug:     "vip-only",
		PostType: "post",
		Status:   "published",
		AuthorID: adminID,
		Body:     makeGatedPostBody("VIP teaser", map[string]any{"scope_patterns": "vip:unauthorized"}, "", "SHOULD_NEVER_UNLOCK_BY_PLUGIN", false),
	})
	if err != nil {
		t.Fatalf("create vip-only: %v", err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// 1. Check /admin/plugins shows read-only reader_scopes badges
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
	pluginsHTML := readBody(t, resp)
	if !strings.Contains(pluginsHTML, "scope: lead:*") || !strings.Contains(pluginsHTML, "scope: plan:*") {
		t.Fatalf("expected read-only reader_scopes badges in /admin/plugins")
	}
	csrf = extractCSRF(t, pluginsHTML)
	resp, err = adminClient.PostForm(ts.URL+"/admin/plugins/member-auth/enable", url.Values{"_csrf_token": {csrf}})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("enable member-auth plugin: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 2. Tier 2: Order ID query -> 302 clean redirect + cookie promotion + ceiling enforcement
	buyerJar, _ := cookiejar.New(nil)
	buyerNoRedir := &http.Client{
		Jar: buyerJar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	buyerClient := &http.Client{Jar: buyerJar}

	resp, err = buyerNoRedir.Get(ts.URL + "/posts/buyer-bonus?order_id=ORD-1234-OK")
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("Tier 2 order_id expected 302 redirect, got err=%v status=%d", err, resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/posts/buyer-bonus" {
		t.Fatalf("expected clean redirect to /posts/buyer-bonus, got %q", loc)
	}
	resp.Body.Close()

	resp, err = buyerClient.Get(ts.URL + "/posts/buyer-bonus")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET buyer-bonus after redirect: %v %d", err, resp.StatusCode)
	}
	if !strings.Contains(readBody(t, resp), "BUYER_BONUS_SECRET") {
		t.Fatalf("expected buyer-bonus unlocked after Tier 2 cookie promotion")
	}

	// Verify /api/reader/me returns ONLY allowed scope `lead:buyer` (dropped `post:hijack` & `admin:root`)
	resp, err = buyerClient.Get(ts.URL + "/api/reader/me")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /api/reader/me (buyer): %v %d", err, resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "private") || !strings.Contains(cc, "no-store") {
		t.Errorf("expected private, no-store on /api/reader/me, got %q", cc)
	}
	var buyerMe map[string]any
	if err := json.Unmarshal([]byte(readBody(t, resp)), &buyerMe); err != nil {
		t.Fatalf("decode /api/reader/me: %v", err)
	}
	buyerScopesJSON, _ := json.Marshal(buyerMe["scopes"])
	if string(buyerScopesJSON) != `["lead:buyer"]` {
		t.Fatalf("expected ceiling-filtered scopes [\"lead:buyer\"], got %s", buyerScopesJSON)
	}

	// 3. Tier 3: HS256 JWT verification -> unlocks plan:* post, does NOT SSR nickname, blocks vip:unauthorized
	jwtToken := makeHS256Token("hs256-jwt-test-secret-0123456789", map[string]any{
		"iss":      "https://idp.example.com",
		"aud":      "typedock",
		"sub":      "mem_9001",
		"nickname": "SecretNicknameNotSSR",
		"exp":      time.Now().Add(10 * time.Minute).Unix(),
	})

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/posts/pro-deep-dive", nil)
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET pro-deep-dive with JWT: %v %d", err, resp.StatusCode)
	}
	proHTML := readBody(t, resp)
	if !strings.Contains(proHTML, "PRO_MEMBER_DEEP_SECRET") {
		t.Fatalf("expected pro-deep-dive unlocked via JWT")
	}
	if strings.Contains(proHTML, "SecretNicknameNotSSR") {
		t.Fatalf("nickname must NOT be SSR'd into post HTML")
	}

	// Attempt to access vip-only with same JWT -> MUST stay locked because plugin ceiling excludes vip:*
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/posts/vip-only", nil)
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET vip-only with JWT: %v %d", err, resp.StatusCode)
	}
	if strings.Contains(readBody(t, resp), "SHOULD_NEVER_UNLOCK_BY_PLUGIN") {
		t.Fatalf("SECURITY: plugin bypassed manifest reader_scopes ceiling to unlock vip:unauthorized")
	}

	// /api/reader/me returns member_id, nickname, filtered scopes, and PII-sanitized attributes
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/api/reader/me", nil)
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /api/reader/me (jwt): %v %d", err, resp.StatusCode)
	}
	var jwtMe map[string]any
	if err := json.Unmarshal([]byte(readBody(t, resp)), &jwtMe); err != nil {
		t.Fatalf("decode jwt /api/reader/me: %v", err)
	}
	if jwtMe["member_id"] != "mem_9001" || jwtMe["nickname"] != "SecretNicknameNotSSR" {
		t.Fatalf("unexpected /api/reader/me identity: %#v", jwtMe)
	}
	attrs, _ := jwtMe["attributes"].(map[string]any)
	if attrs["plan_tier"] != "pro" || attrs["currency"] != "JPY" {
		t.Fatalf("expected plan_tier and currency in /api/reader/me attributes, got %#v", attrs)
	}
	if _, hasEmail := attrs["email"]; hasEmail {
		t.Fatalf("SECURITY: PII key 'email' should have been stripped from attributes")
	}

	// 4. Verify CAPI events (reader.unlocked & reader.viewed) were captured by plugin listener
	resp, err = http.Get(ts.URL + "/plugins/member-auth/debug-events")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /plugins/member-auth/debug-events: %v %d", err, resp.StatusCode)
	}
	var evData map[string]any
	if err := json.Unmarshal([]byte(readBody(t, resp)), &evData); err != nil {
		t.Fatalf("decode debug-events: %v", err)
	}
	unlockedEv, _ := evData["unlocked"].(map[string]any)
	viewedEv, _ := evData["viewed"].(map[string]any)
	if unlockedEv == nil || unlockedEv["event_id"] == "" || unlockedEv["unlock_method"] != "order_id" {
		t.Fatalf("expected reader.unlocked event with event_id and unlock_method=order_id, got %#v", unlockedEv)
	}
	if viewedEv == nil || viewedEv["event_id"] == "" {
		t.Fatalf("expected reader.viewed event with event_id, got %#v", viewedEv)
	}
	if uReader, _ := unlockedEv["reader"].(map[string]any); uReader != nil {
		if uAttrs, _ := uReader["attributes"].(map[string]any); uAttrs != nil {
			if _, hasEmail := uAttrs["email"]; hasEmail {
				t.Fatalf("SECURITY: PII 'email' leaked into reader.unlocked CAPI event")
			}
			if uAttrs["plan_tier"] != "buyer" {
				t.Fatalf("expected plan_tier=buyer in reader.unlocked CAPI event, got %#v", uAttrs)
			}
		}
	}
	if uAttrs, _ := unlockedEv["attributes"].(map[string]any); uAttrs != nil {
		if _, hasEmail := uAttrs["email"]; hasEmail {
			t.Fatalf("SECURITY: PII 'email' leaked into reader.unlocked CAPI event")
		}
	}
}
