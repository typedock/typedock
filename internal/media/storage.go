package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/s3client"
)

// KeyedStorageDriver persists objects under explicit keys separate from public delivery URLs.
// Used in stateless mode (GCS XML API / S3) so CDN changes never require re-uploading or rewriting keys.
type KeyedStorageDriver interface {
	DriverName() string
	PutObject(ctx context.Context, relKey, contentType string, data []byte) (storageKey string, err error)
	OpenObject(ctx context.Context, storageKey string, opts s3client.OpenOptions) (*s3client.ObjectStream, error)
	HeadObject(ctx context.Context, storageKey string) (*s3client.ObjectMeta, error)
	DeleteObject(ctx context.Context, storageKey string) error
	TestConnection(ctx context.Context) error
}

// S3KeyedStorage adapts *s3client.Client to KeyedStorageDriver with an optional site key prefix.
type S3KeyedStorage struct {
	Client *s3client.Client
	Driver string // "gcs" or "s3"
	Prefix string
}

// NewS3KeyedStorage creates a KeyedStorageDriver backed by client.
func NewS3KeyedStorage(client *s3client.Client, driver string) *S3KeyedStorage {
	d := strings.TrimSpace(driver)
	if d == "" {
		d = "s3"
	}
	prefix := ""
	if client != nil {
		prefix = s3client.NormalizePrefix(client.Cfg.Prefix)
	}
	return &S3KeyedStorage{
		Client: client,
		Driver: d,
		Prefix: prefix,
	}
}

func (s *S3KeyedStorage) DriverName() string {
	if s == nil || s.Driver == "" {
		return "s3"
	}
	return s.Driver
}

func (s *S3KeyedStorage) fullKey(relKey string) string {
	return s3client.JoinKey(s.Prefix, relKey)
}

func (s *S3KeyedStorage) PutObject(ctx context.Context, relKey, contentType string, data []byte) (string, error) {
	if s == nil || s.Client == nil {
		return "", errors.New("object storage client is not configured")
	}
	key := s.fullKey(relKey)
	if key == "" {
		return "", errors.New("empty object storage key")
	}
	if err := s.Client.PutObjectContext(ctx, key, contentType, data); err != nil {
		return "", err
	}
	return key, nil
}

func (s *S3KeyedStorage) OpenObject(ctx context.Context, storageKey string, opts s3client.OpenOptions) (*s3client.ObjectStream, error) {
	if s == nil || s.Client == nil {
		return nil, errors.New("object storage client is not configured")
	}
	return s.Client.OpenObjectContext(ctx, storageKey, opts)
}

func (s *S3KeyedStorage) HeadObject(ctx context.Context, storageKey string) (*s3client.ObjectMeta, error) {
	if s == nil || s.Client == nil {
		return nil, errors.New("object storage client is not configured")
	}
	return s.Client.HeadObjectContext(ctx, storageKey)
}

func (s *S3KeyedStorage) DeleteObject(ctx context.Context, storageKey string) error {
	if s == nil || s.Client == nil {
		return errors.New("object storage client is not configured")
	}
	if strings.TrimSpace(storageKey) == "" {
		return nil
	}
	return s.Client.DeleteObjectContext(ctx, storageKey)
}

func (s *S3KeyedStorage) TestConnection(ctx context.Context) error {
	if s == nil || s.Client == nil {
		return errors.New("object storage client is not configured")
	}
	return s.Client.TestConnectionContext(ctx)
}

// isInlineSafeMime reports whether a user-uploaded media MIME type may be served inline
// without risking active script execution in the origin.
func isInlineSafeMime(mimeType string) bool {
	m := strings.ToLower(strings.TrimSpace(mimeType))
	if idx := strings.Index(m, ";"); idx >= 0 {
		m = strings.TrimSpace(m[:idx])
	}
	switch m {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/avif",
		"image/x-icon", "image/vnd.microsoft.icon",
		"audio/mpeg", "video/mp4", "application/pdf", "text/plain":
		return true
	default:
		return false
	}
}

// StreamObjectResponse streams an authorized object from drv with ETag, 304, Range, and Cache-Control headers.
// When enforceSafeDisposition is true (e.g. user uploads), executable or unknown MIME types are forced as attachments.
func StreamObjectResponse(
	w http.ResponseWriter,
	r *http.Request,
	drv KeyedStorageDriver,
	storageKey string,
	fallbackContentType string,
	downloadFilename string,
	cacheControl string,
	enforceSafeDisposition bool,
) {
	if drv == nil || strings.TrimSpace(storageKey) == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.Method == http.MethodHead {
		meta, err := drv.HeadObject(r.Context(), storageKey)
		if err != nil {
			if errors.Is(err, s3client.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "Storage unavailable", http.StatusBadGateway)
			return
		}
		writeStreamHeaders(w, meta, fallbackContentType, downloadFilename, cacheControl, enforceSafeDisposition)
		w.WriteHeader(http.StatusOK)
		return
	}

	stream, err := drv.OpenObject(r.Context(), storageKey, s3client.OpenOptions{
		IfNoneMatch:     r.Header.Get("If-None-Match"),
		IfModifiedSince: r.Header.Get("If-Modified-Since"),
		Range:           r.Header.Get("Range"),
	})
	if err != nil {
		if errors.Is(err, s3client.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "Storage unavailable", http.StatusBadGateway)
		return
	}
	if stream.StatusCode == http.StatusNotModified {
		if stream.Meta.ETag != "" {
			w.Header().Set("ETag", stream.Meta.ETag)
		}
		if cacheControl != "" {
			w.Header().Set("Cache-Control", cacheControl)
		}
		w.WriteHeader(http.StatusNotModified)
		return
	}
	defer func() {
		if stream.Body != nil {
			if closeErr := stream.Body.Close(); closeErr != nil {
				slog.Debug("close object stream failed", "key", storageKey, "err", closeErr)
			}
		}
	}()

	writeStreamHeaders(w, &stream.Meta, fallbackContentType, downloadFilename, cacheControl, enforceSafeDisposition)
	if stream.Meta.ContentRange != "" {
		w.Header().Set("Content-Range", stream.Meta.ContentRange)
	}
	w.WriteHeader(stream.StatusCode)
	if stream.Body != nil {
		if _, copyErr := io.Copy(w, stream.Body); copyErr != nil {
			slog.Debug("stream object body failed", "key", storageKey, "err", copyErr)
		}
	}
}

func writeStreamHeaders(w http.ResponseWriter, meta *s3client.ObjectMeta, fallbackCT, filename, cacheControl string, enforceSafeDisposition bool) {
	ct := strings.TrimSpace(meta.ContentType)
	if ct == "" || ct == "application/octet-stream" {
		if fallbackCT != "" {
			ct = fallbackCT
		} else if ext := filepath.Ext(filename); ext != "" {
			if guessed := mime.TypeByExtension(ext); guessed != "" {
				ct = guessed
			}
		}
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Accept-Ranges", "bytes")
	if meta.ETag != "" {
		w.Header().Set("ETag", meta.ETag)
	}
	if meta.LastModified != "" {
		w.Header().Set("Last-Modified", meta.LastModified)
	}
	if meta.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(meta.ContentLength, 10))
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	if enforceSafeDisposition && !isInlineSafeMime(ct) {
		safeName := filepath.Base(strings.TrimSpace(filename))
		if safeName == "" || safeName == "." || safeName == "/" {
			safeName = "download"
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, strings.ReplaceAll(safeName, `"`, "")))
	}
}
