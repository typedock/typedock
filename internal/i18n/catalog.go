package i18n

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/language"
)

const MaxDictionaryBytes = 512 << 10

var (
	localePattern     = regexp.MustCompile(`^[a-z]{2,8}(-[a-z0-9]{1,8})*$`)
	placeholder       = regexp.MustCompile(`\{\{([a-zA-Z_][a-zA-Z_0-9]*)\}\}`)
	errInvalidCatalog = errors.New("expected a JSON object with string values")
)

// Normalize validates a locale code before it can be used in a path.
func Normalize(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "auto" || len(code) > 63 || !localePattern.MatchString(code) {
		return ""
	}
	if _, err := language.Parse(code); err != nil {
		return ""
	}
	return code
}

func Primary(code string) string {
	primary, _, _ := strings.Cut(code, "-")
	return primary
}

func Dir(locale string) string {
	switch Primary(strings.ToLower(locale)) {
	case "ar", "he", "fa", "ur":
		return "rtl"
	default:
		return "ltr"
	}
}

func Decode(r io.Reader) (map[string]string, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxDictionaryBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxDictionaryBytes {
		return nil, errors.New("translation dictionary exceeds size limit")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, errInvalidCatalog
	}
	dict := make(map[string]string, len(raw))
	for key, value := range raw {
		if key == "" || value[0] != '"' {
			return nil, errInvalidCatalog
		}
		var message string
		if err := json.Unmarshal(value, &message); err != nil {
			return nil, err
		}
		dict[key] = message
	}
	return dict, nil
}

type fileEntry struct {
	modTime time.Time
	size    int64
	dict    map[string]string
}

// Files caches a bounded number of validated dictionaries by path and modification time.
type Files struct {
	mu      sync.Mutex
	entries map[string]fileEntry
}

func (f *Files) Load(dir, locale string) map[string]string {
	locale = Normalize(locale)
	if dir == "" || locale == "" {
		return nil
	}
	path := filepath.Join(dir, locale+".json")
	f.mu.Lock()
	defer f.mu.Unlock()
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		delete(f.entries, path)
		return nil
	}
	if entry, ok := f.entries[path]; ok && entry.modTime.Equal(info.ModTime()) && entry.size == info.Size() {
		return entry.dict
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	file, openErr := root.Open(locale + ".json")
	if err := root.Close(); err != nil && openErr == nil {
		openErr = err
		if err := file.Close(); err != nil {
			return nil
		}
	}
	if openErr != nil {
		return nil
	}
	dict, readErr := Decode(file)
	if err := file.Close(); err != nil || readErr != nil {
		dict = nil
	}
	if len(f.entries) >= 32 || f.entries == nil {
		f.entries = make(map[string]fileEntry)
	}
	f.entries[path] = fileEntry{info.ModTime(), info.Size(), dict}
	return dict
}

func (f *Files) Invalidate(dir, locale string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.entries, filepath.Join(dir, locale+".json"))
}

type Translator []map[string]string

func (t Translator) Text(key string, vars map[string]any) string {
	message := key
	for _, dict := range t {
		if value, ok := dict[key]; ok {
			message = value
			break
		}
	}
	if len(vars) == 0 {
		return message
	}
	return placeholder.ReplaceAllStringFunc(message, func(token string) string {
		if value, ok := vars[token[2:len(token)-2]]; ok {
			return fmt.Sprint(value)
		}
		return token
	})
}

func (f *Files) Translator(dir, locale string) Translator {
	locale = Normalize(locale)
	t := Translator{f.Load(dir, locale)}
	if primary := Primary(locale); primary != locale {
		t = append(t, f.Load(dir, primary))
	}
	if Primary(locale) != "en" {
		t = append(t, f.Load(dir, "en"))
	}
	return t
}

func Merge(base, override map[string]string) map[string]string {
	merged := make(map[string]string, len(base)+len(override))
	maps.Copy(merged, base)
	maps.Copy(merged, override)
	return merged
}

// WithLocale passes an already resolved request locale to downstream renderers.
func WithLocale(ctx context.Context, locale string) context.Context {
	return context.WithValue(ctx, localeKey{}, locale)
}

type localeKey struct{}

func Locale(ctx context.Context) string {
	locale, _ := ctx.Value(localeKey{}).(string)
	return locale
}

type translatorKey struct{}

// WithTranslator supplies the host's request-scoped dictionary to bundled integrations.
func WithTranslator(ctx context.Context, translator Translator) context.Context {
	return context.WithValue(ctx, translatorKey{}, translator)
}

func FromContext(ctx context.Context) Translator {
	translator, _ := ctx.Value(translatorKey{}).(Translator)
	return translator
}
