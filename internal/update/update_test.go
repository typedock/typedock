package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func createTestSQLiteDB(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir db dir: %v", err)
	}
	d, err := db.Open(&core.Config{DBDriver: "sqlite", DBSQLitePath: path})
	if err != nil {
		t.Fatalf("open test sqlite db: %v", err)
	}
	if _, err := d.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create test table: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close test sqlite db: %v", err)
	}
}

func TestHybridSignAndVerifyBothAlgorithmsRequired(t *testing.T) {
	priv, pub, err := GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	pubStr := pub.FormatPublicKey()
	secStr := priv.FormatSecretKey()

	// Round-trip key parsing
	parsedPriv, err := ParseHybridPrivateKey(secStr)
	if err != nil {
		t.Fatalf("ParseHybridPrivateKey: %v", err)
	}
	if parsedPriv.KeyID != priv.KeyID {
		t.Fatalf("secret key ID mismatch: got %q want %q", parsedPriv.KeyID, priv.KeyID)
	}
	if parsedPriv.PublicKey().FormatPublicKey() != pubStr {
		t.Fatal("derived public key from parsed secret key does not match original")
	}

	// Reject tampered key ID on public/secret keys
	badPub := strings.Replace(pubStr, pub.KeyID, "0000000000000000", 1)
	if _, err := ParseHybridPublicKey(badPub); err == nil {
		t.Fatal("expected public key with tampered KeyID to fail parsing")
	}
	badSec := strings.Replace(secStr, priv.KeyID, "0000000000000000", 1)
	if _, err := ParseHybridPrivateKey(badSec); err == nil {
		t.Fatal("expected secret key with tampered KeyID to fail parsing")
	}

	payload := []byte("0123456789abcdef  typedock_0.5.0_linux_amd64.tar.gz\n")
	if _, err := SignHybrid(priv, payload, "", "missing version"); err == nil {
		t.Fatal("expected SignHybrid without release version to fail")
	}

	sigStr, err := SignHybrid(priv, payload, "v0.5.0", "typedock v0.5.0")
	if err != nil {
		t.Fatalf("SignHybrid: %v", err)
	}

	env, err := VerifyHybrid(pubStr, sigStr, payload)
	if err != nil {
		t.Fatalf("VerifyHybrid: %v", err)
	}
	if env.Algorithm != HybridAlgorithm || env.Context != ReleaseSignatureContext || env.ReleaseVersion != "v0.5.0" || env.Comment != "typedock v0.5.0" {
		t.Fatalf("unexpected signature envelope: %+v", env)
	}

	// Tampered payload must fail
	if _, err := VerifyHybrid(pubStr, sigStr, append(append([]byte(nil), payload...), '!')); err == nil {
		t.Fatal("expected tampered payload to fail")
	}

	// Tampering ONLY Ed25519 signature bytes must fail (even though ML-DSA-65 is valid)
	var envCopy HybridSignature
	if err := json.Unmarshal([]byte(sigStr), &envCopy); err != nil {
		t.Fatalf("unmarshal sig: %v", err)
	}
	edRaw, err := base64.StdEncoding.DecodeString(envCopy.Ed25519)
	if err != nil {
		t.Fatalf("decode ed25519 sig: %v", err)
	}
	edRaw[0] ^= 0xFF
	envCopy.Ed25519 = base64.StdEncoding.EncodeToString(edRaw)
	tamperedEdJSON, err := json.Marshal(envCopy)
	if err != nil {
		t.Fatalf("marshal tampered ed25519 sig: %v", err)
	}
	if _, err := VerifyHybrid(pubStr, string(tamperedEdJSON), payload); err == nil {
		t.Fatal("expected Ed25519-only tamper to fail hybrid verification")
	}

	// Tampering ONLY ML-DSA-65 signature bytes must fail (even though Ed25519 is valid)
	if err := json.Unmarshal([]byte(sigStr), &envCopy); err != nil {
		t.Fatalf("unmarshal sig: %v", err)
	}
	mlRaw, err := base64.StdEncoding.DecodeString(envCopy.MLDSA65)
	if err != nil {
		t.Fatalf("decode mldsa65 sig: %v", err)
	}
	mlRaw[0] ^= 0xFF
	envCopy.MLDSA65 = base64.StdEncoding.EncodeToString(mlRaw)
	tamperedMLJSON, err := json.Marshal(envCopy)
	if err != nil {
		t.Fatalf("marshal tampered mldsa65 sig: %v", err)
	}
	if _, err := VerifyHybrid(pubStr, string(tamperedMLJSON), payload); err == nil {
		t.Fatal("expected ML-DSA-65-only tamper to fail hybrid verification")
	}

	// Tampered context must fail
	if err := json.Unmarshal([]byte(sigStr), &envCopy); err != nil {
		t.Fatalf("unmarshal sig: %v", err)
	}
	envCopy.Context = "other-context"
	tamperedCtxJSON, err := json.Marshal(envCopy)
	if err != nil {
		t.Fatalf("marshal tampered context: %v", err)
	}
	if _, err := VerifyHybrid(pubStr, string(tamperedCtxJSON), payload); err == nil {
		t.Fatal("expected context mismatch to fail verification")
	}

	// Tampered Comment must fail (metadata is cryptographically authenticated)
	if err := json.Unmarshal([]byte(sigStr), &envCopy); err != nil {
		t.Fatalf("unmarshal sig: %v", err)
	}
	envCopy.Comment = "forged comment"
	tamperedCommentJSON, err := json.Marshal(envCopy)
	if err != nil {
		t.Fatalf("marshal tampered comment: %v", err)
	}
	if _, err := VerifyHybrid(pubStr, string(tamperedCommentJSON), payload); err == nil {
		t.Fatal("expected tampered comment to fail verification")
	}

	// Tampered SignedAt must fail (metadata is cryptographically authenticated)
	if err := json.Unmarshal([]byte(sigStr), &envCopy); err != nil {
		t.Fatalf("unmarshal sig: %v", err)
	}
	envCopy.SignedAt = "2099-01-01T00:00:00Z"
	tamperedTimeJSON, err := json.Marshal(envCopy)
	if err != nil {
		t.Fatalf("marshal tampered signed_at: %v", err)
	}
	if _, err := VerifyHybrid(pubStr, string(tamperedTimeJSON), payload); err == nil {
		t.Fatal("expected tampered signed_at to fail verification")
	}

	// Tampered ReleaseVersion must fail (version binding is cryptographically authenticated)
	if err := json.Unmarshal([]byte(sigStr), &envCopy); err != nil {
		t.Fatalf("unmarshal sig: %v", err)
	}
	envCopy.ReleaseVersion = "v0.9.9"
	tamperedVersionJSON, err := json.Marshal(envCopy)
	if err != nil {
		t.Fatalf("marshal tampered release_version: %v", err)
	}
	if _, err := VerifyHybrid(pubStr, string(tamperedVersionJSON), payload); err == nil {
		t.Fatal("expected tampered release_version to fail verification")
	}

	// Wrong public key must fail
	_, otherPub, err := GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair other: %v", err)
	}
	if _, err := VerifyHybrid(otherPub.FormatPublicKey(), sigStr, payload); err == nil {
		t.Fatal("expected verification with wrong public key to fail")
	}

	// Embedded release_keyring.json must always parse cleanly
	if _, err := EmbeddedPublicKeys(); err != nil {
		t.Fatalf("EmbeddedPublicKeys: %v", err)
	}
}

func TestUpdaterCheckApplyAndRollback(t *testing.T) {
	priv, pub, err := GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	pubStr := pub.FormatPublicKey()

	newBinary := []byte("ELF-FAKE-TYPEDOCK-NEW-BINARY-v0.5.0")
	sum := sha256.Sum256(newBinary)
	sumHex := hex.EncodeToString(sum[:])
	sigStr, err := SignHybrid(priv, newBinary, "0.5.0", "version:0.5.0")
	if err != nil {
		t.Fatalf("SignHybrid: %v", err)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			m := Manifest{
				Version:     "0.5.0",
				PublishedAt: "2026-12-13T00:00:00Z",
				Notes:       "Hybrid PQC release",
				Assets: map[string]Asset{
					"linux/amd64": {
						URL:    srv.URL + "/typedock-linux-amd64",
						SigURL: srv.URL + "/typedock-linux-amd64.sig",
						SHA256: sumHex,
					},
				},
			}
			if err := json.NewEncoder(w).Encode(m); err != nil {
				t.Errorf("encode manifest: %v", err)
			}
		case "/typedock-linux-amd64":
			if _, err := w.Write(newBinary); err != nil {
				t.Errorf("write binary: %v", err)
			}
		case "/typedock-linux-amd64.sig":
			if _, err := w.Write([]byte(sigStr)); err != nil {
				t.Errorf("write sig: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "storage", "cms.db")
	createTestSQLiteDB(t, dbPath)

	binPath := filepath.Join(tmp, "app.fcgi")
	oldBinary := []byte("ELF-FAKE-TYPEDOCK-OLD-BINARY-v0.4.0")
	if err := os.WriteFile(binPath, oldBinary, 0o755); err != nil {
		t.Fatalf("write old binary: %v", err)
	}

	cfg := &core.Config{
		DataDir:           filepath.Join(tmp, "storage"),
		DBDriver:          "sqlite",
		DBSQLitePath:      dbPath,
		UpdateManifestURL: srv.URL + "/manifest.json",
		UpdatePublicKey:   pubStr,
	}

	upd := NewUpdater(cfg)
	upd.HTTPClient = srv.Client()
	upd.AllowInsecureHTTP = true
	upd.Platform = "linux/amd64"

	check, err := upd.CheckLatest(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}
	if !check.UpdateAvailable || check.LatestVersion != "0.5.0" {
		t.Fatalf("unexpected check result: %+v", check)
	}

	applied, err := upd.Apply(context.Background(), check, "", binPath)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if applied.Verification != HybridAlgorithm+"+sha256" {
		t.Fatalf("expected %s+sha256 verification, got %q", HybridAlgorithm, applied.Verification)
	}
	if applied.KeyID != pub.KeyID {
		t.Fatalf("expected key_id=%q, got %q", pub.KeyID, applied.KeyID)
	}
	if applied.DBBackupPath == "" {
		t.Fatalf("expected DB backup to be created")
	}
	if _, err := os.Stat(applied.DBBackupPath); err != nil {
		t.Fatalf("DB backup file missing: %v", err)
	}

	gotBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read new binary: %v", err)
	}
	if !bytes.Equal(gotBin, newBinary) {
		t.Fatalf("binary was not replaced")
	}
	gotPrev, err := os.ReadFile(applied.PreviousBinary)
	if err != nil {
		t.Fatalf("read prev binary: %v", err)
	}
	if !bytes.Equal(gotPrev, oldBinary) {
		t.Fatalf("previous binary backup mismatch")
	}

	// Rollback restores original binary
	if err := Rollback(binPath); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	restoredBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read restored binary: %v", err)
	}
	if !bytes.Equal(restoredBin, oldBinary) {
		t.Fatalf("rollback did not restore original binary")
	}
}

func TestUpdaterGitHubReleaseSignedChecksumsVerifiesBeforeDownload(t *testing.T) {
	priv, pub, err := GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	pubStr := pub.FormatPublicKey()

	newBinary := []byte("ELF-FAKE-TYPEDOCK-v0.5.0")
	archiveBytes := makeTestTarGz(t, map[string][]byte{
		"typedock":                           newBinary,
		"public/admin/dist/editor.bundle.js": []byte("console.log('v0.5.0');"),
	})
	sum := sha256.Sum256(archiveBytes)
	sumHex := hex.EncodeToString(sum[:])

	archiveName := "typedock_0.5.0_linux_amd64.tar.gz"
	checksumsBody := sumHex + "  " + archiveName + "\n"
	checksumsSig, err := SignHybrid(priv, []byte(checksumsBody), "v0.5.0", "typedock v0.5.0")
	if err != nil {
		t.Fatalf("SignHybrid: %v", err)
	}
	replayedOldSig, err := SignHybrid(priv, []byte(checksumsBody), "v0.4.0", "typedock v0.4.0")
	if err != nil {
		t.Fatalf("SignHybrid replay: %v", err)
	}

	var serveBadSig atomic.Bool
	var serveReplayedSig atomic.Bool
	var omitSig atomic.Bool
	var archiveDownloads atomic.Int32

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/typedock/typedock/releases/latest":
			assets := []githubAsset{
				{Name: "checksums.txt", BrowserDownloadURL: srv.URL + "/dl/checksums.txt"},
				{Name: archiveName, BrowserDownloadURL: srv.URL + "/dl/" + archiveName, Digest: "sha256:" + sumHex},
			}
			if !omitSig.Load() {
				assets = append(assets, githubAsset{Name: "checksums.txt.sig", BrowserDownloadURL: srv.URL + "/dl/checksums.txt.sig"})
			}
			if err := json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.5.0",
				Assets:  assets,
			}); err != nil {
				t.Errorf("encode release: %v", err)
			}
		case "/dl/checksums.txt":
			if _, err := w.Write([]byte(checksumsBody)); err != nil {
				t.Errorf("write checksums: %v", err)
			}
		case "/dl/checksums.txt.sig":
			sigToServe := checksumsSig
			if serveBadSig.Load() {
				sigToServe = strings.Replace(sigToServe, "typedock-release-v1", "tampered-context", 1)
			} else if serveReplayedSig.Load() {
				sigToServe = replayedOldSig
			}
			if _, err := w.Write([]byte(sigToServe)); err != nil {
				t.Errorf("write sig: %v", err)
			}
		case "/dl/" + archiveName:
			archiveDownloads.Add(1)
			if _, err := w.Write(archiveBytes); err != nil {
				t.Errorf("write archive: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "typedock")
	if err := os.WriteFile(binPath, []byte("OLD-BIN"), 0o755); err != nil {
		t.Fatalf("write old binary: %v", err)
	}

	cfg := &core.Config{
		RootDir:           tmp,
		DataDir:           filepath.Join(tmp, "storage"),
		PublicDir:         filepath.Join(tmp, "public"),
		UpdateManifestURL: srv.URL + "/repos/typedock/typedock/releases/latest",
		UpdatePublicKeys:  []string{pubStr},
	}
	upd := NewUpdater(cfg)
	upd.HTTPClient = srv.Client()
	upd.AllowInsecureHTTP = true
	upd.Platform = "linux/amd64"

	// 1. Missing checksums.txt.sig must fail BEFORE downloading archive even when GitHub digest is present
	omitSig.Store(true)
	checkNoSig, err := upd.CheckLatest(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckLatest (no sig): %v", err)
	}
	if _, err := upd.Apply(context.Background(), checkNoSig, "", binPath); err == nil {
		t.Fatal("expected unsigned release to fail when trusted keys are configured")
	}
	if archiveDownloads.Load() != 0 {
		t.Fatalf("archive should NOT be downloaded when signature is missing (got %d downloads)", archiveDownloads.Load())
	}

	// 2. Invalid checksums.txt.sig must fail BEFORE downloading archive
	omitSig.Store(false)
	serveBadSig.Store(true)
	check, err := upd.CheckLatest(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}
	if _, err := upd.Apply(context.Background(), check, "", binPath); err == nil {
		t.Fatal("expected invalid checksums.txt.sig to fail")
	}
	if archiveDownloads.Load() != 0 {
		t.Fatalf("archive should NOT be downloaded when checksums.txt.sig is invalid (got %d downloads)", archiveDownloads.Load())
	}

	// 3. Replaying a validly signed older release (v0.4.0) under a manifest claiming v0.5.0 must fail BEFORE download
	serveBadSig.Store(false)
	serveReplayedSig.Store(true)
	if _, err := upd.Apply(context.Background(), check, "", binPath); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected version mismatch rejection on replayed signature, got: %v", err)
	}
	if archiveDownloads.Load() != 0 {
		t.Fatalf("archive should NOT be downloaded when signed release_version mismatches manifest (got %d downloads)", archiveDownloads.Load())
	}

	// 4. Valid checksums.txt.sig verifies Ed25519+ML-DSA-65, version binding, and SHA-256 and applies update
	serveReplayedSig.Store(false)
	res, err := upd.Apply(context.Background(), check, "", binPath)
	if err != nil {
		t.Fatalf("Apply with signed checksums.txt failed: %v", err)
	}
	if res.Verification != HybridAlgorithm+"+sha256" {
		t.Fatalf("expected verification=%s+sha256, got %q", HybridAlgorithm, res.Verification)
	}
	if res.KeyID != pub.KeyID {
		t.Fatalf("expected key_id=%q, got %q", pub.KeyID, res.KeyID)
	}
	if archiveDownloads.Load() != 1 {
		t.Fatalf("expected exactly 1 archive download, got %d", archiveDownloads.Load())
	}
}

func makeTestTarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func makeTestZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestUpdaterGitHubReleaseTarGzSHA256FallbackAndFullRollback(t *testing.T) {
	newBinary := []byte("ELF-FAKE-TYPEDOCK-v0.3.0")
	archiveBytes := makeTestTarGz(t, map[string][]byte{
		"typedock":                            newBinary,
		"public/admin/dist/editor.bundle.js":  []byte("console.log('v0.3.0');"),
		"public/admin/assets/css/admin.css":   []byte("body{color:#111}"),
		"public/admin/assets/js/v030-only.js": []byte("window.v030=true;"),
		"themes/default/templates/home.html":  []byte("SHOULD-NOT-OVERWRITE"),
		"config.json":                         []byte(`{"app_env":"evil"}`),
		"public/admin/assets/js/.gitkeep":     []byte(""),
	})
	sum := sha256.Sum256(archiveBytes)
	sumHex := hex.EncodeToString(sum[:])

	archiveName := "typedock_0.3.0_linux_amd64.tar.gz"
	checksumsBody := "0000000000000000000000000000000000000000000000000000000000000000  other.tar.gz\n" +
		sumHex + "  " + archiveName + "\n"

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/typedock/typedock/releases/latest":
			if err := json.NewEncoder(w).Encode(githubRelease{
				TagName:     "v0.3.0",
				PublishedAt: "2026-12-03T00:00:00Z",
				Body:        "LiteSpeed CGI fix & excerpt improvements",
				HTMLURL:     "https://github.com/typedock/typedock/releases/tag/v0.3.0",
				Assets: []githubAsset{
					{Name: "checksums.txt", BrowserDownloadURL: srv.URL + "/dl/checksums.txt"},
					{Name: archiveName, BrowserDownloadURL: srv.URL + "/dl/" + archiveName},
				},
			}); err != nil {
				t.Errorf("encode release: %v", err)
			}
		case "/dl/checksums.txt":
			if _, err := w.Write([]byte(checksumsBody)); err != nil {
				t.Errorf("write checksums: %v", err)
			}
		case "/dl/" + archiveName:
			if _, err := w.Write(archiveBytes); err != nil {
				t.Errorf("write archive: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	publicDir := filepath.Join(tmp, "public")
	for _, dir := range []string{
		filepath.Join(publicDir, "admin", "dist"),
		filepath.Join(publicDir, "admin", "assets", "css"),
		filepath.Join(tmp, "themes", "default", "templates"),
		filepath.Join(tmp, "storage"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	oldJSPath := filepath.Join(publicDir, "admin", "dist", "editor.bundle.js")
	oldCSSPath := filepath.Join(publicDir, "admin", "assets", "css", "admin.css")
	if err := os.WriteFile(oldJSPath, []byte("console.log('v0.2.2');"), 0o644); err != nil {
		t.Fatalf("write old js: %v", err)
	}
	if err := os.WriteFile(oldCSSPath, []byte("body{color:#000}"), 0o644); err != nil {
		t.Fatalf("write old css: %v", err)
	}

	userTheme := filepath.Join(tmp, "themes", "default", "templates", "home.html")
	if err := os.WriteFile(userTheme, []byte("USER-CUSTOM-THEME"), 0o644); err != nil {
		t.Fatalf("write user theme: %v", err)
	}
	userCfg := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(userCfg, []byte(`{"app_env":"production"}`), 0o644); err != nil {
		t.Fatalf("write user cfg: %v", err)
	}
	dbPath := filepath.Join(tmp, "storage", "cms.db")
	createTestSQLiteDB(t, dbPath)

	binPath := filepath.Join(tmp, "app.cgi")
	oldBinary := []byte("ELF-FAKE-TYPEDOCK-v0.2.2")
	if err := os.WriteFile(binPath, oldBinary, 0o755); err != nil {
		t.Fatalf("write old bin: %v", err)
	}

	cfg := &core.Config{
		RootDir:           tmp,
		DataDir:           filepath.Join(tmp, "storage"),
		PublicDir:         publicDir,
		DBDriver:          "sqlite",
		DBSQLitePath:      dbPath,
		UpdateManifestURL: srv.URL + "/repos/typedock/typedock/releases/latest",
	}

	upd := NewUpdater(cfg)
	upd.HTTPClient = srv.Client()
	upd.AllowInsecureHTTP = true
	upd.DisableEmbeddedKeyring = true
	upd.Platform = "linux/amd64"

	check, err := upd.CheckLatest(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}
	if !check.UpdateAvailable || check.LatestVersion != "v0.3.0" {
		t.Fatalf("unexpected check result: %+v", check)
	}
	if check.Asset.Filename != archiveName {
		t.Fatalf("expected asset %q, got %q", archiveName, check.Asset.Filename)
	}

	res, err := upd.Apply(context.Background(), check, "", binPath)
	if err != nil {
		t.Fatalf("Apply with sha256 fallback failed: %v", err)
	}
	if res.Verification != "sha256" {
		t.Fatalf("expected verification=sha256, got %q", res.Verification)
	}
	if res.AssetsUpdated != 3 {
		t.Fatalf("expected 3 admin assets updated, got %d", res.AssetsUpdated)
	}

	gotBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read bin: %v", err)
	}
	if !bytes.Equal(gotBin, newBinary) {
		t.Fatalf("binary mismatch: got %q", string(gotBin))
	}
	gotJS, err := os.ReadFile(oldJSPath)
	if err != nil {
		t.Fatalf("read js: %v", err)
	}
	if string(gotJS) != "console.log('v0.3.0');" {
		t.Fatalf("admin bundle not updated: got %q", string(gotJS))
	}
	gotCSS, err := os.ReadFile(oldCSSPath)
	if err != nil {
		t.Fatalf("read css: %v", err)
	}
	if string(gotCSS) != "body{color:#111}" {
		t.Fatalf("admin css not updated: got %q", string(gotCSS))
	}
	newOnlyJS := filepath.Join(publicDir, "admin", "assets", "js", "v030-only.js")
	if _, err := os.Stat(newOnlyJS); err != nil {
		t.Fatalf("expected new v0.3.0 admin asset to exist: %v", err)
	}
	// User theme & config must remain untouched
	if got, err := os.ReadFile(userTheme); err != nil || string(got) != "USER-CUSTOM-THEME" {
		t.Fatalf("user theme was overwritten: %q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(userCfg); err != nil || string(got) != `{"app_env":"production"}` {
		t.Fatalf("config.json was overwritten: %q err=%v", string(got), err)
	}

	// Rollback via Updater must restore BOTH binary AND admin assets to v0.2.2 (and drop v0.3.0-only files).
	if err := upd.Rollback(binPath); err != nil {
		t.Fatalf("upd.Rollback: %v", err)
	}
	if got, err := os.ReadFile(binPath); err != nil || !bytes.Equal(got, oldBinary) {
		t.Fatalf("binary not rolled back: got %q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(oldJSPath); err != nil || string(got) != "console.log('v0.2.2');" {
		t.Fatalf("admin bundle not rolled back: got %q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(oldCSSPath); err != nil || string(got) != "body{color:#000}" {
		t.Fatalf("admin css not rolled back: got %q err=%v", string(got), err)
	}
	if _, err := os.Stat(newOnlyJS); !os.IsNotExist(err) {
		t.Fatalf("expected v0.3.0-only admin asset to be removed after rollback, err=%v", err)
	}
}

func TestUpdaterAssetFailurePreservesBinaryAndPrev(t *testing.T) {
	priv, pub, err := GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	pubStr := pub.FormatPublicKey()

	newBinary := []byte("ELF-FAKE-TYPEDOCK-v0.3.0")
	archiveBytes := makeTestTarGz(t, map[string][]byte{
		"typedock":                           newBinary,
		"public/admin/dist/editor.bundle.js": []byte("console.log('v0.3.0');"),
	})
	sum := sha256.Sum256(archiveBytes)
	sumHex := hex.EncodeToString(sum[:])
	archiveName := "typedock_0.3.0_linux_amd64.tar.gz"
	checksumsBody := sumHex + "  " + archiveName + "\n"
	checksumsSig, err := SignHybrid(priv, []byte(checksumsBody), "v0.3.0", "typedock v0.3.0")
	if err != nil {
		t.Fatalf("SignHybrid: %v", err)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			if err := json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.3.0",
				Assets: []githubAsset{
					{Name: "checksums.txt", BrowserDownloadURL: srv.URL + "/dl/checksums.txt"},
					{Name: "checksums.txt.sig", BrowserDownloadURL: srv.URL + "/dl/checksums.txt.sig"},
					{
						Name:               archiveName,
						BrowserDownloadURL: srv.URL + "/dl/" + archiveName,
						Digest:             "sha256:" + sumHex,
					},
				},
			}); err != nil {
				t.Errorf("encode release: %v", err)
			}
		case "/dl/checksums.txt":
			if _, err := w.Write([]byte(checksumsBody)); err != nil {
				t.Errorf("write checksums: %v", err)
			}
		case "/dl/checksums.txt.sig":
			if _, err := w.Write([]byte(checksumsSig)); err != nil {
				t.Errorf("write sig: %v", err)
			}
		case "/dl/" + archiveName:
			if _, err := w.Write(archiveBytes); err != nil {
				t.Errorf("write archive: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	publicDir := filepath.Join(tmp, "public")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatalf("mkdir public: %v", err)
	}
	// Place a regular file at public/admin so preparing/writing admin assets deterministically fails (even as root).
	if err := os.WriteFile(filepath.Join(publicDir, "admin"), []byte("blocker"), 0o644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	binPath := filepath.Join(tmp, "app.cgi")
	curBinary := []byte("ELF-CURRENT-v0.2.2")
	prevBinary := []byte("ELF-ORIGINAL-PREV-v0.2.1")
	if err := os.WriteFile(binPath, curBinary, 0o755); err != nil {
		t.Fatalf("write cur bin: %v", err)
	}
	if err := os.WriteFile(binPath+".prev", prevBinary, 0o755); err != nil {
		t.Fatalf("write prev bin: %v", err)
	}

	cfg := &core.Config{
		RootDir:           tmp,
		DataDir:           filepath.Join(tmp, "storage"),
		PublicDir:         publicDir,
		UpdateManifestURL: srv.URL + "/releases/latest",
		UpdatePublicKeys:  []string{pubStr},
	}
	upd := NewUpdater(cfg)
	upd.HTTPClient = srv.Client()
	upd.AllowInsecureHTTP = true
	upd.Platform = "linux/amd64"

	check, err := upd.CheckLatest(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}
	if _, err := upd.Apply(context.Background(), check, "", binPath); err == nil {
		t.Fatalf("expected Apply to fail when public/admin cannot be updated")
	}

	// Neither live binary nor existing .prev may be modified on asset update failure.
	if got, err := os.ReadFile(binPath); err != nil || !bytes.Equal(got, curBinary) {
		t.Fatalf("live binary was modified despite asset failure: got %q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(binPath + ".prev"); err != nil || !bytes.Equal(got, prevBinary) {
		t.Fatalf("existing .prev backup was overwritten despite asset failure: got %q err=%v", string(got), err)
	}
}

func TestUpdaterGitHubReleaseFCGIZipAndChecksumMismatch(t *testing.T) {
	priv, pub, err := GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	pubStr := pub.FormatPublicKey()

	newBinary := []byte("ELF-FCGI-NEW-BINARY")
	zipBytes := makeTestZip(t, map[string][]byte{
		"app.fcgi":             newBinary,
		"admin/assets/js/a.js": []byte("window.ok=true;"),
		"../evil.txt":          []byte("traversal"),
	})
	sum := sha256.Sum256(zipBytes)
	sumHex := hex.EncodeToString(sum[:])

	archiveName := "typedock-fcgi_0.3.0_linux_amd64.zip"
	checksumsBody := sumHex + "  " + archiveName + "\n"
	checksumsSig, err := SignHybrid(priv, []byte(checksumsBody), "v0.3.0", "typedock v0.3.0")
	if err != nil {
		t.Fatalf("SignHybrid: %v", err)
	}
	serveTampered := false

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			if err := json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.3.0",
				Assets: []githubAsset{
					{Name: "checksums.txt", BrowserDownloadURL: srv.URL + "/dl/checksums.txt"},
					{Name: "checksums.txt.sig", BrowserDownloadURL: srv.URL + "/dl/checksums.txt.sig"},
					{
						Name:               archiveName,
						BrowserDownloadURL: srv.URL + "/dl/" + archiveName,
						Digest:             "sha256:" + sumHex,
					},
				},
			}); err != nil {
				t.Errorf("encode release: %v", err)
			}
		case "/dl/checksums.txt":
			if _, err := w.Write([]byte(checksumsBody)); err != nil {
				t.Errorf("write checksums: %v", err)
			}
		case "/dl/checksums.txt.sig":
			if _, err := w.Write([]byte(checksumsSig)); err != nil {
				t.Errorf("write sig: %v", err)
			}
		case "/dl/" + archiveName:
			if serveTampered {
				if _, err := w.Write(append(append([]byte(nil), zipBytes...), 'X')); err != nil {
					t.Errorf("write tampered: %v", err)
				}
				return
			}
			if _, err := w.Write(zipBytes); err != nil {
				t.Errorf("write zip: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "app.fcgi")
	oldBinary := []byte("ELF-FCGI-OLD-BINARY")
	if err := os.WriteFile(binPath, oldBinary, 0o755); err != nil {
		t.Fatalf("write old bin: %v", err)
	}

	cfg := &core.Config{
		RootDir:           tmp,
		DataDir:           filepath.Join(tmp, "storage"),
		PublicDir:         tmp, // flat shared-hosting layout: admin/ directly under webroot
		UpdateManifestURL: srv.URL + "/releases/latest",
		UpdatePublicKeys:  []string{pubStr},
	}
	upd := NewUpdater(cfg)
	upd.HTTPClient = srv.Client()
	upd.AllowInsecureHTTP = true
	upd.Platform = "linux/amd64"

	check, err := upd.CheckLatest(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}

	// 1. Tampered archive must be rejected before modifying binary.
	serveTampered = true
	if _, err := upd.Apply(context.Background(), check, "", binPath); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got: %v", err)
	}
	if got, err := os.ReadFile(binPath); err != nil || !bytes.Equal(got, oldBinary) {
		t.Fatalf("live binary was modified despite checksum mismatch")
	}

	// 2. Valid archive succeeds and updates flat webroot admin/assets/js/a.js.
	serveTampered = false
	res, err := upd.Apply(context.Background(), check, "", binPath)
	if err != nil {
		t.Fatalf("Apply zip failed: %v", err)
	}
	if res.AssetsUpdated != 1 {
		t.Fatalf("expected 1 admin asset updated, got %d", res.AssetsUpdated)
	}
	if got, err := os.ReadFile(binPath); err != nil || !bytes.Equal(got, newBinary) {
		t.Fatalf("fcgi binary not replaced")
	}
	if got, err := os.ReadFile(filepath.Join(tmp, "admin", "assets", "js", "a.js")); err != nil || string(got) != "window.ok=true;" {
		t.Fatalf("flat webroot admin asset not updated: %q err=%v", string(got), err)
	}
}

func TestIsNewerVersion(t *testing.T) {
	cases := []struct {
		cur, latest string
		want        bool
	}{
		{"0.1.0-dev", "v0.2.2", true},
		{"0.2.2", "v0.2.2", false},
		{"v0.2.2", "0.2.2", false},
		{"0.2.3", "v0.2.2", false},
		{"0.2.2-dev", "0.2.2", true},
		{"0.2.2", "0.2.2-rc1", false},
		{"0.2.2", "v0.2.3", true},
		{"0.2.2", "v0.10.0", true},
		{"1.0.0", "v0.9.9", false},
		// SemVer 2.0.0 prerelease identifier precedence
		{"0.3.0-rc.9", "0.3.0-rc.10", true},
		{"0.3.0-rc.10", "0.3.0-rc.9", false},
		{"0.3.0-alpha", "0.3.0-alpha.1", true},
		{"0.3.0-alpha.1", "0.3.0-alpha", false},
		{"0.3.0-1", "0.3.0-alpha", true},
		{"0.3.0-alpha", "0.3.0-1", false},
		{"0.3.0-alpha.beta", "0.3.0-beta", true},
		{"0.3.0-rc.1+build.5", "0.3.0-rc.2+build.1", true},
		// SemVer 2.0.0 build metadata MUST be ignored for precedence
		{"0.3.0+build.1", "0.3.0+build.2", false},
		{"0.3.0+build.1", "0.3.0", false},
		{"0.3.0", "0.3.0+build.1", false},
	}
	for _, tc := range cases {
		if got := isNewerVersion(tc.cur, tc.latest); got != tc.want {
			t.Errorf("isNewerVersion(%q, %q) = %v, want %v", tc.cur, tc.latest, got, tc.want)
		}
	}
}

func TestHybridKeyRotationAndUpdaterSecurityGuards(t *testing.T) {
	privA, pubA, err := GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("keygen A: %v", err)
	}
	privB, pubB, err := GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("keygen B: %v", err)
	}
	pubAStr := pubA.FormatPublicKey()
	pubBStr := pubB.FormatPublicKey()

	payload := []byte("release-payload-v2")
	sigA, err := SignHybrid(privA, payload, "v2.0.0", "v2.0.0")
	if err != nil {
		t.Fatalf("sign A: %v", err)
	}
	sigB, err := SignHybrid(privB, payload, "v2.0.0", "v2.0.0")
	if err != nil {
		t.Fatalf("sign B: %v", err)
	}

	// Keyring with [KeyA, KeyB] accepts signatures from BOTH keys (zero-downtime rotation)
	keyring := []string{pubAStr, pubBStr}
	if id, _, err := VerifyHybridAny(keyring, sigA, payload); err != nil || id != pubA.KeyID {
		t.Fatalf("expected KeyA signature to verify in keyring: id=%q err=%v", id, err)
	}
	if id, _, err := VerifyHybridAny(keyring, sigB, payload); err != nil || id != pubB.KeyID {
		t.Fatalf("expected KeyB signature to verify in keyring: id=%q err=%v", id, err)
	}
	// After retiring KeyA, only KeyB is accepted
	if _, _, err := VerifyHybridAny([]string{pubBStr}, sigA, payload); err == nil {
		t.Fatal("expected retired KeyA signature to be rejected")
	}

	// Corrupt embedded keyring JSON must fail closed (never downgrade to empty/SHA-256-only)
	if _, err := resolveTrustedPublicKeys(&core.Config{}, []byte("{corrupt-json"), true); err == nil {
		t.Fatal("expected corrupt embedded release keyring to fail closed")
	}

	// Malformed configured UPDATE_PUBLIC_KEYS must fail closed in both ResolveTrustedPublicKeys and Apply
	badCfg := &core.Config{UpdatePublicKeys: []string{"not-a-valid-hybrid-key"}}
	if _, err := ResolveTrustedPublicKeys(badCfg); err == nil {
		t.Fatal("expected invalid configured UPDATE_PUBLIC_KEYS to fail closed")
	}
	updBadKey := NewUpdater(badCfg)
	if _, err := updBadKey.Apply(context.Background(), &CheckResult{
		CurrentVersion: "0.1.0",
		LatestVersion:  "0.2.0",
		Asset:          Asset{URL: "https://example.com/bin", SHA256: strings.Repeat("a", 64)},
	}, "", filepath.Join(t.TempDir(), "bin")); err == nil || !strings.Contains(err.Error(), "keyring") {
		t.Fatalf("expected Apply to fail closed on invalid UPDATE_PUBLIC_KEYS, got: %v", err)
	}

	// Plain HTTP URL must be rejected when AllowInsecureHTTP is false
	upd := NewUpdater(&core.Config{})
	if _, err := upd.CheckLatest(context.Background(), "http://example.com/manifest.json"); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("expected plain HTTP rejection, got: %v", err)
	}

	// Downgrade must be rejected by Apply
	if _, err := upd.Apply(context.Background(), &CheckResult{
		CurrentVersion: "1.0.0",
		LatestVersion:  "0.9.0",
		Asset:          Asset{URL: "https://example.com/bin"},
	}, "", filepath.Join(t.TempDir(), "bin")); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected downgrade rejection, got: %v", err)
	}

	// Unverified release (no hybrid signature AND no sha256) must be refused
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write([]byte("unsigned-bin")); err != nil {
			t.Errorf("write unsigned bin: %v", err)
		}
	}))
	defer srv.Close()
	updUnv := NewUpdater(&core.Config{})
	updUnv.HTTPClient = srv.Client()
	updUnv.AllowInsecureHTTP = true
	updUnv.DisableEmbeddedKeyring = true
	if _, err := updUnv.Apply(context.Background(), &CheckResult{
		CurrentVersion: "0.1.0",
		LatestVersion:  "0.2.0",
		Asset:          Asset{URL: srv.URL + "/bin"},
	}, "", filepath.Join(t.TempDir(), "bin")); err == nil || !strings.Contains(err.Error(), "unverified") {
		t.Fatalf("expected unverified update rejection, got: %v", err)
	}
}

func TestEvaluateRecommendation48hDelay(t *testing.T) {
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	pub := base.Format(time.RFC3339)
	wantRecAt := base.Add(DefaultRecommendDelay).Format(time.RFC3339)

	cases := []struct {
		name      string
		avail     bool
		published string
		now       time.Time
		wantRec   bool
		wantRecAt string
	}{
		{"not available", false, pub, base.Add(72 * time.Hour), false, ""},
		{"1 hour after publish", true, pub, base.Add(1 * time.Hour), false, wantRecAt},
		{"just under 48h", true, pub, base.Add(48*time.Hour - time.Second), false, wantRecAt},
		{"exactly 48h", true, pub, base.Add(48 * time.Hour), true, wantRecAt},
		{"72 hours after publish", true, pub, base.Add(72 * time.Hour), true, wantRecAt},
		{"future publish timestamp", true, pub, base.Add(-1 * time.Hour), false, wantRecAt},
		{"missing publish timestamp", true, "", base, true, ""},
		{"invalid publish timestamp", true, "not-a-timestamp", base, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotRec, gotRecAt := EvaluateRecommendation(tc.avail, tc.published, tc.now, DefaultRecommendDelay)
			if gotRec != tc.wantRec || gotRecAt != tc.wantRecAt {
				t.Fatalf("EvaluateRecommendation(%v, %q, %v) = (%v, %q), want (%v, %q)",
					tc.avail, tc.published, tc.now, gotRec, gotRecAt, tc.wantRec, tc.wantRecAt)
			}
		})
	}
}

func TestParseManifestAndRefreshRecommendation(t *testing.T) {
	origVer := core.Version
	core.Version = "0.7.1"
	t.Cleanup(func() { core.Version = origVer })

	pubTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	now := pubTime.Add(12 * time.Hour)

	ghPayload := `{
		"tag_name": "v0.7.2",
		"published_at": "` + pubTime.Format(time.RFC3339) + `",
		"body": "Bug fixes",
		"html_url": "https://github.com/typedock/typedock/releases/tag/v0.7.2",
		"assets": [
			{"name": "typedock_0.7.2_linux_amd64.tar.gz", "browser_download_url": "https://github.com/typedock/typedock/releases/download/v0.7.2/typedock_0.7.2_linux_amd64.tar.gz"}
		]
	}`

	upd := NewUpdater(&core.Config{})
	upd.Platform = "linux/amd64"
	upd.Now = func() time.Time { return now }

	res, err := upd.ParseManifest([]byte(ghPayload), DefaultManifestURL)
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if !res.UpdateAvailable {
		t.Fatal("expected UpdateAvailable=true")
	}
	if res.UpdateRecommended {
		t.Fatal("expected UpdateRecommended=false before 48h")
	}
	wantRecAt := pubTime.Add(48 * time.Hour).Format(time.RFC3339)
	if res.RecommendedAt != wantRecAt {
		t.Fatalf("RecommendedAt = %q, want %q", res.RecommendedAt, wantRecAt)
	}

	// Re-evaluate after 48h elapsed: becomes recommended without refetching.
	res.RefreshRecommendation(pubTime.Add(49*time.Hour), DefaultRecommendDelay)
	if !res.UpdateAvailable || !res.UpdateRecommended {
		t.Fatalf("expected UpdateAvailable=true and UpdateRecommended=true after 49h, got avail=%v rec=%v",
			res.UpdateAvailable, res.UpdateRecommended)
	}

	// After upgrading core.Version to 0.7.2, cached entry no longer recommends.
	core.Version = "0.7.2"
	res.RefreshRecommendation(pubTime.Add(49*time.Hour), DefaultRecommendDelay)
	if res.UpdateAvailable || res.UpdateRecommended {
		t.Fatalf("expected no update after upgrading to 0.7.2, got avail=%v rec=%v",
			res.UpdateAvailable, res.UpdateRecommended)
	}
}
