package admin

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInstallSecretsCompatibilityPreservesExistingKeys(t *testing.T) {
	dir := t.TempDir()
	secPath := filepath.Join(dir, ".secrets.json")
	orig := `{"app_key":"existing-app-key","session_secret":"existing-session-secret"}`
	if err := os.WriteFile(secPath, []byte(orig), 0o600); err != nil {
		t.Fatalf("write existing secrets: %v", err)
	}

	// Mismatched keys must be rejected without modifying the existing file.
	if err := checkInstallSecretsCompatibility(dir, "new-app-key", "new-session-secret"); err == nil {
		t.Fatalf("expected error for mismatched existing secrets")
	}
	if err := persistInstallSecrets(dir, "new-app-key", "new-session-secret"); err == nil {
		t.Fatalf("expected persistInstallSecrets to reject mismatched existing secrets")
	}
	got, err := os.ReadFile(secPath)
	if err != nil {
		t.Fatalf("read secrets after failed persist: %v", err)
	}
	if string(got) != orig {
		t.Fatalf("existing secrets file was modified: got %q, want %q", string(got), orig)
	}

	// Matching keys succeed without overwriting.
	if err := persistInstallSecrets(dir, "existing-app-key", "existing-session-secret"); err != nil {
		t.Fatalf("persistInstallSecrets with matching keys: %v", err)
	}

	// Fresh directory creates .secrets.json with 0600 permissions.
	freshDir := t.TempDir()
	if err := persistInstallSecrets(freshDir, "fresh-app-key", "fresh-session-secret"); err != nil {
		t.Fatalf("persistInstallSecrets in fresh dir: %v", err)
	}
	info, err := os.Stat(filepath.Join(freshDir, ".secrets.json"))
	if err != nil {
		t.Fatalf("stat fresh secrets: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("fresh secrets perm = %o, want 600", info.Mode().Perm())
	}
}
