package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"strings"
	"time"

	"github.com/kolesa-team/go-webp/v2/decoder"
	"github.com/kolesa-team/go-webp/v2/webp"
)

const (
	// Hard upper bounds enforced before decoding pixels to defend against decompression bombs (OOM DoS).
	MaxImageDimension      = 16384
	MaxImagePixels         = 40_000_000  // 40 megapixels (~160 MiB RGBA peak)
	MaxAnimatedFrames      = 300         // Max frames in animated GIF / WebP
	MaxAnimatedTotalPixels = 100_000_000 // Max cumulative pixels across animated frames

	// DefaultImageProcessTimeout bounds per-image decode/encode work.
	DefaultImageProcessTimeout = 15 * time.Second
	// MaxConcurrentImageJobs bounds simultaneous CPU/memory-heavy image operations.
	MaxConcurrentImageJobs = 4
)

var imageProcessSem = make(chan struct{}, MaxConcurrentImageJobs)

// AcquireImageSlot acquires a bounded concurrency slot for image decode/encode work.
// Callers must invoke the returned release function when done.
func AcquireImageSlot(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case imageProcessSem <- struct{}{}:
		return func() { <-imageProcessSem }, nil
	case <-ctx.Done():
		return nil, &UploadError{
			StatusCode: http.StatusServiceUnavailable,
			Message:    "image processing timed out; please retry",
			Err:        ctx.Err(),
		}
	}
}

// UploadError carries an HTTP status code for client-facing upload validation failures
// (413 Payload Too Large, 415 Unsupported Media Type, 422 Unprocessable Entity, 400 Bad Request).
type UploadError struct {
	StatusCode int
	Message    string
	Err        error
}

func (e *UploadError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "upload failed"
}

func (e *UploadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// UploadStatusCode returns the HTTP status code associated with err, defaulting to 400 Bad Request.
func UploadStatusCode(err error) int {
	var ue *UploadError
	if errors.As(err, &ue) && ue.StatusCode >= 400 && ue.StatusCode < 600 {
		return ue.StatusCode
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

// IsClientUploadError reports whether err is a safe client-facing upload validation error.
func IsClientUploadError(err error) bool {
	var ue *UploadError
	if errors.As(err, &ue) {
		return ue.StatusCode >= 400 && ue.StatusCode < 500
	}
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

// ImageValidation holds validated metadata extracted before/during upload verification.
type ImageValidation struct {
	Width    int
	Height   int
	Animated bool
}

// ValidateImageData enforces pre-decode dimension/pixel/frame bounds and verifies that
// the image payload decodes cleanly without corruption or decompression bombs.
func ValidateImageData(ctx context.Context, mimeType string, data []byte) (*ImageValidation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultImageProcessTimeout)
		defer cancel()
	}

	switch mimeType {
	case "image/x-icon", "image/vnd.microsoft.icon":
		return validateICOData(data)
	case "image/webp":
		return validateWebPData(ctx, data)
	case "image/gif":
		return validateGIFData(ctx, data)
	case "image/jpeg", "image/png":
		return validateRasterData(ctx, mimeType, data)
	default:
		if !strings.HasPrefix(mimeType, "image/") {
			return &ImageValidation{}, nil
		}
		return validateRasterData(ctx, mimeType, data)
	}
}

func checkImageBounds(w, h int) error {
	if w <= 0 || h <= 0 {
		return &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "invalid image dimensions",
		}
	}
	if w > MaxImageDimension || h > MaxImageDimension || int64(w)*int64(h) > MaxImagePixels {
		return &UploadError{
			StatusCode: http.StatusUnprocessableEntity,
			Message:    fmt.Sprintf("image dimensions %dx%d exceed safety limits (%dpx / %dMP)", w, h, MaxImageDimension, MaxImagePixels/1_000_000),
		}
	}
	return nil
}

func validateICOData(data []byte) (*ImageValidation, error) {
	if len(data) < 22 || data[0] != 0x00 || data[1] != 0x00 || data[2] != 0x01 || data[3] != 0x00 {
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "invalid or corrupted ICO file",
		}
	}
	count := int(binary.LittleEndian.Uint16(data[4:6]))
	if count == 0 || count > 64 {
		return nil, &UploadError{
			StatusCode: http.StatusUnprocessableEntity,
			Message:    "ICO image count out of supported range",
		}
	}
	w := int(data[6])
	h := int(data[7])
	if w == 0 {
		w = 256
	}
	if h == 0 {
		h = 256
	}
	return &ImageValidation{Width: w, Height: h}, nil
}

func validateRasterData(ctx context.Context, mimeType string, data []byte) (*ImageValidation, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "invalid or corrupted image file",
			Err:        err,
		}
	}
	expectedFormat := strings.TrimPrefix(mimeType, "image/")
	if expectedFormat != "" && format != expectedFormat {
		return nil, &UploadError{
			StatusCode: http.StatusUnsupportedMediaType,
			Message:    fmt.Sprintf("image content %q does not match detected MIME type %q", format, mimeType),
		}
	}
	if err := checkImageBounds(cfg.Width, cfg.Height); err != nil {
		return nil, err
	}

	release, err := AcquireImageSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "corrupted or truncated image file",
			Err:        err,
		}
	}
	return &ImageValidation{Width: cfg.Width, Height: cfg.Height}, nil
}

func validateWebPData(ctx context.Context, data []byte) (*ImageValidation, error) {
	features, err := webp.GetFeatures(bytes.NewReader(data))
	if err != nil {
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "invalid or corrupted WebP image",
			Err:        err,
		}
	}
	if err := checkImageBounds(features.Width, features.Height); err != nil {
		return nil, err
	}

	if features.HasAnimation {
		frames, frameErr := countWebPAnimationFrames(data)
		if frameErr != nil {
			return nil, &UploadError{
				StatusCode: http.StatusBadRequest,
				Message:    "invalid or corrupted animated WebP image",
				Err:        frameErr,
			}
		}
		if frames > MaxAnimatedFrames || int64(frames)*int64(features.Width)*int64(features.Height) > MaxAnimatedTotalPixels {
			return nil, &UploadError{
				StatusCode: http.StatusUnprocessableEntity,
				Message:    fmt.Sprintf("animated WebP exceeds frame safety limits (%d frames)", frames),
			}
		}
		return &ImageValidation{Width: features.Width, Height: features.Height, Animated: true}, nil
	}

	release, err := AcquireImageSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if _, err := webp.DecodeContext(ctx, bytes.NewReader(data), &decoder.Options{}); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, &UploadError{
				StatusCode: http.StatusRequestTimeout,
				Message:    "image decoding timed out",
				Err:        err,
			}
		}
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "corrupted or truncated WebP image",
			Err:        err,
		}
	}
	return &ImageValidation{Width: features.Width, Height: features.Height, Animated: false}, nil
}

func validateGIFData(ctx context.Context, data []byte) (*ImageValidation, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "gif" {
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "invalid or corrupted GIF image",
			Err:        err,
		}
	}
	if err := checkImageBounds(cfg.Width, cfg.Height); err != nil {
		return nil, err
	}

	frames, err := countGIFFrames(data, MaxAnimatedFrames+1)
	if err != nil {
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "corrupted or truncated GIF image",
			Err:        err,
		}
	}
	if frames == 0 {
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "GIF image contains no frames",
		}
	}
	if frames > MaxAnimatedFrames || int64(frames)*int64(cfg.Width)*int64(cfg.Height) > MaxAnimatedTotalPixels {
		return nil, &UploadError{
			StatusCode: http.StatusUnprocessableEntity,
			Message:    fmt.Sprintf("animated GIF exceeds safety limits (%d frames)", frames),
		}
	}

	release, err := AcquireImageSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if _, err := gif.Decode(bytes.NewReader(data)); err != nil {
		return nil, &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "corrupted or truncated GIF image",
			Err:        err,
		}
	}
	return &ImageValidation{
		Width:    cfg.Width,
		Height:   cfg.Height,
		Animated: frames > 1,
	}, nil
}

// countGIFFrames scans a GIF byte stream to count image frames without allocating pixel buffers.
// Stops early once limit is reached.
func countGIFFrames(data []byte, limit int) (int, error) {
	if len(data) < 13 {
		return 0, errors.New("gif header too short")
	}
	hdr := string(data[:6])
	if hdr != "GIF87a" && hdr != "GIF89a" {
		return 0, errors.New("invalid gif magic")
	}
	pos := 13
	packed := data[10]
	if packed&0x80 != 0 {
		colorTableSize := 3 * (1 << ((packed & 0x07) + 1))
		pos += colorTableSize
		if pos > len(data) {
			return 0, errors.New("truncated global color table")
		}
	}

	frames := 0
	for pos < len(data) {
		block := data[pos]
		pos++
		switch block {
		case 0x3B: // Trailer
			return frames, nil
		case 0x2C: // Image Descriptor
			if pos+9 > len(data) {
				return 0, errors.New("truncated image descriptor")
			}
			imgPacked := data[pos+8]
			pos += 9
			if imgPacked&0x80 != 0 {
				lctSize := 3 * (1 << ((imgPacked & 0x07) + 1))
				pos += lctSize
				if pos > len(data) {
					return 0, errors.New("truncated local color table")
				}
			}
			// LZW minimum code size
			if pos >= len(data) {
				return 0, errors.New("truncated lzw minimum code size")
			}
			pos++
			// Skip LZW sub-blocks
			var err error
			pos, err = skipGIFSubBlocks(data, pos)
			if err != nil {
				return 0, err
			}
			frames++
			if limit > 0 && frames >= limit {
				return frames, nil
			}
		case 0x21: // Extension introducer
			if pos >= len(data) {
				return 0, errors.New("truncated extension label")
			}
			pos++ // extension label
			var err error
			pos, err = skipGIFSubBlocks(data, pos)
			if err != nil {
				return 0, err
			}
		case 0x00:
			// Some encoders emit stray padding zero bytes between blocks.
			continue
		default:
			return 0, fmt.Errorf("unexpected gif block 0x%02x", block)
		}
	}
	return frames, nil
}

func skipGIFSubBlocks(data []byte, pos int) (int, error) {
	for {
		if pos >= len(data) {
			return 0, errors.New("truncated gif sub-block")
		}
		size := int(data[pos])
		pos++
		if size == 0 {
			return pos, nil
		}
		pos += size
		if pos > len(data) {
			return 0, errors.New("gif sub-block exceeds file length")
		}
	}
}

// countWebPAnimationFrames walks RIFF/WEBP top-level chunks and counts ANMF frame chunks.
func countWebPAnimationFrames(data []byte) (int, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, errors.New("invalid riff/webp header")
	}
	riffSize := int(binary.LittleEndian.Uint32(data[4:8]))
	limit := 8 + riffSize
	if limit > len(data) {
		limit = len(data)
	}
	pos := 12
	frames := 0
	for pos+8 <= limit {
		fourCC := string(data[pos : pos+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8
		if chunkSize < 0 || pos+chunkSize > len(data) {
			return 0, errors.New("truncated webp chunk")
		}
		if fourCC == "ANMF" {
			frames++
			if frames > MaxAnimatedFrames {
				return frames, nil
			}
		}
		pos += chunkSize
		if chunkSize%2 == 1 && pos < len(data) {
			pos++ // RIFF chunks are padded to even sizes
		}
	}
	return frames, nil
}

// HasImageMetadata reports whether a JPEG, PNG, or WebP payload carries metadata chunks
// (EXIF, XMP, comments, text chunks) or trailing non-image bytes that re-encoding strips.
func HasImageMetadata(mimeType string, data []byte) bool {
	switch mimeType {
	case "image/jpeg":
		return jpegHasMetadataOrTrailer(data)
	case "image/png":
		return pngHasMetadataOrTrailer(data)
	case "image/webp":
		return webpHasMetadata(data)
	default:
		return false
	}
}

func jpegHasMetadataOrTrailer(data []byte) bool {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return false
	}
	pos := 2
	for pos+1 < len(data) {
		if data[pos] != 0xFF {
			break
		}
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			break
		}
		marker := data[pos]
		pos++
		if marker == 0xD9 { // EOI
			return pos < len(data)
		}
		if marker == 0xDA { // SOS: scan entropy data to EOI for trailing junk
			idx := bytes.LastIndex(data[pos:], []byte{0xFF, 0xD9})
			return idx >= 0 && pos+idx+2 < len(data)
		}
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if pos+2 > len(data) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			break
		}
		// APP1..APP15 (EXIF/XMP/IPTC/ICC) or COM comment marker
		if (marker >= 0xE1 && marker <= 0xEF) || marker == 0xFE {
			return true
		}
		pos += segLen
	}
	return false
}

func pngHasMetadataOrTrailer(data []byte) bool {
	if len(data) < 8 || !bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}) {
		return false
	}
	pos := 8
	for pos+12 <= len(data) {
		chunkLen := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		chunkType := string(data[pos+4 : pos+8])
		next := pos + 12 + chunkLen
		if chunkLen < 0 || next > len(data) {
			break
		}
		switch chunkType {
		case "eXIf", "tEXt", "zTXt", "iTXt":
			return true
		case "IEND":
			return next < len(data)
		}
		pos = next
	}
	return false
}

func webpHasMetadata(data []byte) bool {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return false
	}
	pos := 12
	for pos+8 <= len(data) {
		fourCC := string(data[pos : pos+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8
		if chunkSize < 0 || pos+chunkSize > len(data) {
			break
		}
		if fourCC == "EXIF" || fourCC == "XMP " {
			return true
		}
		pos += chunkSize
		if chunkSize%2 == 1 && pos < len(data) {
			pos++
		}
	}
	return false
}
