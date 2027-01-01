package media

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/core"
)

// Variant describes a generated derived image size (e.g. "thumb", "medium", "large").
type Variant struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	URL        string `json:"url,omitempty"`
	StorageKey string `json:"storage_key,omitempty"`
	MimeType   string `json:"mime_type"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	FileSize   int64  `json:"file_size"`
}

// OptimizedVariantFile is a generated thumbnail/variant file returned by ImageOptimizerHook.
type OptimizedVariantFile struct {
	Name     string
	Suffix   string // e.g. "-400w"
	Ext      string // e.g. ".webp" or ".jpg"
	MimeType string
	Width    int
	Height   int
	Data     []byte
}

// OptimizeResult describes the result of optimizing an uploaded image.
type OptimizeResult struct {
	Data     []byte
	MimeType string
	Ext      string
	Width    int
	Height   int
	Modified bool
	Variants []OptimizedVariantFile
}

// MarshalVariants serializes variants for persistence in media.thumbnails, omitting derived URLs.
func MarshalVariants(variants []Variant) string {
	if len(variants) == 0 {
		return ""
	}
	clean := make([]Variant, 0, len(variants))
	for _, v := range variants {
		if strings.TrimSpace(v.Path) == "" || v.Width <= 0 || v.Height <= 0 {
			continue
		}
		clean = append(clean, Variant{
			Name:       v.Name,
			Path:       v.Path,
			StorageKey: v.StorageKey,
			MimeType:   v.MimeType,
			Width:      v.Width,
			Height:     v.Height,
			FileSize:   v.FileSize,
		})
	}
	if len(clean) == 0 {
		return ""
	}
	sort.Slice(clean, func(i, j int) bool {
		return clean[i].Width < clean[j].Width
	})
	b, err := json.Marshal(clean)
	if err != nil {
		return ""
	}
	return string(b)
}

// UnmarshalVariants parses persisted media.thumbnails JSON and resolves public URLs.
func UnmarshalVariants(raw, mediaBaseURL, basePath string) []Variant {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "[]" {
		return nil
	}
	var list []Variant
	if err := json.Unmarshal([]byte(trimmed), &list); err != nil || len(list) == 0 {
		return nil
	}
	out := make([]Variant, 0, len(list))
	for _, v := range list {
		if strings.TrimSpace(v.Path) == "" || v.Width <= 0 || v.Height <= 0 {
			continue
		}
		v.URL = resolveVariantPublicURL(v.Path, mediaBaseURL, basePath)
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Width < out[j].Width
	})
	return out
}

func resolveVariantPublicURL(storedPath, mediaBaseURL, basePath string) string {
	if strings.HasPrefix(storedPath, "http://") || strings.HasPrefix(storedPath, "https://") {
		return storedPath
	}
	rel := "/uploads/" + strings.TrimPrefix(storedPath, "/")
	return core.MediaPublicURL(mediaBaseURL, basePath, rel)
}

// ResolveThumbnailURL picks the best small preview URL for admin/card thumbnails,
// falling back to item.URL when no generated variants exist.
func ResolveThumbnailURL(item *Item) string {
	if item == nil {
		return ""
	}
	if u := item.BestVariantURL(320); u != "" {
		return u
	}
	return item.URL
}

// BestVariantURL returns the smallest variant whose width is at least minWidth,
// or the largest available variant if all are narrower, or "" if no variants exist.
func (it *Item) BestVariantURL(minWidth int) string {
	if it == nil || len(it.Variants) == 0 {
		return ""
	}
	if minWidth <= 0 {
		for _, v := range it.Variants {
			if v.Name == "thumb" && v.URL != "" {
				return v.URL
			}
		}
		return it.Variants[0].URL
	}
	var largest Variant
	for _, v := range it.Variants {
		if v.URL == "" {
			continue
		}
		if v.Width >= minWidth {
			return v.URL
		}
		if v.Width > largest.Width {
			largest = v
		}
	}
	return largest.URL
}

// ExtractMediaIDFromRelPath extracts the parent media ID from either a main upload path
// ("2026/12/<id>.webp") or a generated variant path ("2026/12/<id>-400w.webp").
func ExtractMediaIDFromRelPath(relPath string) (id string, isVariant bool) {
	base := filepath.Base(strings.TrimSpace(relPath))
	if base == "" || base == "." || base == "/" {
		return "", false
	}
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" || stem == "." {
		return "", false
	}
	if idx := strings.LastIndexByte(stem, '-'); idx > 0 && idx < len(stem)-2 && stem[len(stem)-1] == 'w' {
		digits := stem[idx+1 : len(stem)-1]
		allDigits := len(digits) > 0
		for i := 0; i < len(digits); i++ {
			if digits[i] < '0' || digits[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return stem[:idx], true
		}
	}
	return stem, false
}
