package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/audit"
	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupReviewAPI(t *testing.T) (*http.ServeMux, *Handler, *auth.User, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "review.db")
	database, err := db.Open(&core.Config{DBDriver: "sqlite", DBSQLitePath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	authSvc := auth.NewService(database, "test-session-secret")
	admin, err := authSvc.CreateUser("admin@example.com", "Admin", "SecretPass123!", "admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	adminKey, _, err := authSvc.CreateAPIKey(admin.ID, "admin-full", []string{"*"}, "")
	if err != nil {
		t.Fatal(err)
	}

	h := &Handler{
		Config:     &core.Config{},
		Auth:       authSvc,
		Site:       content.NewSiteService(database),
		Posts:      content.NewPostService(database),
		Categories: content.NewCategoryService(database),
		Tags:       content.NewTagService(database),
		Audit:      audit.NewService(database),
	}
	mux := http.NewServeMux()
	h.Register(mux)
	return mux, h, admin, adminKey
}

func TestRevisionsIDORAndGatedContentIsolation(t *testing.T) {
	mux, h, admin, adminKey := setupReviewAPI(t)

	// 1. Admin creates a draft post (with revision) and a published gated post (with revision).
	draft, err := h.Posts.Create(content.PostInput{
		PostType:     "post",
		Title:        "Secret Admin Draft",
		Body:         `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"top secret draft text"}]}]}`,
		Status:       "draft",
		AuthorID:     admin.ID,
		SaveRevision: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	gatedBody := `{"type":"doc","content":[
		{"type":"paragraph","content":[{"type":"text","text":"Public teaser"}]},
		{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"passcode":"secret123"}}},
		{"type":"paragraph","content":[{"type":"text","text":"PAYWALLED-SECRET-BODY"}]}
	]}`
	gated, err := h.Posts.Create(content.PostInput{
		PostType:     "post",
		Title:        "Paywalled Article",
		Body:         gatedBody,
		Status:       "published",
		AuthorID:     admin.ID,
		SaveRevision: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !gated.HasReaderGate {
		t.Fatal("expected gated post to have HasReaderGate=true")
	}

	// 2. Contributor with posts:read cannot read another author's draft revisions or gated post revisions (404, not 403).
	contrib, err := h.Auth.CreateUser("contrib@example.com", "Contributor", "password1234", "contributor", "contrib")
	if err != nil {
		t.Fatal(err)
	}
	contribKey, _, err := h.Auth.CreateAPIKey(contrib.ID, "contrib-read", []string{"posts:read"}, "")
	if err != nil {
		t.Fatal(err)
	}

	// 3. Service account (role=admin in DB) with ONLY posts:read MUST also be blocked by scope granularity.
	svcUser, err := h.Auth.CreateServiceAccount("readonly-agent")
	if err != nil {
		t.Fatal(err)
	}
	svcReadKey, _, err := h.Auth.CreateAPIKey(svcUser.ID, "svc-read", []string{"posts:read"}, "")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		key  string
	}{
		{"contributor_read_key", contribKey},
		{"service_account_read_only_key", svcReadKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{
				"/api/v1/posts/" + draft.ID,
				"/api/v1/posts/" + draft.ID + "/revisions",
				"/api/v1/posts/" + gated.ID,
				"/api/v1/posts/" + gated.ID + "/revisions",
			} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("Authorization", "Bearer "+tc.key)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("%s GET %s: expected 404, got %d (%s)", tc.name, path, rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "PAYWALLED-SECRET-BODY") || strings.Contains(rec.Body.String(), "top secret draft text") {
					t.Fatalf("%s leaked protected content on %s", tc.name, path)
				}
			}

			// List published posts must also omit gated posts for read-only callers.
			req := httptest.NewRequest(http.MethodGet, "/api/v1/posts?status=published", nil)
			req.Header.Set("Authorization", "Bearer "+tc.key)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s list published: expected 200, got %d", tc.name, rec.Code)
			}
			if strings.Contains(rec.Body.String(), "PAYWALLED-SECRET-BODY") {
				t.Fatalf("%s leaked gated post in published list: %s", tc.name, rec.Body.String())
			}
		})
	}

	// 4. Service account CAN read its own draft and its revisions with posts:read.
	ownDraft, err := h.Posts.Create(content.PostInput{
		PostType:     "post",
		Title:        "Own Service Draft",
		Status:       "draft",
		AuthorID:     svcUser.ID,
		SaveRevision: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/posts/"+ownDraft.ID+"/revisions", nil)
	req.Header.Set("Authorization", "Bearer "+svcReadKey)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("service account reading own draft revisions expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 5. Full admin key (with edit_any) CAN still read both draft and gated revisions.
	for _, id := range []string{draft.ID, gated.ID} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/posts/"+id+"/revisions", nil)
		req.Header.Set("Authorization", "Bearer "+adminKey)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("admin reading revisions for %s expected 200, got %d (%s)", id, rec.Code, rec.Body.String())
		}
	}
}

func TestConcurrentOptimisticLockAndLifecycleETagInvalidation(t *testing.T) {
	mux, h, admin, adminKey := setupReviewAPI(t)

	// Create a draft (version 1).
	created, err := h.Posts.Create(content.PostInput{
		PostType: "post",
		Title:    "Race Target",
		Status:   "draft",
		AuthorID: admin.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent PATCH requests with If-Match: "v1" — strictly one must succeed, one must get 412.
	const workers = 2
	start := make(chan struct{})
	codes := make([]int, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			body := `{"title":"Concurrent Update ` + string(rune('A'+idx)) + `"}`
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/posts/"+created.ID, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+adminKey)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("If-Match", `"v1"`)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			codes[idx] = rec.Code
		}(i)
	}
	close(start)
	wg.Wait()

	okCount, conflictCount := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			okCount++
		case http.StatusPreconditionFailed:
			conflictCount++
		default:
			t.Fatalf("unexpected concurrent PATCH status %d (all=%v)", c, codes)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected exactly one 200 and one 412 under concurrent If-Match:\"v1\", got %v", codes)
	}

	// 2. Trash must increment version so stale ETag ("v2") fails with 412.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/posts/"+created.ID, nil)
	delReq.Header.Set("Authorization", "Bearer "+adminKey)
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("trash failed: %d %s", delRec.Code, delRec.Body.String())
	}

	staleReq := httptest.NewRequest(http.MethodPatch, "/api/v1/posts/"+created.ID, strings.NewReader(`{"status":"draft"}`))
	staleReq.Header.Set("Authorization", "Bearer "+adminKey)
	staleReq.Header.Set("Content-Type", "application/json")
	staleReq.Header.Set("If-Match", `"v2"`)
	staleRec := httptest.NewRecorder()
	mux.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusPreconditionFailed {
		t.Fatalf("PATCH with stale ETag after trash expected 412, got %d (%s)", staleRec.Code, staleRec.Body.String())
	}

	// 3. Restore and PublishDueScheduled must also bump version.
	beforeRestore, err := h.Posts.GetByID(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Posts.Restore(created.ID); err != nil {
		t.Fatal(err)
	}
	afterRestore, err := h.Posts.GetByID(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterRestore.Version <= beforeRestore.Version {
		t.Fatalf("expected Restore to increment version: before=%d after=%d", beforeRestore.Version, afterRestore.Version)
	}

	past := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	sched, err := h.Posts.Create(content.PostInput{
		PostType:    "post",
		Title:       "Due Scheduled",
		Status:      "scheduled",
		ScheduledAt: past,
		AuthorID:    admin.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Posts.PublishDueScheduled(); err != nil {
		t.Fatal(err)
	}
	afterSched, err := h.Posts.GetByID(sched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterSched.Status != "published" || afterSched.Version <= sched.Version {
		t.Fatalf("expected PublishDueScheduled to publish and increment version: before=%d after=%+v", sched.Version, afterSched)
	}
}

func TestAgentSelfCorrectionManifestWarningsAndValidateOnly(t *testing.T) {
	mux, h, _, adminKey := setupReviewAPI(t)

	// 1. Service account with posts:create + posts:read (NO posts:publish)
	svc, err := h.Auth.CreateServiceAccount("draft-writer")
	if err != nil {
		t.Fatal(err)
	}
	draftKey, _, err := h.Auth.CreateAPIKey(svc.ID, "draft-key", []string{"posts:read", "posts:create", "pages:create"}, "")
	if err != nil {
		t.Fatal(err)
	}

	// Manifest exposes available_scopes and effective_scopes.
	mReq := httptest.NewRequest(http.MethodGet, "/api/v1/manifest", nil)
	mReq.Header.Set("Authorization", "Bearer "+draftKey)
	mRec := httptest.NewRecorder()
	mux.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("manifest failed: %d %s", mRec.Code, mRec.Body.String())
	}
	var mEnv struct {
		Data struct {
			AvailableScopes []string `json:"available_scopes"`
			EffectiveScopes []string `json:"effective_scopes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(mRec.Body.Bytes(), &mEnv); err != nil {
		t.Fatal(err)
	}
	if len(mEnv.Data.AvailableScopes) == 0 {
		t.Fatal("expected available_scopes in manifest")
	}
	if len(mEnv.Data.EffectiveScopes) != 3 {
		t.Fatalf("expected 3 effective_scopes for draftKey, got %v", mEnv.Data.EffectiveScopes)
	}

	// 2. Creating a post with status:"published" without posts:publish downgrades with explicit warning.
	cReq := httptest.NewRequest(http.MethodPost, "/api/v1/posts", strings.NewReader(`{"title":"Attempt Publish","status":"published"}`))
	cReq.Header.Set("Authorization", "Bearer "+draftKey)
	cReq.Header.Set("Content-Type", "application/json")
	cRec := httptest.NewRecorder()
	mux.ServeHTTP(cRec, cReq)
	if cRec.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", cRec.Code, cRec.Body.String())
	}
	var cEnv struct {
		Data     content.Post `json:"data"`
		Warnings []string     `json:"warnings"`
	}
	if err := json.Unmarshal(cRec.Body.Bytes(), &cEnv); err != nil {
		t.Fatal(err)
	}
	if cEnv.Data.Status != "draft" || len(cEnv.Warnings) == 0 || !strings.Contains(cEnv.Warnings[0], "posts:publish") {
		t.Fatalf("expected draft downgrade with posts:publish warning, got status=%q warnings=%v", cEnv.Data.Status, cEnv.Warnings)
	}

	// 3. 403 responses include required_scope for self-correction.
	fReq := httptest.NewRequest(http.MethodGet, "/api/v1/audit", nil)
	fReq.Header.Set("Authorization", "Bearer "+draftKey)
	fRec := httptest.NewRecorder()
	mux.ServeHTTP(fRec, fReq)
	if fRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on audit without audit:read, got %d", fRec.Code)
	}
	var errEnv APIError
	if err := json.Unmarshal(fRec.Body.Bytes(), &errEnv); err != nil {
		t.Fatal(err)
	}
	if errEnv.RequiredScope != "audit:read" {
		t.Fatalf("expected required_scope=audit:read, got %+v", errEnv)
	}

	// 4. validate_only rejects missing parent_id, bad timestamps, and missing category_ids.
	for _, tc := range []struct {
		name    string
		path    string
		payload string
		wantErr string
	}{
		{"missing_parent_id", "/api/v1/pages?validate_only=1", `{"title":"First","parent_id":"missing"}`, "parent_id not found"},
		{"invalid_published_at", "/api/v1/posts?validate_only=1", `{"title":"Bad Date","published_at":"not-a-date"}`, "invalid published_at"},
		{"missing_category_id", "/api/v1/posts?validate_only=1", `{"title":"Bad Cat","category_ids":["no-such-cat"]}`, "category_id not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.payload))
			req.Header.Set("Authorization", "Bearer "+adminKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s: expected 422, got %d (%s)", tc.name, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantErr) {
				t.Fatalf("%s: expected %q in body, got %s", tc.name, tc.wantErr, rec.Body.String())
			}
		})
	}
}

func TestAuditDedicatedScopeAndNoEmailLeak(t *testing.T) {
	mux, h, _, _ := setupReviewAPI(t)

	// Create an admin user with blank DisplayName/Name so email fallback would previously have leaked.
	u, err := h.Auth.CreateUser("private-email@example.com", "", "password1234", "admin", "blankname")
	if err != nil {
		t.Fatal(err)
	}
	settingsOnlyKey, _, err := h.Auth.CreateAPIKey(u.ID, "settings-only", []string{"settings:manage", "posts:create"}, "")
	if err != nil {
		t.Fatal(err)
	}
	auditKey, _, err := h.Auth.CreateAPIKey(u.ID, "audit-reader", []string{"audit:read"}, "")
	if err != nil {
		t.Fatal(err)
	}

	// Trigger an audit entry via POST /api/v1/posts.
	cReq := httptest.NewRequest(http.MethodPost, "/api/v1/posts", strings.NewReader(`{"title":"Audited Post"}`))
	cReq.Header.Set("Authorization", "Bearer "+settingsOnlyKey)
	cReq.Header.Set("Content-Type", "application/json")
	cRec := httptest.NewRecorder()
	mux.ServeHTTP(cRec, cReq)
	if cRec.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", cRec.Code, cRec.Body.String())
	}

	// settings:manage alone must NOT grant GET /api/v1/audit.
	denyReq := httptest.NewRequest(http.MethodGet, "/api/v1/audit", nil)
	denyReq.Header.Set("Authorization", "Bearer "+settingsOnlyKey)
	denyRec := httptest.NewRecorder()
	mux.ServeHTTP(denyRec, denyReq)
	if denyRec.Code != http.StatusForbidden {
		t.Fatalf("settings:manage must not access /api/v1/audit, got %d", denyRec.Code)
	}

	// audit:read grants access, and user_name must NOT leak email.
	okReq := httptest.NewRequest(http.MethodGet, "/api/v1/audit", nil)
	okReq.Header.Set("Authorization", "Bearer "+auditKey)
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("audit:read expected 200, got %d (%s)", okRec.Code, okRec.Body.String())
	}
	if strings.Contains(okRec.Body.String(), "private-email@example.com") {
		t.Fatalf("audit log leaked user email address: %s", okRec.Body.String())
	}
}
