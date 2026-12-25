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
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

// DefaultManifestURL points to the official TypeDock GitHub Releases API endpoint.
// When no custom manifest URL is configured, CheckLatest uses this endpoint automatically.
const DefaultManifestURL = "https://api.github.com/repos/typedock/typedock/releases/latest"

// DefaultRecommendDelay is the wait period after a release is published before
// automatic update checks recommend upgrading to it.
const DefaultRecommendDelay = 48 * time.Hour

const (
	maxManifestBytes     = 2 << 20   // 2 MiB
	maxChecksumBytes     = 1 << 20   // 1 MiB
	maxSignatureBytes    = 64 << 10  // 64 KiB
	maxDownloadBytes     = 128 << 20 // 128 MiB
	maxBinaryBytes       = 128 << 20 // 128 MiB
	maxAssetFileBytes    = 20 << 20  // 20 MiB
	maxArchiveTotalBytes = 256 << 20 // 256 MiB aggregate cap (anti zip-bomb)
	maxArchiveFiles      = 2000      // max archive entries processed
)

var (
	managedAdminSubtrees     = []string{"dist", "assets"}
	validBundledPluginSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// Asset describes a platform-specific release artifact (archive or raw binary) in the update manifest.
type Asset struct {
	URL            string `json:"url"`
	Filename       string `json:"filename,omitempty"`
	ChecksumURL    string `json:"checksum_url,omitempty"`
	ChecksumSigURL string `json:"checksum_sig_url,omitempty"`
	ChecksumSig    string `json:"checksum_sig,omitempty"`
	SigURL         string `json:"sig_url,omitempty"`
	Sig            string `json:"sig,omitempty"`
	SHA256         string `json:"sha256,omitempty"`
}

// Manifest is the JSON update manifest served by a custom release endpoint.
type Manifest struct {
	Version     string           `json:"version"`
	PublishedAt string           `json:"published_at,omitempty"`
	Notes       string           `json:"notes,omitempty"`
	ReleaseURL  string           `json:"release_url,omitempty"`
	Assets      map[string]Asset `json:"assets,omitempty"`
	// Optional flat single-asset fields for simple deployments
	URL            string `json:"url,omitempty"`
	Filename       string `json:"filename,omitempty"`
	ChecksumURL    string `json:"checksum_url,omitempty"`
	ChecksumSigURL string `json:"checksum_sig_url,omitempty"`
	ChecksumSig    string `json:"checksum_sig,omitempty"`
	SigURL         string `json:"sig_url,omitempty"`
	Sig            string `json:"sig,omitempty"`
	SHA256         string `json:"sha256,omitempty"`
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
	CurrentVersion    string `json:"current_version"`
	LatestVersion     string `json:"latest_version"`
	UpdateAvailable   bool   `json:"update_available"`
	UpdateRecommended bool   `json:"update_recommended"`
	RecommendedAt     string `json:"recommended_at,omitempty"`
	PublishedAt       string `json:"published_at,omitempty"`
	Notes             string `json:"notes,omitempty"`
	ReleaseURL        string `json:"release_url,omitempty"`
	Source            string `json:"source,omitempty"`
	Platform          string `json:"platform"`
	Asset             Asset  `json:"asset"`
}

// RefreshRecommendation re-evaluates UpdateAvailable against core.Version and
// UpdateRecommended / RecommendedAt against now and delay.
func (r *CheckResult) RefreshRecommendation(now time.Time, delay time.Duration) {
	if r == nil {
		return
	}
	r.CurrentVersion = core.Version
	r.UpdateAvailable = isNewerVersion(core.Version, r.LatestVersion)
	r.UpdateRecommended, r.RecommendedAt = EvaluateRecommendation(r.UpdateAvailable, r.PublishedAt, now, delay)
}

// EvaluateRecommendation reports whether an available release has aged past delay
// since publishedAt, along with the RFC3339 timestamp when recommendation starts.
func EvaluateRecommendation(updateAvailable bool, publishedAt string, now time.Time, delay time.Duration) (bool, string) {
	if !updateAvailable {
		return false, ""
	}
	if delay <= 0 {
		return true, ""
	}
	raw := strings.TrimSpace(publishedAt)
	if raw == "" {
		return true, ""
	}
	pubTime, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		pubTime, err = core.ParseTime(raw)
		if err != nil {
			return false, ""
		}
	}
	recAt := pubTime.UTC().Add(delay)
	recAtStr := recAt.Format(time.RFC3339)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return !now.UTC().Before(recAt), recAtStr
}

// ApplyResult summarizes a completed binary self-update.
type ApplyResult struct {
	Version        string   `json:"version"`
	TargetBinary   string   `json:"target_binary"`
	PreviousBinary string   `json:"previous_binary"`
	DBBackupPath   string   `json:"db_backup_path,omitempty"`
	KeyID          string   `json:"key_id,omitempty"`
	TrustedComment string   `json:"trusted_comment,omitempty"`
	Verification   string   `json:"verification"`
	SHA256         string   `json:"sha256"`
	AssetsUpdated  int      `json:"assets_updated,omitempty"`
	PluginsUpdated []string `json:"plugins_updated,omitempty"`
}

type adminBackupManifest struct {
	Subtrees map[string]bool `json:"subtrees"`
}

type pluginBackupManifest struct {
	Plugins map[string]bool `json:"plugins"` // slug -> existed before update
}

type extractedArchive struct {
	AdminAssets map[string][]byte
	Plugins     map[string]map[string][]byte // slug -> (relPath -> content)
}

// Updater handles single-binary self-updates (GitHub Releases or custom manifest)
// with SHA-256 verification, hybrid Ed25519+ML-DSA-65 signature verification, automatic backups, and rollback.
type Updater struct {
	Config                 *core.Config
	HTTPClient             *http.Client
	Platform               string           // defaults to runtime.GOOS + "/" + runtime.GOARCH
	Now                    func() time.Time // defaults to time.Now
	RecommendDelay         time.Duration    // defaults to DefaultRecommendDelay (48h)
	AllowInsecureHTTP      bool             // tests only; production enforces HTTPS-only downloads
	AllowDowngrade         bool             // tests only; production refuses same/older versions
	DisableEmbeddedKeyring bool             // tests only; simulates a build without release_keyring.json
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

func (u *Updater) now() time.Time {
	if u != nil && u.Now != nil {
		return u.Now()
	}
	return time.Now().UTC()
}

func (u *Updater) recommendDelay() time.Duration {
	if u != nil && u.RecommendDelay > 0 {
		return u.RecommendDelay
	}
	return DefaultRecommendDelay
}

// ValidateManifestURL validates that rawURL is a valid HTTPS URL (or HTTP when allowInsecureHTTP is true).
func ValidateManifestURL(rawURL string, allowInsecureHTTP bool) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", fmt.Errorf("invalid update URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && !(allowInsecureHTTP && scheme == "http") {
		return "", fmt.Errorf("update URL must use https:// (got %q)", parsed.Scheme)
	}
	return parsed.String(), nil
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

	return u.ParseManifest(raw, resolvedURL)
}

// ParseManifest parses raw GitHub Releases API JSON or custom manifest.json bytes
// into a CheckResult with 48-hour recommendation delay evaluated.
func (u *Updater) ParseManifest(raw []byte, sourceURL string) (*CheckResult, error) {
	plat := u.platformKey()

	// Detect GitHub Releases API response (contains "tag_name").
	var gh githubRelease
	if err := json.Unmarshal(raw, &gh); err == nil && strings.TrimSpace(gh.TagName) != "" {
		res, err := u.parseGitHubRelease(&gh, plat, sourceURL)
		if err != nil {
			return nil, err
		}
		res.RefreshRecommendation(u.now(), u.recommendDelay())
		return res, nil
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
				URL:            m.URL,
				Filename:       m.Filename,
				ChecksumURL:    m.ChecksumURL,
				ChecksumSigURL: m.ChecksumSigURL,
				ChecksumSig:    m.ChecksumSig,
				SigURL:         m.SigURL,
				Sig:            m.Sig,
				SHA256:         m.SHA256,
			}
		} else {
			return nil, fmt.Errorf("no release asset for platform %s", plat)
		}
	}
	if asset.Filename == "" {
		asset.Filename = filenameFromURL(asset.URL)
	}

	res := &CheckResult{
		CurrentVersion:  core.Version,
		LatestVersion:   m.Version,
		UpdateAvailable: isNewerVersion(core.Version, m.Version),
		PublishedAt:     m.PublishedAt,
		Notes:           m.Notes,
		ReleaseURL:      core.SanitizeSafeURL(m.ReleaseURL, false),
		Source:          sourceURL,
		Platform:        plat,
		Asset:           asset,
	}
	res.RefreshRecommendation(u.now(), u.recommendDelay())
	return res, nil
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
	if csSig, ok := assetByName["checksums.txt.sig"]; ok && csSig.BrowserDownloadURL != "" {
		asset.ChecksumSigURL = csSig.BrowserDownloadURL
	}
	if sig, ok := assetByName[matched.Name+".sig"]; ok && sig.BrowserDownloadURL != "" {
		asset.SigURL = sig.BrowserDownloadURL
	}

	return &CheckResult{
		CurrentVersion:  core.Version,
		LatestVersion:   gh.TagName,
		UpdateAvailable: isNewerVersion(core.Version, gh.TagName),
		PublishedAt:     gh.PublishedAt,
		Notes:           gh.Body,
		ReleaseURL:      core.SanitizeSafeURL(gh.HTMLURL, false),
		Source:          sourceURL,
		Platform:        plat,
		Asset:           asset,
	}, nil
}

// Apply downloads the release artifact (archive or raw binary), verifies its hybrid
// Ed25519+ML-DSA-65 signature (when trusted keys are configured) and SHA-256 checksum, stages binary, admin assets, and
// version-newer bundled JS plugins before mutating live files, backs up the DB, current binary
// (`.prev`), current admin assets, and updated bundled plugins, and atomically swaps them into
// place. On any failure, live files and previous `.prev` backups remain intact.
func (u *Updater) Apply(ctx context.Context, check *CheckResult, pubKey, targetBinary string) (*ApplyResult, error) {
	if check == nil {
		return nil, errors.New("check result is required")
	}
	if !u.AllowDowngrade && check.LatestVersion != "" && check.CurrentVersion != "" && !isNewerVersion(check.CurrentVersion, check.LatestVersion) {
		return nil, fmt.Errorf("refusing downgrade or same-version update (%s -> %s)", check.CurrentVersion, check.LatestVersion)
	}
	trustedKeys, err := resolveTrustedPublicKeys(u.Config, embeddedReleaseKeyringJSON, !u.DisableEmbeddedKeyring, pubKey)
	if err != nil {
		return nil, fmt.Errorf("resolve trusted update keyring: %w", err)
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

	// 1. Resolve expected SHA-256 and verify detached checksums.txt.sig BEFORE downloading the archive.
	wantSHA := strings.ToLower(strings.TrimSpace(check.Asset.SHA256))
	hasChecksumSig := strings.TrimSpace(check.Asset.ChecksumSig) != "" || strings.TrimSpace(check.Asset.ChecksumSigURL) != ""
	hasArtifactSig := strings.TrimSpace(check.Asset.Sig) != "" || strings.TrimSpace(check.Asset.SigURL) != ""

	var trustedComment string
	var matchedKeyID string
	verifiedSig := false

	needChecksums := strings.TrimSpace(check.Asset.ChecksumURL) != "" &&
		(wantSHA == "" || (len(trustedKeys) > 0 && hasChecksumSig))
	if needChecksums {
		csBytes, err := u.fetchBytes(ctx, check.Asset.ChecksumURL, maxChecksumBytes)
		if err != nil {
			return nil, fmt.Errorf("download checksums.txt: %w", err)
		}
		if len(trustedKeys) > 0 && hasChecksumSig {
			sigText := strings.TrimSpace(check.Asset.ChecksumSig)
			if sigText == "" {
				sigBytes, err := u.fetchBytes(ctx, check.Asset.ChecksumSigURL, maxSignatureBytes)
				if err != nil {
					return nil, fmt.Errorf("download checksums.txt.sig: %w", err)
				}
				sigText = string(sigBytes)
			}
			keyID, sigEnv, err := VerifyHybridAny(trustedKeys, sigText, csBytes)
			if err != nil {
				return nil, fmt.Errorf("checksums signature verification failed: %w", err)
			}
			if err := verifySignedReleaseVersion(sigEnv, check, u.AllowDowngrade); err != nil {
				return nil, err
			}
			matchedKeyID = keyID
			trustedComment = sigEnv.Comment
			verifiedSig = true
		}
		fname := check.Asset.Filename
		if fname == "" {
			fname = filenameFromURL(check.Asset.URL)
		}
		parsed, ok := lookupChecksum(string(csBytes), fname)
		if !ok {
			return nil, fmt.Errorf("checksum entry for %q not found in checksums.txt", fname)
		}
		if wantSHA != "" && wantSHA != parsed {
			return nil, fmt.Errorf("checksum mismatch between release metadata (%s) and checksums.txt (%s)", wantSHA, parsed)
		}
		wantSHA = parsed
	}

	if len(trustedKeys) > 0 && !verifiedSig && !hasArtifactSig {
		return nil, errors.New("release missing hybrid signature (checksums.txt.sig or artifact .sig); trusted public keys are configured")
	}

	// 2. Stream download to a private random temp file next to targetBinary while computing SHA-256.
	dlTmp, err := os.CreateTemp(filepath.Dir(targetBinary), ".typedock-dl-*")
	if err != nil {
		return nil, fmt.Errorf("create temp download file: %w", err)
	}
	dlPath := dlTmp.Name()
	if err := dlTmp.Close(); err != nil {
		return nil, fmt.Errorf("close temp download file: %w", err)
	}
	defer func() {
		if rmErr := os.Remove(dlPath); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Debug("remove temp download file failed", "path", dlPath, "err", rmErr)
		}
	}()
	sumHex, dlSize, err := u.downloadToFile(ctx, check.Asset.URL, dlPath, maxDownloadBytes)
	if err != nil {
		return nil, fmt.Errorf("download release artifact: %w", err)
	}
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

	// 4. Direct per-artifact hybrid Ed25519+ML-DSA-65 verification when checksums.txt.sig was not used.
	if len(trustedKeys) > 0 && !verifiedSig {
		sigText := strings.TrimSpace(check.Asset.Sig)
		if sigText == "" {
			sigBytes, err := u.fetchBytes(ctx, check.Asset.SigURL, maxSignatureBytes)
			if err != nil {
				return nil, fmt.Errorf("download artifact signature: %w", err)
			}
			sigText = string(sigBytes)
		}
		dlBytes, err := os.ReadFile(dlPath)
		if err != nil {
			return nil, fmt.Errorf("read downloaded artifact for signature verification: %w", err)
		}
		keyID, sigEnv, err := VerifyHybridAny(trustedKeys, sigText, dlBytes)
		if err != nil {
			return nil, fmt.Errorf("signature verification failed: %w", err)
		}
		if err := verifySignedReleaseVersion(sigEnv, check, u.AllowDowngrade); err != nil {
			return nil, err
		}
		matchedKeyID = keyID
		trustedComment = sigEnv.Comment
		verifiedSig = true
	}

	if !verifiedSig && !verifiedSHA && os.Getenv("UPDATE_ALLOW_UNVERIFIED") != "1" {
		return nil, errors.New("refusing unverified update: release provides neither hybrid signature nor SHA-256 checksum")
	}

	verification := "unverified"
	switch {
	case verifiedSig && verifiedSHA:
		verification = HybridAlgorithm + "+sha256"
	case verifiedSig:
		verification = HybridAlgorithm
	case verifiedSHA:
		verification = "sha256"
	}

	// 5. Stage binary (extracting from .tar.gz / .zip if needed) to a random temp file before touching live files.
	stageTmp, err := os.CreateTemp(filepath.Dir(targetBinary), ".typedock-stage-*")
	if err != nil {
		return nil, fmt.Errorf("create temp stage file: %w", err)
	}
	stagedPath := stageTmp.Name()
	if err := stageTmp.Close(); err != nil {
		return nil, fmt.Errorf("close temp stage file: %w", err)
	}
	if err := os.Remove(stagedPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("clear temp stage path: %w", err)
	}
	defer func() {
		if rmErr := os.Remove(stagedPath); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Debug("remove temp stage file failed", "path", stagedPath, "err", rmErr)
		}
	}()

	var extracted extractedArchive
	kind := detectArtifactKind(check.Asset.Filename, check.Asset.URL, dlPath)
	switch kind {
	case artifactTarGz:
		extracted, err = extractTarGz(dlPath, stagedPath)
		if err != nil {
			return nil, fmt.Errorf("extract tar.gz release archive: %w", err)
		}
	case artifactZip:
		extracted, err = extractZip(dlPath, stagedPath)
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
	adminAssets := extracted.AdminAssets

	// 6. Stage admin static assets on the same filesystem BEFORE mutating live binary or `.prev`.
	wantAdminSync := false
	var adminDir, adminStageDir, adminOldDir, adminBackupDir, adminBackupTmp string
	var touchedSubtrees []string
	if len(adminAssets) > 0 && u.Config != nil && u.Config.PublicDir != "" {
		if info, statErr := os.Stat(u.Config.PublicDir); statErr == nil && info.IsDir() {
			wantAdminSync = true
			adminDir = filepath.Join(u.Config.PublicDir, "admin")
			adminBackupDir = u.adminBackupDir(targetBinary)

			if err := os.MkdirAll(adminDir, 0o755); err != nil {
				return nil, fmt.Errorf("prepare admin assets directory: %w", err)
			}
			// Verify adminDir is writable before mutating anything.
			if err := verifyDirWritable(adminDir); err != nil {
				return nil, fmt.Errorf("admin assets directory not writable: %w", err)
			}

			adminStageDir, err = os.MkdirTemp(u.Config.PublicDir, ".admin-stage-*")
			if err != nil {
				return nil, fmt.Errorf("create admin assets staging directory: %w", err)
			}
			defer os.RemoveAll(adminStageDir)

			touchedSubtrees, err = stageAdminAssets(adminStageDir, adminAssets)
			if err != nil {
				return nil, fmt.Errorf("stage admin assets: %w", err)
			}

			adminOldDir, err = os.MkdirTemp(u.Config.PublicDir, ".admin-old-*")
			if err != nil {
				return nil, fmt.Errorf("create admin assets swap directory: %w", err)
			}
			defer os.RemoveAll(adminOldDir)

			// Snapshot existing managed subtrees to a temporary backup directory.
			adminBackupTmp = adminBackupDir + ".tmp"
			_ = os.RemoveAll(adminBackupTmp)
			defer os.RemoveAll(adminBackupTmp)
			if err := snapshotAdminSubtrees(adminDir, adminBackupTmp, touchedSubtrees); err != nil {
				return nil, fmt.Errorf("backup current admin assets: %w", err)
			}
		}
	}

	// 6b. Stage eligible bundled plugins (new or strictly newer version only; user/3rd-party plugins untouched).
	wantPluginSync := false
	var pluginsDir, pluginsStageDir, pluginsOldDir, pluginsBackupDir, pluginsBackupTmp string
	var pluginsToSync []string
	if len(extracted.Plugins) > 0 && u.Config != nil && u.Config.PluginsDir != "" {
		if info, statErr := os.Stat(u.Config.PluginsDir); statErr == nil && info.IsDir() {
			pluginsDir = u.Config.PluginsDir
			pluginsToSync, err = selectBundledPluginsToSync(pluginsDir, extracted.Plugins)
			if err != nil {
				return nil, fmt.Errorf("inspect bundled plugins: %w", err)
			}
			if len(pluginsToSync) > 0 {
				wantPluginSync = true
				pluginsBackupDir = u.pluginsBackupDir(targetBinary)

				if err := verifyDirWritable(pluginsDir); err != nil {
					return nil, fmt.Errorf("plugins directory not writable: %w", err)
				}

				pluginsStageDir, err = os.MkdirTemp(pluginsDir, ".plugins-stage-*")
				if err != nil {
					return nil, fmt.Errorf("create plugins staging directory: %w", err)
				}
				defer os.RemoveAll(pluginsStageDir)

				if err := stagePluginDirs(pluginsStageDir, extracted.Plugins, pluginsToSync); err != nil {
					return nil, fmt.Errorf("stage bundled plugins: %w", err)
				}

				pluginsOldDir, err = os.MkdirTemp(pluginsDir, ".plugins-old-*")
				if err != nil {
					return nil, fmt.Errorf("create plugins swap directory: %w", err)
				}
				defer os.RemoveAll(pluginsOldDir)

				pluginsBackupTmp = pluginsBackupDir + ".tmp"
				_ = os.RemoveAll(pluginsBackupTmp)
				defer os.RemoveAll(pluginsBackupTmp)
				if err := snapshotPluginDirs(pluginsDir, pluginsBackupTmp, pluginsToSync); err != nil {
					return nil, fmt.Errorf("backup current bundled plugins: %w", err)
				}
			}
		}
	}

	// 7. Back up SQLite database before replacing live files (VACUUM INTO captures WAL state).
	var dbBackupPath string
	if u.Config != nil && u.Config.DBDriver == "sqlite" && u.Config.DBSQLitePath != "" && u.Config.DBSQLitePath != ":memory:" {
		if _, err := os.Stat(u.Config.DBSQLitePath); err == nil {
			ts := time.Now().UTC().Format("20060102-150405")
			safeVer := strings.ReplaceAll(check.LatestVersion, "/", "_")
			dbBackupPath = filepath.Join(u.Config.BackupsDir(), fmt.Sprintf("pre-update-%s-%s.db", safeVer, ts))
			if err := db.SnapshotSQLitePath(u.Config.DBSQLitePath, dbBackupPath); err != nil {
				return nil, fmt.Errorf("backup database before update: %w", err)
			}
		}
	}

	// 8. Stage current binary backup to `<target>.prev.tmp` so an existing `.prev` is not clobbered on failure.
	prevPath := targetBinary + ".prev"
	prevTmpPath := prevPath + ".tmp"
	_ = os.Remove(prevTmpPath)
	defer os.Remove(prevTmpPath)
	hasExistingBinary := false
	if _, err := os.Stat(targetBinary); err == nil {
		hasExistingBinary = true
		if err := copyFile(targetBinary, prevTmpPath, 0o755); err != nil {
			return nil, fmt.Errorf("backup current binary: %w", err)
		}
	}

	// 9. Swap staged admin subtrees into place (reversible via adminOldDir if anything fails).
	var swappedSubtrees []string
	if wantAdminSync {
		swappedSubtrees, err = swapAdminSubtrees(adminStageDir, adminDir, adminOldDir, touchedSubtrees)
		if err != nil {
			revertSwappedSubtrees(adminDir, adminOldDir, swappedSubtrees)
			return nil, fmt.Errorf("swap admin assets failed (reverted): %w", err)
		}
	}

	// 9b. Swap staged bundled plugin directories into place; revert both on failure.
	var swappedPlugins []string
	if wantPluginSync {
		swappedPlugins, err = swapAdminSubtrees(pluginsStageDir, pluginsDir, pluginsOldDir, pluginsToSync)
		if err != nil {
			revertSwappedSubtrees(pluginsDir, pluginsOldDir, swappedPlugins)
			if wantAdminSync {
				revertSwappedSubtrees(adminDir, adminOldDir, swappedSubtrees)
			}
			return nil, fmt.Errorf("swap bundled plugins failed (reverted): %w", err)
		}
	}

	// 10. Atomically swap staged binary into place; revert plugins & admin assets if binary swap fails.
	if err := os.Rename(stagedPath, targetBinary); err != nil {
		if wantPluginSync {
			revertSwappedSubtrees(pluginsDir, pluginsOldDir, swappedPlugins)
		}
		if wantAdminSync {
			revertSwappedSubtrees(adminDir, adminOldDir, swappedSubtrees)
		}
		return nil, fmt.Errorf("atomic binary swap failed (reverted): %w", err)
	}

	// 11. Commit `.prev` backups now that binary, admin assets, and bundled plugins are live.
	if hasExistingBinary {
		if err := os.Rename(prevTmpPath, prevPath); err != nil {
			// Live update succeeded; best-effort copy fallback for .prev.
			_ = copyFile(prevTmpPath, prevPath, 0o755)
		}
	}
	if wantAdminSync {
		_ = os.RemoveAll(adminBackupDir)
		if err := os.Rename(adminBackupTmp, adminBackupDir); err != nil {
			_ = copyDir(adminBackupTmp, adminBackupDir)
		}
	} else if u.Config != nil {
		// Remove any stale admin asset backup from an earlier archive-based update.
		_ = os.RemoveAll(u.adminBackupDir(targetBinary))
	}
	if wantPluginSync {
		_ = os.RemoveAll(pluginsBackupDir)
		if err := os.Rename(pluginsBackupTmp, pluginsBackupDir); err != nil {
			_ = copyDir(pluginsBackupTmp, pluginsBackupDir)
		}
	} else if u.Config != nil {
		_ = os.RemoveAll(u.pluginsBackupDir(targetBinary))
	}

	assetsUpdated := 0
	if wantAdminSync {
		assetsUpdated = len(adminAssets)
	}

	return &ApplyResult{
		Version:        check.LatestVersion,
		TargetBinary:   targetBinary,
		PreviousBinary: prevPath,
		DBBackupPath:   dbBackupPath,
		KeyID:          matchedKeyID,
		TrustedComment: trustedComment,
		Verification:   verification,
		SHA256:         sumHex,
		AssetsUpdated:  assetsUpdated,
		PluginsUpdated: pluginsToSync,
	}, nil
}

// verifySignedReleaseVersion ensures the cryptographically authenticated release_version
// in sigEnv matches the advertised target release and is not a replay/downgrade.
func verifySignedReleaseVersion(sigEnv *HybridSignature, check *CheckResult, allowDowngrade bool) error {
	if sigEnv == nil {
		return errors.New("missing hybrid signature envelope")
	}
	signedVer := strings.TrimSpace(sigEnv.ReleaseVersion)
	if signedVer == "" {
		return errors.New("hybrid signature missing authenticated release_version")
	}
	if check != nil {
		wantVer := strings.TrimSpace(check.LatestVersion)
		if wantVer != "" && NormalizeReleaseVersion(signedVer) != NormalizeReleaseVersion(wantVer) {
			return fmt.Errorf("signed release_version %q does not match manifest version %q", signedVer, wantVer)
		}
		if !allowDowngrade && strings.TrimSpace(check.CurrentVersion) != "" && !isNewerVersion(check.CurrentVersion, signedVer) {
			return fmt.Errorf("refusing downgrade or same-version signed release (%s -> %s)", check.CurrentVersion, signedVer)
		}
	}
	return nil
}

// Rollback restores `<targetBinary>.prev` back over `targetBinary` and, when matching
// backups exist, restores previous admin JS/CSS assets and bundled plugins.
func (u *Updater) Rollback(targetBinary string) error {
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

	var adminBackupDir, adminDir string
	restoreAdmin := false
	if u != nil && u.Config != nil && u.Config.PublicDir != "" {
		adminBackupDir = u.adminBackupDir(targetBinary)
		if _, err := os.Stat(filepath.Join(adminBackupDir, "manifest.json")); err == nil {
			adminDir = filepath.Join(u.Config.PublicDir, "admin")
			restoreAdmin = true
		}
	}

	var pluginsBackupDir, pluginsDir string
	restorePlugins := false
	if u != nil && u.Config != nil && u.Config.PluginsDir != "" {
		pluginsBackupDir = u.pluginsBackupDir(targetBinary)
		if _, err := os.Stat(filepath.Join(pluginsBackupDir, "manifest.json")); err == nil {
			pluginsDir = u.Config.PluginsDir
			restorePlugins = true
		}
	}

	// Restore admin assets first so if it fails, the binary and `.prev` remain untouched.
	var rollbackOldDir string
	var restoredSubtrees []string
	if restoreAdmin {
		var err error
		rollbackOldDir, restoredSubtrees, err = restoreAdminBackup(adminBackupDir, adminDir, u.Config.PublicDir)
		if err != nil {
			return fmt.Errorf("restore previous admin assets: %w", err)
		}
		defer os.RemoveAll(rollbackOldDir)
	}

	var pluginsRollbackOldDir string
	var restoredPlugins []string
	if restorePlugins {
		var err error
		pluginsRollbackOldDir, restoredPlugins, err = restorePluginsBackup(pluginsBackupDir, pluginsDir)
		if err != nil {
			if restoreAdmin {
				revertSwappedSubtrees(adminDir, rollbackOldDir, restoredSubtrees)
			}
			return fmt.Errorf("restore previous bundled plugins: %w", err)
		}
		defer os.RemoveAll(pluginsRollbackOldDir)
	}

	if err := os.Rename(prevPath, targetBinary); err != nil {
		if restorePlugins {
			revertSwappedSubtrees(pluginsDir, pluginsRollbackOldDir, restoredPlugins)
		}
		if restoreAdmin {
			revertSwappedSubtrees(adminDir, rollbackOldDir, restoredSubtrees)
		}
		return err
	}

	if restoreAdmin {
		_ = os.RemoveAll(adminBackupDir)
	}
	if restorePlugins {
		_ = os.RemoveAll(pluginsBackupDir)
	}
	return nil
}

// Rollback restores `<targetBinary>.prev` back over `targetBinary` (binary-only convenience wrapper).
func Rollback(targetBinary string) error {
	return (&Updater{}).Rollback(targetBinary)
}

func (u *Updater) adminBackupDir(targetBinary string) string {
	if u != nil && u.Config != nil && u.Config.DataDir != "" {
		return filepath.Join(u.Config.BackupsDir(), "admin-prev")
	}
	return filepath.Join(filepath.Dir(targetBinary), ".typedock-admin.prev")
}

func (u *Updater) pluginsBackupDir(targetBinary string) string {
	if u != nil && u.Config != nil && u.Config.DataDir != "" {
		return filepath.Join(u.Config.BackupsDir(), "plugins-prev")
	}
	return filepath.Join(filepath.Dir(targetBinary), ".typedock-plugins.prev")
}

func (u *Updater) newRequest(ctx context.Context, rawURL string) (*http.Request, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid update URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && !(u.AllowInsecureHTTP && scheme == "http") {
		return nil, fmt.Errorf("update URL must use https:// (got %q)", parsed.Scheme)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "TypeDock-Updater/"+core.Version)
	if strings.EqualFold(parsed.Hostname(), "api.github.com") {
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

func extractBundledPluginRelPath(cleanPath string) (slug, rel string, ok bool) {
	if !strings.HasPrefix(cleanPath, "plugins/") {
		return "", "", false
	}
	rest := strings.TrimPrefix(cleanPath, "plugins/")
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash == len(rest)-1 {
		return "", "", false
	}
	slug = rest[:slash]
	rel = rest[slash+1:]
	if !validBundledPluginSlugRe.MatchString(slug) {
		return "", "", false
	}
	if rel == "" || path.Base(rel) == ".gitkeep" {
		return "", "", false
	}
	return slug, rel, true
}

func extractTarGz(archivePath, binaryDst string) (extractedArchive, error) {
	out := extractedArchive{
		AdminAssets: make(map[string][]byte),
		Plugins:     make(map[string]map[string][]byte),
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return out, err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return out, err
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	foundBin := false
	var totalExtracted int64
	fileCount := 0

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		fileCount++
		if fileCount > maxArchiveFiles {
			return out, fmt.Errorf("archive exceeds maximum allowed file count (%d)", maxArchiveFiles)
		}
		cleanPath, ok := cleanArchivePath(hdr.Name)
		if !ok {
			continue
		}

		if !foundBin && isReleaseBinaryPath(cleanPath) {
			if err := writeLimitedFile(binaryDst, tr, maxBinaryBytes, 0o755); err != nil {
				return out, fmt.Errorf("extract binary %s: %w", cleanPath, err)
			}
			foundBin = true
			continue
		}

		if rel, ok := extractAdminAssetRelPath(cleanPath); ok {
			data, err := readLimitedBytes(tr, maxAssetFileBytes)
			if err != nil {
				return out, fmt.Errorf("extract admin asset %s: %w", cleanPath, err)
			}
			totalExtracted += int64(len(data))
			if totalExtracted > maxArchiveTotalBytes {
				return out, fmt.Errorf("archive exceeds maximum total extracted size (%d bytes)", maxArchiveTotalBytes)
			}
			out.AdminAssets[rel] = data
			continue
		}

		if slug, rel, ok := extractBundledPluginRelPath(cleanPath); ok {
			data, err := readLimitedBytes(tr, maxAssetFileBytes)
			if err != nil {
				return out, fmt.Errorf("extract bundled plugin %s: %w", cleanPath, err)
			}
			totalExtracted += int64(len(data))
			if totalExtracted > maxArchiveTotalBytes {
				return out, fmt.Errorf("archive exceeds maximum total extracted size (%d bytes)", maxArchiveTotalBytes)
			}
			if out.Plugins[slug] == nil {
				out.Plugins[slug] = make(map[string][]byte)
			}
			out.Plugins[slug][rel] = data
		}
	}

	if !foundBin {
		return out, errors.New("release binary not found in tar.gz archive")
	}
	return out, nil
}

func extractZip(archivePath, binaryDst string) (extractedArchive, error) {
	out := extractedArchive{
		AdminAssets: make(map[string][]byte),
		Plugins:     make(map[string]map[string][]byte),
	}
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return out, err
	}
	defer zr.Close()

	if len(zr.File) > maxArchiveFiles {
		return out, fmt.Errorf("zip archive exceeds maximum allowed file count (%d)", maxArchiveFiles)
	}
	foundBin := false
	var totalExtracted int64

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
				return out, err
			}
			wErr := writeLimitedFile(binaryDst, rc, maxBinaryBytes, 0o755)
			_ = rc.Close()
			if wErr != nil {
				return out, fmt.Errorf("extract binary %s: %w", cleanPath, wErr)
			}
			foundBin = true
			continue
		}

		if rel, ok := extractAdminAssetRelPath(cleanPath); ok {
			rc, err := zf.Open()
			if err != nil {
				return out, err
			}
			data, rErr := readLimitedBytes(rc, maxAssetFileBytes)
			_ = rc.Close()
			if rErr != nil {
				return out, fmt.Errorf("extract admin asset %s: %w", cleanPath, rErr)
			}
			totalExtracted += int64(len(data))
			if totalExtracted > maxArchiveTotalBytes {
				return out, fmt.Errorf("zip archive exceeds maximum total extracted size (%d bytes)", maxArchiveTotalBytes)
			}
			out.AdminAssets[rel] = data
			continue
		}

		if slug, rel, ok := extractBundledPluginRelPath(cleanPath); ok {
			rc, err := zf.Open()
			if err != nil {
				return out, err
			}
			data, rErr := readLimitedBytes(rc, maxAssetFileBytes)
			_ = rc.Close()
			if rErr != nil {
				return out, fmt.Errorf("extract bundled plugin %s: %w", cleanPath, rErr)
			}
			totalExtracted += int64(len(data))
			if totalExtracted > maxArchiveTotalBytes {
				return out, fmt.Errorf("zip archive exceeds maximum total extracted size (%d bytes)", maxArchiveTotalBytes)
			}
			if out.Plugins[slug] == nil {
				out.Plugins[slug] = make(map[string][]byte)
			}
			out.Plugins[slug][rel] = data
		}
	}

	if !foundBin {
		return out, errors.New("release binary not found in zip archive")
	}
	return out, nil
}

func pluginManifestVersion(raw []byte) (string, bool) {
	var m struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", false
	}
	v := strings.TrimSpace(m.Version)
	if v == "" {
		v = "1.0.0"
	}
	return v, true
}

// selectBundledPluginsToSync picks bundled plugin slugs that should be installed (missing locally)
// or upgraded (archive plugin.json version is strictly newer than the local plugin.json version).
// Third-party/custom plugins not present in archivePlugins and locally equal/newer forks are untouched.
func selectBundledPluginsToSync(pluginsDir string, archivePlugins map[string]map[string][]byte) ([]string, error) {
	slugs := make([]string, 0, len(archivePlugins))
	for slug := range archivePlugins {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	var selected []string
	for _, slug := range slugs {
		files := archivePlugins[slug]
		archiveManifestRaw, ok := files["plugin.json"]
		if !ok {
			continue
		}
		archiveVer, ok := pluginManifestVersion(archiveManifestRaw)
		if !ok {
			continue
		}

		liveDir := filepath.Join(pluginsDir, slug)
		info, err := os.Stat(liveDir)
		if errors.Is(err, os.ErrNotExist) {
			selected = append(selected, slug)
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("expected directory at %s", liveDir)
		}

		localManifestRaw, err := os.ReadFile(filepath.Join(liveDir, "plugin.json"))
		if err != nil {
			// Skip unmanaged directories lacking plugin.json rather than clobbering unknown user data.
			continue
		}
		localVer, ok := pluginManifestVersion(localManifestRaw)
		if !ok {
			continue
		}
		if isNewerVersion(localVer, archiveVer) {
			selected = append(selected, slug)
		}
	}
	return selected, nil
}

func stagePluginDirs(stageDir string, archivePlugins map[string]map[string][]byte, slugs []string) error {
	for _, slug := range slugs {
		files := archivePlugins[slug]
		for rel, data := range files {
			dst := filepath.Join(stageDir, slug, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func snapshotPluginDirs(pluginsDir, backupDir string, slugs []string) error {
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return err
	}
	manifest := pluginBackupManifest{Plugins: make(map[string]bool, len(slugs))}
	for _, slug := range slugs {
		src := filepath.Join(pluginsDir, slug)
		info, err := os.Stat(src)
		if errors.Is(err, os.ErrNotExist) {
			manifest.Plugins[slug] = false
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("expected directory at %s", src)
		}
		manifest.Plugins[slug] = true
		if err := copyDir(src, filepath.Join(backupDir, slug)); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(backupDir, "manifest.json"), raw, 0o644)
}

func restorePluginsBackup(backupDir, pluginsDir string) (string, []string, error) {
	raw, err := os.ReadFile(filepath.Join(backupDir, "manifest.json"))
	if err != nil {
		return "", nil, err
	}
	var manifest pluginBackupManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		return "", nil, err
	}
	if err := verifyDirWritable(pluginsDir); err != nil {
		return "", nil, err
	}

	slugs := make([]string, 0, len(manifest.Plugins))
	for slug := range manifest.Plugins {
		if validBundledPluginSlugRe.MatchString(slug) {
			slugs = append(slugs, slug)
		}
	}
	sort.Strings(slugs)

	stageDir, err := os.MkdirTemp(pluginsDir, ".plugins-rollback-stage-*")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(stageDir)

	oldDir, err := os.MkdirTemp(pluginsDir, ".plugins-rollback-old-*")
	if err != nil {
		return "", nil, err
	}

	for _, slug := range slugs {
		if !manifest.Plugins[slug] {
			continue
		}
		if err := copyDir(filepath.Join(backupDir, slug), filepath.Join(stageDir, slug)); err != nil {
			_ = os.RemoveAll(oldDir)
			return "", nil, err
		}
	}

	var restored []string
	for _, slug := range slugs {
		existed := manifest.Plugins[slug]
		live := filepath.Join(pluginsDir, slug)
		old := filepath.Join(oldDir, slug)
		hadLive := false
		if _, err := os.Stat(live); err == nil {
			if err := os.Rename(live, old); err != nil {
				revertSwappedSubtrees(pluginsDir, oldDir, restored)
				_ = os.RemoveAll(oldDir)
				return "", nil, err
			}
			hadLive = true
		}
		if existed {
			if err := os.Rename(filepath.Join(stageDir, slug), live); err != nil {
				if hadLive {
					_ = os.Rename(old, live)
				}
				revertSwappedSubtrees(pluginsDir, oldDir, restored)
				_ = os.RemoveAll(oldDir)
				return "", nil, err
			}
		}
		restored = append(restored, slug)
	}
	return oldDir, restored, nil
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

func verifyDirWritable(dir string) error {
	probe, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	_ = probe.Close()
	return os.Remove(name)
}

func stageAdminAssets(stageDir string, assets map[string][]byte) ([]string, error) {
	touchedMap := make(map[string]bool)
	for rel, data := range assets {
		dst := filepath.Join(stageDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return nil, err
		}
		for _, sub := range managedAdminSubtrees {
			if strings.HasPrefix(rel, sub+"/") {
				touchedMap[sub] = true
			}
		}
	}
	var touched []string
	for _, sub := range managedAdminSubtrees {
		if touchedMap[sub] {
			touched = append(touched, sub)
		}
	}
	return touched, nil
}

func snapshotAdminSubtrees(adminDir, backupDir string, subtrees []string) error {
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return err
	}
	manifest := adminBackupManifest{Subtrees: make(map[string]bool, len(subtrees))}
	for _, sub := range subtrees {
		src := filepath.Join(adminDir, sub)
		info, err := os.Stat(src)
		if errors.Is(err, os.ErrNotExist) {
			manifest.Subtrees[sub] = false
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("expected directory at %s", src)
		}
		manifest.Subtrees[sub] = true
		if err := copyDir(src, filepath.Join(backupDir, sub)); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(backupDir, "manifest.json"), raw, 0o644)
}

func swapAdminSubtrees(stageDir, adminDir, oldDir string, subtrees []string) ([]string, error) {
	var swapped []string
	for _, sub := range subtrees {
		live := filepath.Join(adminDir, sub)
		staged := filepath.Join(stageDir, sub)
		old := filepath.Join(oldDir, sub)

		hadLive := false
		if _, err := os.Stat(live); err == nil {
			if err := os.Rename(live, old); err != nil {
				return swapped, err
			}
			hadLive = true
		}
		if err := os.Rename(staged, live); err != nil {
			if hadLive {
				_ = os.Rename(old, live)
			}
			return swapped, err
		}
		swapped = append(swapped, sub)
	}
	return swapped, nil
}

func revertSwappedSubtrees(adminDir, oldDir string, swapped []string) {
	for _, sub := range swapped {
		live := filepath.Join(adminDir, sub)
		old := filepath.Join(oldDir, sub)
		_ = os.RemoveAll(live)
		if _, err := os.Stat(old); err == nil {
			_ = os.Rename(old, live)
		}
	}
}

func restoreAdminBackup(backupDir, adminDir, publicDir string) (string, []string, error) {
	raw, err := os.ReadFile(filepath.Join(backupDir, "manifest.json"))
	if err != nil {
		return "", nil, err
	}
	var manifest adminBackupManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(adminDir, 0o755); err != nil {
		return "", nil, err
	}
	if err := verifyDirWritable(adminDir); err != nil {
		return "", nil, err
	}

	stageDir, err := os.MkdirTemp(publicDir, ".admin-rollback-stage-*")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(stageDir)

	oldDir, err := os.MkdirTemp(publicDir, ".admin-rollback-old-*")
	if err != nil {
		return "", nil, err
	}

	// Copy backed-up subtrees into stageDir on the same filesystem as adminDir first.
	for _, sub := range managedAdminSubtrees {
		existed, tracked := manifest.Subtrees[sub]
		if !tracked || !existed {
			continue
		}
		if err := copyDir(filepath.Join(backupDir, sub), filepath.Join(stageDir, sub)); err != nil {
			_ = os.RemoveAll(oldDir)
			return "", nil, err
		}
	}

	var restored []string
	for _, sub := range managedAdminSubtrees {
		existed, tracked := manifest.Subtrees[sub]
		if !tracked {
			continue
		}
		live := filepath.Join(adminDir, sub)
		old := filepath.Join(oldDir, sub)
		hadLive := false
		if _, err := os.Stat(live); err == nil {
			if err := os.Rename(live, old); err != nil {
				revertSwappedSubtrees(adminDir, oldDir, restored)
				_ = os.RemoveAll(oldDir)
				return "", nil, err
			}
			hadLive = true
		}
		if existed {
			if err := os.Rename(filepath.Join(stageDir, sub), live); err != nil {
				if hadLive {
					_ = os.Rename(old, live)
				}
				revertSwappedSubtrees(adminDir, oldDir, restored)
				_ = os.RemoveAll(oldDir)
				return "", nil, err
			}
		}
		restored = append(restored, sub)
	}
	return oldDir, restored, nil
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return copyFile(p, target, info.Mode().Perm())
	})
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
	// SemVer 2.0.0 §10: build metadata (+...) MUST be ignored for version precedence.
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
		if pre == "" {
			return semver{}, false
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return semver{}, false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil || maj < 0 {
		return semver{}, false
	}
	min, err := strconv.Atoi(parts[1])
	if err != nil || min < 0 {
		return semver{}, false
	}
	pat := 0
	if len(parts) == 3 {
		pat, err = strconv.Atoi(parts[2])
		if err != nil || pat < 0 {
			return semver{}, false
		}
	}
	return semver{major: maj, minor: min, patch: pat, pre: pre}, true
}

func isASCIIUint(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func compareASCIIUint(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// comparePrerelease compares two SemVer 2.0.0 prerelease strings per §11.4.
// Returns >0 if a > b, <0 if a < b, 0 if equal.
func comparePrerelease(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := len(pa)
	if len(pb) < n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		if pa[i] == pb[i] {
			continue
		}
		aNum := isASCIIUint(pa[i])
		bNum := isASCIIUint(pb[i])
		switch {
		case aNum && bNum:
			if c := compareASCIIUint(pa[i], pb[i]); c != 0 {
				return c
			}
		case aNum && !bNum:
			// Numeric identifiers always have lower precedence than non-numeric identifiers.
			return -1
		case !aNum && bNum:
			return 1
		default:
			if c := strings.Compare(pa[i], pb[i]); c != 0 {
				return c
			}
		}
	}
	if len(pa) != len(pb) {
		if len(pa) < len(pb) {
			return -1
		}
		return 1
	}
	return 0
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
	if cur.pre == "" && lat.pre == "" {
		return false
	}
	if cur.pre != "" && lat.pre == "" {
		return true
	}
	if cur.pre == "" && lat.pre != "" {
		return false
	}
	return comparePrerelease(lat.pre, cur.pre) > 0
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
