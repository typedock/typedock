package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

// Asset describes a platform-specific release binary in the update manifest.
type Asset struct {
	URL        string `json:"url"`
	MinisigURL string `json:"minisig_url,omitempty"`
	Minisig    string `json:"minisig,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
}

// Manifest is the JSON update manifest served by a release endpoint.
type Manifest struct {
	Version     string           `json:"version"`
	PublishedAt string           `json:"published_at,omitempty"`
	Notes       string           `json:"notes,omitempty"`
	Assets      map[string]Asset `json:"assets,omitempty"`
	// Optional flat single-asset fields for simple deployments
	URL        string `json:"url,omitempty"`
	MinisigURL string `json:"minisig_url,omitempty"`
	Minisig    string `json:"minisig,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
}

// CheckResult reports current vs latest available release metadata.
type CheckResult struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	PublishedAt     string `json:"published_at,omitempty"`
	Notes           string `json:"notes,omitempty"`
	Platform        string `json:"platform"`
	Asset           Asset  `json:"asset"`
}

// ApplyResult summarizes a completed binary self-update.
type ApplyResult struct {
	Version        string `json:"version"`
	TargetBinary   string `json:"target_binary"`
	PreviousBinary string `json:"previous_binary"`
	DBBackupPath   string `json:"db_backup_path,omitempty"`
	TrustedComment string `json:"trusted_comment"`
	SHA256         string `json:"sha256"`
}

// Updater handles signed single-binary self-updates with automatic backup and rollback.
type Updater struct {
	Config     *core.Config
	HTTPClient *http.Client
	Platform   string // defaults to runtime.GOOS + "/" + runtime.GOARCH
}

func NewUpdater(cfg *core.Config) *Updater {
	return &Updater{
		Config:     cfg,
		HTTPClient: core.NewSafeHTTPClient(60 * time.Second),
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
	}
}

func (u *Updater) client() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return core.NewSafeHTTPClient(60 * time.Second)
}

func (u *Updater) platformKey() string {
	if u.Platform != "" {
		return u.Platform
	}
	return runtime.GOOS + "/" + runtime.GOARCH
}

// CheckLatest fetches and parses the release manifest and resolves the matching platform asset.
func (u *Updater) CheckLatest(ctx context.Context, manifestURL string) (*CheckResult, error) {
	manifestURL = strings.TrimSpace(manifestURL)
	if manifestURL == "" && u.Config != nil {
		manifestURL = strings.TrimSpace(u.Config.UpdateManifestURL)
	}
	if manifestURL == "" {
		return nil, errors.New("update manifest URL is not configured")
	}

	raw, err := u.fetchBytes(ctx, manifestURL, 2<<20)
	if err != nil {
		return nil, fmt.Errorf("fetch update manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse update manifest: %w", err)
	}
	if strings.TrimSpace(m.Version) == "" {
		return nil, errors.New("update manifest missing version")
	}

	plat := u.platformKey()
	asset, ok := m.Assets[plat]
	if !ok {
		if m.URL != "" {
			asset = Asset{
				URL:        m.URL,
				MinisigURL: m.MinisigURL,
				Minisig:    m.Minisig,
				SHA256:     m.SHA256,
			}
		} else {
			return nil, fmt.Errorf("no release asset for platform %s", plat)
		}
	}

	return &CheckResult{
		CurrentVersion:  core.Version,
		LatestVersion:   m.Version,
		UpdateAvailable: strings.TrimPrefix(m.Version, "v") != strings.TrimPrefix(core.Version, "v"),
		PublishedAt:     m.PublishedAt,
		Notes:           m.Notes,
		Platform:        plat,
		Asset:           asset,
	}, nil
}

// Apply downloads the release binary, strictly verifies its minisign signature, backs up the DB
// and current binary to `.prev`, and atomically swaps the binary into place.
func (u *Updater) Apply(ctx context.Context, check *CheckResult, pubKey, targetBinary string) (*ApplyResult, error) {
	if check == nil {
		return nil, errors.New("check result is required")
	}
	pubKey = strings.TrimSpace(pubKey)
	if pubKey == "" && u.Config != nil {
		pubKey = strings.TrimSpace(u.Config.UpdatePublicKey)
	}
	if pubKey == "" {
		return nil, errors.New("minisign public key is required for self-update")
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

	// 1. Download binary (up to 128 MiB)
	binBytes, err := u.fetchBytes(ctx, check.Asset.URL, 128<<20)
	if err != nil {
		return nil, fmt.Errorf("download release binary: %w", err)
	}
	if len(binBytes) == 0 {
		return nil, errors.New("downloaded binary is empty")
	}

	// 2. Fetch or read minisign signature
	sigText := strings.TrimSpace(check.Asset.Minisig)
	if sigText == "" {
		if check.Asset.MinisigURL == "" {
			return nil, errors.New("release asset missing minisign signature")
		}
		sigBytes, err := u.fetchBytes(ctx, check.Asset.MinisigURL, 64<<10)
		if err != nil {
			return nil, fmt.Errorf("download minisign signature: %w", err)
		}
		sigText = string(sigBytes)
	}

	// 3. Strict minisign Ed25519 signature verification
	trustedComment, err := VerifyMinisign(pubKey, sigText, binBytes)
	if err != nil {
		return nil, fmt.Errorf("signature verification failed: %w", err)
	}

	// 4. Verify SHA256 if declared in manifest
	sum := sha256.Sum256(binBytes)
	sumHex := hex.EncodeToString(sum[:])
	if want := strings.ToLower(strings.TrimSpace(check.Asset.SHA256)); want != "" && want != sumHex {
		return nil, fmt.Errorf("sha256 mismatch: got %s, want %s", sumHex, want)
	}

	// 5. Back up SQLite database before replacing the binary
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

	// 6. Back up current binary to <target>.prev
	prevPath := targetBinary + ".prev"
	if _, err := os.Stat(targetBinary); err == nil {
		if err := copyFile(targetBinary, prevPath, 0o755); err != nil {
			return nil, fmt.Errorf("backup current binary: %w", err)
		}
	}

	// 7. Write staged binary and atomically rename over target
	stagedPath := targetBinary + ".new"
	if err := os.WriteFile(stagedPath, binBytes, 0o755); err != nil {
		return nil, fmt.Errorf("write staged binary: %w", err)
	}
	if err := os.Rename(stagedPath, targetBinary); err != nil {
		_ = os.Remove(stagedPath)
		_ = Rollback(targetBinary)
		return nil, fmt.Errorf("atomic binary swap failed (rolled back): %w", err)
	}

	return &ApplyResult{
		Version:        check.LatestVersion,
		TargetBinary:   targetBinary,
		PreviousBinary: prevPath,
		DBBackupPath:   dbBackupPath,
		TrustedComment: trustedComment,
		SHA256:         sumHex,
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

func (u *Updater) fetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "TypeDock-Updater/"+core.Version)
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
