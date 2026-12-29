package pkgstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/s3client"
)

const (
	StatusActive   = "active"
	StatusPrevious = "previous"
	StatusInactive = "inactive"
)

// Release describes a persisted package release record (without loading runtime_zip BLOB on listings).
type Release struct {
	ID                   string
	Kind                 string
	Slug                 string
	Version              string
	ContentHash          string
	SourceSHA256         string
	RuntimeFormatVersion int
	Manifest             *RuntimeManifest
	SourceKey            string
	AssetsPrefix         string
	Status               string
	CreatedBy            string
	CreatedAt            string
	UpdatedAt            string
}

// PublishInput holds validated package inputs ready for 3-tier stateless storage.
type PublishInput struct {
	Kind        string
	Slug        string
	Version     string
	SourceZip   []byte
	Files       map[string][]byte
	CreatedBy   string
	UploadLimit int // max parallel object storage uploads (default 8)
}

type cachedActiveMeta struct {
	gen string
	rel *Release // nil caches "no active release"
}

// Store manages 3-tier stateless package persistence (source.zip & assets in object storage,
// lightweight runtime.zip & generation metadata in DB, extracted runtime files in WorkDir).
type Store struct {
	db      *db.DB
	storage media.KeyedStorageDriver
	workDir string

	// SyncGenFunc optionally returns the current cross-instance packages generation token
	// (e.g. SiteService.SyncGen("packages")). When set, warm EnsureExtracted calls reuse
	// cached active release metadata and already-extracted runtime directories with zero DB BLOB reads.
	SyncGenFunc func() string

	mu              sync.Mutex
	cacheMu         sync.RWMutex
	activeMetaCache map[string]cachedActiveMeta
	blobReads       atomic.Int64
}

// NewStore creates a stateless package Store.
func NewStore(database *db.DB, storage media.KeyedStorageDriver, workDir string) *Store {
	return &Store{
		db:              database,
		storage:         storage,
		workDir:         workDir,
		activeMetaCache: make(map[string]cachedActiveMeta),
	}
}

// InvalidateMetaCache clears the in-process active release metadata cache.
func (s *Store) InvalidateMetaCache() {
	if s == nil {
		return
	}
	s.cacheMu.Lock()
	s.activeMetaCache = make(map[string]cachedActiveMeta)
	s.cacheMu.Unlock()
}

// BlobReadCount returns how many times runtime_zip BLOBs were fetched from the database (useful for diagnostics/tests).
func (s *Store) BlobReadCount() int64 {
	if s == nil {
		return 0
	}
	return s.blobReads.Load()
}

// Storage returns the underlying object storage driver.
func (s *Store) Storage() media.KeyedStorageDriver {
	if s == nil {
		return nil
	}
	return s.storage
}

// ErrActiveReleaseExists is returned by PublishNew when an active release already exists for (kind, slug).
var ErrActiveReleaseExists = errors.New("active package release already exists")

// PublishNew publishes a package release only if no active release currently exists for (kind, slug).
// It checks the active release under the store mutex immediately before staging and activating.
func (s *Store) PublishNew(ctx context.Context, in PublishInput) (*Release, error) {
	if s == nil || s.db == nil || s.storage == nil {
		return nil, errors.New("stateless package store is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateSlug(in.Slug); err != nil {
		return nil, err
	}

	// Pre-check before uploading artifacts to object storage.
	if existing, err := s.queryActiveMeta(ctx, in.Kind, in.Slug); err != nil {
		return nil, fmt.Errorf("check active release: %w", err)
	} else if existing != nil {
		return nil, fmt.Errorf("%w: %s/%s (%s)", ErrActiveReleaseExists, in.Kind, in.Slug, existing.Version)
	}

	rtFiles, pubAssets, previewAsset := ClassifyPackageFiles(in.Kind, in.Files)
	rtZip, manifest, contentHash, err := BuildRuntimeZip(in.Kind, in.Slug, in.Version, in.SourceZip, rtFiles, pubAssets, previewAsset)
	if err != nil {
		return nil, err
	}

	sourceRelKey := fmt.Sprintf("packages/%s/%s/%s/source.zip", PluralKind(in.Kind), in.Slug, contentHash)
	sourceKey, err := s.storage.PutObject(ctx, sourceRelKey, "application/zip", in.SourceZip)
	if err != nil {
		return nil, fmt.Errorf("upload source.zip: %w", err)
	}
	if _, err := s.storage.HeadObject(ctx, sourceKey); err != nil {
		return nil, fmt.Errorf("verify uploaded source.zip: %w", err)
	}

	assetsRelPrefix := PublicAssetRelPrefix(in.Kind, in.Slug, contentHash)
	assetsPrefix, err := s.uploadAssetsParallel(ctx, assetsRelPrefix, pubAssets, in.UploadLimit)
	if err != nil {
		return nil, fmt.Errorf("upload public assets: %w", err)
	}
	if assetsPrefix == "" {
		assetsPrefix = assetsRelPrefix
		if s3k, ok := s.storage.(*media.S3KeyedStorage); ok && s3k != nil && s3k.Prefix != "" {
			assetsPrefix = s3client.JoinKey(s3k.Prefix, assetsRelPrefix)
		}
	}

	if _, err := ExtractRuntimeZipToDir(rtZip, s.runtimeDir(in.Kind, in.Slug, contentHash)); err != nil {
		return nil, fmt.Errorf("verify runtime.zip extraction: %w", err)
	}

	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("encode runtime manifest: %w", err)
	}
	now := core.NowUTC()
	var userArg any
	if strings.TrimSpace(in.CreatedBy) != "" {
		userArg = strings.TrimSpace(in.CreatedBy)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, err := s.queryActiveMeta(ctx, in.Kind, in.Slug); err != nil {
		return nil, fmt.Errorf("re-check active release: %w", err)
	} else if existing != nil {
		return nil, fmt.Errorf("%w: %s/%s (%s)", ErrActiveReleaseExists, in.Kind, in.Slug, existing.Version)
	}

	stagedID := core.NewID()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO package_releases (
			id, kind, slug, version, content_hash, source_sha256,
			runtime_format_version, runtime_manifest_json, runtime_zip,
			source_key, assets_prefix, status, created_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(kind, slug, content_hash) DO NOTHING
	`, stagedID, in.Kind, in.Slug, manifest.Version, contentHash, manifest.SourceSHA256,
		manifest.FormatVersion, string(manifestJSON), rtZip,
		sourceKey, assetsPrefix, StatusInactive, userArg, now, now); err != nil {
		return nil, fmt.Errorf("stage package release: %w", err)
	}

	target, err := s.FindByHash(ctx, in.Kind, in.Slug, contentHash)
	if err != nil {
		return nil, fmt.Errorf("locate staged release: %w", err)
	}
	if target == nil {
		return nil, errors.New("staged package release missing after insert")
	}
	if target.Status == StatusActive {
		return nil, fmt.Errorf("%w: %s/%s (%s)", ErrActiveReleaseExists, in.Kind, in.Slug, target.Version)
	}
	if target.ID != stagedID {
		if _, err := s.db.ExecContext(ctx, `
			UPDATE package_releases
			SET version = ?, runtime_format_version = ?, runtime_manifest_json = ?, runtime_zip = ?,
			    source_key = ?, assets_prefix = ?, updated_at = ?
			WHERE id = ?
		`, manifest.Version, manifest.FormatVersion, string(manifestJSON), rtZip, sourceKey, assetsPrefix, now, target.ID); err != nil {
			return nil, fmt.Errorf("refresh staged release: %w", err)
		}
	}

	// Conditional activation: only promote target if no active row currently exists for (kind, slug).
	res, err := s.db.ExecContext(ctx, `
		UPDATE package_releases
		SET status = ?, updated_at = ?
		WHERE id = ? AND NOT EXISTS (
			SELECT 1 FROM package_releases WHERE kind = ? AND slug = ? AND status = ?
		)
	`, StatusActive, now, target.ID, in.Kind, in.Slug, StatusActive)
	if err != nil {
		return nil, fmt.Errorf("activate new package release: %w", err)
	}
	affected, raErr := res.RowsAffected()
	if raErr == nil && affected == 0 {
		return nil, fmt.Errorf("%w: %s/%s activated concurrently", ErrActiveReleaseExists, in.Kind, in.Slug)
	}

	s.InvalidateMetaCache()
	target.Version = manifest.Version
	target.RuntimeFormatVersion = manifest.FormatVersion
	target.Manifest = manifest
	target.SourceKey = sourceKey
	target.AssetsPrefix = assetsPrefix
	target.Status = StatusActive
	target.UpdatedAt = now
	return target, nil
}

// Publish builds runtime.zip, uploads source.zip and public assets to object storage,
// stages the release as inactive first, and then performs a single atomic SQL UPDATE
// to switch generations (preserving the existing active release if staging fails, and
// remaining portable across SQLite, MySQL, PostgreSQL, and libSQL/D1).
func (s *Store) Publish(ctx context.Context, in PublishInput) (*Release, error) {
	if s == nil || s.db == nil || s.storage == nil {
		return nil, errors.New("stateless package store is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateSlug(in.Slug); err != nil {
		return nil, err
	}

	rtFiles, pubAssets, previewAsset := ClassifyPackageFiles(in.Kind, in.Files)
	rtZip, manifest, contentHash, err := BuildRuntimeZip(in.Kind, in.Slug, in.Version, in.SourceZip, rtFiles, pubAssets, previewAsset)
	if err != nil {
		return nil, err
	}

	// 1. Upload unmodified source.zip to private packages/ prefix.
	sourceRelKey := fmt.Sprintf("packages/%s/%s/%s/source.zip", PluralKind(in.Kind), in.Slug, contentHash)
	sourceKey, err := s.storage.PutObject(ctx, sourceRelKey, "application/zip", in.SourceZip)
	if err != nil {
		return nil, fmt.Errorf("upload source.zip: %w", err)
	}
	if _, err := s.storage.HeadObject(ctx, sourceKey); err != nil {
		return nil, fmt.Errorf("verify uploaded source.zip: %w", err)
	}

	// 2. Upload public static assets under canonical plural path matching public CDN URLs.
	assetsRelPrefix := PublicAssetRelPrefix(in.Kind, in.Slug, contentHash)
	assetsPrefix, err := s.uploadAssetsParallel(ctx, assetsRelPrefix, pubAssets, in.UploadLimit)
	if err != nil {
		return nil, fmt.Errorf("upload public assets: %w", err)
	}
	if assetsPrefix == "" {
		assetsPrefix = assetsRelPrefix
		if s3k, ok := s.storage.(*media.S3KeyedStorage); ok && s3k != nil && s3k.Prefix != "" {
			assetsPrefix = s3client.JoinKey(s3k.Prefix, assetsRelPrefix)
		}
	}

	// 3. Verify runtime.zip extraction into WorkDir before touching DB.
	if _, err := ExtractRuntimeZipToDir(rtZip, s.runtimeDir(in.Kind, in.Slug, contentHash)); err != nil {
		return nil, fmt.Errorf("verify runtime.zip extraction: %w", err)
	}

	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("encode runtime manifest: %w", err)
	}

	now := core.NowUTC()
	var userArg any
	if strings.TrimSpace(in.CreatedBy) != "" {
		userArg = strings.TrimSpace(in.CreatedBy)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// 4. Stage release row as inactive first so any DB error leaves the current active release intact.
	// Using ON CONFLICT DO NOTHING makes concurrent publication of identical content across instances safe.
	stagedID := core.NewID()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO package_releases (
			id, kind, slug, version, content_hash, source_sha256,
			runtime_format_version, runtime_manifest_json, runtime_zip,
			source_key, assets_prefix, status, created_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(kind, slug, content_hash) DO NOTHING
	`, stagedID, in.Kind, in.Slug, manifest.Version, contentHash, manifest.SourceSHA256,
		manifest.FormatVersion, string(manifestJSON), rtZip,
		sourceKey, assetsPrefix, StatusInactive, userArg, now, now); err != nil {
		return nil, fmt.Errorf("stage package release: %w", err)
	}

	target, err := s.FindByHash(ctx, in.Kind, in.Slug, contentHash)
	if err != nil {
		return nil, fmt.Errorf("locate staged release: %w", err)
	}
	if target == nil {
		return nil, errors.New("staged package release missing after insert")
	}
	if target.Status == StatusActive {
		s.InvalidateMetaCache()
		return target, nil
	}

	// Refresh payload if an older inactive/previous record with the same hash was reused.
	if target.ID != stagedID {
		if _, err := s.db.ExecContext(ctx, `
			UPDATE package_releases
			SET version = ?, runtime_format_version = ?, runtime_manifest_json = ?, runtime_zip = ?,
			    source_key = ?, assets_prefix = ?, updated_at = ?
			WHERE id = ?
		`, manifest.Version, manifest.FormatVersion, string(manifestJSON), rtZip, sourceKey, assetsPrefix, now, target.ID); err != nil {
			return nil, fmt.Errorf("refresh staged release: %w", err)
		}
	}

	// 5. Single atomic SQL statement to promote target -> active, demote old active -> previous,
	// and archive old previous -> inactive without ever leaving zero active releases.
	if _, err := s.db.ExecContext(ctx, `
		UPDATE package_releases
		SET status = CASE
			WHEN id = ? THEN ?
			WHEN status = ? THEN ?
			WHEN status = ? THEN ?
			ELSE status
		END,
		updated_at = ?
		WHERE kind = ? AND slug = ? AND (id = ? OR status IN (?, ?))
	`, target.ID, StatusActive, StatusActive, StatusPrevious, StatusPrevious, StatusInactive,
		now, in.Kind, in.Slug, target.ID, StatusActive, StatusPrevious); err != nil {
		return nil, fmt.Errorf("activate package release: %w", err)
	}

	s.InvalidateMetaCache()
	target.Version = manifest.Version
	target.RuntimeFormatVersion = manifest.FormatVersion
	target.Manifest = manifest
	target.SourceKey = sourceKey
	target.AssetsPrefix = assetsPrefix
	target.Status = StatusActive
	target.UpdatedAt = now
	return target, nil
}

func (s *Store) uploadAssetsParallel(ctx context.Context, assetsRelPrefix string, assets map[string][]byte, concurrency int) (string, error) {
	if len(assets) == 0 {
		return "", nil
	}
	if concurrency <= 0 {
		concurrency = 8
	}
	if concurrency > len(assets) {
		concurrency = len(assets)
	}
	type job struct {
		rel  string
		data []byte
	}
	jobs := make(chan job, len(assets))
	for rel, data := range assets {
		jobs <- job{rel: rel, data: data}
	}
	close(jobs)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg          sync.WaitGroup
		errMu       sync.Mutex
		firstErr    error
		resolvedPfx string
	)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if ctx.Err() != nil {
					return
				}
				ct, ok := AssetContentType(j.rel)
				if !ok {
					ct = "application/octet-stream"
				}
				cleanRel := strings.TrimPrefix(j.rel, "/")
				relKey := assetsRelPrefix + "/" + cleanRel
				storedKey, err := s.storage.PutObject(ctx, relKey, ct, j.data)
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("put asset %s: %w", j.rel, err)
						cancel()
					}
					errMu.Unlock()
					return
				}
				if suffix := "/" + cleanRel; strings.HasSuffix(storedKey, suffix) {
					errMu.Lock()
					if resolvedPfx == "" {
						resolvedPfx = strings.TrimSuffix(storedKey, suffix)
					}
					errMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return resolvedPfx, firstErr
}

func (s *Store) runtimeDir(kind, slug, contentHash string) string {
	return filepath.Join(s.workDir, PluralKind(kind), slug, contentHash)
}

// FindByHash looks up a release by (kind, slug, contentHash) without loading runtime_zip.
func (s *Store) FindByHash(ctx context.Context, kind, slug, contentHash string) (*Release, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, kind, slug, version, content_hash, source_sha256,
		       runtime_format_version, runtime_manifest_json, source_key, assets_prefix,
		       status, created_by, created_at, updated_at
		FROM package_releases
		WHERE kind = ? AND slug = ? AND content_hash = ?
		LIMIT 1
	`, kind, slug, contentHash)
	rel, err := scanRelease(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rel, err
}

// GetActive returns the active release metadata for (kind, slug) without loading runtime_zip,
// or nil if none is active.
func (s *Store) GetActive(ctx context.Context, kind, slug string) (*Release, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	cacheKey := kind + ":" + slug
	if s.SyncGenFunc != nil {
		gen := s.SyncGenFunc()
		s.cacheMu.RLock()
		ent, ok := s.activeMetaCache[cacheKey]
		s.cacheMu.RUnlock()
		if ok && ent.gen == gen {
			return ent.rel, nil
		}
		rel, err := s.queryActiveMeta(ctx, kind, slug)
		if err != nil {
			return nil, err
		}
		s.cacheMu.Lock()
		if s.activeMetaCache == nil {
			s.activeMetaCache = make(map[string]cachedActiveMeta)
		}
		s.activeMetaCache[cacheKey] = cachedActiveMeta{gen: gen, rel: rel}
		s.cacheMu.Unlock()
		return rel, nil
	}
	return s.queryActiveMeta(ctx, kind, slug)
}

func (s *Store) queryActiveMeta(ctx context.Context, kind, slug string) (*Release, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, kind, slug, version, content_hash, source_sha256,
		       runtime_format_version, runtime_manifest_json, source_key, assets_prefix,
		       status, created_by, created_at, updated_at
		FROM package_releases
		WHERE kind = ? AND slug = ? AND status = ?
		LIMIT 1
	`, kind, slug, StatusActive)
	rel, err := scanRelease(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rel, err
}

// HasPrevious reports whether a previous release exists for rollback.
func (s *Store) HasPrevious(ctx context.Context, kind, slug string) bool {
	if s == nil || s.db == nil {
		return false
	}
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM package_releases WHERE kind = ? AND slug = ? AND status = ?`,
		kind, slug, StatusPrevious,
	).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

// ListActive returns all active releases for kind without loading runtime_zip BLOBs.
func (s *Store) ListActive(ctx context.Context, kind string) (out []*Release, err error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, slug, version, content_hash, source_sha256,
		       runtime_format_version, runtime_manifest_json, source_key, assets_prefix,
		       status, created_by, created_at, updated_at
		FROM package_releases
		WHERE kind = ? AND status = ?
		ORDER BY slug ASC
	`, kind, StatusActive)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	for rows.Next() {
		rel, scanErr := scanRelease(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, rel)
	}
	return out, rows.Err()
}

// EnsureExtracted resolves the active release for (kind, slug) and ensures its lightweight runtime bundle
// is extracted in WorkDir. On warm requests where the extraction marker matches the active release's
// RuntimeSHA256, it returns immediately without reading the runtime_zip BLOB from the database.
// Returns ("", nil, nil) when no active DB release exists (bundled fallback applies).
func (s *Store) EnsureExtracted(ctx context.Context, kind, slug string) (string, *Release, error) {
	if s == nil || s.db == nil {
		return "", nil, nil
	}
	rel, err := s.GetActive(ctx, kind, slug)
	if err != nil {
		return "", nil, fmt.Errorf("load active %s %q: %w", kind, slug, err)
	}
	if rel == nil {
		return "", nil, nil
	}
	if rel.RuntimeFormatVersion < 1 || rel.RuntimeFormatVersion > RuntimeFormatVersion {
		return "", nil, fmt.Errorf("unsupported runtime_format_version %d for %s %q", rel.RuntimeFormatVersion, kind, slug)
	}

	destDir := s.runtimeDir(kind, slug, rel.ContentHash)
	if rel.Manifest != nil && rel.Manifest.RuntimeSHA256 != "" {
		markerPath := filepath.Join(destDir, ".typedock-ready")
		if rawMarker, rErr := os.ReadFile(markerPath); rErr == nil && strings.TrimSpace(string(rawMarker)) == rel.Manifest.RuntimeSHA256 {
			return destDir, rel, nil
		}
	}

	// Cache miss (cold start or new generation): fetch runtime_zip BLOB once and extract.
	var runtimeZip []byte
	if err := s.db.QueryRowContext(ctx,
		`SELECT runtime_zip FROM package_releases WHERE id = ? LIMIT 1`,
		rel.ID,
	).Scan(&runtimeZip); err != nil {
		return "", nil, fmt.Errorf("fetch runtime_zip for %s %q: %w", kind, slug, err)
	}
	s.blobReads.Add(1)

	man, err := ExtractRuntimeZipToDir(runtimeZip, destDir)
	if err != nil {
		return "", nil, fmt.Errorf("extract runtime.zip for %s %q: %w", kind, slug, err)
	}
	rel.Manifest = man
	return destDir, rel, nil
}

// RollbackToPrevious promotes the previous release back to active and demotes the current active to previous
// in a single atomic SQL UPDATE statement.
func (s *Store) RollbackToPrevious(ctx context.Context, kind, slug string) (*Release, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("stateless package store is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		prevID     string
		prevHash   string
		prevFmt    int
		prevRTZip  []byte
		prevSrcKey string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT id, content_hash, runtime_format_version, runtime_zip, source_key
		FROM package_releases
		WHERE kind = ? AND slug = ? AND status = ?
		LIMIT 1
	`, kind, slug, StatusPrevious).Scan(&prevID, &prevHash, &prevFmt, &prevRTZip, &prevSrcKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("no previous release available for %s %q", kind, slug)
	}
	if err != nil {
		return nil, err
	}
	if prevFmt < 1 || prevFmt > RuntimeFormatVersion {
		return nil, fmt.Errorf("previous release has unsupported runtime_format_version %d", prevFmt)
	}
	if _, err := ExtractRuntimeZipToDir(prevRTZip, s.runtimeDir(kind, slug, prevHash)); err != nil {
		return nil, fmt.Errorf("verify previous release runtime: %w", err)
	}
	if s.storage != nil && prevSrcKey != "" {
		if _, err := s.storage.HeadObject(ctx, prevSrcKey); err != nil {
			return nil, fmt.Errorf("verify previous release source.zip: %w", err)
		}
	}

	now := core.NowUTC()
	if _, err := s.db.ExecContext(ctx, `
		UPDATE package_releases
		SET status = CASE
			WHEN id = ? THEN ?
			WHEN status = ? THEN ?
			ELSE status
		END,
		updated_at = ?
		WHERE kind = ? AND slug = ? AND (id = ? OR status = ?)
	`, prevID, StatusActive, StatusActive, StatusPrevious, now, kind, slug, prevID, StatusActive); err != nil {
		return nil, err
	}
	s.InvalidateMetaCache()
	return s.GetActive(ctx, kind, slug)
}

// RestoreBundled atomically deactivates DB overrides for (kind, slug) so the image-bundled version takes effect.
func (s *Store) RestoreBundled(ctx context.Context, kind, slug string) error {
	if s == nil || s.db == nil {
		return errors.New("stateless package store is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := core.NowUTC()
	if _, err := s.db.ExecContext(ctx, `
		UPDATE package_releases
		SET status = CASE
			WHEN status = ? THEN ?
			WHEN status = ? THEN ?
			ELSE status
		END,
		updated_at = ?
		WHERE kind = ? AND slug = ? AND status IN (?, ?)
	`, StatusActive, StatusPrevious, StatusPrevious, StatusInactive, now, kind, slug, StatusActive, StatusPrevious); err != nil {
		return err
	}
	s.InvalidateMetaCache()
	return nil
}

// DeactivateAll marks all active and previous releases for (kind, slug) as inactive so the
// package immediately disappears from discovery and cold restarts before physical artifact deletion.
func (s *Store) DeactivateAll(ctx context.Context, kind, slug string) error {
	if s == nil || s.db == nil {
		return errors.New("stateless package store is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := core.NowUTC()
	if _, err := s.db.ExecContext(ctx, `
		UPDATE package_releases
		SET status = ?, updated_at = ?
		WHERE kind = ? AND slug = ? AND status IN (?, ?)
	`, StatusInactive, now, kind, slug, StatusActive, StatusPrevious); err != nil {
		return fmt.Errorf("deactivate releases for %s/%s: %w", kind, slug, err)
	}
	s.InvalidateMetaCache()
	return nil
}

// PurgeInactiveReleases physically deletes inactive release rows, their object storage source.zip
// and public assets, and extracted WorkDir caches for (kind, slug).
// Active releases are never touched; call DeactivateAll first to remove a package completely.
func (s *Store) PurgeInactiveReleases(ctx context.Context, kind, slug string) (purged int, err error) {
	if s == nil || s.db == nil {
		return 0, errors.New("stateless package store is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, slug, version, content_hash, source_sha256,
		       runtime_format_version, runtime_manifest_json, source_key, assets_prefix,
		       status, created_by, created_at, updated_at
		FROM package_releases
		WHERE kind = ? AND slug = ? AND status = ?
	`, kind, slug, StatusInactive)
	if err != nil {
		return 0, fmt.Errorf("query inactive releases: %w", err)
	}
	var targets []*Release
	for rows.Next() {
		rel, scanErr := scanRelease(rows)
		if scanErr != nil {
			return 0, errors.Join(scanErr, rows.Close())
		}
		targets = append(targets, rel)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}

	var firstErr error
	for _, rel := range targets {
		objErr := s.deleteReleaseObjects(ctx, rel)
		if objErr != nil {
			if firstErr == nil {
				firstErr = objErr
			}
			continue
		}
		if _, delErr := s.db.ExecContext(ctx, `DELETE FROM package_releases WHERE id = ? AND status = ?`, rel.ID, StatusInactive); delErr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("delete release row %s: %w", rel.ID, delErr)
			}
			continue
		}
		if rmErr := os.RemoveAll(s.runtimeDir(kind, slug, rel.ContentHash)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = fmt.Errorf("remove workdir cache: %w", rmErr)
			}
		}
		purged++
	}
	s.InvalidateMetaCache()
	return purged, firstErr
}

func (s *Store) deleteReleaseObjects(ctx context.Context, rel *Release) error {
	if s.storage == nil || rel == nil {
		return nil
	}
	if rel.SourceKey != "" {
		if err := s.storage.DeleteObject(ctx, rel.SourceKey); err != nil && !errors.Is(err, s3client.ErrNotFound) {
			return fmt.Errorf("delete source.zip %s: %w", rel.SourceKey, err)
		}
	}
	if rel.Manifest != nil && rel.AssetsPrefix != "" {
		prefix := strings.TrimRight(rel.AssetsPrefix, "/")
		for _, asset := range rel.Manifest.PublicAssets {
			key := prefix + "/" + strings.TrimLeft(asset.Path, "/")
			if err := s.storage.DeleteObject(ctx, key); err != nil && !errors.Is(err, s3client.ErrNotFound) {
				return fmt.Errorf("delete asset %s: %w", key, err)
			}
		}
	}
	return nil
}

// RebuildRuntime downloads source.zip from object storage and regenerates runtime.zip
// using the current RuntimeFormatVersion (for long-term cross-version upgrades).
func (s *Store) RebuildRuntime(ctx context.Context, kind, slug string) (int, error) {
	if s == nil || s.db == nil || s.storage == nil {
		return 0, errors.New("stateless package store is not configured")
	}
	var conds []string
	var args []any
	conds = append(conds, `status IN (?, ?)`)
	args = append(args, StatusActive, StatusPrevious)
	if strings.TrimSpace(kind) != "" {
		conds = append(conds, `kind = ?`)
		args = append(args, strings.TrimSpace(kind))
	}
	if strings.TrimSpace(slug) != "" {
		conds = append(conds, `slug = ?`)
		args = append(args, strings.TrimSpace(slug))
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, slug, version, content_hash, source_sha256,
		       runtime_format_version, runtime_manifest_json, source_key, assets_prefix,
		       status, created_by, created_at, updated_at
		FROM package_releases
		WHERE `+strings.Join(conds, " AND "), args...)
	if err != nil {
		return 0, err
	}
	var targets []*Release
	for rows.Next() {
		rel, scanErr := scanRelease(rows)
		if scanErr != nil {
			return 0, errors.Join(scanErr, rows.Close())
		}
		targets = append(targets, rel)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}

	rebuilt := 0
	for _, rel := range targets {
		if rel.SourceKey == "" {
			return rebuilt, fmt.Errorf("release %s/%s (%s) has no source_key", rel.Kind, rel.Slug, rel.ContentHash)
		}
		stream, openErr := s.storage.OpenObject(ctx, rel.SourceKey, s3client.OpenOptions{})
		if openErr != nil {
			return rebuilt, fmt.Errorf("fetch source.zip for %s/%s: %w", rel.Kind, rel.Slug, openErr)
		}
		var buf bytes.Buffer
		_, copyErr := buf.ReadFrom(stream.Body)
		closeErr := stream.Body.Close()
		if copyErr != nil || closeErr != nil {
			return rebuilt, fmt.Errorf("read source.zip for %s/%s: %w", rel.Kind, rel.Slug, errors.Join(copyErr, closeErr))
		}
		srcBytes := buf.Bytes()

		reqManifest := manifestFileForKind(rel.Kind)
		files, _, extErr := ExtractSafeZip(bytes.NewReader(srcBytes), int64(len(srcBytes)), reqManifest)
		if extErr != nil {
			return rebuilt, fmt.Errorf("validate source.zip for %s/%s: %w", rel.Kind, rel.Slug, extErr)
		}
		rtFiles, pubAssets, previewAsset := ClassifyPackageFiles(rel.Kind, files)
		rtZip, man, _, buildErr := BuildRuntimeZip(rel.Kind, rel.Slug, rel.Version, srcBytes, rtFiles, pubAssets, previewAsset)
		if buildErr != nil {
			return rebuilt, fmt.Errorf("rebuild runtime.zip for %s/%s: %w", rel.Kind, rel.Slug, buildErr)
		}
		manJSON, mErr := json.Marshal(man)
		if mErr != nil {
			return rebuilt, mErr
		}
		if _, updErr := s.db.ExecContext(ctx, `
			UPDATE package_releases
			SET runtime_format_version = ?, runtime_manifest_json = ?, runtime_zip = ?, updated_at = ?
			WHERE id = ?
		`, man.FormatVersion, string(manJSON), rtZip, core.NowUTC(), rel.ID); updErr != nil {
			return rebuilt, fmt.Errorf("update rebuilt runtime for %s/%s: %w", rel.Kind, rel.Slug, updErr)
		}
		rebuilt++
	}
	s.InvalidateMetaCache()
	return rebuilt, nil
}

// ServePublicAsset serves an authorized published package asset under /assets/{kindPlural}/{slug}/{hash}/{rel...}.
// Only assets listed in the release's runtime manifest are served; arbitrary keys and source.zip are never exposed.
func (s *Store) ServePublicAsset(w http.ResponseWriter, r *http.Request, kindPlural, slug, contentHash, relAsset string) {
	if s == nil || s.storage == nil {
		http.NotFound(w, r)
		return
	}
	kind := singularKind(kindPlural)
	if kind == "" || ValidateSlug(slug) != nil || contentHash == "" {
		http.NotFound(w, r)
		return
	}
	rel, err := s.FindByHash(r.Context(), kind, slug, contentHash)
	if err != nil || rel == nil || rel.Manifest == nil {
		http.NotFound(w, r)
		return
	}
	if rel.Status != StatusActive && rel.Status != StatusPrevious {
		http.NotFound(w, r)
		return
	}
	assetEntry, ok := rel.Manifest.LookupPublicAsset(relAsset)
	if !ok {
		http.NotFound(w, r)
		return
	}
	key := strings.TrimRight(rel.AssetsPrefix, "/") + "/" + strings.TrimLeft(assetEntry.Path, "/")
	media.StreamObjectResponse(
		w, r, s.storage, key, assetEntry.ContentType, path.Base(assetEntry.Path),
		"public, max-age=31536000, immutable", false,
	)
}

// ServeActiveAsset serves an authorized asset for the currently active release (used as compatibility fallback
// for /themes/{slug}/assets/{rel...} when a custom theme references {{ theme.url }}/assets/...).
func (s *Store) ServeActiveAsset(w http.ResponseWriter, r *http.Request, kind, slug, relAsset string) bool {
	if s == nil || s.storage == nil || ValidateSlug(slug) != nil {
		return false
	}
	rel, err := s.GetActive(r.Context(), kind, slug)
	if err != nil || rel == nil || rel.Manifest == nil {
		return false
	}
	assetEntry, ok := rel.Manifest.LookupPublicAsset(relAsset)
	if !ok {
		return false
	}
	key := strings.TrimRight(rel.AssetsPrefix, "/") + "/" + strings.TrimLeft(assetEntry.Path, "/")
	media.StreamObjectResponse(
		w, r, s.storage, key, assetEntry.ContentType, path.Base(assetEntry.Path),
		"public, max-age=3600", false,
	)
	return true
}

func singularKind(plural string) string {
	switch plural {
	case "themes", "theme":
		return KindTheme
	case "plugins", "plugin":
		return KindPlugin
	case "embeds", "embed":
		return KindEmbed
	default:
		return ""
	}
}

func manifestFileForKind(kind string) string {
	switch kind {
	case KindTheme:
		return "theme.json"
	case KindPlugin:
		return "plugin.json"
	case KindEmbed:
		return "embed.json"
	default:
		return ""
	}
}

func scanRelease(scanner interface{ Scan(dest ...any) error }) (*Release, error) {
	var (
		rel          Release
		manifestJSON string
		createdBy    sql.NullString
	)
	err := scanner.Scan(
		&rel.ID, &rel.Kind, &rel.Slug, &rel.Version, &rel.ContentHash, &rel.SourceSHA256,
		&rel.RuntimeFormatVersion, &manifestJSON, &rel.SourceKey, &rel.AssetsPrefix,
		&rel.Status, &createdBy, &rel.CreatedAt, &rel.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	rel.CreatedBy = createdBy.String
	if strings.TrimSpace(manifestJSON) != "" {
		var man RuntimeManifest
		if uErr := json.Unmarshal([]byte(manifestJSON), &man); uErr == nil {
			rel.Manifest = &man
		}
	}
	return &rel, nil
}
