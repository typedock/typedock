package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestWritePrivateFileRefusesSymlinkAndTightensPerms(t *testing.T) {
	tmp := t.TempDir()

	// Pre-existing permissive file must be tightened to 0600 on Unix.
	existingPath := filepath.Join(tmp, "existing.json")
	if err := os.WriteFile(existingPath, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFile(existingPath, []byte("new-secret")); err != nil {
		t.Fatalf("WritePrivateFile existing: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(existingPath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("existing file mode = %o, want 0600", perm)
		}
	}

	// Symlink target must be refused without overwriting its target.
	realTarget := filepath.Join(tmp, "victim.txt")
	if err := os.WriteFile(realTarget, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(tmp, "link.json")
	if err := os.Symlink(realTarget, linkPath); err != nil {
		t.Skipf("symlinks unsupported in test environment: %v", err)
	}
	if err := WritePrivateFile(linkPath, []byte("overwrite")); err == nil {
		t.Fatal("expected WritePrivateFile to refuse symlink")
	}
	got, err := os.ReadFile(realTarget)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "untouched" {
		t.Fatalf("symlink target was modified: %q", string(got))
	}
}

func TestAPIKeyCreateOutFileOmitsPlaintextFromStdout(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg)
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
	authSvc := auth.NewService(database, cfg.SessionSecret)

	keyFile := filepath.Join(tmp, "keys", "agent.json")
	var out, errBuf bytes.Buffer
	err = RunAPIKey([]string{
		"create",
		"-name", "file-agent",
		"-scopes", "posts:read,posts:create",
		"-expires", "30d",
		"-out", keyFile,
		"-json",
	}, authSvc, &out, &errBuf)
	if err != nil {
		t.Fatalf("RunAPIKey create -out: %v (stderr=%s)", err, errBuf.String())
	}

	var stdoutPayload apiKeyCreateOutput
	if err := json.Unmarshal(out.Bytes(), &stdoutPayload); err != nil {
		t.Fatalf("decode stdout JSON: %v\n%s", err, out.String())
	}
	if stdoutPayload.Key != "" {
		t.Fatalf("stdout must omit plaintext key when -out is used, got key=%q", stdoutPayload.Key)
	}
	if stdoutPayload.KeyFile != keyFile {
		t.Fatalf("stdout key_file = %q, want %q", stdoutPayload.KeyFile, keyFile)
	}

	raw, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatalf("read key file: %v", err)
	}
	var filePayload apiKeyCreateOutput
	if err := json.Unmarshal(raw, &filePayload); err != nil {
		t.Fatalf("decode key file JSON: %v", err)
	}
	if !strings.HasPrefix(filePayload.Key, "td_") {
		t.Fatalf("expected plaintext key in file, got %+v", filePayload)
	}
	if strings.Contains(out.String(), filePayload.Key) {
		t.Fatal("plaintext key leaked to stdout")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(keyFile)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("key file mode = %o, want 0600", perm)
		}
	}

	// Verify key written to file authenticates cleanly.
	if _, _, err := authSvc.AuthenticateAPIKey(filePayload.Key); err != nil {
		t.Fatalf("AuthenticateAPIKey from file: %v", err)
	}

	// Refusing symlink in -out must not leave an active key behind.
	target := filepath.Join(tmp, "target.txt")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(tmp, "link-key.json")
	if err := os.Symlink(target, linkPath); err == nil {
		out.Reset()
		errBuf.Reset()
		if err := RunAPIKey([]string{
			"create",
			"-name", "symlink-agent",
			"-scopes", "posts:read",
			"-expires", "7d",
			"-out", linkPath,
		}, authSvc, &out, &errBuf); err == nil {
			t.Fatal("expected error when -out is a symlink")
		}
	}
}
