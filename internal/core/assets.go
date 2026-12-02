package core

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// AssetVersion returns a deterministic cache-busting token for a static asset
// on disk derived from its modification time and byte size (hex "<mtime>-<size>").
// If filePath is empty or cannot be stat'd as a regular file, it falls back to Version.
func AssetVersion(filePath string) string {
	if filePath != "" {
		if fi, err := os.Stat(filePath); err == nil && !fi.IsDir() {
			return fmt.Sprintf("%x-%x", fi.ModTime().Unix(), fi.Size())
		}
	}
	return Version
}

// SafeAssetVersion resolves relPath under rootDir, guarding against directory
// traversal, and returns AssetVersion for the resulting file. If rootDir is
// empty or relPath escapes rootDir, it falls back to Version.
func SafeAssetVersion(rootDir, relPath string) string {
	if rootDir == "" || relPath == "" {
		return Version
	}
	cleanRel, _, _ := strings.Cut(relPath, "#")
	cleanRel, _, _ = strings.Cut(cleanRel, "?")
	cleanRel = strings.TrimPrefix(cleanRel, "/")
	if cleanRel == "" || strings.Contains(cleanRel, "..") {
		return Version
	}
	absRoot, err1 := filepath.Abs(rootDir)
	absFull, err2 := filepath.Abs(filepath.Join(absRoot, filepath.FromSlash(cleanRel)))
	if err1 != nil || err2 != nil || !strings.HasPrefix(absFull, absRoot+string(filepath.Separator)) {
		return Version
	}
	return AssetVersion(absFull)
}

// AppendVersionQuery appends a "v=<ver>" query parameter to rawURL while
// preserving any existing query string or fragment.
func AppendVersionQuery(rawURL, ver string) string {
	if ver == "" {
		return rawURL
	}
	base, frag, hasFrag := strings.Cut(rawURL, "#")
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	out := base + sep + "v=" + url.QueryEscape(ver)
	if hasFrag {
		out += "#" + frag
	}
	return out
}
