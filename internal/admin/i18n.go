package admin

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/i18n"
)

//go:embed locales/*.json
var embeddedLocales embed.FS

type adminCatalog struct {
	dir   string
	files i18n.Files
}

func embeddedDictionary(locale string) map[string]string {
	f, err := embeddedLocales.Open("locales/" + locale + ".json")
	if err != nil {
		return nil
	}
	dict, readErr := i18n.Decode(f)
	if err := f.Close(); err != nil || readErr != nil {
		return nil
	}
	return dict
}

var bundledAdmin = map[string]map[string]string{
	"en": embeddedDictionary("en"),
	"ja": embeddedDictionary("ja"),
}

func (c *adminCatalog) languages() map[string]string {
	labels := make(map[string]string)
	for code, dict := range bundledAdmin {
		labels[code] = dict["_meta.label"]
	}
	if c.dir == "" {
		return labels
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return labels
	}
	for _, entry := range entries {
		name := entry.Name()
		code := strings.TrimSuffix(name, ".json")
		if code == name || code != i18n.Normalize(code) {
			continue
		}
		if dict := c.files.Load(c.dir, code); dict != nil {
			label := dict["_meta.label"]
			if label == "" {
				label = labels[code]
			}
			if label == "" {
				label = code
			}
			labels[code] = label
		}
	}
	return labels
}

type localeOption struct{ Code, Label string }

func localeOptions(labels map[string]string) []localeOption {
	options := make([]localeOption, 0, len(labels))
	for code, label := range labels {
		options = append(options, localeOption{code, label})
	}
	sort.Slice(options, func(i, j int) bool { return options[i].Code < options[j].Code })
	return options
}

func (c *adminCatalog) translator(locale string) i18n.Translator {
	var translator i18n.Translator
	primary := i18n.Primary(locale)
	codes := []string{locale}
	if primary != locale {
		codes = append(codes, primary)
	}
	if primary != "en" {
		codes = append(codes, "en")
	}
	for _, code := range codes {
		translator = append(translator, c.files.Load(c.dir, code), bundledAdmin[code])
	}
	return translator
}

// TimezoneOption represents a selectable IANA timezone option.
type TimezoneOption struct {
	ID    string
	Label string
}

// CommonTimezones lists curated IANA timezones for the General Settings dropdown.
var CommonTimezones = []TimezoneOption{
	{"UTC", "UTC (Coordinated Universal Time)"},
	{"Asia/Tokyo", "Asia/Tokyo (JST, UTC+9)"},
	{"Asia/Seoul", "Asia/Seoul (KST, UTC+9)"},
	{"Asia/Singapore", "Asia/Singapore (SGT, UTC+8)"},
	{"Asia/Taipei", "Asia/Taipei (CST, UTC+8)"},
	{"America/Los_Angeles", "America/Los_Angeles (PT)"},
	{"America/New_York", "America/New_York (ET)"},
	{"Europe/London", "Europe/London (GMT/BST)"},
	{"Europe/Berlin", "Europe/Berlin (CET/CEST)"},
	{"Australia/Sydney", "Australia/Sydney (AEST/AEDT)"},
}

// detectLocaleFromAcceptLanguage parses an HTTP Accept-Language header and
// returns the highest-priority supported admin locale, defaulting to "en".
func detectLocaleFromAcceptLanguage(header string, supported map[string]string) string {
	header = strings.TrimSpace(header)
	if header == "" {
		return "en"
	}

	type candidate struct {
		tag string
		q   float64
		idx int
	}
	var items []candidate
	for i, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		seg := strings.Split(part, ";")
		tag := strings.ToLower(strings.TrimSpace(seg[0]))
		if tag == "" || tag == "*" {
			continue
		}
		q := 1.0
		for _, param := range seg[1:] {
			param = strings.TrimSpace(param)
			if strings.HasPrefix(strings.ToLower(param), "q=") {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil {
					q = parsed
				}
			}
		}
		if !(q > 0 && q <= 1) {
			continue
		}
		items = append(items, candidate{tag: tag, q: q, idx: i})
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].q != items[j].q {
			return items[i].q > items[j].q
		}
		return items[i].idx < items[j].idx
	})

	for _, it := range items {
		if supported[it.tag] != "" {
			return it.tag
		}
		if primary, _, found := strings.Cut(it.tag, "-"); found && supported[primary] != "" {
			return primary
		}
	}
	return "en"
}

// The legacy site setting supplies a default for accounts with no saved preference.
func resolveAdminLocale(r *http.Request, siteDefault string, supported map[string]string) string {
	if q := i18n.Normalize(r.URL.Query().Get("lang")); supported[q] != "" {
		return q
	}
	if user := auth.CurrentUser(r.Context()); user != nil {
		if user.AdminLocale == "auto" {
			return detectLocaleFromAcceptLanguage(r.Header.Get("Accept-Language"), supported)
		}
		if supported[user.AdminLocale] != "" {
			return user.AdminLocale
		}
	} else if cookie, err := r.Cookie("td_admin_locale"); err == nil {
		if code := i18n.Normalize(cookie.Value); supported[code] != "" {
			return code
		}
	}
	if code := i18n.Normalize(siteDefault); supported[code] != "" {
		return code
	}
	return detectLocaleFromAcceptLanguage(r.Header.Get("Accept-Language"), supported)
}

func (h *Handler) adminLanguage(r *http.Request) string {
	return resolveAdminLocale(r, h.Site.Info().AdminLocale, h.locales.languages())
}

func (h *Handler) handleSetLocale(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r.Context())
	loc := strings.ToLower(strings.TrimSpace(r.PostFormValue("locale")))
	if loc != "auto" && h.locales.languages()[loc] == "" {
		http.Error(w, "Unsupported display language", http.StatusBadRequest)
		return
	}
	if err := h.Auth.SetAdminLocale(r.Context(), user.ID, loc); err != nil {
		logTranslationError(r.Context(), err)
		setFlash(w, r, "error", h.locales.translator(h.adminLanguage(r)).Text("admin.locale.save_error", nil))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
		return
	}
	ref := r.PostFormValue("redirect")
	if !core.IsLocalPath(ref) {
		ref = core.URL(r.Context(), "/admin/dashboard")
	}
	if target, err := url.Parse(ref); err == nil {
		query := target.Query()
		query.Del("lang")
		target.RawQuery = query.Encode()
		ref = target.String()
	}
	http.Redirect(w, r, ref, http.StatusFound)
}

func (h *Handler) exportTranslations(w http.ResponseWriter, r *http.Request) {
	dict := i18n.Merge(bundledAdmin["en"], h.locales.files.Load(h.locales.dir, "en"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="en.json"`)
	w.Header().Set("Cache-Control", "private, no-store")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(dict); err != nil {
		logTranslationError(r.Context(), err)
	}
}

func (h *Handler) importTranslations(w http.ResponseWriter, r *http.Request) {
	text := h.locales.translator(h.adminLanguage(r)).Text
	result := func(kind, key string) {
		setFlash(w, r, kind, text("admin.translations."+key, nil))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/general"), http.StatusFound)
	}
	if err := r.ParseMultipartForm(i18n.MaxDictionaryBytes + 8192); err != nil {
		result("error", "invalid")
		return
	}
	file, _, err := r.FormFile("dictionary")
	if err != nil {
		result("error", "invalid")
		return
	}
	dict, readErr := i18n.Decode(file)
	closeErr := file.Close()
	locale := i18n.Normalize(r.PostFormValue("locale"))
	if readErr != nil || closeErr != nil || locale == "" {
		result("error", "invalid")
		return
	}
	if err := saveDictionary(h.locales.dir, locale, dict); err != nil {
		logTranslationError(r.Context(), err)
		result("error", "error")
		return
	}
	h.locales.files.Invalidate(h.locales.dir, locale)
	result("success", "saved")
}

func saveDictionary(dir, locale string, dict map[string]string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".locale-*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(file.Name()); err != nil && !os.IsNotExist(err) {
			logTranslationError(context.Background(), err)
		}
	}()
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	writeErr := encoder.Encode(dict)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	info, err := os.Stat(file.Name())
	if err != nil {
		return err
	}
	if info.Size() > i18n.MaxDictionaryBytes {
		return fs.ErrInvalid
	}
	return os.Rename(file.Name(), filepath.Join(dir, locale+".json"))
}

func logTranslationError(ctx context.Context, err error) {
	slog.WarnContext(ctx, "admin translation operation failed", "err", err)
}
