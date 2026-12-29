package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
)

var (
	// ErrPluginNotInCatalog indicates the requested slug is absent from the verified catalog.
	ErrPluginNotInCatalog = errors.New("plugin not found in official registry catalog")
	// ErrReleaseRevoked indicates the requested release version has been revoked in the catalog.
	ErrReleaseRevoked = errors.New("plugin release has been revoked")
	// ErrReleaseChanged indicates the verified release hash/version changed since the caller viewed it.
	ErrReleaseChanged = errors.New("plugin release changed in latest catalog; refresh and review before retrying")
	// ErrNoCompatibleRelease indicates no non-revoked stable release supports this TypeDock version.
	ErrNoCompatibleRelease = errors.New("no compatible non-revoked release is available for this TypeDock version")
)

// InstallOptions specifies a verified registry plugin install or update operation shared by Admin UI and CLI.
type InstallOptions struct {
	Slug                    string
	Version                 string // optional: empty selects latest compatible non-revoked stable release
	ExpectedSHA256          string // optional: when set (Admin POST), must match latest verified catalog SHA-256
	ExpectedDisclosuresHash string // optional: when set (Admin POST), must match effective disclosures digest
	CreatedBy               string
	Mode                    plugin.InstallMode // InstallModeNew or InstallModeUpdate
}

// InstallPlugin fetches and verifies the latest signed catalog (bypassing search cache),
// resolves the requested release, enforces revocation/compatibility/hash checks, downloads
// and verifies the ZIP archive, and installs or updates it via Manager.InstallVerifiedPlugin.
func InstallPlugin(
	ctx context.Context,
	client *Client,
	mgr *plugin.Manager,
	opts InstallOptions,
) (*plugin.InstallResult, *CatalogPlugin, *CatalogRelease, error) {
	if client == nil {
		return nil, nil, nil, errors.New("registry client is not configured")
	}
	if mgr == nil {
		return nil, nil, nil, errors.New("plugin manager is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	slug := strings.TrimSpace(opts.Slug)
	if err := pkgstore.ValidateSlug(slug); err != nil {
		return nil, nil, nil, err
	}
	mode := opts.Mode
	if mode == "" {
		mode = plugin.InstallModeNew
	}

	// Always verify the latest signed catalog generation before installing or updating.
	verified, err := client.FetchLatestCatalog(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	cat := verified.Catalog
	entry, ok := cat.PluginBySlug(slug)
	if !ok {
		return nil, nil, nil, fmt.Errorf("%w: %q", ErrPluginNotInCatalog, slug)
	}

	rel, err := resolveCatalogRelease(entry, strings.TrimSpace(opts.Version), core.Version)
	if err != nil {
		return nil, entry, nil, err
	}
	if wantSHA := strings.ToLower(strings.TrimSpace(opts.ExpectedSHA256)); wantSHA != "" && rel.SHA256 != wantSHA {
		return nil, entry, rel, fmt.Errorf("%w: %s %s sha256 is now %s", ErrReleaseChanged, slug, rel.Version, rel.SHA256)
	}

	disclosures := entry.EffectiveDisclosures(rel)
	if wantDisc := strings.ToLower(strings.TrimSpace(opts.ExpectedDisclosuresHash)); wantDisc != "" && disclosures.Digest() != wantDisc {
		return nil, entry, rel, fmt.Errorf("%w: disclosures for %s %s changed since the page was loaded", ErrReleaseChanged, slug, rel.Version)
	}

	rawZip, err := client.DownloadReleaseZip(ctx, slug, rel)
	if err != nil {
		return nil, entry, rel, err
	}

	res, err := mgr.InstallVerifiedPlugin(ctx, plugin.InstallRequest{
		RawZip:            rawZip,
		Mode:              mode,
		Origin:            plugin.OriginRegistry,
		RegistryID:        cat.RegistryID,
		CatalogGen:        cat.Generation,
		ExpectedSlug:      slug,
		ExpectedVersion:   rel.Version,
		ExpectedZipSHA256: rel.SHA256,
		CreatedBy:         strings.TrimSpace(opts.CreatedBy),
		Disclosures:       &disclosures,
	})
	if err != nil {
		return nil, entry, rel, err
	}
	return res, entry, rel, nil
}

func resolveCatalogRelease(entry *CatalogPlugin, requestedVersion, currentTypeDockVersion string) (*CatalogRelease, error) {
	if requestedVersion != "" {
		if !core.IsExactStableSemver(requestedVersion) {
			return nil, fmt.Errorf("version %q must be an exact stable MAJOR.MINOR.PATCH version", requestedVersion)
		}
		rel, rev, found := entry.FindRelease(requestedVersion)
		if rev != nil {
			msg := rev.Reason
			if rev.RecommendedAction != "" {
				msg += " (" + rev.RecommendedAction + ")"
			}
			return nil, fmt.Errorf("%w: %s %s: %s", ErrReleaseRevoked, entry.Slug, requestedVersion, msg)
		}
		if !found || rel == nil {
			return nil, fmt.Errorf("version %s of plugin %q not found in catalog", requestedVersion, entry.Slug)
		}
		if rel.MinTypeDockVersion != "" {
			ok, err := core.SatisfiesMinVersion(currentTypeDockVersion, rel.MinTypeDockVersion)
			if err != nil {
				return nil, fmt.Errorf("invalid min_typedock_version %q: %w", rel.MinTypeDockVersion, err)
			}
			if !ok {
				return nil, fmt.Errorf("%w: %s %s requires TypeDock %s (running %s)", ErrNoCompatibleRelease, entry.Slug, rel.Version, rel.MinTypeDockVersion, currentTypeDockVersion)
			}
		}
		return rel, nil
	}

	rel, ok := entry.LatestCompatibleRelease(currentTypeDockVersion)
	if !ok || rel == nil {
		return nil, fmt.Errorf("%w: plugin %q", ErrNoCompatibleRelease, entry.Slug)
	}
	return rel, nil
}
