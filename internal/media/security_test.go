package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kolesa-team/go-webp/v2/encoder"
	"github.com/kolesa-team/go-webp/v2/webp"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/s3client"
)

func setupTestMediaService(t *testing.T, maxBytes int64) (*Service, *db.DB, string) {
	t.Helper()
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	uploadsDir := filepath.Join(tmp, "uploads")
	return NewService(database, uploadsDir, maxBytes), database, uploadsDir
}

// buildFakeBombPNG constructs a valid PNG signature + IHDR chunk claiming huge width/height
// without allocating any pixel data (a classic decompression bomb header).
func buildFakeBombPNG(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'})
	var ihdr bytes.Buffer
	_ = binary.Write(&ihdr, binary.BigEndian, width)
	_ = binary.Write(&ihdr, binary.BigEndian, height)
	ihdr.Write([]byte{8, 2, 0, 0, 0}) // 8-bit RGB

	writeChunk := func(typ string, payload []byte) {
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(payload)))
		buf.WriteString(typ)
		buf.Write(payload)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(payload)
		_ = binary.Write(&buf, binary.BigEndian, crc.Sum32())
	}
	writeChunk("IHDR", ihdr.Bytes())
	writeChunk("IEND", nil)
	return buf.Bytes()
}

// buildMultiFrameGIF generates a minimal valid animated GIF with n frames.
func buildMultiFrameGIF(t *testing.T, n int) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White}
	anim := &gif.GIF{
		Image: make([]*image.Paletted, n),
		Delay: make([]int, n),
	}
	for i := 0; i < n; i++ {
		frame := image.NewPaletted(image.Rect(0, 0, 2, 2), pal)
		frame.SetColorIndex(0, 0, uint8(i%2))
		anim.Image[i] = frame
		anim.Delay[i] = 1
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

// buildJPEGWithEXIFOrientation wraps a valid JPEG with an APP1 EXIF segment carrying the given orientation.
func buildJPEGWithEXIFOrientation(t *testing.T, img image.Image, orient uint16, order binary.ByteOrder) []byte {
	t.Helper()
	var base bytes.Buffer
	if err := jpeg.Encode(&base, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := base.Bytes()
	if len(raw) < 2 || raw[0] != 0xFF || raw[1] != 0xD8 {
		t.Fatal("unexpected jpeg header")
	}

	var tiff bytes.Buffer
	if order == binary.LittleEndian {
		tiff.WriteString("II")
	} else {
		tiff.WriteString("MM")
	}
	_ = binary.Write(&tiff, order, uint16(42))
	_ = binary.Write(&tiff, order, uint32(8))      // IFD0 offset
	_ = binary.Write(&tiff, order, uint16(1))      // 1 entry
	_ = binary.Write(&tiff, order, uint16(0x0112)) // Orientation tag
	_ = binary.Write(&tiff, order, uint16(3))      // SHORT
	_ = binary.Write(&tiff, order, uint32(1))      // count = 1
	_ = binary.Write(&tiff, order, orient)         // value
	_ = binary.Write(&tiff, order, uint16(0))      // padding
	_ = binary.Write(&tiff, order, uint32(0))      // next IFD offset

	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var out bytes.Buffer
	out.Write([]byte{0xFF, 0xD8})
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, uint16(len(payload)+2))
	out.Write(payload)
	out.Write(raw[2:])
	return out.Bytes()
}

func TestUploadSecurityValidationWithoutOptimizer(t *testing.T) {
	svc, _, _ := setupTestMediaService(t, 64<<10) // 64 KiB cap

	// 1. Oversized payload -> 413
	big := bytes.Repeat([]byte("a"), (64<<10)+10)
	_, err := svc.Upload("big.txt", bytes.NewReader(big), "", "")
	if err == nil || UploadStatusCode(err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload: got err=%v status=%d, want 413", err, UploadStatusCode(err))
	}

	// 2. Disallowed MIME (HTML, SVG, XML+SVG) -> 415
	for name, body := range map[string]string{
		"page.html":   "<html><body>hi</body></html>",
		"vector.svg":  `<svg xmlns="http://www.w3.org/2000/svg"></svg>`,
		"xml-svg.txt": `<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"></svg>`,
	} {
		_, err := svc.Upload(name, strings.NewReader(body), "", "")
		if err == nil || UploadStatusCode(err) != http.StatusUnsupportedMediaType {
			t.Fatalf("%s: got err=%v status=%d, want 415", name, err, UploadStatusCode(err))
		}
	}

	// 3. Decompression bomb PNG (20000x20000) -> 422 even with optimizer disabled!
	bombPNG := buildFakeBombPNG(20000, 20000)
	_, err = svc.Upload("bomb.png", bytes.NewReader(bombPNG), "", "")
	if err == nil || UploadStatusCode(err) != http.StatusUnprocessableEntity {
		t.Fatalf("bomb PNG: got err=%v status=%d, want 422", err, UploadStatusCode(err))
	}

	// 4. Pixel-count bomb PNG (10000x5000 = 50MP > 40MP limit) -> 422
	pixelBomb := buildFakeBombPNG(10000, 5000)
	_, err = svc.Upload("pixel-bomb.png", bytes.NewReader(pixelBomb), "", "")
	if err == nil || UploadStatusCode(err) != http.StatusUnprocessableEntity {
		t.Fatalf("pixel bomb PNG: got err=%v status=%d, want 422", err, UploadStatusCode(err))
	}

	// 5. Corrupt / truncated JPEG & PNG & WebP -> 400
	corruptCases := map[string][]byte{
		"broken.jpg":  {0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00},
		"broken.png":  append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}, []byte("corrupt-ihdr-data")...),
		"broken.webp": []byte("RIFF\x20\x00\x00\x00WEBPVP8 \x0c\x00\x00\x00not-real-vp8"),
	}
	for name, payload := range corruptCases {
		_, err := svc.Upload(name, bytes.NewReader(payload), "", "")
		if err == nil || UploadStatusCode(err) != http.StatusBadRequest {
			t.Fatalf("%s: got err=%v status=%d, want 400", name, err, UploadStatusCode(err))
		}
	}

	// 6. Animated GIF exceeding MaxAnimatedFrames -> 422
	gifBomb := buildMultiFrameGIF(t, MaxAnimatedFrames+2)
	_, err = svc.Upload("frames.gif", bytes.NewReader(gifBomb), "", "")
	if err == nil || UploadStatusCode(err) != http.StatusUnprocessableEntity {
		t.Fatalf("animated GIF bomb: got err=%v status=%d, want 422", err, UploadStatusCode(err))
	}

	// 7. Valid 2-frame animated GIF succeeds
	validGIF := buildMultiFrameGIF(t, 2)
	gifItem, err := svc.Upload("ok.gif", bytes.NewReader(validGIF), "", "")
	if err != nil {
		t.Fatalf("valid animated GIF failed: %v", err)
	}
	if gifItem.Width != 2 || gifItem.Height != 2 || gifItem.MimeType != "image/gif" {
		t.Fatalf("unexpected GIF item: %+v", gifItem)
	}

	// 8. Valid WebP extracts real width & height (not 0x0)
	src := image.NewNRGBA(image.Rect(0, 0, 12, 8))
	src.Set(0, 0, color.NRGBA{R: 10, G: 200, B: 100, A: 255})
	opts, err := encoder.NewLossyEncoderOptions(encoder.PresetDefault, 80)
	if err != nil {
		t.Fatal(err)
	}
	var webpBuf bytes.Buffer
	if err := webp.Encode(&webpBuf, src, opts); err != nil {
		t.Fatal(err)
	}
	webpItem, err := svc.Upload("sample.webp", bytes.NewReader(webpBuf.Bytes()), "", "")
	if err != nil {
		t.Fatalf("valid WebP upload failed: %v", err)
	}
	if webpItem.Width != 12 || webpItem.Height != 8 || webpItem.MimeType != "image/webp" {
		t.Fatalf("unexpected WebP metadata: %+v", webpItem)
	}
}

func TestOptimizerHookErrorIsNotSwallowed(t *testing.T) {
	svc, _, uploadsDir := setupTestMediaService(t, 1<<20)
	svc.SetOptimizerHook(func(_ context.Context, _ []byte, _ string) (*OptimizeResult, error) {
		return nil, &UploadError{
			StatusCode: http.StatusUnprocessableEntity,
			Message:    "rejected by optimizer",
		}
	})

	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Upload("reject.png", bytes.NewReader(buf.Bytes()), "", "")
	if err == nil || UploadStatusCode(err) != http.StatusUnprocessableEntity {
		t.Fatalf("expected optimizer error to propagate as 422, got err=%v status=%d", err, UploadStatusCode(err))
	}
	// Ensure no orphan files or DB rows were created.
	if svc.Count() != 0 {
		t.Fatalf("expected 0 media rows after rejected upload, got %d", svc.Count())
	}
	if entries, readErr := os.ReadDir(uploadsDir); readErr == nil && len(entries) > 0 {
		t.Fatalf("expected no files written on optimizer failure, found %d", len(entries))
	}
}

func TestEXIFOrientationAndMetadataDetection(t *testing.T) {
	// Asymmetric 4x2 image with distinct red pixel at (0,0) so rotation can be verified precisely.
	img := image.NewNRGBA(image.Rect(0, 0, 4, 2))
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	img.SetNRGBA(3, 1, color.NRGBA{R: 0, G: 0, B: 255, A: 255})

	// Test both LittleEndian ("II") and BigEndian ("MM") EXIF headers.
	for _, tc := range []struct {
		name   string
		order  binary.ByteOrder
		orient uint16
	}{
		{"LE-6", binary.LittleEndian, 6},
		{"BE-8", binary.BigEndian, 8},
		{"LE-3", binary.LittleEndian, 3},
	} {
		jpg := buildJPEGWithEXIFOrientation(t, img, tc.orient, tc.order)
		if got := ReadJPEGOrientation(jpg); got != int(tc.orient) {
			t.Fatalf("%s: ReadJPEGOrientation = %d, want %d", tc.name, got, tc.orient)
		}
		if !HasImageMetadata("image/jpeg", jpg) {
			t.Fatalf("%s: expected HasImageMetadata=true for JPEG with APP1 EXIF", tc.name)
		}
	}

	// Verify ApplyOrientation swaps dimensions for 90-degree rotations (6 & 8) and keeps them for 3.
	rot6 := ApplyOrientation(img, 6)
	if rot6.Bounds().Dx() != 2 || rot6.Bounds().Dy() != 4 {
		t.Fatalf("orient 6 dims = %dx%d, want 2x4", rot6.Bounds().Dx(), rot6.Bounds().Dy())
	}
	// (0,0) rotated 90 CW moves to (h-1-0, 0) = (1, 0)
	c := color.NRGBAModel.Convert(rot6.At(1, 0)).(color.NRGBA)
	if c.R != 255 || c.G != 0 || c.B != 0 {
		t.Fatalf("orient 6 pixel at (1,0) = %+v, want red", c)
	}

	rot3 := ApplyOrientation(img, 3)
	if rot3.Bounds().Dx() != 4 || rot3.Bounds().Dy() != 2 {
		t.Fatalf("orient 3 dims = %dx%d, want 4x2", rot3.Bounds().Dx(), rot3.Bounds().Dy())
	}
	c3 := color.NRGBAModel.Convert(rot3.At(3, 1)).(color.NRGBA)
	if c3.R != 255 || c3.G != 0 || c3.B != 0 {
		t.Fatalf("orient 3 pixel at (3,1) = %+v, want red", c3)
	}

	// Plain Go-encoded JPEG has no APP1/COM metadata.
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	if HasImageMetadata("image/jpeg", plain.Bytes()) {
		t.Fatal("expected HasImageMetadata=false for clean stdlib JPEG")
	}
	// Trailing bytes after JPEG EOI should be detected.
	withTrailer := append(append([]byte(nil), plain.Bytes()...), []byte("secret-trailer")...)
	if !HasImageMetadata("image/jpeg", withTrailer) {
		t.Fatal("expected HasImageMetadata=true for JPEG with trailing bytes")
	}
}

type fakeKeyedDriver struct {
	objects map[string]struct {
		ct   string
		data []byte
	}
}

func newFakeKeyedDriver() *fakeKeyedDriver {
	return &fakeKeyedDriver{
		objects: make(map[string]struct {
			ct   string
			data []byte
		}),
	}
}

func (f *fakeKeyedDriver) DriverName() string { return "gcs" }

func (f *fakeKeyedDriver) PutObject(_ context.Context, relKey, contentType string, data []byte) (string, error) {
	cp := append([]byte(nil), data...)
	key := "site/" + relKey
	f.objects[key] = struct {
		ct   string
		data []byte
	}{ct: contentType, data: cp}
	return key, nil
}

func (f *fakeKeyedDriver) OpenObject(_ context.Context, storageKey string, _ s3client.OpenOptions) (*s3client.ObjectStream, error) {
	obj, ok := f.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectStream{
		StatusCode: http.StatusOK,
		Meta: s3client.ObjectMeta{
			ContentType:   obj.ct,
			ContentLength: int64(len(obj.data)),
		},
		Body: io.NopCloser(bytes.NewReader(obj.data)),
	}, nil
}

func (f *fakeKeyedDriver) HeadObject(_ context.Context, storageKey string) (*s3client.ObjectMeta, error) {
	obj, ok := f.objects[storageKey]
	if !ok {
		return nil, s3client.ErrNotFound
	}
	return &s3client.ObjectMeta{
		ContentType:   obj.ct,
		ContentLength: int64(len(obj.data)),
	}, nil
}

func (f *fakeKeyedDriver) DeleteObject(_ context.Context, storageKey string) error {
	delete(f.objects, storageKey)
	return nil
}

func (f *fakeKeyedDriver) TestConnection(_ context.Context) error { return nil }

func TestStatelessVariantsProxyAndDelete(t *testing.T) {
	svc, _, _ := setupTestMediaService(t, 4<<20)
	drv := newFakeKeyedDriver()
	svc.ConfigureStateless(drv, t.TempDir(), "")

	thumbBytes := []byte("fake-webp-400w-bytes")
	svc.SetOptimizerHook(func(_ context.Context, data []byte, mimeType string) (*OptimizeResult, error) {
		return &OptimizeResult{
			Data:     data,
			MimeType: mimeType,
			Ext:      ".png",
			Width:    1000,
			Height:   500,
			Modified: true,
			Variants: []OptimizedVariantFile{
				{
					Name:     "thumb",
					Suffix:   "-400w",
					Ext:      ".webp",
					MimeType: "image/webp",
					Width:    400,
					Height:   200,
					Data:     thumbBytes,
				},
			},
		}, nil
	})

	img := image.NewRGBA(image.Rect(0, 0, 10, 5))
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	item, err := svc.Upload("hero.png", bytes.NewReader(pngBuf.Bytes()), "", "/blog")
	if err != nil {
		t.Fatalf("stateless Upload: %v", err)
	}
	if len(item.Variants) != 1 {
		t.Fatalf("expected 1 variant, got %+v", item.Variants)
	}
	if len(drv.objects) != 2 {
		t.Fatalf("expected 2 objects in stateless store (main + variant), got %d", len(drv.objects))
	}
	if !strings.HasSuffix(item.ThumbnailURL, "-400w.webp") {
		t.Fatalf("expected ThumbnailURL to use 400w variant, got %q", item.ThumbnailURL)
	}

	// ServeUploadProxy must stream the generated variant by relative path.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/uploads/"+item.Variants[0].Path, nil)
	svc.ServeUploadProxy(rec, req, item.Variants[0].Path)
	if rec.Code != http.StatusOK || rec.Body.String() != string(thumbBytes) {
		t.Fatalf("ServeUploadProxy variant: status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Batch FindByRelPaths returns the item by main relPath.
	batch, err := svc.FindByRelPaths([]string{item.Path, "2020/01/missing.png"}, "/blog")
	if err != nil {
		t.Fatalf("FindByRelPaths: %v", err)
	}
	if len(batch) != 1 || batch[item.Path] == nil || len(batch[item.Path].Variants) != 1 {
		t.Fatalf("unexpected batch lookup result: %+v", batch)
	}

	// Delete must remove both main object and variant object.
	if err := svc.Delete(item.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(drv.objects) != 0 {
		t.Fatalf("expected 0 remaining objects after Delete, got %d (%v)", len(drv.objects), drv.objects)
	}

	// Sanity check UploadError unwrap helper.
	inner := errors.New("boom")
	ue := &UploadError{StatusCode: http.StatusUnprocessableEntity, Message: "bad", Err: inner}
	if !errors.Is(ue, inner) {
		t.Fatal("UploadError Unwrap failed")
	}
}

func buildAnimatedWebPFixture(t *testing.T, frame1, frame2 []byte, w, h int) []byte {
	t.Helper()
	extractVP8Chunk := func(singleWebP []byte) []byte {
		// Standard simple WebP: "RIFF" (4) + size (4) + "WEBP" (4) + chunk ("VP8 "/"VP8L" + size + data)
		if len(singleWebP) < 20 {
			t.Fatalf("unexpected webp length %d", len(singleWebP))
		}
		return singleWebP[12:]
	}
	makeANMF := func(subChunk []byte) []byte {
		var payload bytes.Buffer
		var hdr [16]byte
		// X=0, Y=0, W-1, H-1, Duration=100ms, Flags=0
		putUint24LE(hdr[6:9], w-1)
		putUint24LE(hdr[9:12], h-1)
		putUint24LE(hdr[12:15], 100)
		payload.Write(hdr[:])
		payload.Write(subChunk)
		var chunk bytes.Buffer
		chunk.WriteString("ANMF")
		_ = binary.Write(&chunk, binary.LittleEndian, uint32(payload.Len()))
		chunk.Write(payload.Bytes())
		if payload.Len()%2 == 1 {
			chunk.WriteByte(0)
		}
		return chunk.Bytes()
	}

	var body bytes.Buffer
	body.WriteString("WEBP")
	// VP8X chunk with Animation flag (0x02)
	var vp8x [18]byte
	copy(vp8x[0:4], "VP8X")
	binary.LittleEndian.PutUint32(vp8x[4:8], 10)
	vp8x[8] = 0x02
	putUint24LE(vp8x[12:15], w-1)
	putUint24LE(vp8x[15:18], h-1)
	body.Write(vp8x[:])
	// ANIM chunk (6 bytes: BGRA background + loop count)
	var anim [14]byte
	copy(anim[0:4], "ANIM")
	binary.LittleEndian.PutUint32(anim[4:8], 6)
	body.Write(anim[:])
	body.Write(makeANMF(extractVP8Chunk(frame1)))
	body.Write(makeANMF(extractVP8Chunk(frame2)))

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

func TestAnimatedFrameValidationRejectsCorruptSecondFrame(t *testing.T) {
	svc, _, uploadsDir := setupTestMediaService(t, 2<<20)

	// 1. Corrupt second frame in a 2-frame animated GIF -> 400 Bad Request, zero persisted rows/files.
	validGIF := buildMultiFrameGIF(t, 2)
	// Walk GIF blocks accurately to locate the second Image Descriptor (0x2C) and corrupt its
	// LZW minimum code size byte (frame 1 remains intact while frame 2 fails gif.DecodeAll).
	corruptGIF := append([]byte(nil), validGIF...)
	pos := 13
	if corruptGIF[10]&0x80 != 0 {
		pos += 3 * (1 << ((corruptGIF[10] & 0x07) + 1))
	}
	frameIdx := 0
	corrupted := false
	for pos < len(corruptGIF) && !corrupted {
		block := corruptGIF[pos]
		pos++
		switch block {
		case 0x3B:
			pos = len(corruptGIF)
		case 0x21:
			pos++ // extension label
			var skipErr error
			pos, skipErr = skipGIFSubBlocks(corruptGIF, pos)
			if skipErr != nil {
				t.Fatalf("walk GIF extension: %v", skipErr)
			}
		case 0x2C:
			imgPacked := corruptGIF[pos+8]
			pos += 9
			if imgPacked&0x80 != 0 {
				pos += 3 * (1 << ((imgPacked & 0x07) + 1))
			}
			frameIdx++
			if frameIdx == 2 {
				corruptGIF[pos] = 0xFF // invalid LZW literal width on frame 2
				corrupted = true
				break
			}
			pos++ // LZW min code size
			var skipErr error
			pos, skipErr = skipGIFSubBlocks(corruptGIF, pos)
			if skipErr != nil {
				t.Fatalf("walk GIF frame 1: %v", skipErr)
			}
		default:
			t.Fatalf("unexpected GIF block 0x%02x at %d", block, pos-1)
		}
	}
	if !corrupted {
		t.Fatal("failed to locate second GIF frame")
	}

	if _, err := svc.Upload("corrupt-frame2.gif", bytes.NewReader(corruptGIF), "", ""); err == nil || UploadStatusCode(err) != http.StatusBadRequest {
		t.Fatalf("corrupt GIF frame 2: got err=%v status=%d, want 400", err, UploadStatusCode(err))
	}
	if svc.Count() != 0 {
		t.Fatalf("expected 0 DB rows after corrupt GIF, got %d", svc.Count())
	}

	// 2. Valid 2-frame animated WebP succeeds, whereas corrupting frame 2's VP8 bitstream -> 400.
	encodeFrame := func(c color.NRGBA) []byte {
		im := image.NewNRGBA(image.Rect(0, 0, 8, 8))
		for y := 0; y < 8; y++ {
			for x := 0; x < 8; x++ {
				im.SetNRGBA(x, y, c)
			}
		}
		opts, err := encoder.NewLossyEncoderOptions(encoder.PresetDefault, 80)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		if err := webp.Encode(&b, im, opts); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	f1 := encodeFrame(color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	f2 := encodeFrame(color.NRGBA{R: 0, G: 0, B: 255, A: 255})

	// Corrupt frame 2 bitstream by replacing its VP8 payload bytes with invalid garbage.
	badF2 := append([]byte(nil), f2...)
	for i := 20; i < len(badF2); i++ {
		badF2[i] = 0xFF
	}
	corruptAnimWebP := buildAnimatedWebPFixture(t, f1, badF2, 8, 8)
	if _, err := svc.Upload("corrupt-frame2.webp", bytes.NewReader(corruptAnimWebP), "", ""); err == nil || UploadStatusCode(err) != http.StatusBadRequest {
		t.Fatalf("corrupt WebP frame 2: got err=%v status=%d, want 400", err, UploadStatusCode(err))
	}
	if svc.Count() != 0 {
		t.Fatalf("expected 0 DB rows after corrupt animated WebP, got %d", svc.Count())
	}
	if entries, readErr := os.ReadDir(uploadsDir); readErr == nil && len(entries) > 0 {
		t.Fatalf("expected 0 stored files after rejected animated uploads, got %d", len(entries))
	}

	// Valid 2-frame animated WebP passes full-frame validation.
	goodAnimWebP := buildAnimatedWebPFixture(t, f1, f2, 8, 8)
	item, err := svc.Upload("valid-anim.webp", bytes.NewReader(goodAnimWebP), "", "")
	if err != nil {
		t.Fatalf("valid animated WebP upload failed: %v", err)
	}
	if item.Width != 8 || item.Height != 8 || item.MimeType != "image/webp" {
		t.Fatalf("unexpected animated WebP metadata: %+v", item)
	}
}
