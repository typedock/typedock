package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestEditorialUXEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	repoRoot, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("abs root: %v", err)
	}
	cfg, err := core.LoadConfig(repoRoot, filepath.Join(tmp, "storage"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.AppBasePath = "/sub"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:        "Editorial Test",
		SiteDescription: "UX Polish E2E",
		AdminName:       "Admin",
		AdminEmail:      "admin@example.com",
		AdminPassword:   "supersecret123",
		WithDemo:        true,
	}); err != nil {
		t.Fatalf("Seed: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, err := buildAppHandler(cfg, database, logger)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	base := srv.URL + "/sub"

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	anonClient := &http.Client{}

	// Login as admin
	resp, err := client.Get(base + "/admin/login")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET login: %v %d", err, resp.StatusCode)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(loginHTML))

	resp, err = client.PostForm(base+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST login: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// --- 1. Configure Timezone = Asia/Tokyo via General Settings ---
	resp, err = client.PostForm(base+"/admin/settings/general", url.Values{
		"_csrf_token":         {csrf},
		"site_name":           {"Editorial Test"},
		"site_description":    {"UX Polish E2E"},
		"site_language":       {"ja"},
		"admin_locale":        {"en"},
		"site_timezone":       {"Asia/Tokyo"},
		"home_mode":           {"archive"},
		"posts_archive_slug":  {"posts"},
		"posts_archive_label": {"Posts"},
		"posts_per_page":      {"10"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("save general settings: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// --- 2. Create Draft Post & Verify Draft Preview (Logged-in vs Anonymous) ---
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"post"},
		"title":       {"Draft Version 1"},
		"slug":        {"secret-draft"},
		"status":      {"draft"},
		"body":        {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"First draft body."}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create draft post: %v %d", err, resp.StatusCode)
	}
	editURL := resp.Request.URL.String()
	editHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	idMatch := regexp.MustCompile(`/admin/posts/([^/]+)/edit`).FindStringSubmatch(editURL)
	if len(idMatch) < 2 {
		t.Fatalf("could not extract post ID from %q", editURL)
	}
	postID := idMatch[1]
	if !strings.Contains(string(editHTML), `href="/sub/posts/secret-draft?preview=1"`) {
		t.Fatalf("expected draft preview link on editor page")
	}

	// Anonymous request with ?preview=1 MUST return 404
	anonResp, err := anonClient.Get(base + "/posts/secret-draft?preview=1")
	if err != nil {
		t.Fatalf("anon preview: %v", err)
	}
	anonResp.Body.Close()
	if anonResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for anonymous draft preview, got %d", anonResp.StatusCode)
	}

	// Logged-in editor request with ?preview=1 MUST return 200 + banner + noindex headers
	prevResp, err := client.Get(base + "/posts/secret-draft?preview=1")
	if err != nil {
		t.Fatalf("authed preview: %v", err)
	}
	prevBody, _ := io.ReadAll(prevResp.Body)
	prevResp.Body.Close()
	if prevResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for authed draft preview, got %d", prevResp.StatusCode)
	}
	if prevResp.Header.Get("X-Robots-Tag") != "noindex, nofollow" {
		t.Fatalf("expected X-Robots-Tag noindex, nofollow; got %q", prevResp.Header.Get("X-Robots-Tag"))
	}
	if !strings.Contains(string(prevBody), "Draft Version 1") || !strings.Contains(string(prevBody), "DRAFT PREVIEW") || !strings.Contains(string(prevBody), `id="td-preview-banner"`) {
		t.Fatalf("preview body missing title or banner")
	}

	// Draft static page preview also works
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"title":       {"Secret Draft Page"},
		"slug":        {"secret-page"},
		"status":      {"draft"},
		"body":        {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hidden page content."}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create draft page: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	anonPageResp, _ := anonClient.Get(base + "/secret-page?preview=1")
	anonPageResp.Body.Close()
	if anonPageResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for anon page preview, got %d", anonPageResp.StatusCode)
	}
	authedPageResp, _ := client.Get(base + "/secret-page?preview=1")
	authedPageBody, _ := io.ReadAll(authedPageResp.Body)
	authedPageResp.Body.Close()
	if authedPageResp.StatusCode != http.StatusOK || !strings.Contains(string(authedPageBody), "Secret Draft Page") {
		t.Fatalf("expected 200 for authed draft page preview, got %d", authedPageResp.StatusCode)
	}

	// --- 3. One-Click Revision Restore ---
	postSvc := content.NewPostService(database)
	revsBefore, _ := postSvc.ListRevisions(postID, 10)
	if len(revsBefore) != 1 {
		t.Fatalf("expected 1 initial revision, got %d", len(revsBefore))
	}
	v1RevID := revsBefore[0].ID

	// Update post to V2
	resp, err = client.PostForm(base+"/admin/posts/"+postID, url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"post"},
		"title":       {"Draft Version 2"},
		"slug":        {"secret-draft"},
		"status":      {"draft"},
		"body":        {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Second version body."}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("update post to v2: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Restore V1 via one-click POST route
	resp, err = client.PostForm(base+"/admin/posts/"+postID+"/revisions/"+v1RevID+"/restore", url.Values{
		"_csrf_token": {csrf},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("restore revision: %v %d", err, resp.StatusCode)
	}
	restoredHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(restoredHTML), `value="Draft Version 1"`) {
		t.Fatalf("expected title restored to Draft Version 1")
	}
	revsAfter, _ := postSvc.ListRevisions(postID, 10)
	if len(revsAfter) < 3 {
		t.Fatalf("expected safety snapshot revision created on restore (>=3 revisions), got %d", len(revsAfter))
	}

	// --- 4. Per-Post Canonical URL + noindex + Sitemap Exclusion ---
	resp, err = client.PostForm(base+"/admin/posts/"+postID, url.Values{
		"_csrf_token":   {csrf},
		"post_type":     {"post"},
		"title":         {"Published SEO Test"},
		"slug":          {"secret-draft"},
		"status":        {"published"},
		"canonical_url": {"https://original.example/syndicated"},
		"seo_noindex":   {"1"},
		"body":          {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"SEO body."}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("publish with SEO meta: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	pubResp, err := anonClient.Get(base + "/posts/secret-draft")
	if err != nil || pubResp.StatusCode != 200 {
		t.Fatalf("GET published post: %v %d", err, pubResp.StatusCode)
	}
	pubBody, _ := io.ReadAll(pubResp.Body)
	pubResp.Body.Close()
	if !strings.Contains(string(pubBody), `<link rel="canonical" href="https://original.example/syndicated">`) {
		t.Fatalf("expected custom canonical link in head")
	}
	if !strings.Contains(string(pubBody), `<meta name="robots" content="noindex, follow">`) {
		t.Fatalf("expected noindex robots meta in head")
	}

	smResp, _ := anonClient.Get(base + "/sitemap-posts.xml")
	smBody, _ := io.ReadAll(smResp.Body)
	smResp.Body.Close()
	if strings.Contains(string(smBody), "secret-draft") {
		t.Fatalf("expected noindex post excluded from sitemap-posts.xml")
	}

	// Clear noindex & canonical -> should reappear in sitemap
	resp, err = client.PostForm(base+"/admin/posts/"+postID, url.Values{
		"_csrf_token":   {csrf},
		"post_type":     {"post"},
		"title":         {"Published SEO Test"},
		"slug":          {"secret-draft"},
		"status":        {"published"},
		"canonical_url": {""},
		"body":          {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"SEO body."}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("clear SEO meta: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	smResp2, _ := anonClient.Get(base + "/sitemap-posts.xml")
	smBody2, _ := io.ReadAll(smResp2.Body)
	smResp2.Body.Close()
	if !strings.Contains(string(smBody2), "secret-draft") {
		t.Fatalf("expected post included in sitemap-posts.xml after clearing noindex")
	}

	// --- 5. Timezone-Aware Scheduling (Asia/Tokyo 09:00 -> UTC 00:00 -> Editor 09:00) ---
	resp, err = client.PostForm(base+"/admin/posts/"+postID, url.Values{
		"_csrf_token":  {csrf},
		"post_type":    {"post"},
		"title":        {"Scheduled JST Post"},
		"slug":         {"secret-draft"},
		"status":       {"scheduled"},
		"published_at": {"2026-12-01T09:00"},
		"body":         {`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Scheduled in JST."}]}]}`},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("save scheduled post: %v %d", err, resp.StatusCode)
	}
	schedEditHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	savedPost, _ := postSvc.GetByID(postID)
	if savedPost == nil {
		t.Fatalf("scheduled post not found")
	}
	schedUTC, perr := core.ParseTime(savedPost.ScheduledAt)
	if perr != nil || core.FormatTime(schedUTC) != "2026-12-01 00:00:00" {
		t.Fatalf("expected JST 09:00 converted to UTC 2026-12-01 00:00:00, got %q (%v)", savedPost.ScheduledAt, perr)
	}
	if !strings.Contains(string(schedEditHTML), `value="2026-12-01T09:00"`) || !strings.Contains(string(schedEditHTML), "(Asia/Tokyo)") {
		t.Fatalf("expected editor to render JST datetime-local 2026-12-01T09:00 and timezone label")
	}

	// --- 6. Admin UI Japanese / English i18n Toggle ---
	resp, err = client.PostForm(base+"/admin/locale", url.Values{
		"_csrf_token": {csrf},
		"locale":      {"ja"},
		"redirect":    {"/sub/admin/dashboard"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("switch admin locale to ja: %v %d", err, resp.StatusCode)
	}
	jaDash, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(jaDash), "ダッシュボード") || !strings.Contains(string(jaDash), "新規投稿") {
		t.Fatalf("expected Japanese admin dashboard labels")
	}

	resp, err = client.Get(base + "/admin/posts/" + postID + "/edit")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET ja editor: %v %d", err, resp.StatusCode)
	}
	jaEdit, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(jaEdit), "リビジョン履歴") || !strings.Contains(string(jaEdit), "検索エンジンにインデックスさせない") {
		t.Fatalf("expected Japanese editor labels")
	}

	// Switch back to EN
	resp, err = client.PostForm(base+"/admin/locale", url.Values{
		"_csrf_token": {csrf},
		"locale":      {"en"},
		"redirect":    {"/sub/admin/dashboard"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("switch admin locale to en: %v %d", err, resp.StatusCode)
	}
	enDash, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(enDash), "Dashboard") {
		t.Fatalf("expected English Dashboard after switching back to en")
	}
}
