package backup

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Component identifies a logical backup/restore unit.
type Component string

const (
	ComponentContent      Component = "content"
	ComponentSettings     Component = "settings"
	ComponentMediaMeta    Component = "media_meta"
	ComponentUploads      Component = "uploads"
	ComponentThemes       Component = "themes"
	ComponentPlugins      Component = "plugins"
	ComponentEmbedsFiles  Component = "embeds_files"
	ComponentLocalesFiles Component = "locales_files"
	ComponentUsers        Component = "users"
	ComponentMail         Component = "mail"
	ComponentSecrets      Component = "secrets"
)

// ComponentMeta describes a component for UI and CLI presentation.
type ComponentMeta struct {
	ID          Component
	Label       string
	Description string
	DefaultOn   bool
	Sensitive   bool
}

// AllComponents returns all supported backup/restore components in display order.
func AllComponents() []ComponentMeta {
	return []ComponentMeta{
		{ID: ComponentContent, Label: "Content", Description: "Posts, pages, revisions, categories, tags, menus, SEO, locales, embeds, reader scopes", DefaultOn: true},
		{ID: ComponentSettings, Label: "Site & Plugin Settings", Description: "Site options (excluding mail/secrets), plugin KV, external source definitions, change log", DefaultOn: true},
		{ID: ComponentMediaMeta, Label: "Media Library Metadata", Description: "Media records and media tags in the database (kept separate from local upload files)", DefaultOn: true},
		{ID: ComponentUploads, Label: "Uploaded Files", Description: "Local files in public/uploads/ (skip if media is stored on S3/R2)", DefaultOn: true},
		{ID: ComponentThemes, Label: "Themes", Description: "Theme files in themes/", DefaultOn: true},
		{ID: ComponentPlugins, Label: "Plugins", Description: "Plugin files in plugins/", DefaultOn: true},
		{ID: ComponentEmbedsFiles, Label: "Embed Templates", Description: "Embed templates in embeds/", DefaultOn: true},
		{ID: ComponentLocalesFiles, Label: "Custom Locales", Description: "Custom translation files in storage/locales/", DefaultOn: true},
		{ID: ComponentUsers, Label: "Users & API Keys", Description: "User accounts and API keys (sessions & password resets are always excluded)", DefaultOn: false},
		{ID: ComponentMail, Label: "Mail Settings (SMTP)", Description: "Mail driver, SMTP host/port/from settings (password requires Secrets)", DefaultOn: false},
		{ID: ComponentSecrets, Label: "Secrets & Encryption Key", Description: "APP_KEY (for re-sealing 2FA, SMTP password, external credentials) and secret plugin keys", DefaultOn: false, Sensitive: true},
	}
}

// DefaultComponents returns the safe default component set (no secrets, no users/mail).
func DefaultComponents() []Component {
	var out []Component
	for _, m := range AllComponents() {
		if m.DefaultOn {
			out = append(out, m.ID)
		}
	}
	return out
}

// AllNonSecretComponents returns every component except Secrets.
func AllNonSecretComponents() []Component {
	var out []Component
	for _, m := range AllComponents() {
		if !m.Sensitive {
			out = append(out, m.ID)
		}
	}
	return out
}

// ParseComponents parses a comma-separated component list and validates every entry.
func ParseComponents(raw string) ([]Component, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultComponents(), nil
	}
	if strings.EqualFold(raw, "all") {
		var all []Component
		for _, m := range AllComponents() {
			all = append(all, m.ID)
		}
		return all, nil
	}
	valid := map[Component]bool{}
	for _, m := range AllComponents() {
		valid[m.ID] = true
	}
	var out []Component
	for _, part := range strings.Split(raw, ",") {
		c := Component(strings.ToLower(strings.TrimSpace(part)))
		if c == "" {
			continue
		}
		if !valid[c] {
			return nil, fmt.Errorf("unknown backup component %q", part)
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one backup component must be selected")
	}
	return out, nil
}

// HasComponent reports whether target is present in list.
func HasComponent(list []Component, target Component) bool {
	return slices.Contains(list, target)
}

// NormalizeComponents deduplicates and orders components canonically.
func NormalizeComponents(in []Component) []Component {
	if len(in) == 0 {
		return DefaultComponents()
	}
	want := map[Component]bool{}
	for _, c := range in {
		want[c] = true
	}
	var out []Component
	for _, m := range AllComponents() {
		if want[m.ID] {
			out = append(out, m.ID)
		}
	}
	return out
}

// tableSpec defines a database table's ownership and restore ordering constraints.
type tableSpec struct {
	Name          string
	Component     Component
	SelfRefParent bool // table has self-referencing parent_id FK
}

// orderedTables lists every backup-eligible database table in foreign-key-safe insert order.
// Ephemeral tables (sessions, password_resets, jobs, backups, imports, snapshots, migrations)
// are intentionally excluded.
var orderedTables = []tableSpec{
	{Name: "users", Component: ComponentUsers},
	{Name: "api_keys", Component: ComponentUsers},
	{Name: "locales", Component: ComponentContent},
	{Name: "media", Component: ComponentMediaMeta},
	{Name: "media_tags", Component: ComponentMediaMeta},
	{Name: "categories", Component: ComponentContent, SelfRefParent: true},
	{Name: "tags", Component: ComponentContent},
	{Name: "translation_groups", Component: ComponentContent},
	{Name: "posts", Component: ComponentContent, SelfRefParent: true},
	{Name: "post_revisions", Component: ComponentContent},
	{Name: "post_categories", Component: ComponentContent},
	{Name: "post_tags", Component: ComponentContent},
	{Name: "seo_meta", Component: ComponentContent},
	{Name: "menus", Component: ComponentContent},
	{Name: "menu_items", Component: ComponentContent, SelfRefParent: true},
	{Name: "slot_placements", Component: ComponentContent},
	{Name: "embeds", Component: ComponentContent},
	{Name: "reader_scopes", Component: ComponentContent},
	{Name: "external_sources", Component: ComponentSettings},
	{Name: "external_source_credentials", Component: ComponentSecrets},
	{Name: "plugin_kv", Component: ComponentSettings},
	{Name: "change_log", Component: ComponentSettings},
	// site_options is handled specially because rows are split across settings, mail, and secrets.
}

// IsMailOptionKey reports whether a site_options key belongs to the mail component.
func IsMailOptionKey(key string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(key)), "mail.")
}

// IsSecretOptionKey reports whether a site_options key stores sensitive credentials or secrets.
func IsSecretOptionKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" {
		return false
	}
	if k == "mail.smtp_password_enc" ||
		k == "plugin.cloud-storage.secret_key" ||
		k == "plugin.backup.s3_secret_key" {
		return true
	}
	for _, suffix := range []string{
		"_secret", ".secret", "_secret_key", ".secret_key",
		"_password", ".password", "_password_enc", ".password_enc",
		"_token", ".token", "_api_key", ".api_key",
		"_private_key", ".private_key", "_passcode", ".passcode",
		"_passcode_hash", ".passcode_hash",
	} {
		if strings.HasSuffix(k, suffix) {
			return true
		}
	}
	return false
}

// GenerateS3BackupPrefix creates a unique date-random prefix like "backups/20261222-a1b2c3d4e5f6".
func GenerateS3BackupPrefix(now time.Time) string {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("backups/%s-%012x", now.UTC().Format("20060102"), now.UnixNano())
	}
	return fmt.Sprintf("backups/%s-%s", now.UTC().Format("20060102"), hex.EncodeToString(b[:]))
}

// Bundled directory names that can optionally be skipped to keep archives lean.
var (
	bundledThemes  = map[string]bool{"default": true, "kinari": true}
	bundledPlugins = map[string]bool{
		"advanced-blocks":      true,
		"form":                 true,
		"github-docs":          true,
		"redirect":             true,
		"simple-ai-writing":    true,
		"social":               true,
		"translation-progress": true,
		"turnstile-captcha":    true,
	}
	bundledEmbeds = map[string]bool{"card-grid": true, "text-list": true}
)
