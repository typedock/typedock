package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestSplitGlobalAndCLIArgs(t *testing.T) {
	cases := []struct {
		name       string
		in         []string
		wantGlobal []string
		wantCmd    string
		wantCLI    []string
		wantHasCLI bool
	}{
		{
			name:       "server mode no cli",
			in:         []string{"-http", ":9090", "-root", "/app"},
			wantGlobal: []string{"-http", ":9090", "-root", "/app"},
			wantHasCLI: false,
		},
		{
			name:       "global flags then apikey subcommand",
			in:         []string{"-root", "/app", "-cli", "apikey", "create", "-name", "agent", "-json"},
			wantGlobal: []string{"-root", "/app"},
			wantCmd:    "apikey",
			wantCLI:    []string{"create", "-name", "agent", "-json"},
			wantHasCLI: true,
		},
		{
			name:       "equals syntax",
			in:         []string{"-data=/tmp/d", "--cli=apply", "-file", "site.json", "-dry-run"},
			wantGlobal: []string{"-data=/tmp/d"},
			wantCmd:    "apply",
			wantCLI:    []string{"-file", "site.json", "-dry-run"},
			wantHasCLI: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, cmd, cArgs, has := SplitGlobalAndCLIArgs(tc.in)
			if has != tc.wantHasCLI || cmd != tc.wantCmd || !reflect.DeepEqual(g, tc.wantGlobal) || !reflect.DeepEqual(cArgs, tc.wantCLI) {
				t.Fatalf("SplitGlobalAndCLIArgs(%v) = (%v, %q, %v, %v), want (%v, %q, %v, %v)",
					tc.in, g, cmd, cArgs, has, tc.wantGlobal, tc.wantCmd, tc.wantCLI, tc.wantHasCLI)
			}
		})
	}
}

func TestRunAPIKeyLifecycleAndServiceAccountIsolation(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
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
	authSvc := auth.NewService(database, cfg.SessionSecret)

	// Missing required flags must fail
	var out, errBuf bytes.Buffer
	if err := RunAPIKey([]string{"create", "-name", "agent", "-expires", "90d"}, authSvc, &out, &errBuf); err == nil {
		t.Fatalf("expected error when -scopes is missing")
	}
	if err := RunAPIKey([]string{"create", "-name", "agent", "-scopes", "posts:create"}, authSvc, &out, &errBuf); err == nil {
		t.Fatalf("expected error when -expires is missing")
	}
	if err := RunAPIKey([]string{"create", "-name", "agent", "-scopes", "not:a_scope", "-expires", "90d"}, authSvc, &out, &errBuf); err == nil {
		t.Fatalf("expected error for unknown scope")
	}

	// Create valid service-account API key
	out.Reset()
	errBuf.Reset()
	err = RunAPIKey([]string{
		"create",
		"-name", "agent",
		"-scopes", "posts:create,pages:create,media:upload",
		"-purpose", "autonomous publishing",
		"-created-by", "ops",
		"-expires", "90d",
		"-json",
	}, authSvc, &out, &errBuf)
	if err != nil {
		t.Fatalf("RunAPIKey create: %v (stderr=%s)", err, errBuf.String())
	}

	var created apiKeyCreateOutput
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("decode create output: %v\n%s", err, out.String())
	}
	if !strings.HasPrefix(created.Key, "td_") || created.ID == "" || created.ServiceAccountID == "" {
		t.Fatalf("unexpected create output: %+v", created)
	}
	if created.Purpose != "autonomous publishing" || created.CreatedBy != "ops" || created.ExpiresAt == "" {
		t.Fatalf("missing metadata in create output: %+v", created)
	}

	// Verify key authenticates and resolves to a service account
	u, k, err := authSvc.AuthenticateAPIKey(created.Key)
	if err != nil {
		t.Fatalf("AuthenticateAPIKey: %v", err)
	}
	if !u.IsServiceAccount() {
		t.Fatalf("expected service account user, got kind=%q", u.Kind)
	}
	if !k.Allows("posts:create") || k.Allows("settings:manage") {
		t.Fatalf("unexpected scope enforcement: %+v", k.Permissions)
	}

	// Service account must NEVER be allowed to log in interactively or create sessions
	if _, err := authSvc.Authenticate(u.Email, "anything123"); err == nil {
		t.Fatalf("service account should not authenticate with password")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/login", nil)
	if _, err := authSvc.CreateSession(rec, req, u.ID); err != auth.ErrServiceAccountLogin {
		t.Fatalf("CreateSession on service account = %v, want ErrServiceAccountLogin", err)
	}
	if err := authSvc.UpdateUser(u.ID, u.Name, u.DisplayName, u.Email, u.Slug, u.Role, "", "", "newpassword123"); err != auth.ErrServiceAccountLogin {
		t.Fatalf("UpdateUser password on service account = %v, want ErrServiceAccountLogin", err)
	}

	// List keys as JSON (must not expose plaintext key)
	out.Reset()
	if err := RunAPIKey([]string{"list", "-json"}, authSvc, &out, &errBuf); err != nil {
		t.Fatalf("RunAPIKey list: %v", err)
	}
	if strings.Contains(out.String(), created.Key) {
		t.Fatalf("apikey list must never expose plaintext key")
	}
	var listed struct {
		Keys []apiKeyListItem `json:"keys"`
	}
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil {
		t.Fatalf("decode list output: %v", err)
	}
	if len(listed.Keys) != 1 || !listed.Keys[0].ServiceAccount || listed.Keys[0].ID != created.ID {
		t.Fatalf("unexpected list output: %+v", listed.Keys)
	}

	// Revoke key
	out.Reset()
	if err := RunAPIKey([]string{"revoke", "-id", created.ID, "-json"}, authSvc, &out, &errBuf); err != nil {
		t.Fatalf("RunAPIKey revoke: %v", err)
	}
	if _, _, err := authSvc.AuthenticateAPIKey(created.Key); err == nil {
		t.Fatalf("revoked key should fail authentication")
	}
	// Revoking again returns not found error
	if err := RunAPIKey([]string{"revoke", "-id", created.ID}, authSvc, &out, &errBuf); err == nil {
		t.Fatalf("expected error revoking already-deleted key")
	}
}
