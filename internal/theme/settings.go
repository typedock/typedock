package theme

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/content"
)

// SettingsService manages per-theme settings persisted in site_options["theme.settings.<slug>"].
type SettingsService struct {
	Site *content.SiteService
}

func NewSettingsService(site *content.SiteService) *SettingsService {
	return &SettingsService{Site: site}
}

func (s *SettingsService) optionKey(slug string) string {
	return "theme.settings." + slug
}

// All returns the merged map[group][field]value combining theme.json defaults and saved overrides.
func (s *SettingsService) All(m *Manifest) map[string]map[string]any {
	merged := make(map[string]map[string]any)
	if m == nil {
		return merged
	}
	var saved map[string]any
	if s.Site != nil {
		saved = s.Site.GetMap(s.optionKey(m.Slug))
	}

	for groupKey, group := range m.Settings {
		gm := make(map[string]any)
		var savedGroup map[string]any
		if raw, ok := saved[groupKey].(map[string]any); ok {
			savedGroup = raw
		}
		for fieldKey, field := range group.Fields {
			val := field.Default
			if savedGroup != nil {
				if sv, exists := savedGroup[fieldKey]; exists && sv != nil {
					val = sv
				}
			}
			gm[fieldKey] = val
		}
		merged[groupKey] = gm
	}
	return merged
}

// LookupSetting reads a dotted setting key like "typography.font_family" from an already merged settings map.
func LookupSetting(merged map[string]map[string]any, dottedKey string, def any) any {
	parts := strings.SplitN(dottedKey, ".", 2)
	if len(parts) != 2 {
		return def
	}
	if gm, ok := merged[parts[0]]; ok {
		if v, exists := gm[parts[1]]; exists && v != nil && v != "" {
			return v
		}
	}
	return def
}

// Get retrieves a dotted setting like "typography.font_family" with fallback def.
func (s *SettingsService) Get(m *Manifest, dottedKey string, def any) any {
	return LookupSetting(s.All(m), dottedKey, def)
}

// Save stores user-submitted theme settings for slug.
func (s *SettingsService) Save(slug string, values map[string]map[string]any) error {
	if s.Site == nil {
		return nil
	}
	return s.Site.Set(s.optionKey(slug), values, "theme")
}

var cssSlugRe = regexp.MustCompile(`[^a-z0-9]+`)

// RenderCSSVariables emits the :root { --td-{group}-{field}: ...; } block matching TypeDock's ThemeStyleRenderer.
func RenderCSSVariables(m *Manifest, values map[string]map[string]any) string {
	if m == nil || len(m.Settings) == 0 {
		return ""
	}

	groupKeys := make([]string, 0, len(m.Settings))
	for k := range m.Settings {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)

	var lines []string
	for _, gk := range groupKeys {
		group := m.Settings[gk]
		fieldKeys := make([]string, 0, len(group.Fields))
		for fk := range group.Fields {
			fieldKeys = append(fieldKeys, fk)
		}
		sort.Strings(fieldKeys)

		for _, fk := range fieldKeys {
			field := group.Fields[fk]
			if field.Type == "textarea" || field.Type == "image" {
				continue
			}
			var val any
			if gm, ok := values[gk]; ok {
				val = gm[fk]
			}
			rendered, ok := renderCSSScalar(val)
			if !ok {
				continue
			}
			prop := "--td-" + cssSlug(gk) + "-" + cssSlug(fk)
			lines = append(lines, "    "+prop+": "+rendered+";")
		}
	}

	if len(lines) == 0 {
		return ""
	}
	return ":root {\n" + strings.Join(lines, "\n") + "\n}"
}

func renderCSSScalar(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	switch x := v.(type) {
	case bool:
		return "", false
	case int:
		return fmt.Sprintf("%d", x), true
	case int64:
		return fmt.Sprintf("%d", x), true
	case float64:
		return fmt.Sprintf("%g", x), true
	case string:
		s := strings.NewReplacer("\r", " ", "\n", " ", ";", " ", "}", " ", "{", " ").Replace(x)
		s = strings.TrimSpace(s)
		if s == "" {
			return "", false
		}
		return s, true
	default:
		return "", false
	}
}

func cssSlug(s string) string {
	s = strings.ToLower(s)
	s = cssSlugRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}
