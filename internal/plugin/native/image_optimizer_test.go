package native

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kolesa-team/go-webp/v2/decoder"
	"github.com/kolesa-team/go-webp/v2/webp"

	"github.com/typedock/typedock/internal/media"
)

func makeJPEGWithEXIF(t *testing.T, img image.Image, orient uint16) []byte {
	t.Helper()
	var base bytes.Buffer
	if err := jpeg.Encode(&base, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := base.Bytes()

	var tiff bytes.Buffer
	tiff.WriteString("II")
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(42))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(1))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
	_ = binary.Write(&tiff, binary.LittleEndian, orient)
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0))

	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var out bytes.Buffer
	out.Write([]byte{0xFF, 0xD8, 0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, uint16(len(payload)+2))
	out.Write(payload)
	out.Write(raw[2:])
	return out.Bytes()
}

func TestImageOptimizerEXIFOrientationAndStrip(t *testing.T) {
	// 600x400 raw JPEG tagged Orientation=6 (90 CW) -> should normalize to 400x600 with EXIF stripped.
	src := image.NewNRGBA(image.Rect(0, 0, 600, 400))
	for y := 0; y < 400; y++ {
		for x := 0; x < 600; x++ {
			src.SetNRGBA(x, y, color.NRGBA{R: uint8(x % 256), G: uint8(y % 256), B: 120, A: 255})
		}
	}
	raw := makeJPEGWithEXIF(t, src, 6)
	if !media.HasImageMetadata("image/jpeg", raw) {
		t.Fatal("test fixture missing EXIF metadata")
	}

	res, err := OptimizeImageBytes(context.Background(), raw, "image/jpeg", ImageOptimizerSettings{
		Enabled:     true,
		MaxWidth:    1920, // larger than image: must STILL re-encode to apply orientation & strip EXIF
		JPEGQuality: 85,
	})
	if err != nil {
		t.Fatalf("OptimizeImageBytes: %v", err)
	}
	if !res.Modified {
		t.Fatal("expected Modified=true when EXIF orientation & metadata are present")
	}
	if res.Width != 400 || res.Height != 600 {
		t.Fatalf("expected rotated dims 400x600, got %dx%d", res.Width, res.Height)
	}
	if media.HasImageMetadata("image/jpeg", res.Data) {
		t.Fatal("expected EXIF metadata to be completely stripped after optimization")
	}
	if orient := media.ReadJPEGOrientation(res.Data); orient != 1 {
		t.Fatalf("expected normalized orientation=1, got %d", orient)
	}
}

func TestImageOptimizerWebPReplaceAndThumbnails(t *testing.T) {
	mgr, cfg, _, _, med := setupNativeTestEnv(t)
	med.SetOptimizerHook(NewImageOptimizerHook(mgr.Site))

	_ = mgr.Site.Set("plugin.image-optimizer.enabled", "1", "plugin:image-optimizer")
	_ = mgr.Site.Set("plugin.image-optimizer.max_width", 1600, "plugin:image-optimizer")
	_ = mgr.Site.Set("plugin.image-optimizer.jpeg_quality", 80, "plugin:image-optimizer")
	_ = mgr.Site.Set("plugin.image-optimizer.convert_webp", "1", "plugin:image-optimizer")
	_ = mgr.Site.Set("plugin.image-optimizer.generate_thumbnails", "1", "plugin:image-optimizer")

	// 1. Upload 1800x900 JPEG -> resized to 1600x800 WebP + 400w/800w/1200w WebP variants
	jpgBytes := makeTestJPEG(t, 1800, 900)
	item, err := med.Upload("landscape.jpg", bytes.NewReader(jpgBytes), "", "")
	if err != nil {
		t.Fatalf("Upload landscape.jpg: %v", err)
	}
	if item.MimeType != "image/webp" || !strings.HasSuffix(item.Path, ".webp") {
		t.Fatalf("expected WebP replacement, got mime=%q path=%q", item.MimeType, item.Path)
	}
	if item.Width != 1600 || item.Height != 800 {
		t.Fatalf("expected 1600x800 main image, got %dx%d", item.Width, item.Height)
	}
	if len(item.Variants) != 3 {
		t.Fatalf("expected 3 variants (400w, 800w, 1200w), got %d: %+v", len(item.Variants), item.Variants)
	}
	wantWidths := []int{400, 800, 1200}
	for i, w := range wantWidths {
		v := item.Variants[i]
		if v.Width != w || v.Height != w/2 || v.MimeType != "image/webp" {
			t.Fatalf("variant[%d] mismatch: %+v", i, v)
		}
		vDisk := filepath.Join(cfg.UploadsDir(), filepath.FromSlash(v.Path))
		vb, err := os.ReadFile(vDisk)
		if err != nil {
			t.Fatalf("variant file missing on disk (%s): %v", vDisk, err)
		}
		decoded, err := webp.Decode(bytes.NewReader(vb), &decoder.Options{})
		if err != nil || decoded.Bounds().Dx() != w {
			t.Fatalf("variant %s failed WebP decode: %v", v.Path, err)
		}
	}
	if !strings.HasSuffix(item.ThumbnailURL, "-400w.webp") {
		t.Fatalf("expected ThumbnailURL to use 400w variant, got %q", item.ThumbnailURL)
	}

	// 2. Upload transparent PNG -> WebP preserves alpha channel & small image has 0 upscaled variants
	alphaImg := image.NewNRGBA(image.Rect(0, 0, 200, 100))
	alphaImg.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 0})      // transparent
	alphaImg.SetNRGBA(100, 50, color.NRGBA{R: 0, G: 255, B: 0, A: 255}) // opaque
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, alphaImg); err != nil {
		t.Fatal(err)
	}
	pngItem, err := med.Upload("logo.png", bytes.NewReader(pngBuf.Bytes()), "", "")
	if err != nil {
		t.Fatalf("Upload logo.png: %v", err)
	}
	if pngItem.MimeType != "image/webp" || len(pngItem.Variants) != 0 {
		t.Fatalf("expected 200px PNG->WebP with 0 upscaled variants, got mime=%q variants=%d", pngItem.MimeType, len(pngItem.Variants))
	}
	if pngItem.ThumbnailURL != pngItem.URL {
		t.Fatalf("expected small image ThumbnailURL == URL, got %q vs %q", pngItem.ThumbnailURL, pngItem.URL)
	}
	rawWebP, err := os.ReadFile(filepath.Join(cfg.UploadsDir(), filepath.FromSlash(pngItem.Path)))
	if err != nil {
		t.Fatal(err)
	}
	feats, err := webp.GetFeatures(bytes.NewReader(rawWebP))
	if err != nil || !feats.HasAlpha {
		t.Fatalf("expected converted PNG WebP to preserve alpha: feats=%+v err=%v", feats, err)
	}

	// 3. Deleting the landscape item must remove main file AND all 3 variant files from disk.
	variantDiskPaths := make([]string, 0, len(item.Variants))
	for _, v := range item.Variants {
		variantDiskPaths = append(variantDiskPaths, filepath.Join(cfg.UploadsDir(), filepath.FromSlash(v.Path)))
	}
	mainDiskPath := filepath.Join(cfg.UploadsDir(), filepath.FromSlash(item.Path))
	if err := med.Delete(item.ID); err != nil {
		t.Fatalf("Delete landscape: %v", err)
	}
	if _, err := os.Stat(mainDiskPath); !os.IsNotExist(err) {
		t.Fatalf("expected main file deleted: %s", mainDiskPath)
	}
	for _, p := range variantDiskPaths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected variant file deleted: %s", p)
		}
	}
}

func TestBatchOptimizePreservesExistingURLsAndGeneratesWebPThumbnails(t *testing.T) {
	mgr, cfg, database, _, med := setupNativeTestEnv(t)
	med.SetOptimizerHook(NewImageOptimizerHook(mgr.Site))

	// Explicitly disable optimizer first so we simulate a pre-existing legacy .jpg upload.
	_ = mgr.Site.Set("plugin.image-optimizer.enabled", "0", "plugin:image-optimizer")

	// Upload BEFORE enabling optimizer -> stored as .jpg
	jpgBytes := makeTestJPEG(t, 1200, 600)
	orig, err := med.Upload("legacy-post-image.jpg", bytes.NewReader(jpgBytes), "", "")
	if err != nil {
		t.Fatalf("Upload legacy jpg: %v", err)
	}
	if !strings.HasSuffix(orig.Path, ".jpg") {
		t.Fatalf("expected .jpg path, got %q", orig.Path)
	}

	// Enable optimizer + WebP + Thumbnails, then run batch optimization.
	_ = mgr.Site.Set("plugin.image-optimizer.enabled", "1", "plugin:image-optimizer")
	_ = mgr.Site.Set("plugin.image-optimizer.max_width", 1000, "plugin:image-optimizer")
	_ = mgr.Site.Set("plugin.image-optimizer.convert_webp", "1", "plugin:image-optimizer")
	_ = mgr.Site.Set("plugin.image-optimizer.generate_thumbnails", "1", "plugin:image-optimizer")

	stats, err := OptimizeAllLocalMedia(database, cfg, mgr.Site)
	if err != nil {
		t.Fatalf("OptimizeAllLocalMedia: %v", err)
	}
	if stats.Scanned != 1 || stats.Optimized != 1 || stats.VariantsGenerated != 2 {
		t.Fatalf("unexpected batch stats: %+v", stats)
	}

	updated, err := med.GetByID(orig.ID, "")
	if err != nil || updated == nil {
		t.Fatalf("GetByID: %v", err)
	}
	// Main URL MUST stay .jpg so existing posts never get 404s.
	if updated.Path != orig.Path || updated.MimeType != "image/jpeg" {
		t.Fatalf("batch optimize must preserve existing URL/path: got %q (%q), want %q", updated.Path, updated.MimeType, orig.Path)
	}
	if updated.Width != 1000 || updated.Height != 500 {
		t.Fatalf("expected resized 1000x500, got %dx%d", updated.Width, updated.Height)
	}
	// Generated variants should be WebP (400w, 800w).
	if len(updated.Variants) != 2 || updated.Variants[0].MimeType != "image/webp" || updated.Variants[1].MimeType != "image/webp" {
		t.Fatalf("expected 2 WebP variants from batch optimize, got %+v", updated.Variants)
	}
}

func makeTwoFrameAPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	im := image.NewNRGBA(image.Rect(0, 0, w, h))
	im.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	var base bytes.Buffer
	if err := png.Encode(&base, im); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	raw := base.Bytes()

	writeChunk := func(dst *bytes.Buffer, typ string, payload []byte) {
		_ = binary.Write(dst, binary.BigEndian, uint32(len(payload)))
		dst.WriteString(typ)
		dst.Write(payload)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(payload)
		_ = binary.Write(dst, binary.BigEndian, crc.Sum32())
	}

	// Copy PNG signature + IHDR, inject acTL + fcTL before IDAT, and append second fcTL + fdAT before IEND.
	var out bytes.Buffer
	out.Write(raw[:8])
	pos := 8
	var idatPayload []byte
	for pos+12 <= len(raw) {
		clen := int(binary.BigEndian.Uint32(raw[pos : pos+4]))
		ctype := string(raw[pos+4 : pos+8])
		payload := raw[pos+8 : pos+8+clen]
		next := pos + 12 + clen

		switch ctype {
		case "IHDR":
			writeChunk(&out, ctype, payload)
			var actl [8]byte
			binary.BigEndian.PutUint32(actl[0:4], 2) // 2 frames
			binary.BigEndian.PutUint32(actl[4:8], 0) // infinite loop
			writeChunk(&out, "acTL", actl[:])
		case "IDAT":
			idatPayload = append(idatPayload, payload...)
			var fctl0 [26]byte
			binary.BigEndian.PutUint32(fctl0[0:4], 0) // seq 0
			binary.BigEndian.PutUint32(fctl0[4:8], uint32(w))
			binary.BigEndian.PutUint32(fctl0[8:12], uint32(h))
			binary.BigEndian.PutUint16(fctl0[20:22], 1)
			binary.BigEndian.PutUint16(fctl0[22:24], 10)
			writeChunk(&out, "fcTL", fctl0[:])
			writeChunk(&out, ctype, payload)
		case "IEND":
			var fctl1 [26]byte
			binary.BigEndian.PutUint32(fctl1[0:4], 1) // seq 1
			binary.BigEndian.PutUint32(fctl1[4:8], uint32(w))
			binary.BigEndian.PutUint32(fctl1[8:12], uint32(h))
			binary.BigEndian.PutUint16(fctl1[20:22], 1)
			binary.BigEndian.PutUint16(fctl1[22:24], 10)
			writeChunk(&out, "fcTL", fctl1[:])
			var fdat bytes.Buffer
			_ = binary.Write(&fdat, binary.BigEndian, uint32(2)) // seq 2
			fdat.Write(idatPayload)
			writeChunk(&out, "fdAT", fdat.Bytes())
			writeChunk(&out, ctype, payload)
		default:
			writeChunk(&out, ctype, payload)
		}
		pos = next
	}
	return out.Bytes()
}

func TestImageOptimizerPreservesAPNGOnUploadAndBatchOptimize(t *testing.T) {
	mgr, cfg, database, _, med := setupNativeTestEnv(t)
	med.SetOptimizerHook(NewImageOptimizerHook(mgr.Site))

	// Default settings: Enabled=true, ConvertWebP=true, GenerateThumbnails=true
	apngBytes := makeTwoFrameAPNG(t, 600, 300)
	item, err := med.Upload("spinner.png", bytes.NewReader(apngBytes), "", "")
	if err != nil {
		t.Fatalf("Upload APNG: %v", err)
	}
	if item.MimeType != "image/png" || !strings.HasSuffix(item.Path, ".png") {
		t.Fatalf("expected APNG preserved as image/png, got mime=%q path=%q", item.MimeType, item.Path)
	}
	diskPath := filepath.Join(cfg.UploadsDir(), filepath.FromSlash(item.Path))
	storedAfterUpload, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("read stored APNG: %v", err)
	}
	if !bytes.Equal(storedAfterUpload, apngBytes) {
		t.Fatal("APNG bytes were mutated during upload")
	}

	// Batch optimization must also leave the APNG intact.
	stats, err := OptimizeAllLocalMedia(database, cfg, mgr.Site)
	if err != nil {
		t.Fatalf("OptimizeAllLocalMedia: %v", err)
	}
	if stats.Optimized != 0 {
		t.Fatalf("expected batch optimize to skip APNG, got stats=%+v", stats)
	}
	storedAfterBatch, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("read APNG after batch: %v", err)
	}
	if !bytes.Equal(storedAfterBatch, apngBytes) {
		t.Fatal("APNG bytes were overwritten during batch optimization")
	}
	if anim, frames, inspectErr := media.InspectAPNG(storedAfterBatch, 600, 300); inspectErr != nil || !anim || frames != 2 {
		t.Fatalf("expected 2-frame APNG intact after batch, got anim=%v frames=%d err=%v", anim, frames, inspectErr)
	}
}
