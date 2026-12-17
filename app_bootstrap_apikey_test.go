package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	t.Setenv("TYPEDOCK_BOOTSTRAP_SCOPES", "posts:create,posts:read,pages:create")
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

	// Verify file permissions (0600) and JSON payload
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key file mode = %o, want 0600", perm)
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

	// Use the issued key directly against the live HTTP API without ever opening Admin UI
	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/posts", strings.NewReader(`{
		"external_id": "boot-post-1",
		"title": "Published via Bootstrap Service Account",
		"slug": "bootstrap-post",
		"body_markdown": "Hello from an autonomous agent.",
		"status": "draft"
	}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+payload.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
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

	// Out-of-scope endpoint must be denied with 403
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
