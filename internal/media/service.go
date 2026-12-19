package media

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

// ImageOptimizerHook is invoked after an image file is written locally during Upload.
// If modified is true, the hook has rewritten filePath in place and returns the updated dimensions and size.
type ImageOptimizerHook func(filePath, mimeType string) (newWidth, newHeight int, newSize int64, modified bool, err error)

// RemoteStorageDriver allows plugins (e.g. cloud-storage S3/R2) to offload uploaded media.
// Returning ("", nil) from Put signals that remote storage is not configured and local storage should be kept.
type RemoteStorageDriver interface {
	Put(relPath, contentType string, data []byte) (publicURL string, err error)
	Delete(storedPath string) error
}

type Item struct {
	Tags             []string `json:"tags,omitempty"`
	ID               string   `json:"id"`
	Path             string   `json:"path"`
	URL              string   `json:"url"`
	ThumbnailURL     string   `json:"thumbnail_url"`
	OriginalFilename string   `json:"original_filename"`
	MimeType         string   `json:"mime_type"`
	FileSize         int64    `json:"file_size"`
	Width            int      `json:"width"`
	Height           int      `json:"height"`
	AltText          string   `json:"alt_text"`
	Caption          string   `json:"caption"`
	Folder           string   `json:"folder"`
	UploadedBy       string   `json:"uploaded_by"`
	CreatedAt        string   `json:"created_at"`
}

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
}

func NewService(database *db.DB, uploadsDir string, maxBytes int64) *Service {
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	return &Service{db: database, uploadsDir: uploadsDir, maxBytes: maxBytes}
}

// SetOptimizerHook registers or clears (nil) the automatic post-upload image optimization hook.
func (s *Service) SetOptimizerHook(fn ImageOptimizerHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.optimizerHook = fn
}

// SetStorageDriver registers or clears (nil) the remote media storage driver.
func (s *Service) SetStorageDriver(drv RemoteStorageDriver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storageDriver = drv
}

// Upload validates, sniffs MIME, writes to local storage, optionally optimizes and offloads to remote storage, and persists metadata.
func (s *Service) Upload(origFilename string, r io.Reader, uploadedBy string, basePath string) (*Item, error) {
	limited := io.LimitReader(r, s.maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read upload: %w", err)
	}
	if int64(len(data)) > s.maxBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes", s.maxBytes)
	}
	if len(data) == 0 {
		return nil, errors.New("empty file")
	}

	sniff := data
	if len(sniff) > 512 {
		sniff = sniff[:512]
	}
	mimeType := http.DetectContentType(sniff)
	// Strip charset suffix e.g. "text/plain; charset=utf-8"
	if idx := strings.Index(mimeType, ";"); idx >= 0 {
		mimeType = strings.TrimSpace(mimeType[:idx])
	}
	// Detect WebP explicitly if needed (RIFF....WEBP)
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		mimeType = "image/webp"
	}
	// Detect ICO explicitly (ICONDIR header: 00 00 01 00 + non-zero count)
	if len(data) >= 6 && data[0] == 0x00 && data[1] == 0x00 && data[2] == 0x01 && data[3] == 0x00 && (data[4] != 0x00 || data[5] != 0x00) {
		mimeType = "image/x-icon"
	}
	// Classify SVG explicitly so bare "<svg..." uploads are never accepted as text/plain (XSS safety).
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(sniff, []byte{0xEF, 0xBB, 0xBF}))
	if strings.EqualFold(filepath.Ext(origFilename), ".svg") ||
		(len(trimmed) >= 4 && strings.EqualFold(string(trimmed[:4]), "<svg")) {
		mimeType = "image/svg+xml"
	}

	ext, ok := allowedMimeExt[mimeType]
	if !ok {
		return nil, fmt.Errorf("unsupported file type %q", mimeType)
	}

	var width, height int
	switch mimeType {
	case "image/x-icon", "image/vnd.microsoft.icon":
		if len(data) >= 22 {
			w := int(data[6])
			h := int(data[7])
			if w == 0 {
				w = 256
			}
			if h == 0 {
				h = 256
			}
			width, height = w, h
		}
	case "image/webp":
	default:
		if strings.HasPrefix(mimeType, "image/") {
			if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
				width = cfg.Width
				height = cfg.Height
			}
		}
	}

	id := core.NewID()
	now := time.Now().UTC()
	subDir := now.Format("2006/01")
	targetDir := filepath.Join(s.uploadsDir, filepath.FromSlash(subDir))
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, fmt.Errorf("create upload dir: %w", err)
	}

	relPath := subDir + "/" + id + ext
	fullPath := filepath.Join(s.uploadsDir, filepath.FromSlash(relPath))
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		return nil, fmt.Errorf("write upload file: %w", err)
	}

	s.mu.RLock()
	optHook := s.optimizerHook
	storageDrv := s.storageDriver
	s.mu.RUnlock()

	if optHook != nil && (mimeType == "image/jpeg" || mimeType == "image/png") {
		if newW, newH, _, modified, optErr := optHook(fullPath, mimeType); optErr == nil && modified {
			if newW > 0 {
				width = newW
			}
			if newH > 0 {
				height = newH
			}
			if refreshed, readErr := os.ReadFile(fullPath); readErr == nil && len(refreshed) > 0 {
				data = refreshed
			}
		}
	}

	dbPath := relPath
	publicURL := strings.TrimRight(basePath, "/") + "/uploads/" + relPath
	offloaded := false
	if storageDrv != nil {
		remoteURL, putErr := storageDrv.Put("uploads/"+relPath, mimeType, data)
		if putErr != nil {
			_ = os.Remove(fullPath)
			return nil, fmt.Errorf("cloud storage upload: %w", putErr)
		}
		if remoteURL != "" {
			dbPath = remoteURL
			publicURL = remoteURL
			offloaded = true
			_ = os.Remove(fullPath)
		}
	}

	cleanOrig := filepath.Base(strings.TrimSpace(origFilename))
	if cleanOrig == "" || cleanOrig == "." {
		cleanOrig = id + ext
	}
	var wArg, hArg, userArg any
	if width > 0 {
		wArg = width
	}
	if height > 0 {
		hArg = height
	}
	if uploadedBy != "" {
		userArg = uploadedBy
	}

	createdAt := core.FormatTime(now)
	_, err = s.db.Exec(`
		INSERT INTO media (id, path, original_filename, mime_type, file_size, width, height, folder, uploaded_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, '/', ?, ?)
	`, id, dbPath, cleanOrig, mimeType, int64(len(data)), wArg, hArg, userArg, createdAt)
	if err != nil {
		if offloaded && storageDrv != nil {
			_ = storageDrv.Delete(dbPath)
		} else {
			_ = os.Remove(fullPath)
		}
		return nil, fmt.Errorf("insert media row: %w", err)
	}

	return &Item{
		ID:               id,
		Path:             dbPath,
		URL:              publicURL,
		ThumbnailURL:     publicURL,
		OriginalFilename: cleanOrig,
		MimeType:         mimeType,
		FileSize:         int64(len(data)),
		Width:            width,
		Height:           height,
		Folder:           "/",
		UploadedBy:       uploadedBy,
		CreatedAt:        createdAt,
	}, nil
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
		`SELECT id, path, original_filename, mime_type, file_size, width, height, alt_text, caption, folder, uploaded_by, created_at FROM media`+
			where+fmt.Sprintf(` ORDER BY created_at DESC LIMIT %d OFFSET %d`, limit, offset),
		args...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []*Item
	for rows.Next() {
		it, err := scanMedia(rows, basePath)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, it)
	}
	return out, total, rows.Err()
}

func (s *Service) GetByID(id, basePath string) (*Item, error) {
	row := s.db.QueryRow(`
		SELECT id, path, original_filename, mime_type, file_size, width, height, alt_text, caption, folder, uploaded_by, created_at
		FROM media WHERE id = ? LIMIT 1
	`, id)
	it, err := scanMedia(row, basePath)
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

func (s *Service) Delete(id string) error {
	var storedPath string
	if err := s.db.QueryRow(`SELECT path FROM media WHERE id = ? LIMIT 1`, id).Scan(&storedPath); err == nil && storedPath != "" {
		s.mu.RLock()
		storageDrv := s.storageDriver
		s.mu.RUnlock()

		if strings.HasPrefix(storedPath, "http://") || strings.HasPrefix(storedPath, "https://") {
			if storageDrv != nil {
				_ = storageDrv.Delete(storedPath)
			}
		} else {
			clean := filepath.Clean(filepath.FromSlash(storedPath))
			if !strings.HasPrefix(clean, "..") {
				_ = os.Remove(filepath.Join(s.uploadsDir, clean))
			}
			if storageDrv != nil {
				_ = storageDrv.Delete(storedPath)
			}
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

func scanMedia(scanner interface{ Scan(dest ...any) error }, basePath string) (*Item, error) {
	var (
		it          Item
		w, h        sql.NullInt64
		alt, capStr sql.NullString
		upBy        sql.NullString
	)
	err := scanner.Scan(
		&it.ID, &it.Path, &it.OriginalFilename, &it.MimeType, &it.FileSize,
		&w, &h, &alt, &capStr, &it.Folder, &upBy, &it.CreatedAt,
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
	if strings.HasPrefix(it.Path, "http://") || strings.HasPrefix(it.Path, "https://") {
		it.URL = it.Path
	} else {
		it.URL = strings.TrimRight(basePath, "/") + "/uploads/" + strings.TrimPrefix(it.Path, "/")
	}
	it.ThumbnailURL = it.URL
	return &it, nil
}
