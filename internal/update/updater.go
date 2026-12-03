package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

// DefaultManifestURL points to the official TypeDock GitHub Releases API endpoint.
// When no custom manifest URL is configured, CheckLatest uses this endpoint automatically.
const DefaultManifestURL = "https://api.github.com/repos/typedock/typedock/releases/latest"

const (
	maxManifestBytes  = 2 << 20   // 2 MiB
	maxChecksumBytes  = 1 << 20   // 1 MiB
	maxSignatureBytes = 64 << 10  // 64 KiB
	maxDownloadBytes  = 128 << 20 // 128 MiB
	maxBinaryBytes    = 128 << 20 // 128 MiB
	maxAssetFileBytes = 20 << 20  // 20 MiB
)

// Asset describes a platform-specific release artifact (archive or raw binary) in the update manifest.
type Asset struct {
	URL         string `json:"url"`
	Filename    string `json:"filename,omitempty"`
	MinisigURL  string `json:"minisig_url,omitempty"`
	Minisig     string `json:"minisig,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	ChecksumURL string `json:"checksum_url,omitempty"`
}

// Manifest is the JSON update manifest served by a custom release endpoint.
type Manifest struct {
	Version     string           `json:"version"`
	PublishedAt string           `json:"published_at,omitempty"`
	Notes       string           `json:"notes,omitempty"`
	ReleaseURL  string           `json:"release_url,omitempty"`
	Assets      map[string]Asset `json:"assets,omitempty"`
	// Optional flat single-asset fields for simple deployments
	URL         string `json:"url,omitempty"`
	Filename    string `json:"filename,omitempty"`
	MinisigURL  string `json:"minisig_url,omitempty"`
	Minisig     string `json:"minisig,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	ChecksumURL string `json:"checksum_url,omitempty"`
}

type githubRelease struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	PublishedAt string        `json:"published_at"`
	Body        string        `json:"body"`
	HTMLURL     string        `json:"html_url"`
	Assets      []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest"`
}

// CheckResult reports current vs latest available release metadata.
type CheckResult struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	PublishedAt     string `json:"published_at,omitempty"`
	Notes           string `json:"notes,omitempty"`
	ReleaseURL      string `json:"release_url,omitempty"`
	Source          string `json:"source,omitempty"`
	Platform        string `json:"platform"`
	Asset           Asset  `json:"asset"`
}

// ApplyResult summarizes a completed binary self-update.
type ApplyResult struct {
	Version        string `json:"version"`
	TargetBinary   string `json:"target_binary"`
	PreviousBinary string `json:"previous_binary"`
	DBBackupPath   string `json:"db_backup_path,omitempty"`
	TrustedComment string `json:"trusted_comment,omitempty"`
	Verification   string `json:"verification"`
	SHA256         string `json:"sha256"`
	AssetsUpdated  int    `json:"assets_updated,omitempty"`
}

// Updater handles single-binary self-updates (GitHub Releases or custom manifest)
// with SHA-256 verification, optional minisign verification, automatic backups, and rollback.
type Updater struct {
	Config     *core.Config
	HTTPClient *http.Client
	Platform   string // defaults to runtime.GOOS + "/" + runtime.GOARCH
}

func NewUpdater(cfg *core.Config) *Updater {
	return &Updater{
		Config:     cfg,
		HTTPClient: core.NewSafeHTTPClient(120 * time.Second),
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
	}
}

func (u *Updater) client() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return core.NewSafeHTTPClient(120 * time.Second)
}

func (u *Updater) platformKey() string {
	if u.Platform != "" {
		return u.Platform
	}
	return runtime.GOOS + "/" + runtime.GOARCH
}

// ResolveManifestURL returns the effective update source URL, falling back to DefaultManifestURL.
func (u *Updater) ResolveManifestURL(manifestURL string) string {
	manifestURL = strings.TrimSpace(manifestURL)
	if manifestURL == "" && u.Config != nil {
		manifestURL = strings.TrimSpace(u.Config.UpdateManifestURL)
	}
	if manifestURL == "" {
		return DefaultManifestURL
	}
	return manifestURL
}

// CheckLatest fetches and parses either the GitHub Releases API JSON or a custom manifest.json
// and resolves the matching platform release asset.
func (u *Updater) CheckLatest(ctx context.Context, manifestURL string) (*CheckResult, error) {
	resolvedURL := u.ResolveManifestURL(manifestURL)

	raw, err := u.fetchBytes(ctx, resolvedURL, maxManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("fetch update manifest: %w", err)
	}

	plat := u.platformKey()

	// Detect GitHub Releases API response (contains "tag_name").
	var gh githubRelease
	if err := json.Unmarshal(raw, &gh); err == nil && strings.TrimSpace(gh.TagName) != "" {
		return u.parseGitHubRelease(&gh, plat, resolvedURL)
	}

	// Fall back to custom TypeDock manifest.json format.
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse update manifest: %w", err)
	}
	if strings.TrimSpace(m.Version) == "" {
		return nil, errors.New("update manifest missing version")
	}

	asset, ok := m.Assets[plat]
	if !ok {
		if m.URL != "" {
			asset = Asset{
				URL:         m.URL,
				Filename:    m.Filename,
				MinisigURL:  m.MinisigURL,
				Minisig:     m.Minisig,
				SHA256:      m.SHA256,
				ChecksumURL: m.ChecksumURL,
			}
		} else {
			return nil, fmt.Errorf("no release asset for platform %s", plat)
		}
	}
	if asset.Filename == "" {
		asset.Filename = filenameFromURL(asset.URL)
	}

	return &CheckResult{
		CurrentVersion:  core.Version,
		LatestVersion:   m.Version,
		UpdateAvailable: isNewerVersion(core.Version, m.Version),
		PublishedAt:     m.PublishedAt,
		Notes:           m.Notes,
		ReleaseURL:      m.ReleaseURL,
		Source:          resolvedURL,
		Platform:        plat,
		Asset:           asset,
	}, nil
}

func (u *Updater) parseGitHubRelease(gh *githubRelease, plat, sourceURL string) (*CheckResult, error) {
	parts := strings.SplitN(plat, "/", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid platform %q", plat)
	}
	goos, goarch := parts[0], parts[1]
	ver := strings.TrimPrefix(strings.TrimSpace(gh.TagName), "v")

	assetByName := make(map[string]githubAsset, len(gh.Assets))
	for _, a := range gh.Assets {
		assetByName[a.Name] = a
	}

	// Candidate GoReleaser archive filenames in priority order.
	var candidates []string
	if goos == "windows" {
		candidates = []string{
			fmt.Sprintf("typedock_%s_%s_%s.zip", ver, goos, goarch),
		}
	} else {
		candidates = []string{
			fmt.Sprintf("typedock_%s_%s_%s.tar.gz", ver, goos, goarch),
			fmt.Sprintf("typedock-fcgi_%s_%s_%s.tar.gz", ver, goos, goarch),
			fmt.Sprintf("typedock-fcgi_%s_%s_%s.zip", ver, goos, goarch),
		}
	}

	var matched *githubAsset
	for _, name := range candidates {
		if a, ok := assetByName[name]; ok && a.BrowserDownloadURL != "" {
			copyA := a
			matched = &copyA
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("no release archive for platform %s in release %s", plat, gh.TagName)
	}

	asset := Asset{
		URL:      matched.BrowserDownloadURL,
		Filename: matched.Name,
	}
	// GitHub Releases API v2025+ provides "sha256:<hex>" directly in asset.digest.
	if d := strings.TrimSpace(matched.Digest); strings.HasPrefix(strings.ToLower(d), "sha256:") {
		asset.SHA256 = strings.ToLower(strings.TrimSpace(d[len("sha256:"):]))
	}
	if cs, ok := assetByName["checksums.txt"]; ok && cs.BrowserDownloadURL != "" {
		asset.ChecksumURL = cs.BrowserDownloadURL
	}
	if sig, ok := assetByName[matched.Name+".minisig"]; ok && sig.BrowserDownloadURL != "" {
		asset.MinisigURL = sig.BrowserDownloadURL
	}

	return &CheckResult{
		CurrentVersion:  core.Version,
		LatestVersion:   gh.TagName,
		UpdateAvailable: isNewerVersion(core.Version, gh.TagName),
		PublishedAt:     gh.PublishedAt,
		Notes:           gh.Body,
		ReleaseURL:      gh.HTMLURL,
		Source:          sourceURL,
		Platform:        plat,
		Asset:           asset,
	}, nil
}

// Apply downloads the release artifact (archive or raw binary), verifies its SHA-256 checksum
// (and minisign signature if a public key is configured), backs up the DB and current binary
// to `.prev`, atomically swaps the binary into place, and updates admin static assets if present.
func (u *Updater) Apply(ctx context.Context, check *CheckResult, pubKey, targetBinary string) (*ApplyResult, error) {
	if check == nil {
		return nil, errors.New("check result is required")
	}
	pubKey = strings.TrimSpace(pubKey)
	if pubKey == "" && u.Config != nil {
		pubKey = strings.TrimSpace(u.Config.UpdatePublicKey)
	}
	if check.Asset.URL == "" {
		return nil, errors.New("release asset URL is empty")
	}
	if targetBinary == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable path: %w", err)
		}
		targetBinary = exe
	}

	// 1. Resolve expected SHA-256 (from manifest/digest or checksums.txt).
	wantSHA := strings.ToLower(strings.TrimSpace(check.Asset.SHA256))
	if wantSHA == "" && strings.TrimSpace(check.Asset.ChecksumURL) != "" {
		csBytes, err := u.fetchBytes(ctx, check.Asset.ChecksumURL, maxChecksumBytes)
		if err != nil {
			return nil, fmt.Errorf("download checksums.txt: %w", err)
		}
		fname := check.Asset.Filename
		if fname == "" {
			fname = filenameFromURL(check.Asset.URL)
		}
		parsed, ok := lookupChecksum(string(csBytes), fname)
		if !ok {
			return nil, fmt.Errorf("checksum entry for %q not found in checksums.txt", fname)
		}
		wantSHA = parsed
	}

	// 2. Stream download to a temp file next to targetBinary while computing SHA-256.
	dlPath := targetBinary + ".download"
	_ = os.Remove(dlPath)
	sumHex, dlSize, err := u.downloadToFile(ctx, check.Asset.URL, dlPath, maxDownloadBytes)
	if err != nil {
		_ = os.Remove(dlPath)
		return nil, fmt.Errorf("download release artifact: %w", err)
	}
	defer os.Remove(dlPath)
	if dlSize == 0 {
		return nil, errors.New("downloaded artifact is empty")
	}

	// 3. Verify SHA-256 when declared or resolved from checksums.txt.
	verifiedSHA := false
	if wantSHA != "" {
		if wantSHA != sumHex {
			return nil, fmt.Errorf("sha256 mismatch: got %s, want %s", sumHex, wantSHA)
		}
		verifiedSHA = true
	}

	// 4. Optional strict minisign Ed25519 verification when a public key is configured.
	var trustedComment string
	verifiedMinisig := false
	if pubKey != "" {
		sigText := strings.TrimSpace(check.Asset.Minisig)
		if sigText == "" {
			if check.Asset.MinisigURL == "" {
				return nil, errors.New("release asset missing minisign signature (public key is configured)")
			}
			sigBytes, err := u.fetchBytes(ctx, check.Asset.MinisigURL, maxSignatureBytes)
			if err != nil {
				return nil, fmt.Errorf("download minisign signature: %w", err)
			}
			sigText = string(sigBytes)
		}
		dlBytes, err := os.ReadFile(dlPath)
		if err != nil {
			return nil, fmt.Errorf("read downloaded artifact for minisign verification: %w", err)
		}
		trustedComment, err = VerifyMinisign(pubKey, sigText, dlBytes)
		if err != nil {
			return nil, fmt.Errorf("signature verification failed: %w", err)
		}
		verifiedMinisig = true
	}

	verification := "unverified"
	switch {
	case verifiedMinisig && verifiedSHA:
		verification = "minisign+sha256"
	case verifiedMinisig:
		verification = "minisign"
	case verifiedSHA:
		verification = "sha256"
	}

	// 5. Stage binary (extracting from .tar.gz / .zip if needed) before touching live files.
	stagedPath := targetBinary + ".new"
	_ = os.Remove(stagedPath)
	defer os.Remove(stagedPath)

	var adminAssets map[string][]byte
	kind := detectArtifactKind(check.Asset.Filename, check.Asset.URL, dlPath)
	switch kind {
	case artifactTarGz:
		adminAssets, err = extractTarGz(dlPath, stagedPath)
		if err != nil {
			return nil, fmt.Errorf("extract tar.gz release archive: %w", err)
		}
	case artifactZip:
		adminAssets, err = extractZip(dlPath, stagedPath)
		if err != nil {
			return nil, fmt.Errorf("extract zip release archive: %w", err)
		}
	default:
		if err := os.Chmod(dlPath, 0o755); err != nil {
			return nil, fmt.Errorf("chmod downloaded binary: %w", err)
		}
		if err := os.Rename(dlPath, stagedPath); err != nil {
			if cpErr := copyFile(dlPath, stagedPath, 0o755); cpErr != nil {
				return nil, fmt.Errorf("stage downloaded binary: %w", cpErr)
			}
		}
	}

	// 6. Back up SQLite database before replacing the binary.
	var dbBackupPath string
	if u.Config != nil && u.Config.DBDriver == "sqlite" && u.Config.DBSQLitePath != "" && u.Config.DBSQLitePath != ":memory:" {
		if _, err := os.Stat(u.Config.DBSQLitePath); err == nil {
			_ = os.MkdirAll(u.Config.BackupsDir(), 0o755)
			ts := time.Now().UTC().Format("20060102-150405")
			safeVer := strings.ReplaceAll(check.LatestVersion, "/", "_")
			dbBackupPath = filepath.Join(u.Config.BackupsDir(), fmt.Sprintf("pre-update-%s-%s.db", safeVer, ts))
			if err := copyFile(u.Config.DBSQLitePath, dbBackupPath, 0o644); err != nil {
				return nil, fmt.Errorf("backup database before update: %w", err)
			}
		}
	}

	// 7. Back up current binary to <target>.prev.
	prevPath := targetBinary + ".prev"
	if _, err := os.Stat(targetBinary); err == nil {
		if err := copyFile(targetBinary, prevPath, 0o755); err != nil {
			return nil, fmt.Errorf("backup current binary: %w", err)
		}
	}

	// 8. Atomically swap staged binary into place.
	if err := os.Rename(stagedPath, targetBinary); err != nil {
		_ = Rollback(targetBinary)
		return nil, fmt.Errorf("atomic binary swap failed (rolled back): %w", err)
	}

	// 9. Update admin static assets (admin/dist/* & admin/assets/*) when present in archive.
	assetsUpdated := 0
	if len(adminAssets) > 0 && u.Config != nil && u.Config.PublicDir != "" {
		if info, statErr := os.Stat(u.Config.PublicDir); statErr == nil && info.IsDir() {
			n, syncErr := syncAdminAssets(filepath.Join(u.Config.PublicDir, "admin"), adminAssets)
			if syncErr != nil {
				return nil, fmt.Errorf("binary updated to %s, but failed to sync admin assets: %w", check.LatestVersion, syncErr)
			}
			assetsUpdated = n
		}
	}

	return &ApplyResult{
		Version:        check.LatestVersion,
		TargetBinary:   targetBinary,
		PreviousBinary: prevPath,
		DBBackupPath:   dbBackupPath,
		TrustedComment: trustedComment,
		Verification:   verification,
		SHA256:         sumHex,
		AssetsUpdated:  assetsUpdated,
	}, nil
}

// Rollback restores `<targetBinary>.prev` back over `targetBinary`.
func Rollback(targetBinary string) error {
	if targetBinary == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		targetBinary = exe
	}
	prevPath := targetBinary + ".prev"
	if _, err := os.Stat(prevPath); err != nil {
		return fmt.Errorf("no previous binary backup found at %s", prevPath)
	}
	return os.Rename(prevPath, targetBinary)
}

func (u *Updater) newRequest(ctx context.Context, rawURL string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "TypeDock-Updater/"+core.Version)
	if parsed, err := url.Parse(rawURL); err == nil && strings.EqualFold(parsed.Hostname(), "api.github.com") {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	return req, nil
}

func (u *Updater) fetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	req, err := u.newRequest(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	resp, err := u.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, rawURL)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBytes))
}

func (u *Updater) downloadToFile(ctx context.Context, rawURL, dstPath string, maxBytes int64) (string, int64, error) {
	req, err := u.newRequest(ctx, rawURL)
	if err != nil {
		return "", 0, err
	}
	resp, err := u.client().Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, rawURL)
	}

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, err
	}
	hasher := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(resp.Body, maxBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		return "", 0, copyErr
	}
	if closeErr != nil {
		return "", 0, closeErr
	}
	if n > maxBytes {
		return "", 0, fmt.Errorf("artifact exceeds maximum allowed size (%d bytes)", maxBytes)
	}
	return hex.EncodeToString(hasher.Sum(nil)), n, nil
}

type artifactKind int

const (
	artifactRaw artifactKind = iota
	artifactTarGz
	artifactZip
)

func detectArtifactKind(filename, rawURL, localPath string) artifactKind {
	name := strings.ToLower(strings.TrimSpace(filename))
	if name == "" {
		name = strings.ToLower(filenameFromURL(rawURL))
	}
	if strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz") {
		return artifactTarGz
	}
	if strings.HasSuffix(name, ".zip") {
		return artifactZip
	}
	// Fallback: inspect magic bytes.
	f, err := os.Open(localPath)
	if err != nil {
		return artifactRaw
	}
	defer f.Close()
	var hdr [4]byte
	n, _ := io.ReadFull(f, hdr[:])
	if n >= 2 && hdr[0] == 0x1f && hdr[1] == 0x8b {
		return artifactTarGz
	}
	if n >= 4 && hdr[0] == 'P' && hdr[1] == 'K' && hdr[2] == 0x03 && hdr[3] == 0x04 {
		return artifactZip
	}
	return artifactRaw
}

func cleanArchivePath(name string) (string, bool) {
	p := strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	p = strings.TrimLeft(p, "/")
	p = path.Clean(p)
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return "", false
	}
	return p, true
}

func isReleaseBinaryPath(cleanPath string) bool {
	if strings.Contains(cleanPath, "/") {
		return false
	}
	switch cleanPath {
	case "typedock", "typedock.exe", "app.fcgi", "app.cgi":
		return true
	default:
		return false
	}
}

func extractAdminAssetRelPath(cleanPath string) (string, bool) {
	var rel string
	switch {
	case strings.HasPrefix(cleanPath, "public/admin/"):
		rel = strings.TrimPrefix(cleanPath, "public/admin/")
	case strings.HasPrefix(cleanPath, "admin/"):
		rel = strings.TrimPrefix(cleanPath, "admin/")
	default:
		return "", false
	}
	if !strings.HasPrefix(rel, "dist/") && !strings.HasPrefix(rel, "assets/") {
		return "", false
	}
	if path.Base(rel) == ".gitkeep" {
		return "", false
	}
	return rel, true
}

func extractTarGz(archivePath, binaryDst string) (map[string][]byte, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	foundBin := false
	adminAssets := make(map[string][]byte)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		cleanPath, ok := cleanArchivePath(hdr.Name)
		if !ok {
			continue
		}

		if !foundBin && isReleaseBinaryPath(cleanPath) {
			if err := writeLimitedFile(binaryDst, tr, maxBinaryBytes, 0o755); err != nil {
				return nil, fmt.Errorf("extract binary %s: %w", cleanPath, err)
			}
			foundBin = true
			continue
		}

		if rel, ok := extractAdminAssetRelPath(cleanPath); ok {
			data, err := readLimitedBytes(tr, maxAssetFileBytes)
			if err != nil {
				return nil, fmt.Errorf("extract admin asset %s: %w", cleanPath, err)
			}
			adminAssets[rel] = data
		}
	}

	if !foundBin {
		return nil, errors.New("release binary not found in tar.gz archive")
	}
	return adminAssets, nil
}

func extractZip(archivePath, binaryDst string) (map[string][]byte, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	foundBin := false
	adminAssets := make(map[string][]byte)

	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() || (zf.Mode()&os.ModeSymlink) != 0 {
			continue
		}
		cleanPath, ok := cleanArchivePath(zf.Name)
		if !ok {
			continue
		}

		if !foundBin && isReleaseBinaryPath(cleanPath) {
			rc, err := zf.Open()
			if err != nil {
				return nil, err
			}
			wErr := writeLimitedFile(binaryDst, rc, maxBinaryBytes, 0o755)
			_ = rc.Close()
			if wErr != nil {
				return nil, fmt.Errorf("extract binary %s: %w", cleanPath, wErr)
			}
			foundBin = true
			continue
		}

		if rel, ok := extractAdminAssetRelPath(cleanPath); ok {
			rc, err := zf.Open()
			if err != nil {
				return nil, err
			}
			data, rErr := readLimitedBytes(rc, maxAssetFileBytes)
			_ = rc.Close()
			if rErr != nil {
				return nil, fmt.Errorf("extract admin asset %s: %w", cleanPath, rErr)
			}
			adminAssets[rel] = data
		}
	}

	if !foundBin {
		return nil, errors.New("release binary not found in zip archive")
	}
	return adminAssets, nil
}

func writeLimitedFile(dst string, r io.Reader, maxBytes int64, mode os.FileMode) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(out, io.LimitReader(r, maxBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n == 0 {
		return errors.New("extracted binary is empty")
	}
	if n > maxBytes {
		return fmt.Errorf("extracted file exceeds maximum size (%d bytes)", maxBytes)
	}
	return nil
}

func readLimitedBytes(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("asset exceeds maximum size (%d bytes)", maxBytes)
	}
	return data, nil
}

func syncAdminAssets(adminDir string, assets map[string][]byte) (int, error) {
	updated := 0
	for rel, data := range assets {
		dst := filepath.Join(adminDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return updated, err
		}
		tmp := dst + ".tmp"
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			return updated, err
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			return updated, err
		}
		updated++
	}
	return updated, nil
}

func lookupChecksum(checksumsText, filename string) (string, bool) {
	target := strings.TrimSpace(filename)
	if target == "" {
		return "", false
	}
	for _, line := range strings.Split(checksumsText, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hash := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		if len(hash) != 64 {
			continue
		}
		if _, err := hex.DecodeString(hash); err != nil {
			continue
		}
		if name == target || path.Base(name) == target {
			return hash, true
		}
	}
	return "", false
}

func filenameFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	base := path.Base(u.Path)
	if base == "." || base == "/" {
		return ""
	}
	return base
}

type semver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseSemver(v string) (semver, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(v), "v")
	if s == "" {
		return semver{}, false
	}
	var pre string
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return semver{}, false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil {
		return semver{}, false
	}
	min, err := strconv.Atoi(parts[1])
	if err != nil {
		return semver{}, false
	}
	pat := 0
	if len(parts) == 3 {
		pat, err = strconv.Atoi(parts[2])
		if err != nil {
			return semver{}, false
		}
	}
	return semver{major: maj, minor: min, patch: pat, pre: pre}, true
}

func isNewerVersion(current, latest string) bool {
	curStr := strings.TrimPrefix(strings.TrimSpace(current), "v")
	latStr := strings.TrimPrefix(strings.TrimSpace(latest), "v")
	if curStr == "" || latStr == "" || curStr == latStr {
		return false
	}
	cur, okCur := parseSemver(curStr)
	lat, okLat := parseSemver(latStr)
	if !okCur || !okLat {
		return curStr != latStr
	}
	if lat.major != cur.major {
		return lat.major > cur.major
	}
	if lat.minor != cur.minor {
		return lat.minor > cur.minor
	}
	if lat.patch != cur.patch {
		return lat.patch > cur.patch
	}
	// Same major.minor.patch: stable release (empty pre) is newer than a prerelease/dev build.
	if cur.pre != "" && lat.pre == "" {
		return true
	}
	if cur.pre == "" && lat.pre != "" {
		return false
	}
	return lat.pre > cur.pre
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
