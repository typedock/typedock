package native

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"image"
	"image/jpeg"
	"image/png"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kolesa-team/go-webp/v2/decoder"
	"github.com/kolesa-team/go-webp/v2/encoder"
	"github.com/kolesa-team/go-webp/v2/webp"
	xdraw "golang.org/x/image/draw"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/plugin"
)

const (
	// Hard upper bounds enforced before decoding pixels to defend against decompression bombs (OOM DoS).
	maxImageDimension = media.MaxImageDimension
	maxImagePixels    = media.MaxImagePixels
	maxWebPDimension  = 16383 // VP8/VP8L bitstream dimension limit
)

func init() {
	// Bound go-webp internal encoder buffer pools to avoid unbounded memory retention.
	encoder.SetBufferLimit(32 << 20)
}

// ThumbnailPreset defines a responsive image variant width.
type ThumbnailPreset struct {
	Name  string
	Width int
}

// DefaultThumbnailPresets are generated when responsive thumbnails are enabled (never upscaling).
var DefaultThumbnailPresets = []ThumbnailPreset{
	{Name: "thumb", Width: 400},
	{Name: "medium", Width: 800},
	{Name: "large", Width: 1200},
}

// ImageOptimizerSettings holds persisted configuration for automatic upload image optimization.
type ImageOptimizerSettings struct {
	Enabled            bool
	MaxWidth           int
	JPEGQuality        int
	ConvertWebP        bool
	GenerateThumbnails bool
}

func parseSiteBool(site *content.SiteService, key string, fallback bool) bool {
	if site == nil {
		return fallback
	}
	raw, ok := site.Get(key)
	if !ok || raw == nil {
		return fallback
	}
	switch v := raw.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case int:
		return v != 0
	case int64:
		return v != 0
	case string:
		trimmed := strings.TrimSpace(strings.ToLower(v))
		if trimmed != "" {
			return trimmed == "1" || trimmed == "true" || trimmed == "yes" || trimmed == "on"
		}
	}
	return fallback
}

// isCoreModuleEnabled resolves whether a migrated core module (image-optimizer or cloud-storage)
// is enabled, preferring the explicit "plugin.<slug>.enabled" site option and falling back to
// legacy presence of <slug> in "plugins.enabled".
func isCoreModuleEnabled(site *content.SiteService, slug string) bool {
	if site == nil || strings.TrimSpace(slug) == "" {
		return false
	}
	if raw, ok := site.Get("plugin." + slug + ".enabled"); ok && raw != nil {
		switch v := raw.(type) {
		case bool:
			return v
		case float64:
			return v != 0
		case int:
			return v != 0
		case int64:
			return v != 0
		case string:
			trimmed := strings.TrimSpace(strings.ToLower(v))
			if trimmed != "" {
				return trimmed == "1" || trimmed == "true" || trimmed == "yes" || trimmed == "on"
			}
		}
	}
	if rawEnabled, ok := site.Get("plugins.enabled"); ok && rawEnabled != nil {
		switch list := rawEnabled.(type) {
		case []any:
			for _, item := range list {
				if s, ok := item.(string); ok && s == slug {
					return true
				}
			}
		case []string:
			for _, s := range list {
				if s == slug {
					return true
				}
			}
		}
	}
	return false
}

// IsImageOptimizerEnabled resolves whether automatic image optimization is enabled.
// Precedence:
//  1. Explicit site option "plugin.image-optimizer.enabled" ("1"/"0", bool, or int).
//  2. Default: true (enabled out of the box on fresh sites; users can disable it in Settings -> Media).
func IsImageOptimizerEnabled(site *content.SiteService) bool {
	if site == nil {
		return false
	}
	return parseSiteBool(site, "plugin.image-optimizer.enabled", true)
}

// LoadImageOptimizerSettings reads image optimizer settings with defaults (enabled, WebP conversion,
// and responsive thumbnails all default to ON unless explicitly disabled).
func LoadImageOptimizerSettings(site *content.SiteService) ImageOptimizerSettings {
	st := ImageOptimizerSettings{
		Enabled:            IsImageOptimizerEnabled(site),
		MaxWidth:           1920,
		JPEGQuality:        82,
		ConvertWebP:        true,
		GenerateThumbnails: true,
	}
	if site != nil {
		if v := site.GetInt("plugin.image-optimizer.max_width", 1920); v >= 200 && v <= 8000 {
			st.MaxWidth = v
		}
		if v := site.GetInt("plugin.image-optimizer.jpeg_quality", 82); v >= 30 && v <= 100 {
			st.JPEGQuality = v
		}
		st.ConvertWebP = parseSiteBool(site, "plugin.image-optimizer.convert_webp", true)
		st.GenerateThumbnails = parseSiteBool(site, "plugin.image-optimizer.generate_thumbnails", true)
	}
	return st
}

// NewImageOptimizerHook returns a media.ImageOptimizerHook always wired into media.Service.
// When optimization is disabled, the hook returns immediately without modifying the upload.
func NewImageOptimizerHook(site *content.SiteService) media.ImageOptimizerHook {
	return func(ctx context.Context, data []byte, mimeType string) (*media.OptimizeResult, error) {
		st := LoadImageOptimizerSettings(site)
		if !st.Enabled {
			return nil, nil
		}
		return OptimizeImageBytes(ctx, data, mimeType, st)
	}
}

// OptimizeImageBytes optimizes a JPEG, PNG, or static WebP byte payload in memory:
// - enforces safety bounds before decoding pixels
// - applies EXIF Orientation for JPEGs before stripping metadata
// - downscales using high-quality Catmull-Rom resampling when exceeding MaxWidth
// - optionally converts JPEG/PNG to WebP (replace mode)
// - always re-encodes when metadata (EXIF/XMP/comments) is present to guarantee stripping
// - optionally generates responsive thumbnail variants (400w / 800w / 1200w)
func OptimizeImageBytes(ctx context.Context, raw []byte, mimeType string, st ImageOptimizerSettings) (*media.OptimizeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(raw) == 0 {
		return nil, &media.UploadError{StatusCode: http.StatusBadRequest, Message: "empty image"}
	}
	if mimeType != "image/jpeg" && mimeType != "image/png" && mimeType != "image/webp" {
		return nil, nil
	}

	// Pre-decode safety check and animation detection.
	var cfgW, cfgH int
	if mimeType == "image/webp" {
		feats, err := webp.GetFeatures(bytes.NewReader(raw))
		if err != nil {
			return nil, &media.UploadError{StatusCode: http.StatusBadRequest, Message: "invalid WebP image", Err: err}
		}
		if feats.HasAnimation {
			return nil, nil
		}
		cfgW, cfgH = feats.Width, feats.Height
	} else {
		cfg, cfgFormat, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil {
			return nil, &media.UploadError{StatusCode: http.StatusBadRequest, Message: "invalid image header", Err: err}
		}
		if cfgFormat != "jpeg" && cfgFormat != "png" {
			return nil, nil
		}
		cfgW, cfgH = cfg.Width, cfg.Height
	}
	if cfgW <= 0 || cfgH <= 0 ||
		cfgW > maxImageDimension || cfgH > maxImageDimension ||
		int64(cfgW)*int64(cfgH) > maxImagePixels {
		return nil, &media.UploadError{
			StatusCode: http.StatusUnprocessableEntity,
			Message:    fmt.Sprintf("image dimensions %dx%d exceed safety limits", cfgW, cfgH),
		}
	}
	// Preserve animated PNGs (APNG) untouched during both upload conversion and batch optimization.
	if mimeType == "image/png" {
		animated, _, apngErr := media.InspectAPNG(raw, cfgW, cfgH)
		if apngErr != nil {
			return nil, apngErr
		}
		if animated {
			return nil, nil
		}
	}

	release, err := media.AcquireImageSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	var img image.Image
	if mimeType == "image/webp" {
		img, err = webp.DecodeContext(ctx, bytes.NewReader(raw), &decoder.Options{})
	} else {
		img, _, err = image.Decode(bytes.NewReader(raw))
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, &media.UploadError{StatusCode: http.StatusRequestTimeout, Message: "image decoding timed out", Err: err}
		}
		return nil, &media.UploadError{StatusCode: http.StatusBadRequest, Message: "corrupted image payload", Err: err}
	}

	// Apply EXIF Orientation on JPEGs so stripping EXIF never leaves portrait photos rotated sideways.
	oriented := false
	if mimeType == "image/jpeg" {
		if orient := media.ReadJPEGOrientation(raw); orient > 1 {
			img = media.ApplyOrientation(img, orient)
			oriented = true
		}
	}

	hasMeta := media.HasImageMetadata(mimeType, raw)
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()

	resized := false
	if st.MaxWidth > 0 && w > st.MaxWidth {
		newH := scaleHeight(w, h, st.MaxWidth)
		img = resizeCatmullRom(img, st.MaxWidth, newH)
		w, h = st.MaxWidth, newH
		resized = true
	}

	quality := st.JPEGQuality
	if quality < 30 || quality > 100 {
		quality = 82
	}

	targetMime := mimeType
	targetExt := extForImageMIME(mimeType)
	convertedToWebP := false
	if st.ConvertWebP && (mimeType == "image/jpeg" || mimeType == "image/png") && w <= maxWebPDimension && h <= maxWebPDimension {
		targetMime = "image/webp"
		targetExt = ".webp"
		convertedToWebP = true
	}

	newBytes, err := encodeImage(ctx, img, targetMime, quality, mimeType == "image/png")
	if err != nil {
		return nil, err
	}

	modified := resized || oriented || hasMeta || convertedToWebP || int64(len(newBytes)) < int64(len(raw))
	res := &media.OptimizeResult{
		Width:    w,
		Height:   h,
		Modified: modified,
	}
	if modified {
		res.Data = newBytes
		res.MimeType = targetMime
		res.Ext = targetExt
	}

	if st.GenerateThumbnails {
		varMime := targetMime
		varExt := targetExt
		if st.ConvertWebP && w <= maxWebPDimension && h <= maxWebPDimension {
			varMime = "image/webp"
			varExt = ".webp"
		}
		variants, varErr := generateVariants(ctx, img, varMime, varExt, quality, mimeType == "image/png")
		if varErr != nil {
			return nil, varErr
		}
		res.Variants = variants
	}

	return res, nil
}

func generateVariants(ctx context.Context, src image.Image, varMime, varExt string, quality int, sourceWasPNG bool) ([]media.OptimizedVariantFile, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	var out []media.OptimizedVariantFile
	for _, preset := range DefaultThumbnailPresets {
		if preset.Width >= w {
			continue
		}
		vh := scaleHeight(w, h, preset.Width)
		if varMime == "image/webp" && (preset.Width > maxWebPDimension || vh > maxWebPDimension) {
			continue
		}
		scaled := resizeCatmullRom(src, preset.Width, vh)
		encoded, err := encodeImage(ctx, scaled, varMime, quality, sourceWasPNG)
		if err != nil {
			return nil, err
		}
		out = append(out, media.OptimizedVariantFile{
			Name:     preset.Name,
			Suffix:   fmt.Sprintf("-%dw", preset.Width),
			Ext:      varExt,
			MimeType: varMime,
			Width:    preset.Width,
			Height:   vh,
			Data:     encoded,
		})
	}
	return out, nil
}

func encodeImage(ctx context.Context, img image.Image, targetMime string, quality int, sourceWasPNG bool) ([]byte, error) {
	var buf bytes.Buffer
	switch targetMime {
	case "image/webp":
		var opts *encoder.Options
		var err error
		if sourceWasPNG && quality >= 100 {
			opts, err = encoder.NewLosslessEncoderOptions(encoder.PresetDefault, 4)
		} else {
			preset := encoder.PresetPhoto
			if sourceWasPNG {
				preset = encoder.PresetDefault
			}
			opts, err = encoder.NewLossyEncoderOptions(preset, float32(quality))
		}
		if err != nil {
			return nil, fmt.Errorf("webp encoder options: %w", err)
		}
		if err := webp.EncodeContext(ctx, &buf, img, opts); err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil, &media.UploadError{StatusCode: http.StatusRequestTimeout, Message: "WebP encoding timed out", Err: err}
			}
			return nil, fmt.Errorf("webp encode: %w", err)
		}
	case "image/jpeg":
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil, fmt.Errorf("jpeg encode: %w", err)
		}
	case "image/png":
		enc := &png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&buf, img); err != nil {
			return nil, fmt.Errorf("png encode: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported target image mime %q", targetMime)
	}
	return buf.Bytes(), nil
}

func extForImageMIME(mimeType string) string {
	switch mimeType {
	case "image/webp":
		return ".webp"
	case "image/png":
		return ".png"
	default:
		return ".jpg"
	}
}

func scaleHeight(origW, origH, dstW int) int {
	newH := int(math.Round(float64(origH) * (float64(dstW) / float64(origW))))
	if newH < 1 {
		newH = 1
	}
	if newH > maxImageDimension {
		newH = maxImageDimension
	}
	return newH
}

// resizeCatmullRom performs pure-Go high-quality Catmull-Rom downscaling.
func resizeCatmullRom(src image.Image, dstW, dstH int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
	return dst
}

// OptimizeAllLocalMedia scans locally stored JPEG/PNG/WebP files in the media table,
// optimizes them in place (preserving existing URLs so published posts never break),
// and generates responsive thumbnail variants when enabled.
func OptimizeAllLocalMedia(database *db.DB, cfg *core.Config, site *content.SiteService) (stats *OptimizeStats, err error) {
	if database == nil || cfg == nil {
		return nil, fmt.Errorf("image-optimizer not initialized")
	}
	st := LoadImageOptimizerSettings(site)
	rows, err := database.Query(`SELECT id, path, mime_type, thumbnails FROM media WHERE mime_type IN ('image/jpeg', 'image/png', 'image/webp')`)
	if err != nil {
		return nil, err
	}
	type item struct {
		id        string
		filePath  string
		mimeType  string
		thumbsRaw string
	}
	var items []item
	for rows.Next() {
		var it item
		var thumbs sql.NullString
		if scanErr := rows.Scan(&it.id, &it.filePath, &it.mimeType, &thumbs); scanErr == nil {
			it.thumbsRaw = thumbs.String
			items = append(items, it)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}

	stats = &OptimizeStats{}
	uploadsDir := cfg.UploadsDir()
	// Batch optimization preserves the main file's extension/URL so existing post references never 404.
	// When ConvertWebP + GenerateThumbnails are both enabled, generated thumbnail variants are WebP
	// and injected into srcset at render time.
	batchSettings := st
	batchSettings.ConvertWebP = false

	for _, it := range items {
		if strings.HasPrefix(it.filePath, "http://") || strings.HasPrefix(it.filePath, "https://") {
			continue
		}
		stats.Scanned++
		rel := strings.TrimPrefix(it.filePath, "/uploads/")
		cleanRel := filepath.Clean(filepath.FromSlash(rel))
		if strings.HasPrefix(cleanRel, "..") {
			continue
		}
		fullPath := filepath.Join(uploadsDir, cleanRel)
		raw, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			continue
		}
		origSize := int64(len(raw))

		ctx, cancel := context.WithTimeout(context.Background(), media.DefaultImageProcessTimeout)
		res, optErr := OptimizeImageBytes(ctx, raw, it.mimeType, batchSettings)
		if optErr != nil {
			cancel()
			continue
		}

		// If ConvertWebP + GenerateThumbnails are enabled, generate WebP variants while keeping main URL intact.
		if st.GenerateThumbnails && st.ConvertWebP && res != nil {
			varSettings := st
			varSettings.Enabled = true
			if varRes, varErr := OptimizeImageBytes(ctx, raw, it.mimeType, varSettings); varErr == nil && varRes != nil {
				res.Variants = varRes.Variants
			}
		}
		cancel()
		if res == nil {
			continue
		}

		mainChanged := false
		newSize := origSize
		if res.Modified && len(res.Data) > 0 {
			if writeErr := os.WriteFile(fullPath, res.Data, 0o644); writeErr != nil {
				continue
			}
			newSize = int64(len(res.Data))
			if origSize > newSize {
				stats.BytesSaved += origSize - newSize
			}
			mainChanged = true
		}

		variantsChanged := false
		newThumbsJSON := it.thumbsRaw
		if st.GenerateThumbnails {
			oldVariants := media.UnmarshalVariants(it.thumbsRaw, "", "")
			relDir := filepath.ToSlash(filepath.Dir(rel))
			if relDir == "." {
				relDir = ""
			}
			savedVariants := make([]media.Variant, 0, len(res.Variants))
			newPaths := make(map[string]struct{}, len(res.Variants))
			writeFailed := false
			for _, pv := range res.Variants {
				varRel := it.id + pv.Suffix + pv.Ext
				if relDir != "" {
					varRel = relDir + "/" + varRel
				}
				varFull := filepath.Join(uploadsDir, filepath.FromSlash(varRel))
				if writeErr := os.WriteFile(varFull, pv.Data, 0o644); writeErr != nil {
					writeFailed = true
					break
				}
				newPaths[varRel] = struct{}{}
				savedVariants = append(savedVariants, media.Variant{
					Name:     pv.Name,
					Path:     varRel,
					MimeType: pv.MimeType,
					Width:    pv.Width,
					Height:   pv.Height,
					FileSize: int64(len(pv.Data)),
				})
			}
			if !writeFailed {
				for _, oldV := range oldVariants {
					if _, keep := newPaths[oldV.Path]; keep {
						continue
					}
					if !strings.HasPrefix(oldV.Path, "http://") && !strings.HasPrefix(oldV.Path, "https://") {
						cleanOld := filepath.Clean(filepath.FromSlash(oldV.Path))
						if !strings.HasPrefix(cleanOld, "..") {
							if rmErr := os.Remove(filepath.Join(uploadsDir, cleanOld)); rmErr != nil && !os.IsNotExist(rmErr) {
								slog.Debug("remove obsolete media variant failed", "path", cleanOld, "err", rmErr)
							}
						}
					}
				}
				newThumbsJSON = media.MarshalVariants(savedVariants)
				stats.VariantsGenerated += len(savedVariants)
				variantsChanged = newThumbsJSON != it.thumbsRaw || len(savedVariants) > 0
			}
		}

		if !mainChanged && !variantsChanged {
			continue
		}
		stats.Optimized++
		var thumbsArg any
		if strings.TrimSpace(newThumbsJSON) != "" {
			thumbsArg = newThumbsJSON
		}
		if _, updErr := database.Exec(`UPDATE media SET width = ?, height = ?, file_size = ?, thumbnails = ? WHERE id = ?`, res.Width, res.Height, newSize, thumbsArg, it.id); updErr != nil {
			slog.Warn("update optimized media metadata failed", "id", it.id, "err", updErr)
		}
	}
	return stats, nil
}

// OptimizeStats reports the outcome of a batch image optimization run.
type OptimizeStats struct {
	Scanned           int
	Optimized         int
	VariantsGenerated int
	BytesSaved        int64
}

// ImageOptimizerPlugin provides pure-Go JPEG/PNG/WebP downscaling, WebP conversion, & thumbnail generation.
type ImageOptimizerPlugin struct {
	ctx *plugin.NativeContext
}

func NewImageOptimizerPlugin() *ImageOptimizerPlugin { return &ImageOptimizerPlugin{} }

func (p *ImageOptimizerPlugin) Manifest() *plugin.Manifest {
	return &plugin.Manifest{
		Slug:        "image-optimizer",
		Name:        "Image Optimizer",
		Version:     "2.0.0",
		Description: "Pure-Go image downscaler, EXIF orientation normalizer, WebP converter, and responsive thumbnail generator.",
		Author:      "TypeDock",
		Native:      true,
	}
}

func (p *ImageOptimizerPlugin) Init(ctx *plugin.NativeContext) error {
	p.ctx = ctx
	ctx.RegisterAdminMenu("Image Optimizer")
	ctx.RegisterAdminRoute("GET", "/", p.handleIndex)
	ctx.RegisterAdminRoute("POST", "/save", p.handleSave)
	ctx.RegisterAdminRoute("POST", "/optimize-all", p.handleOptimizeAll)
	if ctx.Media != nil {
		ctx.Media.SetOptimizerHook(func(optCtx context.Context, data []byte, mimeType string) (*media.OptimizeResult, error) {
			st := p.loadSettings()
			st.Enabled = true
			return OptimizeImageBytes(optCtx, data, mimeType, st)
		})
	}
	return nil
}

func (p *ImageOptimizerPlugin) Shutdown() error {
	if p.ctx != nil && p.ctx.Media != nil {
		p.ctx.Media.SetOptimizerHook(nil)
	}
	return nil
}

func (p *ImageOptimizerPlugin) loadSettings() ImageOptimizerSettings {
	if p.ctx != nil && p.ctx.Site != nil {
		return LoadImageOptimizerSettings(p.ctx.Site)
	}
	return ImageOptimizerSettings{
		Enabled:     true,
		MaxWidth:    1920,
		JPEGQuality: 82,
	}
}

// OptimizeFile optimizes a single JPEG, PNG, or static WebP file on disk in place,
// returning (newWidth, newHeight, bytesSaved, modified, err).
func OptimizeFile(filePath string, maxWidth, jpegQuality int) (int, int, int64, bool, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return 0, 0, 0, false, err
	}
	origSize := int64(len(raw))

	mimeType := http.DetectContentType(raw)
	if idx := strings.Index(mimeType, ";"); idx >= 0 {
		mimeType = strings.TrimSpace(mimeType[:idx])
	}
	if len(raw) >= 12 && string(raw[0:4]) == "RIFF" && string(raw[8:12]) == "WEBP" {
		mimeType = "image/webp"
	}

	ctx, cancel := context.WithTimeout(context.Background(), media.DefaultImageProcessTimeout)
	defer cancel()
	res, err := OptimizeImageBytes(ctx, raw, mimeType, ImageOptimizerSettings{
		Enabled:     true,
		MaxWidth:    maxWidth,
		JPEGQuality: jpegQuality,
	})
	if err != nil {
		return 0, 0, 0, false, err
	}
	if res == nil || !res.Modified {
		if res != nil {
			return res.Width, res.Height, 0, false, nil
		}
		return 0, 0, 0, false, nil
	}
	if err := os.WriteFile(filePath, res.Data, 0o644); err != nil {
		return res.Width, res.Height, 0, false, err
	}
	saved := origSize - int64(len(res.Data))
	if saved < 0 {
		saved = 0
	}
	return res.Width, res.Height, saved, true, nil
}

// OptimizeAll iterates all locally uploaded JPEG/PNG/WebP records in the media table and optimizes them.
func (p *ImageOptimizerPlugin) OptimizeAll() (*OptimizeStats, error) {
	if p.ctx == nil || p.ctx.DB == nil || p.ctx.Config == nil {
		return nil, fmt.Errorf("image-optimizer not initialized")
	}
	return OptimizeAllLocalMedia(p.ctx.DB, p.ctx.Config, p.ctx.Site)
}

func (p *ImageOptimizerPlugin) handleIndex(w http.ResponseWriter, r *http.Request) {
	tr := adminLabel(r)
	st := p.loadSettings()
	base := core.URL(r.Context(), "/admin/plugins/image-optimizer/_frame")
	csrf := html.EscapeString(auth.CSRFToken(r.Context()))
	msg := html.EscapeString(r.URL.Query().Get("msg"))
	errMsg := html.EscapeString(r.URL.Query().Get("err"))
	banner := ""
	if msg != "" {
		banner = `<div class="ok">` + msg + `</div>`
	} else if errMsg != "" {
		banner = `<div class="err">` + errMsg + `</div>`
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>
body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}
h2{margin:0 0 14px;font-size:18px}label{display:block;font-size:13px;font-weight:600;margin:10px 0 4px}
input{padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:14px;width:180px}
button{margin-top:14px;background:#0f172a;color:#fff;border:0;padding:9px 16px;border-radius:6px;cursor:pointer;font-size:13px}
.ok{background:#dcfce7;color:#166534;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.err{background:#fee2e2;color:#991b1b;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.sec{border-top:1px solid #e2e8f0;margin-top:24px;padding-top:18px}
.note{font-size:12px;color:#475569;margin:0 0 14px}
</style></head><body><h2>%s</h2><p class="note">%s</p>%s
<form method="post" action="%s/save">
<input type="hidden" name="_csrf_token" value="%s">
<label>%s</label><input type="number" name="max_width" value="%d" min="200" max="8000">
<label>%s</label><input type="number" name="jpeg_quality" value="%d" min="30" max="100">
<div><button type="submit">%s</button></div></form>
<div class="sec"><h2>%s</h2>
<form method="post" action="%s/optimize-all">
<input type="hidden" name="_csrf_token" value="%s">
<button type="submit">%s</button></form></div></body></html>`,
		tr("native.image-optimizer.title", "Image Optimizer Settings"),
		tr("native.image-optimizer.active", "Active: newly uploaded JPEG/PNG/WebP images are automatically resized, stripped of EXIF metadata, and compressed on upload."),
		banner,
		html.EscapeString(base),
		csrf,
		tr("native.image-optimizer.width", "Max Image Width (px)"),
		st.MaxWidth,
		tr("native.image-optimizer.quality", "Image Quality (30-100)"),
		st.JPEGQuality,
		tr("native.image-optimizer.save", "Save Settings"),
		tr("native.image-optimizer.batch", "Batch Optimize Media Library"),
		html.EscapeString(base),
		csrf,
		tr("native.image-optimizer.optimize", "Optimize All Uploaded Images"))
}

func (p *ImageOptimizerPlugin) handleSave(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/image-optimizer/_frame/")
	if mw, err := strconv.Atoi(r.FormValue("max_width")); err == nil && mw >= 200 && mw <= 8000 {
		_ = p.ctx.Site.Set("plugin.image-optimizer.max_width", mw, "plugin:image-optimizer")
	}
	if q, err := strconv.Atoi(r.FormValue("jpeg_quality")); err == nil && q >= 30 && q <= 100 {
		_ = p.ctx.Site.Set("plugin.image-optimizer.jpeg_quality", q, "plugin:image-optimizer")
	}
	redirectWithMsg(w, r, base, "msg", "Settings saved")
}

func (p *ImageOptimizerPlugin) handleOptimizeAll(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/image-optimizer/_frame/")
	stats, err := p.OptimizeAll()
	if err != nil {
		var cfg *core.Config
		if p.ctx != nil {
			cfg = p.ctx.Config
		}
		redirectWithMsg(w, r, base, "err", core.PublicError(cfg, "Batch optimization failed", err))
		return
	}
	msg := fmt.Sprintf("Optimized %d/%d images (saved %.1f KB)", stats.Optimized, stats.Scanned, float64(stats.BytesSaved)/1024.0)
	if stats.VariantsGenerated > 0 {
		msg = fmt.Sprintf("Optimized %d/%d images, generated %d thumbnails (saved %.1f KB)", stats.Optimized, stats.Scanned, stats.VariantsGenerated, float64(stats.BytesSaved)/1024.0)
	}
	redirectWithMsg(w, r, base, "msg", msg)
}
