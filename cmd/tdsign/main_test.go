package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/update"
)

func TestTDSignKeygenSignVerifyAndCheckKeyring(t *testing.T) {
	var out, errBuf bytes.Buffer
	if err := run([]string{"keygen", "-label", "test-2026"}, &out, &errBuf); err != nil {
		t.Fatalf("keygen failed: %v", err)
	}
	output := out.String()
	var secretLine string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "TYPEDOCK_SIGNING_KEY=") {
			secretLine = strings.TrimPrefix(line, "TYPEDOCK_SIGNING_KEY=")
			break
		}
	}
	if secretLine == "" {
		t.Fatalf("keygen output missing TYPEDOCK_SIGNING_KEY line:\n%s", output)
	}
	priv, err := update.ParseHybridPrivateKey(secretLine)
	if err != nil {
		t.Fatalf("ParseHybridPrivateKey: %v", err)
	}
	pubStr := priv.PublicKey().FormatPublicKey()

	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "secret.key")
	if err := os.WriteFile(keyPath, []byte(secretLine), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	checksumsPath := filepath.Join(tmp, "checksums.txt")
	if err := os.WriteFile(checksumsPath, []byte("abc123  typedock_0.5.0_linux_amd64.tar.gz\n"), 0o644); err != nil {
		t.Fatalf("write checksums: %v", err)
	}
	sigPath := filepath.Join(tmp, "checksums.txt.sig")

	// Sign without -version must fail
	out.Reset()
	errBuf.Reset()
	if err := run([]string{"sign", "-in", checksumsPath, "-out", sigPath, "-key-file", keyPath}, &out, &errBuf); err == nil {
		t.Fatal("expected sign without -version to fail")
	}

	// Sign with -version
	out.Reset()
	errBuf.Reset()
	if err := run([]string{"sign", "-in", checksumsPath, "-out", sigPath, "-key-file", keyPath, "-version", "v0.5.0", "-comment", "typedock v0.5.0"}, &out, &errBuf); err != nil {
		t.Fatalf("sign failed: %v", err)
	}

	// Build temporary keyring file
	kr := update.ReleaseKeyring{
		Version:   1,
		Algorithm: update.HybridAlgorithm,
		Keys: []update.ReleaseKeyEntry{
			{ID: priv.KeyID, Label: "test-2026", PublicKey: pubStr},
		},
	}
	krBytes, err := json.MarshalIndent(kr, "", "  ")
	if err != nil {
		t.Fatalf("marshal keyring: %v", err)
	}
	krPath := filepath.Join(tmp, "release_keyring.json")
	if err := os.WriteFile(krPath, krBytes, 0o644); err != nil {
		t.Fatalf("write keyring: %v", err)
	}

	// Verify with keyring and matching -version (both with and without leading "v")
	out.Reset()
	if err := run([]string{"verify", "-in", checksumsPath, "-sig", sigPath, "-keyring", krPath, "-version", "v0.5.0"}, &out, &errBuf); err != nil {
		t.Fatalf("verify failed: %v", err)
	}
	if !strings.Contains(out.String(), update.HybridAlgorithm) || !strings.Contains(out.String(), "version=v0.5.0") {
		t.Fatalf("expected algorithm and version in verify output, got: %s", out.String())
	}

	// Verify with mismatched -version must fail
	out.Reset()
	if err := run([]string{"verify", "-in", checksumsPath, "-sig", sigPath, "-keyring", krPath, "-version", "v0.6.0"}, &out, &errBuf); err == nil {
		t.Fatal("expected verify with mismatched -version to fail")
	}

	// check-keyring succeeds when key matches
	out.Reset()
	if err := run([]string{"check-keyring", "-keyring", krPath, "-key-file", keyPath}, &out, &errBuf); err != nil {
		t.Fatalf("check-keyring failed: %v", err)
	}
	if !strings.Contains(out.String(), "SIGNING_MODE=sign") {
		t.Fatalf("unexpected check-keyring output: %s", out.String())
	}

	// check-keyring must fail if keyring is non-empty and secret is missing
	t.Setenv("TYPEDOCK_SIGNING_KEY", "")
	if err := run([]string{"check-keyring", "-keyring", krPath}, &out, &errBuf); err == nil {
		t.Fatal("expected check-keyring to fail when keyring has active keys and secret is unset")
	}

	// check-keyring must fail if secret key is NOT in keyring
	otherPriv, _, err := update.GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("generate other key: %v", err)
	}
	otherKeyPath := filepath.Join(tmp, "other.key")
	if err := os.WriteFile(otherKeyPath, []byte(otherPriv.FormatSecretKey()), 0o600); err != nil {
		t.Fatalf("write other key: %v", err)
	}
	if err := run([]string{"check-keyring", "-keyring", krPath, "-key-file", otherKeyPath}, &out, &errBuf); err == nil {
		t.Fatal("expected check-keyring to fail when secret key is not in keyring")
	}
}
