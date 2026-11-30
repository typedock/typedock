package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestMinisignVerifyPrehashedAndLegacy(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	keyID := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	pubStr := FormatMinisignPublicKey(pub, keyID)
	payload := []byte("#!/bin/sh\necho typedock v1.0.0\n")

	for _, prehashed := range []bool{true, false} {
		sigStr := SignMinisign(priv, keyID, payload, prehashed, "timestamp:1700000000\tfile:typedock")
		comment, err := VerifyMinisign(pubStr, sigStr, payload)
		if err != nil {
			t.Fatalf("verify (prehashed=%v) failed: %v", prehashed, err)
		}
		if !strings.Contains(comment, "file:typedock") {
			t.Fatalf("unexpected trusted comment: %q", comment)
		}

		// Tampered payload must fail
		if _, err := VerifyMinisign(pubStr, sigStr, append([]byte(nil), append(payload, '!')...)); err == nil {
			t.Fatalf("expected tampered payload to fail (prehashed=%v)", prehashed)
		}

		// Tampered trusted comment must fail
		tamperedSig := strings.Replace(sigStr, "file:typedock", "file:evil", 1)
		if _, err := VerifyMinisign(pubStr, tamperedSig, payload); err == nil {
			t.Fatalf("expected tampered trusted comment to fail")
		}

		// Wrong key ID must fail
		otherPubStr := FormatMinisignPublicKey(pub, [8]byte{9, 9, 9, 9, 9, 9, 9, 9})
		if _, err := VerifyMinisign(otherPubStr, sigStr, payload); err == nil {
			t.Fatalf("expected key ID mismatch to fail")
		}
	}
}

func TestUpdaterCheckApplyAndRollback(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	keyID := [8]byte{0xAA, 0xBB, 0xCC, 0xDD, 1, 2, 3, 4}
	pubStr := FormatMinisignPublicKey(pub, keyID)

	newBinary := []byte("ELF-FAKE-TYPEDOCK-NEW-BINARY-v0.4.0")
	sum := sha256.Sum256(newBinary)
	sumHex := hex.EncodeToString(sum[:])
	sigStr := SignMinisign(priv, keyID, newBinary, true, "version:0.4.0")

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			m := Manifest{
				Version:     "0.4.0",
				PublishedAt: "2026-11-28T00:00:00Z",
				Notes:       "Phase 3 release",
				Assets: map[string]Asset{
					"linux/amd64": {
						URL:        srv.URL + "/typedock-linux-amd64",
						MinisigURL: srv.URL + "/typedock-linux-amd64.minisig",
						SHA256:     sumHex,
					},
				},
			}
			_ = json.NewEncoder(w).Encode(m)
		case "/typedock-linux-amd64":
			_, _ = w.Write(newBinary)
		case "/typedock-linux-amd64.minisig":
			_, _ = w.Write([]byte(sigStr))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "storage", "cms.db")
	_ = os.MkdirAll(filepath.Dir(dbPath), 0o755)
	_ = os.WriteFile(dbPath, []byte("SQLITE-DUMMY-DB"), 0o644)

	binPath := filepath.Join(tmp, "app.fcgi")
	oldBinary := []byte("ELF-FAKE-TYPEDOCK-OLD-BINARY-v0.1.0")
	_ = os.WriteFile(binPath, oldBinary, 0o755)

	cfg := &core.Config{
		DataDir:           filepath.Join(tmp, "storage"),
		DBDriver:          "sqlite",
		DBSQLitePath:      dbPath,
		UpdateManifestURL: srv.URL + "/manifest.json",
		UpdatePublicKey:   pubStr,
	}

	upd := NewUpdater(cfg)
	upd.HTTPClient = srv.Client()
	upd.Platform = "linux/amd64"

	check, err := upd.CheckLatest(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}
	if !check.UpdateAvailable || check.LatestVersion != "0.4.0" {
		t.Fatalf("unexpected check result: %+v", check)
	}

	applied, err := upd.Apply(context.Background(), check, "", binPath)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if applied.DBBackupPath == "" {
		t.Fatalf("expected DB backup to be created")
	}
	if _, err := os.Stat(applied.DBBackupPath); err != nil {
		t.Fatalf("DB backup file missing: %v", err)
	}

	gotBin, _ := os.ReadFile(binPath)
	if !bytes.Equal(gotBin, newBinary) {
		t.Fatalf("binary was not replaced")
	}
	gotPrev, _ := os.ReadFile(applied.PreviousBinary)
	if !bytes.Equal(gotPrev, oldBinary) {
		t.Fatalf("previous binary backup mismatch")
	}

	// Rollback restores original binary
	if err := Rollback(binPath); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	restoredBin, _ := os.ReadFile(binPath)
	if !bytes.Equal(restoredBin, oldBinary) {
		t.Fatalf("rollback did not restore original binary")
	}
}
