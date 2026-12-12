package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
)

func TestAdminSecurityHardeningE2E(t *testing.T) {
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

	authSvc := auth.NewService(database, cfg.SessionSecret)
	postSvc := content.NewPostService(database)
	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)

	adminUser, err := authSvc.CreateUser("admin@example.com", "Admin", "adminpass123", "admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	authorUser, err := authSvc.CreateUser("author@example.com", "Author", "authorpass123", "author", "author")
	if err != nil {
		t.Fatal(err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatal(err)
	}
	// When cgiMode is true, every HTTP request builds a brand-new handler instance sharing the DB,
	// simulating CGI process-per-request / multi-worker FastCGI execution.
	var cgiMode atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cgiMode.Load() {
			freshHandler, err := buildAppHandler(cfg, database, nil)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			freshHandler.ServeHTTP(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	attemptLogin := func(email, password string) (*http.Client, string, int) {
		jar, _ := cookiejar.New(nil)
		c := &http.Client{
			Jar: jar,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, err := c.Get(srv.URL + "/admin/login")
		if err != nil {
			t.Fatalf("GET login: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		csrf := extractCSRF(t, string(raw))
		if csrf == "" {
			t.Fatalf("missing csrf on login page")
		}
		resp, err = c.PostForm(srv.URL+"/admin/login", url.Values{
			"_csrf_token": {csrf},
			"email":       {email},
			"password":    {password},
		})
		if err != nil {
			t.Fatalf("POST login: %v", err)
		}
		resp.Body.Close()
		return c, csrf, resp.StatusCode
	}

	newLoggedInClient := func(email, password string) (*http.Client, string) {
		c, csrf, status := attemptLogin(email, password)
		if status != http.StatusFound {
			t.Fatalf("login failed for %s: status=%d", email, status)
		}
		return c, csrf
	}

	// --- 1. Media deletion ownership check (RBAC/IDOR fix) ---
	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	_ = png.Encode(&pngBuf, img)

	adminMedia, err := mediaSvc.Upload("admin-only.png", bytes.NewReader(pngBuf.Bytes()), adminUser.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	authorMedia, err := mediaSvc.Upload("author-own.png", bytes.NewReader(pngBuf.Bytes()), authorUser.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	authorClient, authorCSRF := newLoggedInClient("author@example.com", "authorpass123")

	// Author tries to delete admin's media -> MUST get 403 and media MUST remain.
	resp, err := authorClient.PostForm(srv.URL+"/admin/media/"+adminMedia.ID+"/delete", url.Values{
		"_csrf_token": {authorCSRF},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when author deletes admin media, got %d", resp.StatusCode)
	}
	if stillThere, _ := mediaSvc.GetByID(adminMedia.ID, ""); stillThere == nil {
		t.Fatalf("admin media was deleted by author!")
	}

	// Author deletes their own media -> MUST succeed (302) and remove media.
	resp, err = authorClient.PostForm(srv.URL+"/admin/media/"+authorMedia.ID+"/delete", url.Values{
		"_csrf_token": {authorCSRF},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 when author deletes own media, got %d", resp.StatusCode)
	}
	if gone, _ := mediaSvc.GetByID(authorMedia.ID, ""); gone != nil {
		t.Fatalf("author's own media was not deleted")
	}

	// --- 2. post_type tampering prevention + protocol-relative canonical URL ---
	authorPage, err := postSvc.Create(content.PostInput{
		PostType: "page",
		Title:    "Author Page",
		Slug:     "author-page",
		Status:   "draft",
		AuthorID: authorUser.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err = authorClient.PostForm(srv.URL+"/admin/posts/"+authorPage.ID, url.Values{
		"_csrf_token":   {authorCSRF},
		"title":         {"Author Page Tampered"},
		"slug":          {"author-page"},
		"post_type":     {"post"}, // attempt to convert page -> post
		"status":        {"draft"},
		"canonical_url": {"//evil.com/phish"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 on page update, got %d", resp.StatusCode)
	}
	updatedPage, err := postSvc.GetByID(authorPage.ID)
	if err != nil || updatedPage == nil {
		t.Fatal(err)
	}
	if updatedPage.PostType != "page" {
		t.Fatalf("post_type tampering succeeded! got %q, want page", updatedPage.PostType)
	}
	if updatedPage.CanonicalURL != "" {
		t.Fatalf("protocol-relative canonical_url was not rejected: %q", updatedPage.CanonicalURL)
	}

	// --- 3. Revision restore must strip restricted blocks for non-privileged users ---
	restrictedBody := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"safe"}]},{"type":"componentBlock","attrs":{"component":"custom_html","params":{"html":"<script>alert(1)</script>"}}}]}`
	authorPost, err := postSvc.Create(content.PostInput{
		PostType:     "post",
		Title:        "Restricted Rev Post",
		Body:         restrictedBody,
		Status:       "draft",
		AuthorID:     authorUser.ID,
		SaveRevision: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Overwrite with clean body so the initial revision with custom_html is in history.
	if _, err := postSvc.Update(authorPost.ID, content.PostInput{
		PostType:     "post",
		Title:        "Clean Body",
		Body:         `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"clean"}]}]}`,
		Status:       "draft",
		AuthorID:     authorUser.ID,
		SaveRevision: true,
	}); err != nil {
		t.Fatal(err)
	}
	revs, err := postSvc.ListRevisions(authorPost.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var targetRevID string
	for _, rv := range revs {
		if strings.Contains(rv.Body, "custom_html") {
			targetRevID = rv.ID
			break
		}
	}
	if targetRevID == "" {
		t.Fatalf("expected revision containing custom_html, got %d revisions", len(revs))
	}

	resp, err = authorClient.PostForm(srv.URL+"/admin/posts/"+authorPost.ID+"/revisions/"+targetRevID+"/restore", url.Values{
		"_csrf_token": {authorCSRF},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 on revision restore, got %d", resp.StatusCode)
	}
	restoredPost, err := postSvc.GetByID(authorPost.ID)
	if err != nil || restoredPost == nil {
		t.Fatal(err)
	}
	if strings.Contains(restoredPost.Body, "custom_html") {
		t.Fatalf("restricted custom_html block survived revision restore by author: %s", restoredPost.Body)
	}

	// --- 4. DB-backed 2FA login brute-force rate limit (works across CGI/FastCGI) & 2FA disable re-auth ---
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	validCode, err := auth.TOTPCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := authSvc.EnableTOTP(adminUser.ID, secret, validCode); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}

	// Enable CGI mode (new Handler instance per request) to prove 2FA attempt limits persist in DB.
	cgiMode.Store(true)

	// Sign in as admin -> redirected to /admin/login/2fa
	twoFAClient, twoFACSRF := newLoggedInClient("admin@example.com", "adminpass123")
	// 4 invalid attempts across fresh CGI handler instances should stay on 2FA page (200),
	// and the 5th should lock the account, destroy the session, and redirect to /admin/login.
	for attempt := 1; attempt <= 5; attempt++ {
		r2, err := twoFAClient.PostForm(srv.URL+"/admin/login/2fa", url.Values{
			"_csrf_token": {twoFACSRF},
			"code":        {"000000"},
		})
		if err != nil {
			t.Fatal(err)
		}
		r2.Body.Close()
		if attempt < 5 && r2.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d: expected 200 re-render, got %d", attempt, r2.StatusCode)
		}
		if attempt == 5 {
			if r2.StatusCode != http.StatusFound || !strings.HasSuffix(r2.Header.Get("Location"), "/admin/login") {
				t.Fatalf("attempt 5: expected 302 -> /admin/login, got %d loc=%q", r2.StatusCode, r2.Header.Get("Location"))
			}
		}
	}
	// Pre-2FA session must now be destroyed: GET /admin/login/2fa redirects to /admin/login.
	rCheck, err := twoFAClient.Get(srv.URL + "/admin/login/2fa")
	if err != nil {
		t.Fatal(err)
	}
	rCheck.Body.Close()
	if rCheck.StatusCode != http.StatusFound || !strings.HasSuffix(rCheck.Header.Get("Location"), "/admin/login") {
		t.Fatalf("expected destroyed session to redirect to /admin/login, got %d loc=%q", rCheck.StatusCode, rCheck.Header.Get("Location"))
	}

	// Account must now be locked in DB: immediate password re-login must be rejected (200 with error, not 302).
	_, _, lockedStatus := attemptLogin("admin@example.com", "adminpass123")
	if lockedStatus != http.StatusOK {
		t.Fatalf("expected locked account login to return 200 error page, got %d", lockedStatus)
	}

	// Clear lockout (simulating lockout window expiry) and switch back to persistent handler.
	if err := authSvc.ClearLoginAttempts(adminUser.ID); err != nil {
		t.Fatalf("ClearLoginAttempts: %v", err)
	}
	cgiMode.Store(false)

	// Sign in again and complete 2FA with valid code.
	adminClient, adminCSRF := newLoggedInClient("admin@example.com", "adminpass123")
	validCode, err = auth.TOTPCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	rOK, err := adminClient.PostForm(srv.URL+"/admin/login/2fa", url.Values{
		"_csrf_token": {adminCSRF},
		"code":        {validCode},
	})
	if err != nil {
		t.Fatal(err)
	}
	rOK.Body.Close()
	if rOK.StatusCode != http.StatusFound || !strings.HasSuffix(rOK.Header.Get("Location"), "/admin/dashboard") {
		t.Fatalf("expected 302 -> /admin/dashboard, got %d loc=%q", rOK.StatusCode, rOK.Header.Get("Location"))
	}

	// Attempting to disable 2FA without password/code must FAIL (2FA stays enabled).
	rDisFail, err := adminClient.PostForm(srv.URL+"/admin/settings/security/2fa/disable", url.Values{
		"_csrf_token": {adminCSRF},
	})
	if err != nil {
		t.Fatal(err)
	}
	rDisFail.Body.Close()
	if _, enabled, _ := authSvc.GetTOTPSecret(adminUser.ID); !enabled {
		t.Fatalf("2FA was disabled without password/TOTP re-authentication!")
	}

	// Attempting with wrong password must also FAIL.
	rDisWrong, err := adminClient.PostForm(srv.URL+"/admin/settings/security/2fa/disable", url.Values{
		"_csrf_token": {adminCSRF},
		"password":    {"wrongpass"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rDisWrong.Body.Close()
	if _, enabled, _ := authSvc.GetTOTPSecret(adminUser.ID); !enabled {
		t.Fatalf("2FA was disabled with wrong password!")
	}

	// Providing only current password without TOTP code must FAIL.
	rDisPwdOnly, err := adminClient.PostForm(srv.URL+"/admin/settings/security/2fa/disable", url.Values{
		"_csrf_token": {adminCSRF},
		"password":    {"adminpass123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rDisPwdOnly.Body.Close()
	if _, enabled, _ := authSvc.GetTOTPSecret(adminUser.ID); !enabled {
		t.Fatalf("2FA was disabled with password alone without TOTP confirmation!")
	}

	// Providing valid current password AND a non-replayed TOTP code disables 2FA cleanly.
	nextCode, err := auth.TOTPCode(secret, time.Now().UTC().Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	rDisOK, err := adminClient.PostForm(srv.URL+"/admin/settings/security/2fa/disable", url.Values{
		"_csrf_token": {adminCSRF},
		"password":    {"adminpass123"},
		"code":        {nextCode},
	})
	if err != nil {
		t.Fatal(err)
	}
	rDisOK.Body.Close()
	if _, enabled, _ := authSvc.GetTOTPSecret(adminUser.ID); enabled {
		t.Fatalf("expected 2FA to be disabled after valid password + TOTP confirmation")
	}
}
