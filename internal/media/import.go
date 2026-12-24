package media

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

// ImportURLOptions configures importing a remote media asset into the Media Library.
type ImportURLOptions struct {
	SourceURL      string
	Filename       string
	AltText        string
	Caption        string
	UploadedBy     string
	BasePath       string
	ExternalSource string
	ExternalID     string
	ImportBatchID  string
	// HTTPClient optionally overrides the HTTP client (primarily for tests).
	// When nil, SSRF validation and core.NewSafeHTTPClient are always enforced.
	HTTPClient *http.Client
}

// ImportURLResult summarizes the outcome of ImportFromURL.
type ImportURLResult struct {
	Item         *Item
	Deduplicated bool
}

// SourceURLHash returns the hex SHA-256 hash used to deduplicate imported media URLs.
func SourceURLHash(rawURL string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawURL)))
	return hex.EncodeToString(sum[:])
}

// FindBySourceURL returns an existing media item previously imported from sourceURL, or nil.
func (s *Service) FindBySourceURL(sourceURL, basePath string) (*Item, error) {
	sourceURL = strings.TrimSpace(sourceURL)
	if sourceURL == "" {
		return nil, nil
	}
	hash := SourceURLHash(sourceURL)
	row := s.db.QueryRow(`
		SELECT id, path, original_filename, mime_type, file_size, width, height, alt_text, caption, folder, uploaded_by, storage_driver, storage_key, created_at
		FROM media WHERE source_hash = ? LIMIT 1
	`, hash)
	it, err := s.scanMedia(row, basePath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// FindByExternalID returns an existing media item matching (externalSource, externalID), or nil.
func (s *Service) FindByExternalID(externalSource, externalID, basePath string) (*Item, error) {
	externalSource = strings.TrimSpace(externalSource)
	externalID = strings.TrimSpace(externalID)
	if externalSource == "" || externalID == "" {
		return nil, nil
	}
	row := s.db.QueryRow(`
		SELECT id, path, original_filename, mime_type, file_size, width, height, alt_text, caption, folder, uploaded_by, storage_driver, storage_key, created_at
		FROM media WHERE external_source = ? AND external_id = ? LIMIT 1
	`, externalSource, externalID)
	it, err := s.scanMedia(row, basePath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// ImportFromURL downloads a remote media file (with SSRF protection), deduplicates by source_url / external_id,
// passes it through Upload (MIME validation, image-optimizer, cloud-storage), and persists import metadata.
func (s *Service) ImportFromURL(ctx context.Context, opts ImportURLOptions) (*ImportURLResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rawURL := strings.TrimSpace(opts.SourceURL)
	if rawURL == "" {
		return nil, errors.New("source_url is required")
	}

	// 1. Deduplicate by source_hash first, then (external_source, external_id).
	if existing, err := s.FindBySourceURL(rawURL, opts.BasePath); err == nil && existing != nil {
		return &ImportURLResult{Item: existing, Deduplicated: true}, nil
	}
	if opts.ExternalSource != "" && opts.ExternalID != "" {
		if existing, err := s.FindByExternalID(opts.ExternalSource, opts.ExternalID, opts.BasePath); err == nil && existing != nil {
			return &ImportURLResult{Item: existing, Deduplicated: true}, nil
		}
	}

	// 2. Validate URL and fetch.
	client := opts.HTTPClient
	var parsedURL *url.URL
	var err error
	if client == nil {
		parsedURL, err = core.ValidateExternalURLContext(ctx, rawURL)
		if err != nil {
			return nil, fmt.Errorf("invalid media URL: %w", err)
		}
		client = core.NewSafeHTTPClient(20 * time.Second)
	} else {
		parsedURL, err = url.Parse(rawURL)
		if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
			return nil, errors.New("invalid media URL scheme")
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", "TypeDock-MediaImporter/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch media: %w", err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			log.Printf("media import: close response body: %v", cerr)
		}
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetch media HTTP %d", resp.StatusCode)
	}

	filename := strings.TrimSpace(opts.Filename)
	if filename == "" {
		base := path.Base(parsedURL.Path)
		if unesc, uErr := url.PathUnescape(base); uErr == nil && unesc != "" {
			base = unesc
		}
		if base == "" || base == "." || base == "/" {
			base = "imported-media"
		}
		filename = base
	}

	item, err := s.Upload(filename, io.LimitReader(resp.Body, s.maxBytes+1), opts.UploadedBy, opts.BasePath)
	if err != nil {
		return nil, err
	}

	hash := SourceURLHash(rawURL)
	alt := strings.TrimSpace(opts.AltText)
	caption := strings.TrimSpace(opts.Caption)
	extSrc := strings.TrimSpace(opts.ExternalSource)
	extID := strings.TrimSpace(opts.ExternalID)
	batchID := strings.TrimSpace(opts.ImportBatchID)

	_, err = s.db.Exec(`
		UPDATE media
		SET source_url = ?, source_hash = ?, alt_text = ?, caption = ?,
		    external_source = ?, external_id = ?, import_batch_id = ?
		WHERE id = ?
	`, rawURL, hash, core.NullIfBlank(alt), core.NullIfBlank(caption),
		core.NullIfBlank(extSrc), core.NullIfBlank(extID), core.NullIfBlank(batchID), item.ID)
	if err != nil {
		// Non-fatal if metadata update hits a race; item is already saved.
		return &ImportURLResult{Item: item, Deduplicated: false}, nil
	}
	item.AltText = alt
	item.Caption = caption
	return &ImportURLResult{Item: item, Deduplicated: false}, nil
}
