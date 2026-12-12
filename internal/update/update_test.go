package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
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
	upd.AllowInsecureHTTP = true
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
	if applied.Verification != "minisign+sha256" {
		t.Fatalf("expected minisign+sha256 verification, got %q", applied.Verification)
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

func TestUpdaterGitHubReleaseTarGzWithoutMinisignAndFullRollback(t *testing.T) {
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
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName:     "v0.3.0",
				PublishedAt: "2026-12-03T00:00:00Z",
				Body:        "LiteSpeed CGI fix & excerpt improvements",
				HTMLURL:     "https://github.com/typedock/typedock/releases/tag/v0.3.0",
				Assets: []githubAsset{
					{Name: "checksums.txt", BrowserDownloadURL: srv.URL + "/dl/checksums.txt"},
					{Name: archiveName, BrowserDownloadURL: srv.URL + "/dl/" + archiveName},
				},
			})
		case "/dl/checksums.txt":
			_, _ = w.Write([]byte(checksumsBody))
		case "/dl/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	publicDir := filepath.Join(tmp, "public")
	_ = os.MkdirAll(filepath.Join(publicDir, "admin", "dist"), 0o755)
	_ = os.MkdirAll(filepath.Join(publicDir, "admin", "assets", "css"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmp, "themes", "default", "templates"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmp, "storage"), 0o755)

	oldJSPath := filepath.Join(publicDir, "admin", "dist", "editor.bundle.js")
	oldCSSPath := filepath.Join(publicDir, "admin", "assets", "css", "admin.css")
	_ = os.WriteFile(oldJSPath, []byte("console.log('v0.2.2');"), 0o644)
	_ = os.WriteFile(oldCSSPath, []byte("body{color:#000}"), 0o644)

	userTheme := filepath.Join(tmp, "themes", "default", "templates", "home.html")
	_ = os.WriteFile(userTheme, []byte("USER-CUSTOM-THEME"), 0o644)
	userCfg := filepath.Join(tmp, "config.json")
	_ = os.WriteFile(userCfg, []byte(`{"app_env":"production"}`), 0o644)
	dbPath := filepath.Join(tmp, "storage", "cms.db")
	_ = os.WriteFile(dbPath, []byte("SQLITE-DB"), 0o644)

	binPath := filepath.Join(tmp, "app.cgi")
	oldBinary := []byte("ELF-FAKE-TYPEDOCK-v0.2.2")
	_ = os.WriteFile(binPath, oldBinary, 0o755)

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
		t.Fatalf("Apply without minisign failed: %v", err)
	}
	if res.Verification != "sha256" {
		t.Fatalf("expected verification=sha256, got %q", res.Verification)
	}
	if res.AssetsUpdated != 3 {
		t.Fatalf("expected 3 admin assets updated, got %d", res.AssetsUpdated)
	}

	gotBin, _ := os.ReadFile(binPath)
	if !bytes.Equal(gotBin, newBinary) {
		t.Fatalf("binary mismatch: got %q", string(gotBin))
	}
	gotJS, _ := os.ReadFile(oldJSPath)
	if string(gotJS) != "console.log('v0.3.0');" {
		t.Fatalf("admin bundle not updated: got %q", string(gotJS))
	}
	gotCSS, _ := os.ReadFile(oldCSSPath)
	if string(gotCSS) != "body{color:#111}" {
		t.Fatalf("admin css not updated: got %q", string(gotCSS))
	}
	newOnlyJS := filepath.Join(publicDir, "admin", "assets", "js", "v030-only.js")
	if _, err := os.Stat(newOnlyJS); err != nil {
		t.Fatalf("expected new v0.3.0 admin asset to exist: %v", err)
	}
	// User theme & config must remain untouched
	if got, _ := os.ReadFile(userTheme); string(got) != "USER-CUSTOM-THEME" {
		t.Fatalf("user theme was overwritten: %q", string(got))
	}
	if got, _ := os.ReadFile(userCfg); string(got) != `{"app_env":"production"}` {
		t.Fatalf("config.json was overwritten: %q", string(got))
	}

	// Rollback via Updater must restore BOTH binary AND admin assets to v0.2.2 (and drop v0.3.0-only files).
	if err := upd.Rollback(binPath); err != nil {
		t.Fatalf("upd.Rollback: %v", err)
	}
	if got, _ := os.ReadFile(binPath); !bytes.Equal(got, oldBinary) {
		t.Fatalf("binary not rolled back: got %q", string(got))
	}
	if got, _ := os.ReadFile(oldJSPath); string(got) != "console.log('v0.2.2');" {
		t.Fatalf("admin bundle not rolled back: got %q", string(got))
	}
	if got, _ := os.ReadFile(oldCSSPath); string(got) != "body{color:#000}" {
		t.Fatalf("admin css not rolled back: got %q", string(got))
	}
	if _, err := os.Stat(newOnlyJS); !os.IsNotExist(err) {
		t.Fatalf("expected v0.3.0-only admin asset to be removed after rollback, err=%v", err)
	}
}

func TestUpdaterAssetFailurePreservesBinaryAndPrev(t *testing.T) {
	newBinary := []byte("ELF-FAKE-TYPEDOCK-v0.3.0")
	archiveBytes := makeTestTarGz(t, map[string][]byte{
		"typedock":                           newBinary,
		"public/admin/dist/editor.bundle.js": []byte("console.log('v0.3.0');"),
	})
	sum := sha256.Sum256(archiveBytes)
	sumHex := hex.EncodeToString(sum[:])
	archiveName := "typedock_0.3.0_linux_amd64.tar.gz"

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.3.0",
				Assets: []githubAsset{
					{
						Name:               archiveName,
						BrowserDownloadURL: srv.URL + "/dl/" + archiveName,
						Digest:             "sha256:" + sumHex,
					},
				},
			})
		case "/dl/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	publicDir := filepath.Join(tmp, "public")
	_ = os.MkdirAll(publicDir, 0o755)
	// Place a regular file at public/admin so preparing/writing admin assets deterministically fails (even as root).
	_ = os.WriteFile(filepath.Join(publicDir, "admin"), []byte("blocker"), 0o644)

	binPath := filepath.Join(tmp, "app.cgi")
	curBinary := []byte("ELF-CURRENT-v0.2.2")
	prevBinary := []byte("ELF-ORIGINAL-PREV-v0.2.1")
	_ = os.WriteFile(binPath, curBinary, 0o755)
	_ = os.WriteFile(binPath+".prev", prevBinary, 0o755)

	cfg := &core.Config{
		RootDir:           tmp,
		DataDir:           filepath.Join(tmp, "storage"),
		PublicDir:         publicDir,
		UpdateManifestURL: srv.URL + "/releases/latest",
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
	if got, _ := os.ReadFile(binPath); !bytes.Equal(got, curBinary) {
		t.Fatalf("live binary was modified despite asset failure: got %q", string(got))
	}
	if got, _ := os.ReadFile(binPath + ".prev"); !bytes.Equal(got, prevBinary) {
		t.Fatalf("existing .prev backup was overwritten despite asset failure: got %q", string(got))
	}
}

func TestUpdaterGitHubReleaseFCGIZipAndChecksumMismatch(t *testing.T) {
	newBinary := []byte("ELF-FCGI-NEW-BINARY")
	zipBytes := makeTestZip(t, map[string][]byte{
		"app.fcgi":             newBinary,
		"admin/assets/js/a.js": []byte("window.ok=true;"),
		"../evil.txt":          []byte("traversal"),
	})
	sum := sha256.Sum256(zipBytes)
	sumHex := hex.EncodeToString(sum[:])

	archiveName := "typedock-fcgi_0.3.0_linux_amd64.zip"
	serveTampered := false

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.3.0",
				Assets: []githubAsset{
					{
						Name:               archiveName,
						BrowserDownloadURL: srv.URL + "/dl/" + archiveName,
						Digest:             "sha256:" + sumHex,
					},
				},
			})
		case "/dl/" + archiveName:
			if serveTampered {
				_, _ = w.Write(append(append([]byte(nil), zipBytes...), 'X'))
				return
			}
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "app.fcgi")
	oldBinary := []byte("ELF-FCGI-OLD-BINARY")
	_ = os.WriteFile(binPath, oldBinary, 0o755)

	cfg := &core.Config{
		RootDir:           tmp,
		DataDir:           filepath.Join(tmp, "storage"),
		PublicDir:         tmp, // flat shared-hosting layout: admin/ directly under webroot
		UpdateManifestURL: srv.URL + "/releases/latest",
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
	if got, _ := os.ReadFile(binPath); !bytes.Equal(got, oldBinary) {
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
	if got, _ := os.ReadFile(binPath); !bytes.Equal(got, newBinary) {
		t.Fatalf("fcgi binary not replaced")
	}
	if got, _ := os.ReadFile(filepath.Join(tmp, "admin", "assets", "js", "a.js")); string(got) != "window.ok=true;" {
		t.Fatalf("flat webroot admin asset not updated: %q", string(got))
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

func TestMinisignKeyRotationAndUpdaterSecurityGuards(t *testing.T) {
	pubA, privA, _ := ed25519.GenerateKey(rand.Reader)
	pubB, privB, _ := ed25519.GenerateKey(rand.Reader)
	keyIDA := [8]byte{1, 1, 1, 1, 1, 1, 1, 1}
	keyIDB := [8]byte{2, 2, 2, 2, 2, 2, 2, 2}
	pubAStr := FormatMinisignPublicKey(pubA, keyIDA)
	pubBStr := FormatMinisignPublicKey(pubB, keyIDB)

	payload := []byte("release-payload-v2")
	sigA := SignMinisign(privA, keyIDA, payload, true, "v2.0.0")
	sigB := SignMinisign(privB, keyIDB, payload, true, "v2.0.0")

	// Keyring with [KeyA, KeyB] accepts signatures from BOTH keys (zero-downtime rotation)
	keyring := []string{pubAStr, pubBStr}
	if _, _, err := VerifyMinisignAny(keyring, sigA, payload); err != nil {
		t.Fatalf("expected KeyA signature to verify in keyring: %v", err)
	}
	if _, _, err := VerifyMinisignAny(keyring, sigB, payload); err != nil {
		t.Fatalf("expected KeyB signature to verify in keyring: %v", err)
	}
	// After retiring KeyA, only KeyB is accepted
	if _, _, err := VerifyMinisignAny([]string{pubBStr}, sigA, payload); err == nil {
		t.Fatal("expected retired KeyA signature to be rejected")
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

	// Unverified release (no minisign AND no sha256) must be refused
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("unsigned-bin"))
	}))
	defer srv.Close()
	updUnv := NewUpdater(&core.Config{})
	updUnv.HTTPClient = srv.Client()
	updUnv.AllowInsecureHTTP = true
	if _, err := updUnv.Apply(context.Background(), &CheckResult{
		CurrentVersion: "0.1.0",
		LatestVersion:  "0.2.0",
		Asset:          Asset{URL: srv.URL + "/bin"},
	}, "", filepath.Join(t.TempDir(), "bin")); err == nil || !strings.Contains(err.Error(), "unverified") {
		t.Fatalf("expected unverified update rejection, got: %v", err)
	}
}
