package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestBootstrapAPIKeyFileEndToEnd(t *testing.T) {
	wd, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "secrets", "agent-key.json")

	t.Setenv("TYPEDOCK_SITE_NAME", "Headless Agent Site")
	t.Setenv("TYPEDOCK_BOOTSTRAP_API_KEY_FILE", keyPath)
	t.Setenv("TYPEDOCK_BOOTSTRAP_SCOPES", "posts:create,posts:read,posts:edit_own,posts:publish,pages:create")
	t.Setenv("TYPEDOCK_BOOTSTRAP_API_KEY_EXPIRES", "30d")

	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("database.Close: %v", err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	bootstrapped, err := bootstrapFromEnv(database, nil)
	if err != nil {
		t.Fatalf("bootstrapFromEnv: %v", err)
	}
	if !bootstrapped {
		t.Fatalf("expected bootstrapFromEnv to bootstrap empty DB")
	}

	// Verify file permissions (0600 on Unix) and JSON payload
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("key file mode = %o, want 0600", perm)
		}
	}
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key file: %v", err)
	}
	var payload bootstrapAPIKeyFilePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal key file: %v", err)
	}
	if !strings.HasPrefix(payload.Key, "td_") || payload.ServiceAccountID == "" {
		t.Fatalf("unexpected bootstrap key payload: %+v", payload)
	}

	// Second bootstrap call must be a no-op (idempotent on restart)
	bootstrapped2, err := bootstrapFromEnv(database, nil)
	if err != nil {
		t.Fatalf("second bootstrapFromEnv: %v", err)
	}
	if bootstrapped2 {
		t.Fatalf("second bootstrapFromEnv should be a no-op")
	}

	// End-to-end headless flow without ever opening Admin UI:
	// env bootstrap -> read key file -> POST draft -> PATCH publish with If-Match -> GET public .md
	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// 1. Create draft post
	createReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/posts", strings.NewReader(`{
		"external_id": "boot-post-1",
		"title": "Published via Bootstrap Service Account",
		"slug": "bootstrap-post",
		"body_markdown": "Hello from an autonomous agent.",
		"status": "draft"
	}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	createReq.Header.Set("Authorization", "Bearer "+payload.Key)
	createReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(createReq)
	if err != nil {
		t.Fatalf("POST /api/v1/posts: %v", err)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("read/close body: %v / %v", err, closeErr)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/posts status = %d, want 201: %s", resp.StatusCode, string(bodyBytes))
	}
	var created struct {
		Data struct {
			ID string `json:"ID"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bodyBytes, &created); err != nil {
		t.Fatalf("decode created post: %v", err)
	}
	etag := resp.Header.Get("ETag")
	if created.Data.ID == "" || etag == "" {
		t.Fatalf("expected data.ID and ETag header in create response: etag=%q body=%s", etag, string(bodyBytes))
	}

	// 2. Publish draft via PATCH with optimistic-locking If-Match header
	pubReq, err := http.NewRequest(http.MethodPatch, srv.URL+"/api/v1/posts/"+created.Data.ID, strings.NewReader(`{"status":"published"}`))
	if err != nil {
		t.Fatalf("NewRequest PATCH: %v", err)
	}
	pubReq.Header.Set("Authorization", "Bearer "+payload.Key)
	pubReq.Header.Set("Content-Type", "application/json")
	pubReq.Header.Set("If-Match", etag)
	pubResp, err := http.DefaultClient.Do(pubReq)
	if err != nil {
		t.Fatalf("PATCH /api/v1/posts/%s: %v", created.Data.ID, err)
	}
	pubBody, err := io.ReadAll(pubResp.Body)
	pubCloseErr := pubResp.Body.Close()
	if err != nil || pubCloseErr != nil {
		t.Fatalf("read/close patch body: %v / %v", err, pubCloseErr)
	}
	if pubResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH publish status = %d, want 200: %s", pubResp.StatusCode, string(pubBody))
	}

	// 3. Verify public Markdown endpoint serves the published post
	mdResp, err := http.Get(srv.URL + "/posts/bootstrap-post.md")
	if err != nil {
		t.Fatalf("GET /posts/bootstrap-post.md: %v", err)
	}
	mdBody, err := io.ReadAll(mdResp.Body)
	mdCloseErr := mdResp.Body.Close()
	if err != nil || mdCloseErr != nil {
		t.Fatalf("read/close md body: %v / %v", err, mdCloseErr)
	}
	if mdResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /posts/bootstrap-post.md status = %d, want 200: %s", mdResp.StatusCode, string(mdBody))
	}
	if !strings.Contains(string(mdBody), "Hello from an autonomous agent.") {
		t.Fatalf("expected markdown output to contain post body, got:\n%s", string(mdBody))
	}

	// 4. Out-of-scope endpoint must be denied with 403
	forbidReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/categories", strings.NewReader(`{"name":"Denied"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	forbidReq.Header.Set("Authorization", "Bearer "+payload.Key)
	forbidReq.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(forbidReq)
	if err != nil {
		t.Fatalf("POST /api/v1/categories: %v", err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close body: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("out-of-scope POST /api/v1/categories status = %d, want 403", resp.StatusCode)
	}
}
