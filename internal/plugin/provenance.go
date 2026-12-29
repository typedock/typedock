package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/reader"
)

const (
	pluginProvenanceLegacyKey = "plugins.provenance"
	pluginProvenanceKeyPrefix = "plugins.provenance."
	pluginProvenanceGroup     = "plugins_provenance"
)

const (
	OriginNative   = "native"
	OriginBundled  = "bundled"
	OriginRegistry = "registry"
	OriginLocalCLI = "local"
	OriginManual   = "manual"
	OriginUnknown  = "unknown"
)

// InstallMode controls whether InstallVerifiedPlugin performs a strict new-only install
// or an explicit upgrade of an existing disabled registry-managed plugin.
type InstallMode string

const (
	InstallModeNew    InstallMode = "new"
	InstallModeUpdate InstallMode = "update"
)

// Disclosures summarizes user-facing privacy, outbound network, and external account
// disclosures published alongside a registry plugin release.
type Disclosures struct {
	ExternalRequests []string `json:"external_requests,omitempty"`
	PersonalData     string   `json:"personal_data,omitempty"`
	RequiredServices []string `json:"required_services,omitempty"`
}

// Equal reports whether two Disclosure structs have identical normalized values.
func (d Disclosures) Equal(other Disclosures) bool {
	return d.Digest() == other.Digest()
}

// Digest returns a deterministic SHA-256 hex digest of the normalized disclosure fields
// so Admin POST handlers can verify the disclosures did not change between render and submit.
func (d Disclosures) Digest() string {
	norm := Disclosures{
		ExternalRequests: normalizeDisclosureSlice(d.ExternalRequests),
		PersonalData:     strings.TrimSpace(d.PersonalData),
		RequiredServices: normalizeDisclosureSlice(d.RequiredServices),
	}
	b, err := json.Marshal(norm)
	if err != nil {
		b = []byte(norm.PersonalData)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func normalizeDisclosureSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ProvenanceRecord tracks the verified installation origin and integrity fingerprint of a plugin
// in per-slug site_options rows ("plugins.provenance.<slug>"), portable across all supported DBs.
type ProvenanceRecord struct {
	Origin        string            `json:"origin"`
	RegistryID    string            `json:"registry_id,omitempty"`
	Slug          string            `json:"slug"`
	Version       string            `json:"version"`
	ZipSHA256     string            `json:"zip_sha256,omitempty"`
	CatalogGen    uint64            `json:"catalog_gen,omitempty"`
	ContentDigest string            `json:"content_digest,omitempty"`
	FileHashes    map[string]string `json:"file_hashes,omitempty"`
	ReleaseID     string            `json:"release_id,omitempty"`
	InstalledBy   string            `json:"installed_by,omitempty"`
	InstalledAt   string            `json:"installed_at"`
	UpdatedAt     string            `json:"updated_at"`
	Disclosures   *Disclosures      `json:"disclosures,omitempty"`
}

// ManagedPluginInfo describes an installed plugin along with its verified provenance status.
type ManagedPluginInfo struct {
	Slug       string            `json:"slug"`
	Name       string            `json:"name"`
	Version    string            `json:"version"`
	Enabled    bool              `json:"enabled"`
	Origin     string            `json:"origin"`
	Modified   bool              `json:"modified,omitempty"`
	Bundled    bool              `json:"bundled,omitempty"`
	LoadError  string            `json:"load_error,omitempty"`
	AdminEntry string            `json:"admin_entry,omitempty"`
	Record     *ProvenanceRecord `json:"record,omitempty"`
}

// InstallRequest defines the validated inputs for InstallVerifiedPlugin shared by Admin UI and CLI.
type InstallRequest struct {
	RawZip            []byte
	Mode              InstallMode
	Origin            string
	RegistryID        string
	CatalogGen        uint64
	ExpectedSlug      string
	ExpectedVersion   string
	ExpectedZipSHA256 string
	CreatedBy         string
	Disclosures       *Disclosures
}

// InstallResult reports the installed manifest, target backend, and provenance record.
type InstallResult struct {
	Manifest   *Manifest
	Storage    string // "filesystem" or "pkgstore"
	Provenance ProvenanceRecord
}

// PostSaveProvenanceError reports that the plugin files/release were already saved,
// but persisting the site provenance record failed. Callers must not retry by overwriting.
type PostSaveProvenanceError struct {
	Slug    string
	Version string
	Storage string
	Err     error
}

func (e *PostSaveProvenanceError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf(
		"plugin %q (%s) was saved to %s, but recording provenance metadata failed (%v); verify database connectivity and inspect `-cli packages list` before taking further action",
		e.Slug, e.Version, e.Storage, e.Err,
	)
}

func (e *PostSaveProvenanceError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

var (
	// ErrPluginNotManaged is returned when an operation requires a registry- or CLI-managed plugin.
	ErrPluginNotManaged = errors.New("plugin is not managed for this operation")
	// ErrPluginEnabled is returned when update or remove is attempted on an enabled plugin.
	ErrPluginEnabled = errors.New("plugin must be disabled first")
	// ErrPluginDowngrade is returned when an update attempts to move to the same or older version.
	ErrPluginDowngrade = errors.New("target version must be newer than installed version")
	// ErrPluginModified is returned when local edits or external replacements invalidated provenance.
	ErrPluginModified = errors.New("plugin files or active release were modified outside managed flow")
)

var bundledJSPluginSlugs = map[string]bool{
	"advanced-blocks":      true,
	"form":                 true,
	"github-docs":          true,
	"redirect":             true,
	"simple-ai-writing":    true,
	"social":               true,
	"translation-progress": true,
	"turnstile-captcha":    true,
}

// IsKnownBundledSlug reports whether slug belongs to the standard bundled JS plugin set.
func IsKnownBundledSlug(slug string) bool {
	return bundledJSPluginSlugs[strings.TrimSpace(slug)]
}

// ComputeDirFileHashes hashes all regular files inside dir deterministically and returns
// both the per-file SHA-256 map (slash-normalized relative paths) and an aggregate digest.
// Symlinks inside dir are rejected to keep verification fail-closed.
func ComputeDirFileHashes(dir string) (map[string]string, string, error) {
	hashes := make(map[string]string)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dir {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unexpected symlink %q in plugin directory", p)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unexpected non-regular entry %q in plugin directory", p)
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		hashes[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return hashes, computeFileHashesDigest(hashes), nil
}

func computeFileHashesDigest(hashes map[string]string) string {
	keys := make([]string, 0, len(hashes))
	for k := range hashes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(hashes[k]))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func provenanceKeyForSlug(slug string) string {
	return pluginProvenanceKeyPrefix + strings.TrimSpace(slug)
}

// LoadProvenance reads all per-slug provenance rows ("plugins.provenance.<slug>") directly from DB,
// merging any legacy single-key entries without letting concurrent writes clobber other slugs.
func (m *Manager) LoadProvenance() (map[string]ProvenanceRecord, error) {
	if m == nil || m.Site == nil {
		return nil, errors.New("site service is not configured")
	}
	ctx := context.Background()
	records := make(map[string]ProvenanceRecord)

	// Read legacy single-key map if present (backward-compatible fallback).
	m.Site.InvalidateCache()
	if legacyRaw, ok, err := m.Site.GetRawContext(ctx, pluginProvenanceLegacyKey); err != nil {
		return nil, fmt.Errorf("read %s: %w", pluginProvenanceLegacyKey, err)
	} else if ok && strings.TrimSpace(legacyRaw) != "" {
		var legacyMap map[string]ProvenanceRecord
		if err := json.Unmarshal([]byte(legacyRaw), &legacyMap); err != nil {
			return nil, fmt.Errorf("parse %s: %w", pluginProvenanceLegacyKey, err)
		}
		for k, v := range legacyMap {
			records[k] = v
		}
	}

	// Per-slug rows take precedence and never conflict across distinct slugs.
	byKey, err := m.Site.ListRawByPrefixContext(ctx, pluginProvenanceKeyPrefix)
	if err != nil {
		return nil, fmt.Errorf("list %s*: %w", pluginProvenanceKeyPrefix, err)
	}
	for k, raw := range byKey {
		slug := strings.TrimPrefix(k, pluginProvenanceKeyPrefix)
		if slug == "" || strings.TrimSpace(raw) == "" {
			continue
		}
		var rec ProvenanceRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return nil, fmt.Errorf("parse %s: %w", k, err)
		}
		records[slug] = rec
	}
	return records, nil
}

func (m *Manager) loadPluginProvenance(ctx context.Context, slug string) (ProvenanceRecord, bool, error) {
	if m == nil || m.Site == nil {
		return ProvenanceRecord{}, false, errors.New("site service is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.Site.InvalidateCache()
	key := provenanceKeyForSlug(slug)
	raw, ok, err := m.Site.GetRawContext(ctx, key)
	if err != nil {
		return ProvenanceRecord{}, false, fmt.Errorf("read %s: %w", key, err)
	}
	if ok && strings.TrimSpace(raw) != "" {
		var rec ProvenanceRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return ProvenanceRecord{}, false, fmt.Errorf("parse %s: %w", key, err)
		}
		return rec, true, nil
	}
	// Fallback to legacy single-key map if no per-slug row exists yet.
	legacyRaw, legacyOK, legacyErr := m.Site.GetRawContext(ctx, pluginProvenanceLegacyKey)
	if legacyErr != nil {
		return ProvenanceRecord{}, false, fmt.Errorf("read %s: %w", pluginProvenanceLegacyKey, legacyErr)
	}
	if legacyOK && strings.TrimSpace(legacyRaw) != "" {
		var legacyMap map[string]ProvenanceRecord
		if err := json.Unmarshal([]byte(legacyRaw), &legacyMap); err != nil {
			return ProvenanceRecord{}, false, fmt.Errorf("parse %s: %w", pluginProvenanceLegacyKey, err)
		}
		if rec, found := legacyMap[slug]; found {
			return rec, true, nil
		}
	}
	return ProvenanceRecord{}, false, nil
}

func (m *Manager) savePluginProvenance(ctx context.Context, slug string, rec ProvenanceRecord) error {
	if m == nil || m.Site == nil {
		return errors.New("site service is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.Site.SetContext(ctx, provenanceKeyForSlug(slug), rec, pluginProvenanceGroup)
}

func (m *Manager) deletePluginProvenance(ctx context.Context, slug string) error {
	if m == nil || m.Site == nil {
		return errors.New("site service is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.Site.DeleteOption(ctx, provenanceKeyForSlug(slug))
}

func (m *Manager) recordManualOriginBestEffort(slug, version, createdBy string) {
	if m == nil || m.Site == nil || strings.TrimSpace(slug) == "" {
		return
	}
	now := core.NowUTC()
	rec := ProvenanceRecord{
		Origin:      OriginManual,
		Slug:        slug,
		Version:     strings.TrimSpace(version),
		InstalledBy: strings.TrimSpace(createdBy),
		InstalledAt: now,
		UpdatedAt:   now,
	}
	if err := m.savePluginProvenance(context.Background(), slug, rec); err != nil {
		slog.Warn("save manual plugin provenance failed", "plugin", slug, "err", err)
	}
}

// InspectPluginOrigin determines the verified origin of an installed plugin slug by comparing
// persisted provenance against the live filesystem contents or active pkgstore release.
// Slugs and versions alone are never sufficient to claim OriginRegistry or OriginLocalCLI.
func (m *Manager) InspectPluginOrigin(slug string) (origin string, modified bool, rec *ProvenanceRecord, err error) {
	stored, hasRec, err := m.loadPluginProvenance(context.Background(), slug)
	if err != nil {
		return "", false, nil, err
	}
	return m.inspectPluginOriginWithRecord(slug, stored, hasRec)
}

func (m *Manager) inspectPluginOriginWithRecord(slug string, stored ProvenanceRecord, hasRec bool) (origin string, modified bool, rec *ProvenanceRecord, err error) {
	m.mu.RLock()
	_, isNative := m.natives[slug]
	m.mu.RUnlock()
	if isNative {
		return OriginNative, false, nil, nil
	}

	var storedCopy *ProvenanceRecord
	if hasRec {
		cp := stored
		storedCopy = &cp
	}

	// Stateless mode: verify active pkgstore release against stored provenance.
	if m.PkgStore != nil {
		activeRel, relErr := m.PkgStore.GetActive(context.Background(), pkgstore.KindPlugin, slug)
		if relErr != nil {
			return "", false, nil, fmt.Errorf("inspect active pkgstore release for %q: %w", slug, relErr)
		}
		if activeRel != nil {
			if !hasRec {
				return OriginUnknown, false, nil, nil
			}
			if stored.Origin == OriginManual {
				return OriginManual, false, storedCopy, nil
			}
			if (stored.Origin == OriginRegistry || stored.Origin == OriginLocalCLI) &&
				stored.ReleaseID != "" &&
				stored.ReleaseID == activeRel.ID &&
				stored.ContentDigest != "" &&
				stored.ContentDigest == activeRel.ContentHash &&
				(stored.ZipSHA256 == "" || stored.ZipSHA256 == activeRel.SourceSHA256) {
				return stored.Origin, false, storedCopy, nil
			}
			return OriginManual, true, storedCopy, nil
		}
		// No active pkgstore override: check if bundled in PluginsDir.
		if m.hasBundledPlugin(slug) {
			if hasRec && (stored.Origin == OriginRegistry || stored.Origin == OriginLocalCLI) {
				return OriginBundled, true, storedCopy, nil
			}
			return OriginBundled, false, storedCopy, nil
		}
		return "", false, storedCopy, nil
	}

	// Traditional filesystem mode.
	if m.Config == nil || strings.TrimSpace(m.Config.PluginsDir) == "" {
		return OriginUnknown, false, storedCopy, nil
	}
	targetDir := filepath.Join(m.Config.PluginsDir, slug)
	info, statErr := os.Lstat(targetDir)
	if errors.Is(statErr, os.ErrNotExist) {
		return "", false, storedCopy, nil
	}
	if statErr != nil {
		return "", false, nil, fmt.Errorf("inspect plugin path %q: %w", slug, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return OriginUnknown, hasRec, storedCopy, nil
	}

	if !hasRec {
		if IsKnownBundledSlug(slug) {
			return OriginBundled, false, nil, nil
		}
		return OriginUnknown, false, nil, nil
	}
	if stored.Origin == OriginManual {
		return OriginManual, false, storedCopy, nil
	}
	if stored.Origin != OriginRegistry && stored.Origin != OriginLocalCLI {
		return OriginUnknown, false, storedCopy, nil
	}
	if len(stored.FileHashes) == 0 || stored.ContentDigest == "" {
		return OriginManual, true, storedCopy, nil
	}
	actualHashes, actualDigest, hashErr := ComputeDirFileHashes(targetDir)
	if hashErr != nil {
		return OriginManual, true, storedCopy, nil
	}
	if actualDigest != stored.ContentDigest || len(actualHashes) != len(stored.FileHashes) {
		return OriginManual, true, storedCopy, nil
	}
	for k, wantHash := range stored.FileHashes {
		if actualHashes[k] != wantHash {
			return OriginManual, true, storedCopy, nil
		}
	}
	return stored.Origin, false, storedCopy, nil
}

// ListManaged returns every discovered plugin with verified origin, enabled state, and metadata.
// It operates completely offline without network access.
func (m *Manager) ListManaged() ([]ManagedPluginInfo, error) {
	records, err := m.LoadProvenance()
	if err != nil {
		return nil, err
	}
	infos := m.List()
	out := make([]ManagedPluginInfo, 0, len(infos))
	for _, info := range infos {
		stored, hasRec := records[info.Manifest.Slug]
		origin, modified, rec, err := m.inspectPluginOriginWithRecord(info.Manifest.Slug, stored, hasRec)
		if err != nil {
			return nil, err
		}
		if origin == "" {
			origin = OriginUnknown
		}
		out = append(out, ManagedPluginInfo{
			Slug:       info.Manifest.Slug,
			Name:       info.Manifest.Name,
			Version:    info.Manifest.Version,
			Enabled:    info.Enabled,
			Origin:     origin,
			Modified:   modified,
			Bundled:    origin == OriginBundled || info.Manifest.HasBundled,
			LoadError:  info.LoadError,
			AdminEntry: info.AdminEntry,
			Record:     rec,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out, nil
}

// InstallVerifiedPlugin validates a plugin ZIP archive and performs either a strict new install
// or an explicit update of a disabled, unmodified registry-managed plugin.
// Both Admin UI and CLI share this path so conflict, compatibility, locking, registry-ID, and
// provenance rules stay identical across entrypoints.
func (m *Manager) InstallVerifiedPlugin(ctx context.Context, req InstallRequest) (*InstallResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Mode == "" {
		req.Mode = InstallModeNew
	}
	if req.Mode != InstallModeNew && req.Mode != InstallModeUpdate {
		return nil, fmt.Errorf("unsupported install mode %q", req.Mode)
	}
	if req.Origin == "" {
		req.Origin = OriginLocalCLI
	}

	zipSum := sha256.Sum256(req.RawZip)
	actualZipSHA := hex.EncodeToString(zipSum[:])
	if want := strings.ToLower(strings.TrimSpace(req.ExpectedZipSHA256)); want != "" && actualZipSHA != want {
		return nil, fmt.Errorf("plugin archive SHA-256 mismatch: got %s, want %s", actualZipSHA, want)
	}

	files, man, err := validatePluginZipArchive(req.RawZip)
	if err != nil {
		return nil, err
	}
	if wantSlug := strings.TrimSpace(req.ExpectedSlug); wantSlug != "" && man.Slug != wantSlug {
		return nil, fmt.Errorf("plugin manifest slug %q does not match expected %q", man.Slug, wantSlug)
	}
	if wantVer := strings.TrimSpace(req.ExpectedVersion); wantVer != "" {
		manifestVer := strings.TrimSpace(man.Version)
		if manifestVer == "" {
			manifestVer = "1.0.0"
		}
		if core.NormalizeSemverString(manifestVer) != core.NormalizeSemverString(wantVer) {
			return nil, fmt.Errorf("plugin manifest version %q does not match expected %q", manifestVer, wantVer)
		}
	}

	unlock, err := m.acquirePluginSlugLock(ctx, man.Slug)
	if err != nil {
		return nil, err
	}
	defer unlock()

	stored, hasRec, err := m.loadPluginProvenance(ctx, man.Slug)
	if err != nil {
		return nil, err
	}

	var prevRecord *ProvenanceRecord
	switch req.Mode {
	case InstallModeNew:
		if err := m.checkNewPluginInstallConflict(man.Slug); err != nil {
			return nil, err
		}
	case InstallModeUpdate:
		if req.Origin != OriginRegistry {
			return nil, fmt.Errorf("%w: only registry-managed plugins can be updated", ErrPluginNotManaged)
		}
		wantReg := strings.TrimSpace(req.RegistryID)
		if wantReg == "" {
			return nil, fmt.Errorf("%w: registry_id is required when updating plugin %q", ErrPluginNotManaged, man.Slug)
		}
		enabledSlugs, err := m.enabledSlugsStrict()
		if err != nil {
			return nil, fmt.Errorf("read %s option: %w", enabledPluginsOptionKey, err)
		}
		if slices.Contains(enabledSlugs, man.Slug) {
			return nil, fmt.Errorf("%w: disable plugin %q before updating", ErrPluginEnabled, man.Slug)
		}
		origin, modified, rec, err := m.inspectPluginOriginWithRecord(man.Slug, stored, hasRec)
		if err != nil {
			return nil, err
		}
		if origin == "" {
			return nil, fmt.Errorf("plugin %q is not installed", man.Slug)
		}
		if modified {
			return nil, fmt.Errorf("%w: plugin %q was modified outside registry management and cannot be auto-updated", ErrPluginModified, man.Slug)
		}
		if origin != OriginRegistry || rec == nil {
			return nil, fmt.Errorf("%w: plugin %q has origin %q (only unmodified registry plugins can be updated)", ErrPluginNotManaged, man.Slug, origin)
		}
		curReg := strings.TrimSpace(rec.RegistryID)
		if curReg == "" || curReg != wantReg {
			return nil, fmt.Errorf("%w: plugin %q was installed from registry %q and cannot be updated from %q", ErrPluginNotManaged, man.Slug, curReg, wantReg)
		}
		newVer := strings.TrimSpace(man.Version)
		if newVer == "" {
			newVer = "1.0.0"
		}
		cmp, ok := core.CompareSemver(newVer, rec.Version)
		if !ok {
			return nil, fmt.Errorf("cannot compare versions %q and %q for plugin %q", newVer, rec.Version, man.Slug)
		}
		if cmp <= 0 {
			return nil, fmt.Errorf("%w: target %s is not newer than installed %s for plugin %q", ErrPluginDowngrade, newVer, rec.Version, man.Slug)
		}
		prevRecord = rec
	}

	now := core.NowUTC()
	installedAt := now
	if prevRecord != nil && prevRecord.InstalledAt != "" {
		installedAt = prevRecord.InstalledAt
	}

	if m.PkgStore != nil {
		var rel *pkgstore.Release
		pubInput := pkgstore.PublishInput{
			Kind:      pkgstore.KindPlugin,
			Slug:      man.Slug,
			Version:   man.Version,
			SourceZip: req.RawZip,
			Files:     files,
			CreatedBy: req.CreatedBy,
		}
		if req.Mode == InstallModeNew {
			rel, err = m.PkgStore.PublishNew(ctx, pubInput)
			if errors.Is(err, pkgstore.ErrActiveReleaseExists) {
				return nil, fmt.Errorf("%w: %v", ErrPluginConflict, err)
			}
		} else {
			rel, err = m.PkgStore.Publish(ctx, pubInput)
		}
		if err != nil {
			return nil, err
		}
		if m.afterPublishHook != nil {
			m.afterPublishHook(man.Slug)
		}
		extractedDir, _, err := m.PkgStore.EnsureExtracted(ctx, pkgstore.KindPlugin, man.Slug)
		if err != nil {
			return nil, &PostPublishError{
				Slug:    man.Slug,
				Version: rel.Version,
				Stage:   "extracting runtime bundle",
				Err:     err,
			}
		}
		loaded, err := LoadManifest(extractedDir)
		if err != nil {
			return nil, &PostPublishError{
				Slug:    man.Slug,
				Version: rel.Version,
				Stage:   "loading extracted manifest",
				Err:     err,
			}
		}
		loaded.ContentHash = rel.ContentHash
		loaded.IsOverride = true
		loaded.HasBundled = m.hasBundledPlugin(man.Slug)
		loaded.HasPrevious = m.PkgStore.HasPrevious(ctx, pkgstore.KindPlugin, man.Slug)
		if m.Site != nil {
			m.Site.BumpSyncGen("packages")
		}

		prov := ProvenanceRecord{
			Origin:        req.Origin,
			RegistryID:    strings.TrimSpace(req.RegistryID),
			Slug:          loaded.Slug,
			Version:       loaded.Version,
			ZipSHA256:     actualZipSHA,
			CatalogGen:    req.CatalogGen,
			ContentDigest: rel.ContentHash,
			ReleaseID:     rel.ID,
			InstalledBy:   strings.TrimSpace(req.CreatedBy),
			InstalledAt:   installedAt,
			UpdatedAt:     now,
			Disclosures:   cloneDisclosures(req.Disclosures),
		}
		if m.beforeSaveProvenanceHook != nil {
			if hookErr := m.beforeSaveProvenanceHook(loaded.Slug); hookErr != nil {
				return nil, &PostSaveProvenanceError{
					Slug:    loaded.Slug,
					Version: loaded.Version,
					Storage: "pkgstore",
					Err:     hookErr,
				}
			}
		}
		if err := m.savePluginProvenance(ctx, loaded.Slug, prov); err != nil {
			return nil, &PostSaveProvenanceError{
				Slug:    loaded.Slug,
				Version: loaded.Version,
				Storage: "pkgstore",
				Err:     err,
			}
		}
		return &InstallResult{
			Manifest:   loaded,
			Storage:    "pkgstore",
			Provenance: prov,
		}, nil
	}

	if m.Config == nil || strings.TrimSpace(m.Config.PluginsDir) == "" {
		return nil, errors.New("plugins directory is not configured")
	}
	if err := pkgstore.InstallToFilesystemAtomic(files, m.Config.PluginsDir, man.Slug); err != nil {
		return nil, err
	}
	targetDir := filepath.Join(m.Config.PluginsDir, man.Slug)
	loaded, err := LoadManifest(targetDir)
	if err != nil {
		return nil, err
	}
	fileHashes, contentDigest, err := ComputeDirFileHashes(targetDir)
	if err != nil {
		return nil, &PostSaveProvenanceError{
			Slug:    loaded.Slug,
			Version: loaded.Version,
			Storage: "filesystem",
			Err:     err,
		}
	}
	prov := ProvenanceRecord{
		Origin:        req.Origin,
		RegistryID:    strings.TrimSpace(req.RegistryID),
		Slug:          loaded.Slug,
		Version:       loaded.Version,
		ZipSHA256:     actualZipSHA,
		CatalogGen:    req.CatalogGen,
		ContentDigest: contentDigest,
		FileHashes:    fileHashes,
		InstalledBy:   strings.TrimSpace(req.CreatedBy),
		InstalledAt:   installedAt,
		UpdatedAt:     now,
		Disclosures:   cloneDisclosures(req.Disclosures),
	}
	if m.beforeSaveProvenanceHook != nil {
		if hookErr := m.beforeSaveProvenanceHook(loaded.Slug); hookErr != nil {
			return nil, &PostSaveProvenanceError{
				Slug:    loaded.Slug,
				Version: loaded.Version,
				Storage: "filesystem",
				Err:     hookErr,
			}
		}
	}
	if err := m.savePluginProvenance(ctx, loaded.Slug, prov); err != nil {
		return nil, &PostSaveProvenanceError{
			Slug:    loaded.Slug,
			Version: loaded.Version,
			Storage: "filesystem",
			Err:     err,
		}
	}
	return &InstallResult{
		Manifest:   loaded,
		Storage:    "filesystem",
		Provenance: prov,
	}, nil
}

// RemoveManagedPlugin deletes a disabled, unmodified plugin installed via registry or CLI `-file`.
// In stateless mode, removal performs logical deactivation (DeactivateAll) without physically
// deleting content-addressed objects so concurrent reinstalls of the same archive remain safe.
// Native modules, bundled plugins, manually modified/unknown plugins, and enabled plugins are rejected.
// Plugin KV entries and plugin options are always preserved.
func (m *Manager) RemoveManagedPlugin(ctx context.Context, slug string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	slug = strings.TrimSpace(slug)
	if !validSlugRe.MatchString(slug) {
		return fmt.Errorf("invalid plugin slug %q", slug)
	}

	unlock, err := m.acquirePluginSlugLock(ctx, slug)
	if err != nil {
		return err
	}
	defer unlock()

	stored, hasRec, err := m.loadPluginProvenance(ctx, slug)
	if err != nil {
		return err
	}

	enabledSlugs, err := m.enabledSlugsStrict()
	if err != nil {
		return fmt.Errorf("read %s option: %w", enabledPluginsOptionKey, err)
	}
	if slices.Contains(enabledSlugs, slug) {
		return fmt.Errorf("%w: disable plugin %q before removing", ErrPluginEnabled, slug)
	}

	origin, modified, _, err := m.inspectPluginOriginWithRecord(slug, stored, hasRec)
	if err != nil {
		return err
	}
	if origin == "" {
		return fmt.Errorf("plugin %q is not installed", slug)
	}
	if modified {
		return fmt.Errorf("%w: plugin %q was modified outside managed flow and cannot be removed automatically", ErrPluginModified, slug)
	}
	if origin != OriginRegistry && origin != OriginLocalCLI {
		return fmt.Errorf("%w: plugin %q has origin %q (native, bundled, manual, and unknown plugins cannot be removed)", ErrPluginNotManaged, slug, origin)
	}

	if m.beforeRemoveDeleteHook != nil {
		m.beforeRemoveDeleteHook(slug)
	}

	if m.PkgStore != nil {
		// Logical removal: deactivate active/previous releases without touching content-addressed objects.
		if err := m.PkgStore.DeactivateAll(ctx, pkgstore.KindPlugin, slug); err != nil {
			return err
		}
		if m.Site != nil {
			m.Site.BumpSyncGen("packages")
		}
		if err := m.deletePluginProvenance(ctx, slug); err != nil {
			return &PostSaveProvenanceError{
				Slug:    slug,
				Version: "",
				Storage: "pkgstore",
				Err:     err,
			}
		}
		return nil
	}

	if m.Config == nil || strings.TrimSpace(m.Config.PluginsDir) == "" {
		return errors.New("plugins directory is not configured")
	}
	targetDir := filepath.Join(m.Config.PluginsDir, slug)
	if err := os.RemoveAll(targetDir); err != nil {
		return fmt.Errorf("remove plugin directory %q: %w", slug, err)
	}
	if err := m.deletePluginProvenance(ctx, slug); err != nil {
		return &PostSaveProvenanceError{
			Slug:    slug,
			Version: "",
			Storage: "filesystem",
			Err:     err,
		}
	}
	return nil
}

func validatePluginZipArchive(rawZip []byte) (map[string][]byte, *Manifest, error) {
	files, _, err := pkgstore.ExtractSafeZip(bytes.NewReader(rawZip), int64(len(rawZip)), "plugin.json")
	if err != nil {
		return nil, nil, err
	}

	var man Manifest
	if err := json.Unmarshal(files["plugin.json"], &man); err != nil {
		return nil, nil, fmt.Errorf("invalid plugin.json: %w", err)
	}
	if !validSlugRe.MatchString(man.Slug) {
		return nil, nil, fmt.Errorf("invalid plugin slug %q", man.Slug)
	}
	entry := strings.TrimSpace(man.Entry)
	if entry == "" {
		entry = "plugin.js"
	}
	if err := validatePluginRelativePath(entry); err != nil {
		return nil, nil, fmt.Errorf("invalid plugin entry: %w", err)
	}
	if _, ok := files[entry]; !ok {
		return nil, nil, fmt.Errorf("plugin entry file %q not found in zip archive", entry)
	}
	for _, mig := range man.Migrations {
		if err := validatePluginRelativePath(mig); err != nil {
			return nil, nil, fmt.Errorf("invalid plugin migration path: %w", err)
		}
	}
	if len(man.ReaderScopes) > 0 {
		if err := reader.ValidateManifestReaderScopes(man.ReaderScopes); err != nil {
			return nil, nil, fmt.Errorf("invalid plugin reader_scopes: %w", err)
		}
	}
	if err := man.ValidateCompatibility(); err != nil {
		return nil, nil, err
	}
	return files, &man, nil
}

func cloneDisclosures(d *Disclosures) *Disclosures {
	if d == nil {
		return nil
	}
	cp := &Disclosures{
		PersonalData: strings.TrimSpace(d.PersonalData),
	}
	if len(d.ExternalRequests) > 0 {
		cp.ExternalRequests = append([]string(nil), d.ExternalRequests...)
	}
	if len(d.RequiredServices) > 0 {
		cp.RequiredServices = append([]string(nil), d.RequiredServices...)
	}
	return cp
}
