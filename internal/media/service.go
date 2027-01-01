package media

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

// ImageOptimizerHook is invoked during Upload for optimizable static raster images
// (JPEG, PNG, static WebP) after validation and before persisting to storage.
type ImageOptimizerHook func(ctx context.Context, data []byte, mimeType string) (*OptimizeResult, error)

// RemoteStorageDriver allows plugins (e.g. cloud-storage S3/R2) to offload uploaded media.
// Returning ("", nil) from Put signals that remote storage is not configured and local storage should be kept.
type RemoteStorageDriver interface {
	Put(relPath, contentType string, data []byte) (publicURL string, err error)
	Delete(storedPath string) error
}

type Item struct {
	Tags             []string  `json:"tags,omitempty"`
	Variants         []Variant `json:"variants,omitempty"`
	ID               string    `json:"id"`
	Path             string    `json:"path"`
	URL              string    `json:"url"`
	CanonicalURL     string    `json:"canonical_url,omitempty"`
	ThumbnailURL     string    `json:"thumbnail_url"`
	OriginalFilename string    `json:"original_filename"`
	MimeType         string    `json:"mime_type"`
	FileSize         int64     `json:"file_size"`
	Width            int       `json:"width"`
	Height           int       `json:"height"`
	AltText          string    `json:"alt_text"`
	Caption          string    `json:"caption"`
	Folder           string    `json:"folder"`
	UploadedBy       string    `json:"uploaded_by"`
	StorageDriver    string    `json:"storage_driver,omitempty"`
	StorageKey       string    `json:"storage_key,omitempty"`
	CreatedAt        string    `json:"created_at"`
}

const mediaSelectCols = `id, path, original_filename, mime_type, file_size, width, height, alt_text, caption, folder, thumbnails, uploaded_by, storage_driver, storage_key, created_at`

var allowedMimeExt = map[string]string{
	"image/jpeg":               ".jpg",
	"image/png":                ".png",
	"image/gif":                ".gif",
	"image/webp":               ".webp",
	"image/x-icon":             ".ico",
	"image/vnd.microsoft.icon": ".ico",
	"application/pdf":          ".pdf",
	"audio/mpeg":               ".mp3",
	"video/mp4":                ".mp4",
	"text/plain":               ".txt",
}

type Service struct {
	db         *db.DB
	uploadsDir string
	maxBytes   int64

	mu            sync.RWMutex
	optimizerHook ImageOptimizerHook
	storageDriver RemoteStorageDriver
	keyedDriver   KeyedStorageDriver
	stateless     bool
	workDir       string
	mediaBaseURL  string
}

func NewService(database *db.DB, uploadsDir string, maxBytes int64) *Service {
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	return &Service{db: database, uploadsDir: uploadsDir, maxBytes: maxBytes}
}

// ConfigureStateless binds the environment-managed object storage driver, temporary work dir,
// and optional CDN base URL. In stateless mode, plugins cannot override or clear the storage driver.
func (s *Service) ConfigureStateless(drv KeyedStorageDriver, workDir, mediaBaseURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stateless = true
	s.keyedDriver = drv
	s.workDir = workDir
	s.mediaBaseURL = strings.TrimRight(strings.TrimSpace(mediaBaseURL), "/")
}

// SetMediaBaseURL updates the optional CDN base URL used to render public media URLs.
func (s *Service) SetMediaBaseURL(mediaBaseURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mediaBaseURL = strings.TrimRight(strings.TrimSpace(mediaBaseURL), "/")
}

// MediaBaseURL returns the configured CDN base URL (empty if serving from the app origin).
func (s *Service) MediaBaseURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mediaBaseURL
}

// KeyedStorage returns the environment-configured KeyedStorageDriver when active.
func (s *Service) KeyedStorage() KeyedStorageDriver {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.keyedDriver
}

// IsStateless reports whether this media service is managed by stateless environment storage.
func (s *Service) IsStateless() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stateless
}

// SetOptimizerHook registers or clears (nil) the automatic post-upload image optimization hook.
func (s *Service) SetOptimizerHook(fn ImageOptimizerHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.optimizerHook = fn
}

// SetStorageDriver registers or clears (nil) the remote media storage driver.
// In stateless mode, environment storage is authoritative and plugin calls are ignored.
func (s *Service) SetStorageDriver(drv RemoteStorageDriver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stateless {
		return
	}
	s.storageDriver = drv
}

// Upload validates, sniffs MIME, checks image safety bounds, optionally optimizes & generates thumbnails,
// persists to active storage (local / S3 / stateless object storage), and records metadata.
func (s *Service) Upload(origFilename string, r io.Reader, uploadedBy string, basePath string) (*Item, error) {
	return s.UploadContext(context.Background(), origFilename, r, uploadedBy, basePath)
}

// UploadContext is like Upload with caller context propagation for timeouts and cancellation.
func (s *Service) UploadContext(ctx context.Context, origFilename string, r io.Reader, uploadedBy string, basePath string) (*Item, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	limited := io.LimitReader(r, s.maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, &UploadError{
				StatusCode: http.StatusRequestEntityTooLarge,
				Message:    fmt.Sprintf("file exceeds maximum size of %d bytes", s.maxBytes),
				Err:        err,
			}
		}
		return nil, fmt.Errorf("read upload: %w", err)
	}
	if int64(len(data)) > s.maxBytes {
		return nil, &UploadError{
			StatusCode: http.StatusRequestEntityTooLarge,
			Message:    fmt.Sprintf("file exceeds maximum size of %d bytes", s.maxBytes),
		}
	}
	if len(data) == 0 {
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "empty file",
		}
	}

	mimeType := sniffUploadMIME(origFilename, data)
	ext, ok := allowedMimeExt[mimeType]
	if !ok {
		return nil, &UploadError{
			StatusCode: http.StatusUnsupportedMediaType,
			Message:    fmt.Sprintf("unsupported file type %q", mimeType),
		}
	}

	var width, height int
	var animated bool
	if strings.HasPrefix(mimeType, "image/") {
		imgVal, valErr := ValidateImageData(ctx, mimeType, data)
		if valErr != nil {
			return nil, valErr
		}
		width = imgVal.Width
		height = imgVal.Height
		animated = imgVal.Animated
	}

	s.mu.RLock()
	optHook := s.optimizerHook
	storageDrv := s.storageDriver
	keyedDrv := s.keyedDriver
	isStateless := s.stateless
	mediaBaseURL := s.mediaBaseURL
	s.mu.RUnlock()

	var pendingVariants []OptimizedVariantFile
	if optHook != nil && !animated && (mimeType == "image/jpeg" || mimeType == "image/png" || mimeType == "image/webp") {
		optCtx, cancel := context.WithTimeout(ctx, DefaultImageProcessTimeout)
		optRes, optErr := optHook(optCtx, data, mimeType)
		cancel()
		if optErr != nil {
			return nil, optErr
		}
		if optRes != nil {
			if optRes.Modified && len(optRes.Data) > 0 {
				data = optRes.Data
				if optRes.Width > 0 {
					width = optRes.Width
				}
				if optRes.Height > 0 {
					height = optRes.Height
				}
				if optRes.MimeType != "" && optRes.Ext != "" {
					mimeType = optRes.MimeType
					ext = optRes.Ext
				}
			}
			pendingVariants = optRes.Variants
		}
	}

	id := core.NewID()
	now := time.Now().UTC()
	subDir := now.Format("2006/01")
	relPath := subDir + "/" + id + ext

	var (
		dbPath            = relPath
		storageDriverName = "local"
		storageKey        = ""
		canonicalURL      = core.MediaPublicURL("", basePath, "/uploads/"+relPath)
		publicURL         = core.MediaPublicURL(mediaBaseURL, basePath, "/uploads/"+relPath)
		savedVariants     []Variant
		createdLocal      []string
		createdKeyed      []string
		createdRemote     []string
	)

	cleanupUploads := func() {
		for _, p := range createdLocal {
			if rmErr := os.Remove(p); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Warn("cleanup local upload failed", "path", p, "err", rmErr)
			}
		}
		if keyedDrv != nil {
			for _, k := range createdKeyed {
				if delErr := keyedDrv.DeleteObject(context.Background(), k); delErr != nil {
					slog.Warn("cleanup orphan object failed", "key", k, "err", delErr)
				}
			}
		}
		if storageDrv != nil {
			for _, u := range createdRemote {
				if delErr := storageDrv.Delete(u); delErr != nil {
					slog.Warn("cleanup orphan remote media failed", "url", u, "err", delErr)
				}
			}
		}
	}

	if isStateless {
		if keyedDrv == nil {
			return nil, errors.New("stateless object storage is not configured")
		}
		key, putErr := keyedDrv.PutObject(ctx, "uploads/"+relPath, mimeType, data)
		if putErr != nil {
			return nil, fmt.Errorf("object storage upload: %w", putErr)
		}
		if strings.TrimSpace(key) == "" {
			return nil, errors.New("object storage returned empty key")
		}
		createdKeyed = append(createdKeyed, key)
		storageDriverName = keyedDrv.DriverName()
		storageKey = key

		for _, pv := range pendingVariants {
			varRel := subDir + "/" + id + pv.Suffix + pv.Ext
			vKey, vErr := keyedDrv.PutObject(ctx, "uploads/"+varRel, pv.MimeType, pv.Data)
			if vErr != nil {
				cleanupUploads()
				return nil, fmt.Errorf("object storage variant upload (%s): %w", pv.Name, vErr)
			}
			if strings.TrimSpace(vKey) == "" {
				cleanupUploads()
				return nil, fmt.Errorf("object storage returned empty key for variant %s", pv.Name)
			}
			createdKeyed = append(createdKeyed, vKey)
			savedVariants = append(savedVariants, Variant{
				Name:       pv.Name,
				Path:       varRel,
				StorageKey: vKey,
				MimeType:   pv.MimeType,
				Width:      pv.Width,
				Height:     pv.Height,
				FileSize:   int64(len(pv.Data)),
			})
		}
	} else {
		useRemote := false
		if storageDrv != nil {
			remoteURL, putErr := storageDrv.Put("uploads/"+relPath, mimeType, data)
			if putErr != nil {
				return nil, fmt.Errorf("cloud storage upload: %w", putErr)
			}
			if remoteURL != "" {
				useRemote = true
				createdRemote = append(createdRemote, remoteURL)
				dbPath = remoteURL
				publicURL = remoteURL
				canonicalURL = remoteURL
				storageDriverName = "remote_url"

				for _, pv := range pendingVariants {
					varRel := subDir + "/" + id + pv.Suffix + pv.Ext
					varRemoteURL, vErr := storageDrv.Put("uploads/"+varRel, pv.MimeType, pv.Data)
					if vErr != nil {
						cleanupUploads()
						return nil, fmt.Errorf("cloud storage variant upload (%s): %w", pv.Name, vErr)
					}
					if varRemoteURL == "" {
						cleanupUploads()
						return nil, fmt.Errorf("cloud storage returned empty URL for variant %s", pv.Name)
					}
					createdRemote = append(createdRemote, varRemoteURL)
					savedVariants = append(savedVariants, Variant{
						Name:     pv.Name,
						Path:     varRemoteURL,
						MimeType: pv.MimeType,
						Width:    pv.Width,
						Height:   pv.Height,
						FileSize: int64(len(pv.Data)),
					})
				}
			}
		}

		if !useRemote {
			targetDir := filepath.Join(s.uploadsDir, filepath.FromSlash(subDir))
			if err := os.MkdirAll(targetDir, 0o755); err != nil {
				return nil, fmt.Errorf("create upload dir: %w", err)
			}
			fullPath := filepath.Join(s.uploadsDir, filepath.FromSlash(relPath))
			if err := os.WriteFile(fullPath, data, 0o644); err != nil {
				return nil, fmt.Errorf("write upload file: %w", err)
			}
			createdLocal = append(createdLocal, fullPath)

			for _, pv := range pendingVariants {
				varRel := subDir + "/" + id + pv.Suffix + pv.Ext
				varFull := filepath.Join(s.uploadsDir, filepath.FromSlash(varRel))
				if err := os.WriteFile(varFull, pv.Data, 0o644); err != nil {
					cleanupUploads()
					return nil, fmt.Errorf("write upload variant (%s): %w", pv.Name, err)
				}
				createdLocal = append(createdLocal, varFull)
				savedVariants = append(savedVariants, Variant{
					Name:     pv.Name,
					Path:     varRel,
					MimeType: pv.MimeType,
					Width:    pv.Width,
					Height:   pv.Height,
					FileSize: int64(len(pv.Data)),
				})
			}
		}
	}

	cleanOrig := filepath.Base(strings.TrimSpace(origFilename))
	if cleanOrig == "" || cleanOrig == "." {
		cleanOrig = id + ext
	}
	var wArg, hArg, userArg, thumbsArg any
	if width > 0 {
		wArg = width
	}
	if height > 0 {
		hArg = height
	}
	if uploadedBy != "" {
		userArg = uploadedBy
	}
	thumbsJSON := MarshalVariants(savedVariants)
	if thumbsJSON != "" {
		thumbsArg = thumbsJSON
	}

	createdAt := core.FormatTime(now)
	_, err = s.db.Exec(`
		INSERT INTO media (id, path, original_filename, mime_type, file_size, width, height, folder, thumbnails, uploaded_by, storage_driver, storage_key, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, '/', ?, ?, ?, ?, ?)
	`, id, dbPath, cleanOrig, mimeType, int64(len(data)), wArg, hArg, thumbsArg, userArg, storageDriverName, storageKey, createdAt)
	if err != nil {
		cleanupUploads()
		return nil, fmt.Errorf("insert media row: %w", err)
	}

	resolvedVariants := UnmarshalVariants(thumbsJSON, mediaBaseURL, basePath)
	item := &Item{
		ID:               id,
		Path:             dbPath,
		URL:              publicURL,
		CanonicalURL:     canonicalURL,
		OriginalFilename: cleanOrig,
		MimeType:         mimeType,
		FileSize:         int64(len(data)),
		Width:            width,
		Height:           height,
		Folder:           "/",
		UploadedBy:       uploadedBy,
		StorageDriver:    storageDriverName,
		StorageKey:       storageKey,
		Variants:         resolvedVariants,
		CreatedAt:        createdAt,
	}
	item.ThumbnailURL = ResolveThumbnailURL(item)
	return item, nil
}

func sniffUploadMIME(origFilename string, data []byte) string {
	sniff := data
	if len(sniff) > 512 {
		sniff = sniff[:512]
	}
	mimeType := http.DetectContentType(sniff)
	if idx := strings.Index(mimeType, ";"); idx >= 0 {
		mimeType = strings.TrimSpace(mimeType[:idx])
	}
	// Detect WebP explicitly (RIFF....WEBP)
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		mimeType = "image/webp"
	}
	// Detect ICO explicitly (ICONDIR header: 00 00 01 00 + non-zero count)
	if len(data) >= 6 && data[0] == 0x00 && data[1] == 0x00 && data[2] == 0x01 && data[3] == 0x00 && (data[4] != 0x00 || data[5] != 0x00) {
		mimeType = "image/x-icon"
	}
	// Classify SVG explicitly so bare "<svg..." or "<?xml ...><svg..." uploads are never accepted as text/plain (XSS safety).
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(sniff, []byte{0xEF, 0xBB, 0xBF}))
	lowerSniff := strings.ToLower(string(trimmed))
	if strings.EqualFold(filepath.Ext(origFilename), ".svg") ||
		strings.HasPrefix(lowerSniff, "<svg") ||
		(strings.HasPrefix(lowerSniff, "<?xml") && strings.Contains(lowerSniff, "<svg")) {
		mimeType = "image/svg+xml"
	}
	return mimeType
}

func (s *Service) List(query, mediaType string, limit, offset int, basePath string) ([]*Item, int, error) {
	return s.ListForLocale(query, mediaType, "", limit, offset, basePath)
}

func (s *Service) ListForLocale(query, mediaType, locale string, limit, offset int, basePath string) ([]*Item, int, error) {
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	if offset < 0 {
		offset = 0
	}

	var conds []string
	var args []any
	if locale != "" {
		conds = append(conds, `(EXISTS (SELECT 1 FROM media_tags mt WHERE mt.media_id = media.id AND mt.tag = ?) OR
			NOT EXISTS (SELECT 1 FROM media_tags mt WHERE mt.media_id = media.id AND mt.tag LIKE 'lang:%'))`)
		args = append(args, "lang:"+locale)
	}
	if mediaType == "image" {
		conds = append(conds, `mime_type LIKE 'image/%'`)
	}
	if q := strings.TrimSpace(query); q != "" {
		like := "%" + q + "%"
		conds = append(conds, `(original_filename LIKE ? OR alt_text LIKE ?)`)
		args = append(args, like, like)
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}

	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM media`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := s.db.Query(
		`SELECT `+mediaSelectCols+` FROM media`+
			where+fmt.Sprintf(` ORDER BY created_at DESC LIMIT %d OFFSET %d`, limit, offset),
		args...,
	)
	if err != nil {
		return nil, 0, err
	}
	var out []*Item
	for rows.Next() {
		it, scanErr := s.scanMedia(rows, basePath)
		if scanErr != nil {
			return nil, 0, errors.Join(scanErr, rows.Close())
		}
		out = append(out, it)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (s *Service) GetByID(id, basePath string) (*Item, error) {
	row := s.db.QueryRow(`
		SELECT `+mediaSelectCols+`
		FROM media WHERE id = ? LIMIT 1
	`, id)
	it, err := s.scanMedia(row, basePath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := s.loadItemTags(it); err != nil {
		return nil, err
	}
	return it, nil
}

// FindByRelPath looks up a registered media record by its relative upload path (e.g. "2026/12/<id>.webp").
// It extracts the media ID from the filename and performs an indexed primary-key lookup first
// (avoiding full table scans on media.path across SQLite, MySQL, PostgreSQL, and libSQL),
// verifying the stored path matches before returning.
func (s *Service) FindByRelPath(relPath, basePath string) (*Item, error) {
	clean := strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(relPath), `\`, "/"), "/")
	if clean == "" || strings.Contains(clean, "..") {
		return nil, nil
	}
	base := filepath.Base(clean)
	if candidateID := strings.TrimSuffix(base, filepath.Ext(base)); candidateID != "" && candidateID != "." {
		row := s.db.QueryRow(`
			SELECT `+mediaSelectCols+`
			FROM media WHERE id = ? LIMIT 1
		`, candidateID)
		it, err := s.scanMedia(row, basePath)
		if err == nil && it != nil && strings.TrimLeft(it.Path, "/") == clean {
			return it, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	row := s.db.QueryRow(`
		SELECT `+mediaSelectCols+`
		FROM media WHERE path = ? LIMIT 1
	`, clean)
	it, err := s.scanMedia(row, basePath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// FindByRelPaths batch-resolves registered media records for a slice of upload references:
// either relative upload paths (e.g. "2026/12/<id>.webp") or standard-mode S3/R2 remote URLs
// (e.g. "https://cdn.example.com/uploads/2026/12/<id>.webp"). Uses indexed primary-key lookups
// to avoid N+1 queries and ignores unrelated external URLs.
func (s *Service) FindByRelPaths(relPaths []string, basePath string) (map[string]*Item, error) {
	result := make(map[string]*Item)
	if len(relPaths) == 0 {
		return result, nil
	}

	wantRel := make(map[string]struct{}, len(relPaths))
	wantAbs := make(map[string]struct{}, len(relPaths))
	idSet := make(map[string]struct{}, len(relPaths))
	ids := make([]string, 0, len(relPaths))
	for _, raw := range relPaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.Contains(trimmed, "..") {
			continue
		}
		if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
			wantAbs[trimmed] = struct{}{}
			if candidateID, _ := ExtractMediaIDFromRelPath(trimmed); candidateID != "" {
				if _, seen := idSet[candidateID]; !seen {
					idSet[candidateID] = struct{}{}
					ids = append(ids, candidateID)
				}
			}
			continue
		}
		clean := strings.TrimLeft(strings.ReplaceAll(trimmed, `\`, "/"), "/")
		clean = strings.TrimPrefix(clean, "uploads/")
		if clean == "" {
			continue
		}
		wantRel[clean] = struct{}{}
		if candidateID, _ := ExtractMediaIDFromRelPath(clean); candidateID != "" {
			if _, seen := idSet[candidateID]; !seen {
				idSet[candidateID] = struct{}{}
				ids = append(ids, candidateID)
			}
		}
	}
	if len(ids) == 0 {
		return result, nil
	}

	mediaBaseURL := s.MediaBaseURL()
	const batchSize = 100
	for start := 0; start < len(ids); start += batchSize {
		end := min(start+batchSize, len(ids))
		batch := ids[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := s.db.Query(
			`SELECT `+mediaSelectCols+` FROM media WHERE id IN (`+strings.Join(placeholders, ",")+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			it, scanErr := s.scanMedia(rows, basePath)
			if scanErr != nil {
				return nil, errors.Join(scanErr, rows.Close())
			}
			if strings.HasPrefix(it.Path, "http://") || strings.HasPrefix(it.Path, "https://") {
				if _, ok := wantAbs[it.Path]; ok {
					result[it.Path] = it
				}
				if mediaBaseURL != "" && strings.HasPrefix(it.Path, mediaBaseURL+"/uploads/") {
					rel := strings.TrimPrefix(it.Path, mediaBaseURL+"/uploads/")
					if _, ok := wantRel[rel]; ok {
						result[rel] = it
					}
				}
				continue
			}
			storedRel := strings.TrimLeft(it.Path, "/")
			if _, ok := wantRel[storedRel]; ok {
				result[storedRel] = it
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// ResolveUploadObject resolves a relative upload path (main file or generated variant) to its
// stateless storage key, MIME type, and download filename using an indexed primary-key lookup.
func (s *Service) ResolveUploadObject(relPath string) (storageKey, mimeType, filename string, err error) {
	clean := strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(relPath), `\`, "/"), "/")
	if clean == "" || strings.Contains(clean, "..") {
		return "", "", "", nil
	}

	candidateID, isVariant := ExtractMediaIDFromRelPath(clean)
	if candidateID != "" {
		row := s.db.QueryRow(`
			SELECT `+mediaSelectCols+`
			FROM media WHERE id = ? LIMIT 1
		`, candidateID)
		it, scanErr := s.scanMedia(row, "")
		if scanErr == nil && it != nil {
			if strings.TrimLeft(it.Path, "/") == clean && it.StorageKey != "" {
				return it.StorageKey, it.MimeType, it.OriginalFilename, nil
			}
			for _, v := range it.Variants {
				if strings.TrimLeft(v.Path, "/") == clean && v.StorageKey != "" {
					return v.StorageKey, v.MimeType, filepath.Base(clean), nil
				}
			}
		} else if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return "", "", "", scanErr
		}
	}
	if isVariant {
		return "", "", "", nil
	}
	it, findErr := s.FindByRelPath(clean, "")
	if findErr != nil || it == nil || it.StorageKey == "" {
		return "", "", "", findErr
	}
	return it.StorageKey, it.MimeType, it.OriginalFilename, nil
}

// ServeUploadProxy streams an authorized stateless upload (main file or generated variant)
// from object storage under /uploads/{relPath}.
func (s *Service) ServeUploadProxy(w http.ResponseWriter, r *http.Request, relPath string) {
	keyed := s.KeyedStorage()
	if keyed == nil {
		http.NotFound(w, r)
		return
	}
	storageKey, mimeType, filename, err := s.ResolveUploadObject(relPath)
	if err != nil || storageKey == "" {
		http.NotFound(w, r)
		return
	}
	StreamObjectResponse(
		w, r, keyed, storageKey, mimeType, filename,
		"public, max-age=31536000, immutable", true,
	)
}

func (s *Service) Delete(id string) error {
	var storedPath, storageDriver, storageKey string
	var thumbsRaw sql.NullString
	if err := s.db.QueryRow(`SELECT path, storage_driver, storage_key, thumbnails FROM media WHERE id = ? LIMIT 1`, id).Scan(&storedPath, &storageDriver, &storageKey, &thumbsRaw); err == nil && storedPath != "" {
		s.mu.RLock()
		storageDrv := s.storageDriver
		keyedDrv := s.keyedDriver
		s.mu.RUnlock()

		variants := UnmarshalVariants(thumbsRaw.String, "", "")
		deleteStoredAsset := func(assetPath, assetKey string) {
			if assetKey != "" && storageDriver != "" && storageDriver != "local" && storageDriver != "remote_url" {
				if keyedDrv != nil && keyedDrv.DriverName() == storageDriver {
					if delErr := keyedDrv.DeleteObject(context.Background(), assetKey); delErr != nil {
						slog.Warn("delete remote object failed", "key", assetKey, "err", delErr)
					}
				}
				return
			}
			if strings.HasPrefix(assetPath, "http://") || strings.HasPrefix(assetPath, "https://") {
				if storageDrv != nil {
					if delErr := storageDrv.Delete(assetPath); delErr != nil {
						slog.Warn("delete remote media URL failed", "url", assetPath, "err", delErr)
					}
				}
				return
			}
			if assetPath != "" {
				clean := filepath.Clean(filepath.FromSlash(assetPath))
				if !strings.HasPrefix(clean, "..") {
					if rmErr := os.Remove(filepath.Join(s.uploadsDir, clean)); rmErr != nil && !os.IsNotExist(rmErr) {
						slog.Warn("delete local media file failed", "path", clean, "err", rmErr)
					}
				}
				if storageDrv != nil {
					if delErr := storageDrv.Delete(assetPath); delErr != nil {
						slog.Debug("delete remote fallback failed", "path", assetPath, "err", delErr)
					}
				}
			}
		}

		deleteStoredAsset(storedPath, storageKey)
		for _, v := range variants {
			deleteStoredAsset(v.Path, v.StorageKey)
		}
	}
	_, err := s.db.Exec(`DELETE FROM media WHERE id = ?`, id)
	return err
}

func (s *Service) Count() int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM media`).Scan(&n)
	return n
}

func (s *Service) scanMedia(scanner interface{ Scan(dest ...any) error }, basePath string) (*Item, error) {
	var (
		it           Item
		w, h         sql.NullInt64
		alt, capStr  sql.NullString
		thumbsRaw    sql.NullString
		upBy         sql.NullString
		drv, storKey sql.NullString
	)
	err := scanner.Scan(
		&it.ID, &it.Path, &it.OriginalFilename, &it.MimeType, &it.FileSize,
		&w, &h, &alt, &capStr, &it.Folder, &thumbsRaw, &upBy, &drv, &storKey, &it.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if w.Valid {
		it.Width = int(w.Int64)
	}
	if h.Valid {
		it.Height = int(h.Int64)
	}
	it.AltText = alt.String
	it.Caption = capStr.String
	it.UploadedBy = upBy.String
	it.StorageDriver = drv.String
	it.StorageKey = storKey.String
	mediaBaseURL := s.MediaBaseURL()
	if strings.HasPrefix(it.Path, "http://") || strings.HasPrefix(it.Path, "https://") {
		it.URL = it.Path
		it.CanonicalURL = it.Path
	} else {
		rel := "/uploads/" + strings.TrimPrefix(it.Path, "/")
		it.CanonicalURL = core.MediaPublicURL("", basePath, rel)
		it.URL = core.MediaPublicURL(mediaBaseURL, basePath, rel)
	}
	it.Variants = UnmarshalVariants(thumbsRaw.String, mediaBaseURL, basePath)
	it.ThumbnailURL = ResolveThumbnailURL(&it)
	return &it, nil
}
