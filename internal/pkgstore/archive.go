package pkgstore

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

const (
	KindTheme  = "theme"
	KindPlugin = "plugin"
	KindEmbed  = "embed"

	// RuntimeFormatVersion identifies the schema of runtime-manifest.json and runtime.zip layout.
	RuntimeFormatVersion = 1
	// RuntimeManifestFilename is written at the root of every generated runtime.zip.
	RuntimeManifestFilename = "runtime-manifest.json"

	MaxZipBytes              int64 = 32 << 20 // 32 MiB upload archive limit (matches Cloud Run HTTP/1 cap)
	MaxExtractedBytes        int64 = 64 << 20 // 64 MiB total uncompressed limit
	MaxSingleFileBytes       int64 = 16 << 20 // 16 MiB per file limit
	MaxRuntimeZipBytes       int64 = 4 << 20  // 4 MiB compressed lightweight runtime bundle limit
	MaxRuntimeExtractedBytes int64 = 16 << 20 // 16 MiB uncompressed runtime bundle extraction limit
	MaxFileCount                   = 2000
)

// PluralKind returns the canonical plural path segment ("themes", "plugins", "embeds")
// shared across both object storage keys and public CDN/proxy URLs.
func PluralKind(kind string) string {
	switch kind {
	case KindTheme:
		return "themes"
	case KindPlugin:
		return "plugins"
	case KindEmbed:
		return "embeds"
	default:
		return kind + "s"
	}
}

// PublicAssetRelPrefix returns the canonical relative object storage prefix (without leading slash)
// for published assets, matching the public URL path "/assets/{pluralKind}/{slug}/{hash}".
func PublicAssetRelPrefix(kind, slug, contentHash string) string {
	return fmt.Sprintf("assets/%s/%s/%s", PluralKind(kind), slug, contentHash)
}

// PublicAssetURLPath returns the canonical site-relative public URL path for a published package asset.
func PublicAssetURLPath(kind, slug, contentHash, relAsset string) string {
	base := "/" + PublicAssetRelPrefix(kind, slug, contentHash)
	clean := strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(relAsset), `\`, "/"), "/")
	if clean == "" {
		return base
	}
	return base + "/" + clean
}

var validSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

var publicAssetExts = map[string]string{
	".css":   "text/css; charset=utf-8",
	".js":    "application/javascript; charset=utf-8",
	".mjs":   "application/javascript; charset=utf-8",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".gif":   "image/gif",
	".webp":  "image/webp",
	".avif":  "image/avif",
	".svg":   "image/svg+xml",
	".ico":   "image/x-icon",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",
	".eot":   "application/vnd.ms-fontobject",
	".map":   "application/json",
}

// PublicAssetEntry records integrity metadata for a single published static asset.
type PublicAssetEntry struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
}

// RuntimeManifest is embedded in every runtime.zip and persisted in package_releases.runtime_manifest_json.
// Versioning it allows long-lived deployments to upgrade safely across major releases or rebuild
// runtime.zip from the unmodified source.zip stored in object storage.
type RuntimeManifest struct {
	FormatVersion   int                `json:"format_version"`
	TypeDockVersion string             `json:"typedock_version"`
	Kind            string             `json:"kind"`
	Slug            string             `json:"slug"`
	Version         string             `json:"version"`
	SourceSHA256    string             `json:"source_sha256"`
	RuntimeSHA256   string             `json:"runtime_sha256"`
	PreviewAsset    string             `json:"preview_asset,omitempty"`
	PublicAssets    []PublicAssetEntry `json:"public_assets,omitempty"`
}

// Validate checks format_version compatibility in fail-closed fashion.
func (m *RuntimeManifest) Validate() error {
	if m == nil {
		return errors.New("missing runtime manifest")
	}
	if m.FormatVersion < 1 || m.FormatVersion > RuntimeFormatVersion {
		return fmt.Errorf("unsupported runtime package format_version %d (supported: 1..%d); upgrade TypeDock or run `-cli packages rebuild`", m.FormatVersion, RuntimeFormatVersion)
	}
	if err := ValidateSlug(m.Slug); err != nil {
		return err
	}
	switch m.Kind {
	case KindTheme, KindPlugin, KindEmbed:
	default:
		return fmt.Errorf("invalid package kind %q", m.Kind)
	}
	return nil
}

// LookupPublicAsset finds an authorized published asset by its relative path (e.g. "css/main.css").
func (m *RuntimeManifest) LookupPublicAsset(rel string) (PublicAssetEntry, bool) {
	if m == nil {
		return PublicAssetEntry{}, false
	}
	clean := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(rel, `\`, "/")), "/")
	for _, a := range m.PublicAssets {
		if a.Path == clean {
			return a, true
		}
	}
	return PublicAssetEntry{}, false
}

// ValidateSlug checks that slug is safe for URLs, object keys, and filesystem paths.
func ValidateSlug(slug string) error {
	if !validSlugRe.MatchString(slug) {
		return fmt.Errorf("invalid package slug %q (expected lowercase alphanumeric, '-', '_')", slug)
	}
	return nil
}

// ExtractSafeZip validates a ZIP archive against Zip-Slip, symlinks, duplicate entries, and size/count limits.
// It accepts archives with requiredManifest at the ZIP root or inside a single top-level directory,
// returning normalized relative file paths -> contents and the stripped top-level directory name (if any).
func ExtractSafeZip(r io.ReaderAt, size int64, requiredManifest string) (map[string][]byte, string, error) {
	if size <= 0 {
		return nil, "", errors.New("empty zip archive")
	}
	if size > MaxZipBytes {
		return nil, "", fmt.Errorf("zip archive exceeds maximum size of %d bytes", MaxZipBytes)
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, "", fmt.Errorf("open zip: %w", err)
	}

	var stripPrefix string
	var suggestedSlug string
	foundManifest := false
	topDirs := map[string]bool{}

	for _, f := range zr.File {
		rawName := strings.ReplaceAll(f.Name, `\`, "/")
		clean := strings.TrimPrefix(rawName, "./")
		if clean == "" || strings.HasPrefix(clean, "__MACOSX/") || clean == "__MACOSX" {
			continue
		}
		if f.FileInfo().Mode()&os.ModeSymlink != 0 {
			return nil, "", fmt.Errorf("symlink entry is not allowed in zip: %q", f.Name)
		}
		if strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") {
			return nil, "", fmt.Errorf("unsafe path in zip: %q", f.Name)
		}
		parts := strings.Split(strings.TrimSuffix(clean, "/"), "/")
		if len(parts) > 0 && parts[0] != "" {
			topDirs[parts[0]] = true
		}
		if clean == requiredManifest {
			foundManifest = true
			stripPrefix = ""
			suggestedSlug = ""
		} else if len(parts) == 2 && parts[1] == requiredManifest && !foundManifest {
			foundManifest = true
			stripPrefix = parts[0] + "/"
			suggestedSlug = parts[0]
		}
	}

	if !foundManifest {
		return nil, "", fmt.Errorf("%s not found at archive root or inside a single top-level directory", requiredManifest)
	}
	if stripPrefix != "" && len(topDirs) > 1 {
		return nil, "", fmt.Errorf("archive must contain either root files or a single top-level directory")
	}

	files := make(map[string][]byte)
	var totalBytes int64
	for _, f := range zr.File {
		rawName := strings.ReplaceAll(f.Name, `\`, "/")
		name := strings.TrimPrefix(rawName, "./")
		if name == "" || strings.HasPrefix(name, "__MACOSX/") || name == "__MACOSX" {
			continue
		}
		if stripPrefix != "" {
			if !strings.HasPrefix(name, stripPrefix) {
				continue
			}
			name = strings.TrimPrefix(name, stripPrefix)
		}
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		clean := path.Clean(name)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
			return nil, "", fmt.Errorf("unsafe path in zip: %q", f.Name)
		}
		if filepath.Base(clean) == ".DS_Store" {
			continue
		}
		if err := validatePackageEntryPath(clean); err != nil {
			return nil, "", err
		}
		if _, dup := files[clean]; dup {
			return nil, "", fmt.Errorf("duplicate file entry in zip: %q", clean)
		}
		if len(files)+1 > MaxFileCount {
			return nil, "", fmt.Errorf("zip archive exceeds maximum file count (%d)", MaxFileCount)
		}
		rc, openErr := f.Open()
		if openErr != nil {
			return nil, "", fmt.Errorf("open zip entry %q: %w", clean, openErr)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, MaxSingleFileBytes+1))
		closeErr := rc.Close()
		if readErr != nil || closeErr != nil {
			return nil, "", errors.Join(readErr, closeErr)
		}
		if int64(len(data)) > MaxSingleFileBytes {
			return nil, "", fmt.Errorf("file %q exceeds single-file limit (%d bytes)", clean, MaxSingleFileBytes)
		}
		totalBytes += int64(len(data))
		if totalBytes > MaxExtractedBytes {
			return nil, "", fmt.Errorf("zip archive exceeds maximum extracted size (%d bytes)", MaxExtractedBytes)
		}
		files[clean] = data
	}

	return files, suggestedSlug, nil
}

var allowedPackageExtensions = map[string]bool{
	".html": true, ".htm": true,
	".css": true, ".js": true, ".mjs": true, ".map": true,
	".json": true, ".xml": true, ".txt": true, ".md": true,
	".svg": true, ".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".avif": true, ".ico": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
}

func validatePackageEntryPath(clean string) error {
	for _, seg := range strings.Split(clean, "/") {
		if strings.HasPrefix(seg, ".") {
			return fmt.Errorf("hidden or dotfile entry is not allowed in package zip: %q", clean)
		}
	}
	base := path.Base(clean)
	ext := strings.ToLower(path.Ext(base))
	if ext == "" {
		upper := strings.ToUpper(base)
		if upper == "LICENSE" || upper == "README" || upper == "NOTICE" {
			return nil
		}
		return fmt.Errorf("file without an allowed extension is not permitted in package zip: %q", clean)
	}
	if !allowedPackageExtensions[ext] {
		return fmt.Errorf("file extension %q is not allowed in package zip: %q", ext, clean)
	}
	return nil
}

// AssetContentType returns the safe Content-Type for a publishable static asset path, or ("", false) if not publishable.
func AssetContentType(relPath string) (string, bool) {
	ext := strings.ToLower(path.Ext(relPath))
	if ct, ok := publicAssetExts[ext]; ok {
		return ct, true
	}
	return "", false
}

// ClassifyPackageFiles splits validated package files into lightweight server-runtime files
// and publishable static assets (uploaded to object storage, omitted from runtime.zip).
func ClassifyPackageFiles(kind string, files map[string][]byte) (runtimeFiles map[string][]byte, publicAssets map[string][]byte, previewAsset string) {
	runtimeFiles = make(map[string][]byte)
	publicAssets = make(map[string][]byte)

	switch kind {
	case KindTheme:
		for name, data := range files {
			switch {
			case name == "theme.json" ||
				name == "embeds.css" ||
				strings.HasPrefix(name, "layouts/") ||
				strings.HasPrefix(name, "partials/") ||
				strings.HasPrefix(name, "components/") ||
				strings.HasPrefix(name, "locales/"):
				runtimeFiles[name] = data
			case name == "assets/embeds.css":
				// Theme embeds.css is inlined server-side by embed.Renderer; keep in runtime bundle too.
				runtimeFiles[name] = data
				publicAssets["embeds.css"] = data
			case strings.HasPrefix(name, "assets/"):
				rel := strings.TrimPrefix(name, "assets/")
				if _, ok := AssetContentType(rel); ok {
					publicAssets[rel] = data
				}
			case name == "screenshot.png" || name == "screenshot.svg":
				publicAssets[name] = data
			}
		}
		for _, cand := range []string{"screenshot.svg", "screenshot.png"} {
			if _, ok := publicAssets[cand]; ok {
				previewAsset = cand
				break
			}
		}
	case KindPlugin:
		for name, data := range files {
			if strings.HasPrefix(name, "assets/") {
				rel := strings.TrimPrefix(name, "assets/")
				if _, ok := AssetContentType(rel); ok {
					publicAssets[rel] = data
				}
				continue
			}
			runtimeFiles[name] = data
		}
	case KindEmbed:
		for name, data := range files {
			if strings.HasPrefix(name, "assets/") {
				rel := strings.TrimPrefix(name, "assets/")
				if _, ok := AssetContentType(rel); ok {
					publicAssets[rel] = data
				}
				continue
			}
			runtimeFiles[name] = data
		}
	}
	return runtimeFiles, publicAssets, previewAsset
}

// BuildRuntimeZip creates a deterministic, lightweight runtime.zip containing only server-side files
// plus runtime-manifest.json. Returns the ZIP bytes, manifest, and short content hash.
func BuildRuntimeZip(kind, slug, version string, sourceBytes []byte, runtimeFiles, publicAssets map[string][]byte, previewAsset string) ([]byte, *RuntimeManifest, string, error) {
	if err := ValidateSlug(slug); err != nil {
		return nil, nil, "", err
	}
	srcSum := sha256.Sum256(sourceBytes)
	srcSHA := hex.EncodeToString(srcSum[:])

	assetKeys := make([]string, 0, len(publicAssets))
	for k := range publicAssets {
		assetKeys = append(assetKeys, k)
	}
	sort.Strings(assetKeys)
	assetEntries := make([]PublicAssetEntry, 0, len(assetKeys))
	for _, k := range assetKeys {
		data := publicAssets[k]
		ct, ok := AssetContentType(k)
		if !ok {
			ct = mime.TypeByExtension(path.Ext(k))
			if ct == "" {
				ct = "application/octet-stream"
			}
		}
		sum := sha256.Sum256(data)
		assetEntries = append(assetEntries, PublicAssetEntry{
			Path:        k,
			Size:        int64(len(data)),
			SHA256:      hex.EncodeToString(sum[:]),
			ContentType: ct,
		})
	}

	// Hash sorted runtime files deterministically for RuntimeSHA256.
	rtKeys := make([]string, 0, len(runtimeFiles))
	for k := range runtimeFiles {
		if k == RuntimeManifestFilename {
			continue
		}
		rtKeys = append(rtKeys, k)
	}
	sort.Strings(rtKeys)
	rtHash := sha256.New()
	for _, k := range rtKeys {
		_, _ = rtHash.Write([]byte(k))
		_, _ = rtHash.Write([]byte{0})
		_, _ = rtHash.Write(runtimeFiles[k])
		_, _ = rtHash.Write([]byte{0})
	}
	rtSHA := hex.EncodeToString(rtHash.Sum(nil))

	manifest := &RuntimeManifest{
		FormatVersion:   RuntimeFormatVersion,
		TypeDockVersion: core.Version,
		Kind:            kind,
		Slug:            slug,
		Version:         strings.TrimSpace(version),
		SourceSHA256:    srcSHA,
		RuntimeSHA256:   rtSHA,
		PreviewAsset:    previewAsset,
		PublicAssets:    assetEntries,
	}
	if err := manifest.Validate(); err != nil {
		return nil, nil, "", err
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, nil, "", fmt.Errorf("marshal runtime manifest: %w", err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fixedTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	writeEntry := func(name string, data []byte) error {
		hdr := &zip.FileHeader{
			Name:     name,
			Method:   zip.Deflate,
			Modified: fixedTime,
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}

	if err := writeEntry(RuntimeManifestFilename, manifestBytes); err != nil {
		return nil, nil, "", errors.Join(err, zw.Close())
	}
	totalUncompressed := int64(len(manifestBytes))
	for _, k := range rtKeys {
		totalUncompressed += int64(len(runtimeFiles[k]))
		if totalUncompressed > MaxRuntimeExtractedBytes {
			return nil, nil, "", errors.Join(
				fmt.Errorf("runtime bundle uncompressed size exceeds %d bytes limit; move large static assets under assets/", MaxRuntimeExtractedBytes),
				zw.Close(),
			)
		}
		if err := writeEntry(k, runtimeFiles[k]); err != nil {
			return nil, nil, "", errors.Join(err, zw.Close())
		}
	}
	if err := zw.Close(); err != nil {
		return nil, nil, "", fmt.Errorf("finalize runtime.zip: %w", err)
	}
	if int64(buf.Len()) > MaxRuntimeZipBytes {
		return nil, nil, "", fmt.Errorf("runtime bundle exceeds %d bytes limit (%d bytes); move large static assets under assets/", MaxRuntimeZipBytes, buf.Len())
	}

	// Content hash combines source SHA256 (16 hex chars = 64 bits, compact for immutable URLs).
	contentHash := srcSHA[:16]
	return buf.Bytes(), manifest, contentHash, nil
}

// ExtractRuntimeZipToDir validates runtime-manifest.json and extracts runtimeZip atomically into destDir.
// If destDir already has a matching .typedock-ready marker, extraction is skipped.
func ExtractRuntimeZipToDir(runtimeZip []byte, destDir string) (*RuntimeManifest, error) {
	zr, err := zip.NewReader(bytes.NewReader(runtimeZip), int64(len(runtimeZip)))
	if err != nil {
		return nil, fmt.Errorf("open runtime.zip: %w", err)
	}
	var man *RuntimeManifest
	for _, f := range zr.File {
		if f.Name == RuntimeManifestFilename {
			rc, openErr := f.Open()
			if openErr != nil {
				return nil, openErr
			}
			raw, readErr := io.ReadAll(io.LimitReader(rc, 2<<20))
			closeErr := rc.Close()
			if readErr != nil || closeErr != nil {
				return nil, errors.Join(readErr, closeErr)
			}
			var parsed RuntimeManifest
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return nil, fmt.Errorf("parse %s: %w", RuntimeManifestFilename, err)
			}
			man = &parsed
			break
		}
	}
	if err := man.Validate(); err != nil {
		return nil, err
	}

	markerPath := filepath.Join(destDir, ".typedock-ready")
	if rawMarker, err := os.ReadFile(markerPath); err == nil && strings.TrimSpace(string(rawMarker)) == man.RuntimeSHA256 {
		return man, nil
	}

	parent := filepath.Dir(destDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("create runtime parent dir: %w", err)
	}
	tmpDir, err := os.MkdirTemp(parent, ".td-rt-*")
	if err != nil {
		return nil, fmt.Errorf("create temp extract dir: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rmErr := os.RemoveAll(tmpDir); rmErr != nil {
				slog.Debug("remove temp runtime dir failed", "dir", tmpDir, "err", rmErr)
			}
		}
	}()

	var totalBytes int64
	for _, f := range zr.File {
		clean := path.Clean(strings.ReplaceAll(f.Name, `\`, "/"))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || strings.HasSuffix(f.Name, "/") {
			continue
		}
		if f.FileInfo().Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("symlink not allowed in runtime.zip: %q", f.Name)
		}
		dest := filepath.Join(tmpDir, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return nil, err
		}
		remaining := MaxRuntimeExtractedBytes - totalBytes
		if remaining < 0 {
			return nil, fmt.Errorf("runtime.zip uncompressed size exceeds safety limit (%d bytes)", MaxRuntimeExtractedBytes)
		}
		rc, openErr := f.Open()
		if openErr != nil {
			return nil, openErr
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, remaining+1))
		closeErr := rc.Close()
		if readErr != nil || closeErr != nil {
			return nil, errors.Join(readErr, closeErr)
		}
		totalBytes += int64(len(data))
		if totalBytes > MaxRuntimeExtractedBytes {
			return nil, fmt.Errorf("runtime.zip uncompressed size exceeds safety limit (%d bytes)", MaxRuntimeExtractedBytes)
		}
		if err := os.WriteFile(dest, data, 0o600); err != nil {
			return nil, err
		}
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".typedock-ready"), []byte(man.RuntimeSHA256+"\n"), 0o600); err != nil {
		return nil, err
	}

	if err := os.Rename(tmpDir, destDir); err != nil {
		// Another goroutine/instance on shared tmp may have won the race; check marker.
		if rawMarker, rErr := os.ReadFile(markerPath); rErr == nil && strings.TrimSpace(string(rawMarker)) == man.RuntimeSHA256 {
			return man, nil
		}
		if rmErr := os.RemoveAll(destDir); rmErr != nil {
			return nil, fmt.Errorf("replace runtime dir: %w", errors.Join(err, rmErr))
		}
		if err2 := os.Rename(tmpDir, destDir); err2 != nil {
			return nil, fmt.Errorf("commit runtime dir: %w", err2)
		}
	}
	committed = true
	return man, nil
}

// InstallToFilesystemAtomic writes validated package files atomically into <baseDir>/<slug>
// for traditional (FastCGI / standalone / persistent Docker) deployments.
// If <baseDir>/<slug> already exists, it is swapped safely and restored on failure.
func InstallToFilesystemAtomic(files map[string][]byte, baseDir, slug string) error {
	if err := ValidateSlug(slug); err != nil {
		return err
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absBase, 0o755); err != nil {
		return fmt.Errorf("directory %s is not writable: %w", absBase, err)
	}
	if !core.CheckDirWritable(absBase) {
		return fmt.Errorf("directory %s is not writable; check filesystem permissions", absBase)
	}

	stageDir, err := os.MkdirTemp(absBase, ".td-stage-"+slug+"-*")
	if err != nil {
		return fmt.Errorf("create staging directory: %w", err)
	}
	stageCommitted := false
	defer func() {
		if !stageCommitted {
			if rmErr := os.RemoveAll(stageDir); rmErr != nil {
				slog.Debug("remove package staging dir failed", "dir", stageDir, "err", rmErr)
			}
		}
	}()

	for rel, data := range files {
		clean := path.Clean(strings.ReplaceAll(rel, `\`, "/"))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
			return fmt.Errorf("unsafe file path: %q", rel)
		}
		dest := filepath.Join(stageDir, filepath.FromSlash(clean))
		absDest, absErr := filepath.Abs(dest)
		if absErr != nil || !strings.HasPrefix(absDest, stageDir+string(filepath.Separator)) {
			return fmt.Errorf("path escape blocked: %q", rel)
		}
		if err := os.MkdirAll(filepath.Dir(absDest), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(absDest, data, 0o644); err != nil {
			return err
		}
	}

	targetDir := filepath.Join(absBase, slug)
	var backupDir string
	if _, statErr := os.Stat(targetDir); statErr == nil {
		backupDir = filepath.Join(absBase, ".td-prev-"+slug+"-"+core.NewID()[:8])
		if err := os.Rename(targetDir, backupDir); err != nil {
			return fmt.Errorf("backup existing package directory: %w", err)
		}
	}

	if err := os.Rename(stageDir, targetDir); err != nil {
		if backupDir != "" {
			if restoreErr := os.Rename(backupDir, targetDir); restoreErr != nil {
				return fmt.Errorf("activate staged package: %w", errors.Join(err, restoreErr))
			}
		}
		return fmt.Errorf("activate staged package: %w", err)
	}
	stageCommitted = true
	if backupDir != "" {
		if rmErr := os.RemoveAll(backupDir); rmErr != nil {
			slog.Debug("remove previous package backup dir failed", "dir", backupDir, "err", rmErr)
		}
	}
	return nil
}
