package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/registry"
)

const (
	declarativeManifestFile = "typedock.json"
	declarativeLockFile     = "typedock.lock"
	declarativeLockSchemaV1 = 1
)

// DeclarativeManifest represents typedock.json (exact plugin versions only in v0.9.0).
type DeclarativeManifest struct {
	Plugins map[string]string `json:"plugins"`
}

// DeclarativeLock represents typedock.lock written deterministically without secrets or host paths.
type DeclarativeLock struct {
	SchemaVersion int                    `json:"schema_version"`
	RegistryID    string                 `json:"registry_id"`
	Packages      []DeclarativeLockEntry `json:"packages"`
}

// DeclarativeLockEntry records one resolved package pin in typedock.lock.
type DeclarativeLockEntry struct {
	Kind    string `json:"kind"`
	Slug    string `json:"slug"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

// ParseDeclarativeManifest strictly parses typedock.json, rejecting unknown fields,
// duplicate JSON keys, invalid slugs, and non-exact/range versions.
func ParseDeclarativeManifest(raw []byte) (*DeclarativeManifest, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("typedock.json is empty")
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return nil, fmt.Errorf("parse typedock.json: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m DeclarativeManifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("parse typedock.json: %w", err)
	}
	if err := ensureSingleJSONValue(dec); err != nil {
		return nil, fmt.Errorf("parse typedock.json: %w", err)
	}
	if m.Plugins == nil {
		return nil, errors.New("typedock.json must define a \"plugins\" object")
	}
	for slug, ver := range m.Plugins {
		if err := pkgstore.ValidateSlug(slug); err != nil {
			return nil, fmt.Errorf("typedock.json plugins[%q]: %w", slug, err)
		}
		if !core.IsExactStableSemver(ver) {
			return nil, fmt.Errorf("typedock.json plugins[%q]: version %q must be an exact MAJOR.MINOR.PATCH version (ranges are not allowed)", slug, ver)
		}
	}
	return &m, nil
}

// ParseDeclarativeLock strictly parses typedock.lock.
func ParseDeclarativeLock(raw []byte) (*DeclarativeLock, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("typedock.lock is empty")
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return nil, fmt.Errorf("parse typedock.lock: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var lk DeclarativeLock
	if err := dec.Decode(&lk); err != nil {
		return nil, fmt.Errorf("parse typedock.lock: %w", err)
	}
	if err := ensureSingleJSONValue(dec); err != nil {
		return nil, fmt.Errorf("parse typedock.lock: %w", err)
	}
	if lk.SchemaVersion != declarativeLockSchemaV1 {
		return nil, fmt.Errorf("unsupported typedock.lock schema_version %d (expected %d)", lk.SchemaVersion, declarativeLockSchemaV1)
	}
	if strings.TrimSpace(lk.RegistryID) == "" {
		return nil, errors.New("typedock.lock missing registry_id")
	}
	seen := make(map[string]struct{}, len(lk.Packages))
	for i, entry := range lk.Packages {
		if entry.Kind != pkgstore.KindPlugin {
			return nil, fmt.Errorf("typedock.lock packages[%d]: unsupported kind %q", i, entry.Kind)
		}
		if err := pkgstore.ValidateSlug(entry.Slug); err != nil {
			return nil, fmt.Errorf("typedock.lock packages[%d]: %w", i, err)
		}
		if !core.IsExactStableSemver(entry.Version) {
			return nil, fmt.Errorf("typedock.lock packages[%d]: invalid version %q", i, entry.Version)
		}
		if len(entry.SHA256) != 64 {
			return nil, fmt.Errorf("typedock.lock packages[%d]: invalid sha256 length", i)
		}
		key := entry.Kind + "/" + entry.Slug
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("typedock.lock has duplicate entry %q", key)
		}
		seen[key] = struct{}{}
	}
	return &lk, nil
}

func rejectDuplicateJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	return walkJSONToken(dec, tok)
}

func walkJSONToken(dec *json.Decoder, first json.Token) error {
	delim, ok := first.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return errors.New("expected string object key")
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("duplicate JSON key %q", key)
			}
			seen[key] = struct{}{}
			valTok, err := dec.Token()
			if err != nil {
				return err
			}
			if err := walkJSONToken(dec, valTok); err != nil {
				return err
			}
		}
		_, err := dec.Token() // closing '}'
		return err
	case '[':
		for dec.More() {
			valTok, err := dec.Token()
			if err != nil {
				return err
			}
			if err := walkJSONToken(dec, valTok); err != nil {
				return err
			}
		}
		_, err := dec.Token() // closing ']'
		return err
	}
	return nil
}

func ensureSingleJSONValue(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON content")
		}
		return err
	}
	return nil
}

func loadManifestFromCWD(subcmd string) (*DeclarativeManifest, string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, "", &ExitError{Code: 1, Err: fmt.Errorf("packages %s: get working directory: %w", subcmd, err)}
	}
	manifestPath := filepath.Join(wd, declarativeManifestFile)
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", &ExitError{
				Code: 1,
				Err:  fmt.Errorf("packages %s: %s not found in current directory; pass -file <path> or plugin/<slug>[@<version>], or create %s", subcmd, declarativeManifestFile, declarativeManifestFile),
			}
		}
		return nil, "", &ExitError{Code: 1, Err: fmt.Errorf("packages %s: read %s: %w", subcmd, declarativeManifestFile, err)}
	}
	m, err := ParseDeclarativeManifest(raw)
	if err != nil {
		return nil, "", &ExitError{Code: 1, Err: fmt.Errorf("packages %s: %w", subcmd, err)}
	}
	return m, wd, nil
}

func loadOptionalLock(dir string) (*DeclarativeLock, bool, error) {
	lockPath := filepath.Join(dir, declarativeLockFile)
	raw, err := os.ReadFile(lockPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", declarativeLockFile, err)
	}
	lk, err := ParseDeclarativeLock(raw)
	if err != nil {
		return nil, false, err
	}
	return lk, true, nil
}

func writeLockAtomic(dir string, lock *DeclarativeLock) (err error) {
	sort.Slice(lock.Packages, func(i, j int) bool {
		if lock.Packages[i].Kind != lock.Packages[j].Kind {
			return lock.Packages[i].Kind < lock.Packages[j].Kind
		}
		return lock.Packages[i].Slug < lock.Packages[j].Slug
	})
	raw, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", declarativeLockFile, err)
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(dir, ".typedock.lock-*")
	if err != nil {
		return fmt.Errorf("create temp lock file: %w", err)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				err = errors.Join(err, rmErr)
			}
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		return errors.Join(fmt.Errorf("write temp lock file: %w", err), tmp.Close())
	}
	if err := tmp.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync temp lock file: %w", err), tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp lock file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("chmod temp lock file: %w", err)
	}
	target := filepath.Join(dir, declarativeLockFile)
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("replace %s: %w", declarativeLockFile, err)
	}
	committed = true
	return nil
}

type declarativePlanItem struct {
	slug    string
	version string
	action  string // "skip", "install", "update"
	entry   *registry.CatalogPlugin
	release *registry.CatalogRelease
}

func runPackagesDeclarative(subcmd string, allowUpdate bool, deps PackagesDeps, stdout, _ io.Writer) error {
	manifest, wd, err := loadManifestFromCWD(subcmd)
	if err != nil {
		return err
	}
	existingLock, hasLock, err := loadOptionalLock(wd)
	if err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: %w", subcmd, err)}
	}
	lockedBySlug := make(map[string]DeclarativeLockEntry)
	if hasLock {
		for _, pkg := range existingLock.Packages {
			lockedBySlug[pkg.Slug] = pkg
		}
		if !allowUpdate {
			if err := verifyManifestMatchesLock(manifest, existingLock); err != nil {
				return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: %w; run `-cli packages update` to apply manifest changes", subcmd, err)}
			}
		}
	}

	mgr, storageTarget, err := buildPackagesManager(subcmd, deps)
	if err != nil {
		return err
	}
	regClient, err := buildPackagesRegistryClient(subcmd, deps, mgr.Site)
	if err != nil {
		return err
	}

	// Always verify latest signed catalog (lock file never bypasses revocation checks).
	ctx := context.Background()
	verified, err := regClient.FetchLatestCatalog(ctx)
	if err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: %s", subcmd, sanitizeCLIError(err))}
	}
	cat := verified.Catalog
	if hasLock && !allowUpdate && existingLock.RegistryID != cat.RegistryID {
		return &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages %s: registry_id mismatch (lock=%q catalog=%q)", subcmd, existingLock.RegistryID, cat.RegistryID),
		}
	}

	slugs := make([]string, 0, len(manifest.Plugins))
	for slug := range manifest.Plugins {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	// Pre-validate every item before modifying disk/pkgstore.
	plan := make([]declarativePlanItem, 0, len(slugs))
	nextLockEntries := make([]DeclarativeLockEntry, 0, len(slugs))
	for _, slug := range slugs {
		wantVer := manifest.Plugins[slug]
		entry, ok := cat.PluginBySlug(slug)
		if !ok {
			return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: plugin %q not found in verified registry catalog", subcmd, slug)}
		}
		rel, rev, found := entry.FindRelease(wantVer)
		if rev != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: plugin %q %s is revoked (%s)", subcmd, slug, wantVer, rev.Reason)}
		}
		if !found || rel == nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: plugin %q version %s not found in catalog", subcmd, slug, wantVer)}
		}
		if rel.MinTypeDockVersion != "" {
			compat, cErr := core.SatisfiesMinVersion(core.Version, rel.MinTypeDockVersion)
			if cErr != nil || !compat {
				return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: plugin %q %s requires TypeDock %s (running %s)", subcmd, slug, wantVer, rel.MinTypeDockVersion, core.Version)}
			}
		}
		if hasLock && !allowUpdate {
			if locked, ok := lockedBySlug[slug]; ok && locked.SHA256 != rel.SHA256 {
				return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: sha256 for %s %s does not match %s", subcmd, slug, wantVer, declarativeLockFile)}
			}
		}

		action, planErr := planDeclarativePluginAction(mgr, cat.RegistryID, slug, rel, allowUpdate)
		if planErr != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: %s", subcmd, sanitizeCLIError(planErr))}
		}
		plan = append(plan, declarativePlanItem{
			slug:    slug,
			version: rel.Version,
			action:  action,
			entry:   entry,
			release: rel,
		})
		nextLockEntries = append(nextLockEntries, DeclarativeLockEntry{
			Kind:    pkgstore.KindPlugin,
			Slug:    slug,
			Version: rel.Version,
			SHA256:  rel.SHA256,
		})
	}

	// Execute plan sequentially, reporting succeeded, failed, and pending items clearly on partial failure.
	succeeded := make([]string, 0, len(plan))
	skipped := make([]string, 0, len(plan))
	for i, item := range plan {
		if item.action == "skip" {
			skipped = append(skipped, item.slug+"@"+item.version)
			if _, wErr := fmt.Fprintf(stdout, "[SKIP   ] plugin/%s %s (already matches verified state)\n", item.slug, item.version); wErr != nil {
				return &ExitError{Code: 1, Err: wErr}
			}
			continue
		}
		rawZip, dlErr := regClient.DownloadReleaseZip(ctx, item.slug, item.release)
		if dlErr != nil {
			return formatDeclarativePartialError(subcmd, item, dlErr, succeeded, skipped, plan[i+1:])
		}
		mode := plugin.InstallModeNew
		if item.action == "update" {
			mode = plugin.InstallModeUpdate
		}
		disc := item.entry.EffectiveDisclosures(item.release)
		if _, instErr := mgr.InstallVerifiedPlugin(ctx, plugin.InstallRequest{
			RawZip:            rawZip,
			Mode:              mode,
			Origin:            plugin.OriginRegistry,
			RegistryID:        cat.RegistryID,
			CatalogGen:        cat.Generation,
			ExpectedSlug:      item.slug,
			ExpectedVersion:   item.release.Version,
			ExpectedZipSHA256: item.release.SHA256,
			Disclosures:       &disc,
		}); instErr != nil {
			return formatDeclarativePartialError(subcmd, item, instErr, succeeded, skipped, plan[i+1:])
		}
		succeeded = append(succeeded, item.slug+"@"+item.version)
		label := "INSTALL"
		if item.action == "update" {
			label = "UPDATE "
		}
		if _, wErr := fmt.Fprintf(stdout, "[%s] plugin/%s %s (%s, disabled)\n", label, item.slug, item.version, storageTarget); wErr != nil {
			return &ExitError{Code: 1, Err: wErr}
		}
	}

	nextLock := &DeclarativeLock{
		SchemaVersion: declarativeLockSchemaV1,
		RegistryID:    cat.RegistryID,
		Packages:      nextLockEntries,
	}
	if err := writeLockAtomic(wd, nextLock); err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: plugins applied, but writing %s failed: %w", subcmd, declarativeLockFile, err)}
	}
	if _, err := fmt.Fprintf(stdout, "Declarative %s complete: applied=%d skipped=%d lock=%s\n", subcmd, len(succeeded), len(skipped), declarativeLockFile); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	return nil
}

func verifyManifestMatchesLock(manifest *DeclarativeManifest, lock *DeclarativeLock) error {
	if len(manifest.Plugins) != len(lock.Packages) {
		return fmt.Errorf("%s (%d plugins) does not match %s (%d entries)", declarativeManifestFile, len(manifest.Plugins), declarativeLockFile, len(lock.Packages))
	}
	lockMap := make(map[string]DeclarativeLockEntry, len(lock.Packages))
	for _, e := range lock.Packages {
		lockMap[e.Slug] = e
	}
	for slug, ver := range manifest.Plugins {
		le, ok := lockMap[slug]
		if !ok {
			return fmt.Errorf("plugin %q in %s is missing from %s", slug, declarativeManifestFile, declarativeLockFile)
		}
		if le.Version != ver {
			return fmt.Errorf("plugin %q version %s in %s does not match %s in %s", slug, ver, declarativeManifestFile, le.Version, declarativeLockFile)
		}
	}
	return nil
}

func planDeclarativePluginAction(
	mgr *plugin.Manager,
	registryID string,
	slug string,
	rel *registry.CatalogRelease,
	allowUpdate bool,
) (string, error) {
	origin, modified, rec, err := mgr.InspectPluginOrigin(slug)
	if err != nil {
		return "", err
	}
	if origin == "" {
		if mgr.IsEnabled(slug) {
			return "", fmt.Errorf("%w: plugin %q is still listed in plugins.enabled", plugin.ErrPluginConflict, slug)
		}
		return "install", nil
	}
	if modified {
		return "", fmt.Errorf("%w: plugin %q was modified locally and will not be overwritten", plugin.ErrPluginModified, slug)
	}
	if origin != plugin.OriginRegistry || rec == nil {
		return "", fmt.Errorf("%w: plugin %q already exists with origin %q (bundled/manual/local plugins are not adopted automatically)", plugin.ErrPluginConflict, slug, origin)
	}
	curReg := strings.TrimSpace(rec.RegistryID)
	wantReg := strings.TrimSpace(registryID)
	if curReg == "" || wantReg == "" || curReg != wantReg {
		return "", fmt.Errorf("%w: plugin %q belongs to registry %q and cannot be managed by %q", plugin.ErrPluginConflict, slug, curReg, wantReg)
	}
	if rec.Version == rel.Version && rec.ZipSHA256 == rel.SHA256 {
		return "skip", nil
	}
	if !allowUpdate {
		return "", fmt.Errorf("%w: plugin %q is installed at %s (manifest requests %s); run `-cli packages update`", plugin.ErrPluginConflict, slug, rec.Version, rel.Version)
	}
	if mgr.IsEnabled(slug) {
		return "", fmt.Errorf("%w: disable plugin %q before updating from %s to %s", plugin.ErrPluginEnabled, slug, rec.Version, rel.Version)
	}
	cmp, ok := core.CompareSemver(rel.Version, rec.Version)
	if !ok || cmp <= 0 {
		return "", fmt.Errorf("%w: target %s is not newer than installed %s for plugin %q", plugin.ErrPluginDowngrade, rel.Version, rec.Version, slug)
	}
	return "update", nil
}

func formatDeclarativePartialError(
	subcmd string,
	failedItem declarativePlanItem,
	cause error,
	succeeded, skipped []string,
	pending []declarativePlanItem,
) error {
	pendingNames := make([]string, 0, len(pending))
	for _, p := range pending {
		pendingNames = append(pendingNames, p.slug+"@"+p.version)
	}
	return &ExitError{
		Code: 1,
		Err: fmt.Errorf(
			"packages %s failed at plugin/%s@%s (%s); succeeded=[%s] skipped=[%s] pending=[%s]; resolve the error and re-run to complete",
			subcmd,
			failedItem.slug,
			failedItem.version,
			sanitizeCLIError(cause),
			strings.Join(succeeded, ","),
			strings.Join(skipped, ","),
			strings.Join(pendingNames, ","),
		),
	}
}
