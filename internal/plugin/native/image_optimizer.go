package native

import (
	"bytes"
	"errors"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/plugin"
)

const (
	// Hard upper bounds enforced before decoding pixels to defend against decompression bombs (OOM DoS).
	maxImageDimension = 16384
	maxImagePixels    = 40_000_000 // 40 megapixels (~160 MiB RGBA peak)
)

// ImageOptimizerSettings holds persisted configuration for automatic upload image optimization.
type ImageOptimizerSettings struct {
	Enabled     bool
	MaxWidth    int
	JPEGQuality int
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
//  2. Legacy fallback: true if "image-optimizer" is present in "plugins.enabled", false otherwise.
func IsImageOptimizerEnabled(site *content.SiteService) bool {
	return isCoreModuleEnabled(site, "image-optimizer")
}

// LoadImageOptimizerSettings reads image optimizer settings with defaults and legacy fallback.
func LoadImageOptimizerSettings(site *content.SiteService) ImageOptimizerSettings {
	st := ImageOptimizerSettings{
		Enabled:     IsImageOptimizerEnabled(site),
		MaxWidth:    1920,
		JPEGQuality: 82,
	}
	if site != nil {
		if v := site.GetInt("plugin.image-optimizer.max_width", 1920); v >= 200 && v <= 8000 {
			st.MaxWidth = v
		}
		if v := site.GetInt("plugin.image-optimizer.jpeg_quality", 82); v >= 30 && v <= 100 {
			st.JPEGQuality = v
		}
	}
	return st
}

// NewImageOptimizerHook returns a media.ImageOptimizerHook always wired into media.Service.
// When optimization is disabled, the hook returns immediately without modifying the file.
func NewImageOptimizerHook(site *content.SiteService) media.ImageOptimizerHook {
	return func(filePath, _ string) (int, int, int64, bool, error) {
		st := LoadImageOptimizerSettings(site)
		if !st.Enabled {
			return 0, 0, 0, false, nil
		}
		w, h, _, modified, err := OptimizeFile(filePath, st.MaxWidth, st.JPEGQuality)
		if err != nil || !modified {
			return w, h, 0, false, err
		}
		var size int64
		if fi, statErr := os.Stat(filePath); statErr == nil {
			size = fi.Size()
		}
		return w, h, size, true, nil
	}
}

// OptimizeAllLocalMedia scans locally stored JPEG/PNG files in the media table and optimizes them in place.
func OptimizeAllLocalMedia(database *db.DB, cfg *core.Config, site *content.SiteService) (stats *OptimizeStats, err error) {
	if database == nil || cfg == nil {
		return nil, fmt.Errorf("image-optimizer not initialized")
	}
	st := LoadImageOptimizerSettings(site)
	rows, err := database.Query(`SELECT id, path, mime_type FROM media WHERE mime_type IN ('image/jpeg', 'image/png')`)
	if err != nil {
		return nil, err
	}
	type item struct {
		id       string
		filePath string
	}
	var items []item
	for rows.Next() {
		var it item
		var mime string
		if scanErr := rows.Scan(&it.id, &it.filePath, &mime); scanErr == nil {
			items = append(items, it)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}

	stats = &OptimizeStats{}
	uploadsDir := cfg.UploadsDir()
	for _, it := range items {
		if strings.HasPrefix(it.filePath, "http://") || strings.HasPrefix(it.filePath, "https://") {
			continue
		}
		stats.Scanned++
		rel := strings.TrimPrefix(it.filePath, "/uploads/")
		fullPath := filepath.Join(uploadsDir, filepath.FromSlash(rel))
		w, h, saved, modified, optErr := OptimizeFile(fullPath, st.MaxWidth, st.JPEGQuality)
		if optErr != nil || !modified {
			continue
		}
		stats.Optimized++
		stats.BytesSaved += saved
		if fi, statErr := os.Stat(fullPath); statErr == nil {
			if _, updErr := database.Exec(`UPDATE media SET width = ?, height = ?, file_size = ? WHERE id = ?`, w, h, fi.Size(), it.id); updErr != nil {
				slog.Warn("update optimized media metadata failed", "id", it.id, "err", updErr)
			}
		}
	}
	return stats, nil
}

// OptimizeStats reports the outcome of a batch image optimization run.
type OptimizeStats struct {
	Scanned    int
	Optimized  int
	BytesSaved int64
}

// ImageOptimizerPlugin provides pure-Go JPEG/PNG downscaling & recompression.
type ImageOptimizerPlugin struct {
	ctx *plugin.NativeContext
}

func NewImageOptimizerPlugin() *ImageOptimizerPlugin { return &ImageOptimizerPlugin{} }

func (p *ImageOptimizerPlugin) Manifest() *plugin.Manifest {
	return &plugin.Manifest{
		Slug:        "image-optimizer",
		Name:        "Image Optimizer",
		Version:     "1.0.0",
		Description: "Pure-Go JPEG and PNG downscaler and lossless/lossy re-encoder for uploaded media.",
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
		ctx.Media.SetOptimizerHook(func(filePath, mimeType string) (int, int, int64, bool, error) {
			maxWidth, quality := p.settings()
			w, h, _, modified, err := OptimizeFile(filePath, maxWidth, quality)
			if err != nil || !modified {
				return w, h, 0, false, err
			}
			var size int64
			if fi, statErr := os.Stat(filePath); statErr == nil {
				size = fi.Size()
			}
			return w, h, size, true, nil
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

func (p *ImageOptimizerPlugin) settings() (maxWidth, quality int) {
	maxWidth = 1920
	quality = 82
	if p.ctx != nil && p.ctx.Site != nil {
		if v := p.ctx.Site.GetInt("plugin.image-optimizer.max_width", 1920); v >= 200 && v <= 8000 {
			maxWidth = v
		}
		if v := p.ctx.Site.GetInt("plugin.image-optimizer.jpeg_quality", 82); v >= 30 && v <= 100 {
			quality = v
		}
	}
	return maxWidth, quality
}

// OptimizeFile optimizes a single JPEG or PNG file on disk in place, returning (newWidth, newHeight, bytesSaved, modified, err).
func OptimizeFile(filePath string, maxWidth, jpegQuality int) (int, int, int64, bool, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return 0, 0, 0, false, err
	}
	origSize := int64(len(raw))

	// Decode header dimensions first to reject decompression bombs before allocating pixel buffers.
	cfg, cfgFormat, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return 0, 0, 0, false, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxImageDimension || cfg.Height > maxImageDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
		return 0, 0, 0, false, fmt.Errorf("image dimensions %dx%d exceed safety limits", cfg.Width, cfg.Height)
	}
	if cfgFormat != "jpeg" && cfgFormat != "png" {
		return cfg.Width, cfg.Height, 0, false, nil
	}

	img, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return 0, 0, 0, false, err
	}
	if format != "jpeg" && format != "png" {
		return img.Bounds().Dx(), img.Bounds().Dy(), 0, false, nil
	}

	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	resized := false
	if maxWidth > 0 && w > maxWidth {
		newH := int(float64(h) * (float64(maxWidth) / float64(w)))
		if newH < 1 {
			newH = 1
		}
		if newH > maxImageDimension {
			newH = maxImageDimension
		}
		img = resizeBilinear(img, maxWidth, newH)
		w, h = maxWidth, newH
		resized = true
	}

	var buf bytes.Buffer
	switch format {
	case "jpeg":
		if jpegQuality < 30 || jpegQuality > 100 {
			jpegQuality = 82
		}
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: jpegQuality}); err != nil {
			return w, h, 0, false, err
		}
	case "png":
		enc := &png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&buf, img); err != nil {
			return w, h, 0, false, err
		}
	}

	newBytes := buf.Bytes()
	if !resized && int64(len(newBytes)) >= origSize {
		return w, h, 0, false, nil
	}
	if err := os.WriteFile(filePath, newBytes, 0o644); err != nil {
		return w, h, 0, false, err
	}
	saved := origSize - int64(len(newBytes))
	if saved < 0 {
		saved = 0
	}
	return w, h, saved, true, nil
}

// OptimizeAll iterates all locally uploaded JPEG/PNG records in the media table and optimizes them.
func (p *ImageOptimizerPlugin) OptimizeAll() (*OptimizeStats, error) {
	if p.ctx == nil || p.ctx.DB == nil || p.ctx.Config == nil {
		return nil, fmt.Errorf("image-optimizer not initialized")
	}
	return OptimizeAllLocalMedia(p.ctx.DB, p.ctx.Config, p.ctx.Site)
}

// resizeBilinear performs pure-Go bilinear image resizing.
func resizeBilinear(src image.Image, dstW, dstH int) *image.NRGBA {
	sb := src.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	xRatio := float64(srcW-1) / float64(max(dstW-1, 1))
	yRatio := float64(srcH-1) / float64(max(dstH-1, 1))

	for y := 0; y < dstH; y++ {
		gy := float64(y) * yRatio
		y0 := int(gy)
		y1 := min(y0+1, srcH-1)
		wy := gy - float64(y0)

		for x := 0; x < dstW; x++ {
			gx := float64(x) * xRatio
			x0 := int(gx)
			x1 := min(x0+1, srcW-1)
			wx := gx - float64(x0)

			c00 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y0)).(color.NRGBA)
			c10 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y0)).(color.NRGBA)
			c01 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y1)).(color.NRGBA)
			c11 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y1)).(color.NRGBA)

			interp := func(v00, v10, v01, v11 uint8) uint8 {
				top := float64(v00)*(1-wx) + float64(v10)*wx
				bot := float64(v01)*(1-wx) + float64(v11)*wx
				return uint8(top*(1-wy) + bot*wy + 0.5)
			}

			dst.SetNRGBA(x, y, color.NRGBA{
				R: interp(c00.R, c10.R, c01.R, c11.R),
				G: interp(c00.G, c10.G, c01.G, c11.G),
				B: interp(c00.B, c10.B, c01.B, c11.B),
				A: interp(c00.A, c10.A, c01.A, c11.A),
			})
		}
	}
	return dst
}

func (p *ImageOptimizerPlugin) handleIndex(w http.ResponseWriter, r *http.Request) {
	tr := adminLabel(r)
	maxW, qual := p.settings()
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
		tr("native.image-optimizer.active", "Active: newly uploaded JPEG/PNG images are automatically resized and compressed on upload."),
		banner,
		html.EscapeString(base),
		csrf,
		tr("native.image-optimizer.width", "Max Image Width (px)"),
		maxW,
		tr("native.image-optimizer.quality", "JPEG Quality (30-100)"),
		qual,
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
	redirectWithMsg(w, r, base, "msg", msg)
}
