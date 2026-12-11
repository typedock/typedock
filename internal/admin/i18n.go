package admin

import (
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
)

const adminLocaleCookieName = "td_admin_locale"

// AdminLocaleOption describes a supported admin UI locale.
// Adding a new language only requires adding an entry here and its dictionary in adminTranslations.
type AdminLocaleOption struct {
	Code  string
	Label string
}

// SupportedAdminLocales is the single source of truth for admin UI & installer locales.
var SupportedAdminLocales = []AdminLocaleOption{
	{Code: "en", Label: "English (en)"},
	{Code: "ja", Label: "日本語 (ja)"},
}

// CommonTimezones lists curated IANA timezones for the General Settings dropdown.
var CommonTimezones = []struct {
	ID    string
	Label string
}{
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

var adminTranslations = map[string]map[string]string{
	"en": {
		// Navigation sections
		"nav.section.overview":   "Overview",
		"nav.section.content":    "Content",
		"nav.section.appearance": "Appearance",
		"nav.section.site":       "Site",
		"nav.section.plugins":    "Module & Plugin Tools",
		"nav.section.account":    "Account",

		// Navigation items
		"nav.dashboard":        "Dashboard",
		"nav.posts":            "Posts",
		"nav.pages":            "Pages",
		"nav.media":            "Media",
		"nav.categories":       "Categories",
		"nav.tags":             "Tags",
		"nav.themes":           "Themes",
		"nav.theme_settings":   "Theme settings",
		"nav.menus":            "Menus",
		"nav.slots":            "Slots",
		"nav.menus_and_slots":  "Menus & Slots",
		"nav.embeds":           "Embeds",
		"nav.plugins":          "Modules & Plugins",
		"nav.external_sources": "External Sources",
		"nav.users":            "Users",
		"nav.settings":         "Settings",
		"settings.tab.general": "General",
		"nav.mail":             "Mail Settings",
		"nav.seo":              "SEO & Feeds",
		"nav.api":              "API Keys",
		"nav.update":           "System & Updates",
		"nav.security":         "Security (2FA)",
		"nav.logout":           "Log out",
		"nav.view_site":        "View site →",

		// Modules & Plugins
		"plugins.page_title":       "Modules & Plugins",
		"plugins.modules_title":    "Built-in Modules",
		"plugins.modules_desc":     "Compiled into the Go binary for native performance. Enable, disable, or configure them here (cannot be uninstalled).",
		"plugins.modules_col":      "Module",
		"plugins.dropin_title":     "Plugins",
		"plugins.dropin_desc":      "Drop-in JavaScript plugins under plugins/ executed inside a 200ms goja sandbox.",
		"plugins.dropin_col":       "Plugin",
		"plugins.upload_title":     "Install Drop-in Plugin (.zip)",
		"plugins.upload_desc":      "Upload a ZIP archive containing plugin.json and plugin.js.",
		"plugins.upload_btn":       "Upload & Install",
		"plugins.col.capabilities": "Capabilities",
		"plugins.col.status":       "Status",
		"plugins.col.actions":      "Actions",
		"plugins.status.enabled":   "Enabled",
		"plugins.status.disabled":  "Disabled",
		"plugins.btn.configure":    "Configure",
		"plugins.btn.enable":       "Enable",
		"plugins.btn.disable":      "Disable",
		"plugins.badge.builtin":    "Built-in",
		"plugins.badge.js":         "JS Plugin",
		"plugins.empty_modules":    "No built-in modules registered.",
		"plugins.empty_plugins":    "No drop-in plugins discovered yet. Add plugins under plugins/<slug>/ or upload a ZIP archive below.",
		"plugins.back_all":         "← All Modules & Plugins",

		// Dashboard
		"dash.title":           "Dashboard",
		"dash.published_posts": "Published Posts",
		"dash.draft_posts":     "Draft Posts",
		"dash.pages":           "Pages",
		"dash.media":           "Media Files",
		"dash.recent_posts":    "Recent Posts",
		"dash.new_post":        "+ New Post",
		"dash.empty":           "No posts yet. Create your first post!",

		// Posts / Pages list
		"list.all":         "All",
		"list.published":   "Published",
		"list.draft":       "Draft",
		"list.scheduled":   "Scheduled",
		"list.trash":       "Trash",
		"list.search":      "Search...",
		"list.filter":      "Filter",
		"list.new_post":    "+ New Post",
		"list.new_page":    "+ New Page",
		"list.col.title":   "Title",
		"list.col.slug":    "Slug",
		"list.col.status":  "Status",
		"list.col.author":  "Author",
		"list.col.updated": "Updated",
		"list.col.actions": "Actions",
		"list.empty":       "No items found.",
		"list.edit":        "Edit",
		"list.restore":     "Restore",
		"list.delete":      "Delete",
		"list.trash_btn":   "Trash",
		"list.confirm_del": "Permanently delete?",

		// Post / Page Editor
		"editor.new_post":          "New Post",
		"editor.edit_post":         "Edit Post",
		"editor.new_page":          "New Page",
		"editor.edit_page":         "Edit Page",
		"editor.status":            "Status",
		"editor.publish_date":      "Publish Date",
		"editor.preview":           "Preview",
		"editor.view_live":         "View",
		"editor.save":              "Save",
		"editor.title_placeholder": "Enter title...",
		"editor.slug":              "Slug",
		"editor.ai_assistant":      "AI Writing Assistant",
		"editor.ai_outline":        "Generate Outline",
		"editor.ai_summary":        "Draft Excerpt / Summary",
		"editor.ai_meta":           "Draft Meta Description",
		"editor.ai_polish":         "Improve Intro",
		"editor.ai_prompt":         "Prompt",
		"editor.ai_generate":       "Generate",
		"editor.ai_copy":           "Copy",
		"editor.ai_apply_excerpt":  "Apply to Excerpt",
		"editor.ai_apply_meta":     "Apply to Meta Description",
		"editor.categories":        "Categories",
		"editor.manage_categories": "Manage categories",
		"editor.no_categories":     "No categories yet.",
		"editor.create_one":        "Create one",
		"editor.tags":              "Tags",
		"editor.manage_tags":       "Manage tags",
		"editor.no_tags":           "No tags yet.",
		"editor.tags_placeholder":  "Search or add tags (Enter or comma to add)...",
		"editor.tags_search_only":  "Search tags...",
		"editor.tags_popular":      "Popular tags",
		"editor.tags_show_all":     "Show all tags",
		"editor.tags_create_fmt":   "Create \"%s\" as a new tag",
		"editor.tags_new_badge":    "NEW",
		"editor.tags_empty_match":  "No matching tags.",
		"editor.excerpt_seo":       "Excerpt & SEO",
		"editor.excerpt":           "Excerpt",
		"editor.excerpt_ph":        "Short summary...",
		"editor.excerpt_hint":      "Optional. Leave blank to hide the lede on single posts while cards and SEO meta automatically fall back to the opening text.",
		"editor.seo_title":         "SEO Title",
		"editor.seo_title_ph":      "Blank = use post title",
		"editor.meta_description":  "Meta Description",
		"editor.canonical_url":     "Canonical URL",
		"editor.canonical_url_ph":  "https://example.com/original (blank = auto)",
		"editor.noindex":           "Exclude from search engines (noindex)",
		"editor.noindex_hint":      "Adds meta robots noindex and excludes this entry from XML sitemaps.",
		"editor.og_image":          "Featured / OG Image",
		"editor.choose_image":      "Choose image",
		"editor.clear":             "Clear",
		"editor.revisions":         "Revisions",
		"editor.restore_revision":  "Restore",
		"editor.confirm_restore":   "Restore this revision? Current content will be saved as a safety revision.",

		// General Settings
		"settings.general.title":                 "General Settings",
		"settings.general.site_name":             "Site Name",
		"settings.general.site_desc":             "Site Description",
		"settings.general.favicon":               "Site Icon (Favicon)",
		"settings.general.favicon_choose":        "Choose icon",
		"settings.general.favicon_reset":         "Reset to default",
		"settings.general.favicon_default_badge": "Using default TypeDock icon",
		"settings.general.favicon_hint":          "Shown in browser tabs and bookmarks. PNG, WebP, or ICO (recommended: square, 32×32 to 512×512). Leave empty to use the default TypeDock icon.",
		"settings.general.site_lang":             "Public Site Language",
		"settings.general.admin_locale":          "Admin UI Language",
		"settings.general.timezone":              "Timezone (for publish & schedule times)",
		"settings.general.home_mode":             "Home Mode",
		"settings.general.home_archive":          "Latest Posts Archive",
		"settings.general.home_page":             "Static Page",
		"settings.general.home_page_id":          "Home Page (when Static Page mode)",
		"settings.general.none":                  "— None —",
		"settings.general.archive_slug":          "Posts Archive Slug",
		"settings.general.archive_label":         "Posts Archive Label",
		"settings.general.permalink_mode":        "Post URL Structure",
		"settings.general.permalink_archive":     "Archive prefix (/{posts_slug}/{post-slug})",
		"settings.general.permalink_category":    "Category prefix (/{category}/{post-slug})",
		"settings.general.permalink_hint":        "In Category prefix mode, posts use /{category}/{slug} (falling back to /{posts_slug}/{slug} if uncategorized), category archives live at /{category} (overridable by a static page of the same slug), and old /{posts_slug}/{slug} links auto-redirect (301). Use the built-in Redirects module for custom rules.",
		"settings.general.per_page":              "Posts Per Page",
		"settings.general.embed_hosts":           "Additional Allowed Embed Hosts",
		"settings.general.embed_hosts_hint":      "One hostname per line or comma-separated (e.g. www.docswell.com). Added on top of built-in providers (YouTube, Vimeo, Speaker Deck, CodePen, Spotify) for iframe embeds.",
		"settings.general.save":                  "Save Settings",
		"editor.parent_page":                     "Parent Page",
		"editor.sort_order":                      "Sort Order",
		"editor.sort_order_hint":                 "Lower numbers appear first in page trees and child lists (default: 0).",
		"editor.parent_none":                     "— None (Top-level / custom path) —",
		"editor.slug_page_hint":                  "No parent selected: you may include '/' in the slug (e.g. company/about or legal/privacy).",
		"editor.slug_child_hint":                 "Child of a parent page: enter only this page's last path segment; the parent path is prepended automatically.",
		"editor.public_url_preview":              "Public URL",

		// Mail Settings
		"mail.title":              "Mail Settings",
		"mail.transport_title":    "Outbound Mail Transport",
		"mail.transport_desc":     "Configure SMTP or local sendmail for Form Block notifications and system emails.",
		"mail.driver":             "Mail Driver",
		"mail.driver.disabled":    "Disabled",
		"mail.driver.smtp":        "SMTP (Recommended)",
		"mail.driver.sendmail":    "Local sendmail (/usr/sbin/sendmail)",
		"mail.from_email":         "From Email",
		"mail.from_name":          "From Name",
		"mail.notify_email":       "Default Notification Recipient(s)",
		"mail.notify_email_hint":  "Comma-separated email addresses used by Form Block unless overridden per form.",
		"mail.smtp_host":          "SMTP Host",
		"mail.smtp_port":          "Port",
		"mail.smtp_enc":           "Encryption",
		"mail.smtp_user":          "SMTP Username",
		"mail.smtp_pass":          "SMTP Password",
		"mail.smtp_pass_saved":    "Saved (leave blank to keep current password)",
		"mail.smtp_pass_ph":       "Enter SMTP password",
		"mail.smtp_pass_clear":    "Clear saved password",
		"mail.sendmail_path":      "Sendmail Binary Path",
		"mail.sendmail_hint":      "Available on most Linux shared hosts. From Email should belong to your server domain.",
		"mail.save":               "Save Mail Settings",
		"mail.test_title":         "Send Test Email",
		"mail.test_desc":          "Save settings above first, then send a test email to verify delivery.",
		"mail.test_btn":           "Send Test Email",
		"mail.provider_active":    "Active Mail Provider Plugin",
		"mail.provider_desc":      "Outbound emails are currently handled by this plugin via the provides: [\"mail\"] hook. From Email, From Name, and Default Notification Recipient below are still passed as defaults; SMTP/sendmail acts as fallback if the plugin is disabled.",
		"mail.provider_configure": "Configure Plugin",
		"mail.provider_tip":       "Need Brevo, Mailjet, Resend, or another HTTP API? Install a drop-in JS plugin with provides: [\"mail\"] (see docs/plugin-mail-provider.md).",

		// Users & 2FA
		"users.title":                      "Users & Security",
		"users.add":                        "Add User",
		"users.col.name":                   "Name",
		"users.col.email":                  "Email",
		"users.col.role":                   "Role",
		"users.col.2fa":                    "2FA",
		"users.you":                        "You",
		"users.2fa_enabled":                "2FA Enabled",
		"users.2fa_off":                    "2FA Off",
		"users.2fa_setup":                  "Setup 2FA",
		"users.2fa_manage":                 "Manage",
		"users.2fa_card_title":             "Your Two-Factor Authentication (2FA)",
		"users.2fa_card_desc":              "Protect your account with a TOTP authenticator app (Google Authenticator, 1Password, Authy, etc.).",
		"users.2fa_enabled_msg":            "Two-factor authentication is currently enabled on your account.",
		"users.2fa_disable_btn":            "Disable 2FA",
		"users.2fa_disable_confirm":        "Disable 2FA for your account?",
		"users.2fa_disable_password_label": "Current password (required to disable 2FA)",
		"users.2fa_scan_hint":              "Scan this QR code with your authenticator app, or enter the manual secret below.",
		"users.2fa_manual_secret":          "Manual Setup Secret (Base32)",
		"users.2fa_otpauth_uri":            "Show otpauth:// URI",
		"users.2fa_code_label":             "6-digit verification code",
		"users.2fa_enable_btn":             "Verify & Enable 2FA",

		// Embeds
		"embeds.title":                      "Embeds",
		"embeds.subtitle":                   "Embed latest posts or pages into external sites and SaaS landing pages via iframe & JS.",
		"embeds.new":                        "+ New Embed",
		"embeds.new_title":                  "New Embed",
		"embeds.edit_title":                 "Edit Embed",
		"embeds.back_to_list":               "Back to Embeds",
		"embeds.clear_all_cache":            "Clear All Cache",
		"embeds.clear_cache":                "Clear Cache",
		"embeds.list_heading":               "Configured Embeds",
		"embeds.col_name":                   "Name / Endpoint",
		"embeds.col_template":               "Template",
		"embeds.col_source":                 "Data Source",
		"embeds.col_origins":                "Allowed Origins",
		"embeds.col_cache":                  "Cache TTL",
		"embeds.col_status":                 "Status",
		"embeds.col_actions":                "Actions",
		"embeds.status_active":              "Active",
		"embeds.status_disabled":            "Disabled",
		"embeds.copy_code":                  "Copy Code",
		"embeds.copied":                     "Copied!",
		"embeds.delete_confirm":             "Delete this embed? External pages referencing this slug will stop displaying it.",
		"embeds.empty":                      "No embeds configured yet. Create your first embed to display news or cards on external sites.",
		"embeds.templates_heading":          "Installed Embed Templates (embeds/)",
		"embeds.no_templates":               "No embed templates found under embeds/.",
		"embeds.templates_hint":             "Place custom declarative templates (embed.json, template.html, style.css) under embeds/<slug>/ to make them selectable here.",
		"embeds.section_basic":              "Basic Settings",
		"embeds.section_source":             "Data Source",
		"embeds.section_style":              "Appearance & CSS",
		"embeds.section_delivery":           "Delivery, Origins & Cache",
		"embeds.field_name":                 "Name",
		"embeds.field_slug":                 "Slug",
		"embeds.field_slug_hint":            "Used in data-typedock-embed=\"slug\" and /embeds/{slug}/iframe (ASCII letters, numbers, hyphens).",
		"embeds.field_status":               "Status",
		"embeds.field_template":             "Template",
		"embeds.field_source_type":          "Source Type",
		"embeds.source_posts":               "Posts (Latest News / Articles)",
		"embeds.source_pages":               "Pages (Static / Child Pages)",
		"embeds.field_count":                "Item Count (1-50)",
		"embeds.field_category":             "Category Filter (optional)",
		"embeds.field_tag":                  "Tag Filter (optional)",
		"embeds.field_parent_page":          "Parent Page Filter (optional)",
		"embeds.option_all":                 "All",
		"embeds.option_all_pages":           "All Published Pages",
		"embeds.field_inherit_theme":        "Inherit active theme base tokens (key color / font) & assets/embeds.css",
		"embeds.field_inherit_theme_hint":   "Applies active theme --td-* color/font tokens and loads themes/<active>/assets/embeds.css if present.",
		"embeds.field_show_date":            "Show date",
		"embeds.field_show_category":        "Show category badge",
		"embeds.field_show_excerpt":         "Show excerpt (card template)",
		"embeds.field_accent_color":         "Accent Color (override)",
		"embeds.field_text_color":           "Text Color (override)",
		"embeds.field_bg_color":             "Iframe Background (blank = transparent)",
		"embeds.field_card_bg_color":        "Card Background",
		"embeds.field_border_color":         "Border Color",
		"embeds.field_border_radius":        "Border Radius",
		"embeds.field_font_family":          "Font Family (override)",
		"embeds.field_custom_css":           "Custom CSS (scoped inside iframe)",
		"embeds.field_custom_css_hint":      "Optional raw CSS applied inside this embed iframe only. Cannot affect the parent page.",
		"embeds.field_allowed_origins":      "Allowed Origins (CSP frame-ancestors)",
		"embeds.field_allowed_origins_hint": "Default * allows embedding anywhere. To restrict, list origins separated by commas (e.g. https://example.com, https://*.example.com).",
		"embeds.field_cache_ttl":            "Cache TTL (seconds)",
		"embeds.field_cache_ttl_hint":       "Default 3600 (60 minutes). Automatically purged when posts or embed settings change. Set 0 to disable cache.",
		"embeds.create_btn":                 "Create Embed",
		"embeds.save_btn":                   "Save Changes",
		"embeds.btn_edit":                   "Edit",
		"embeds.btn_delete":                 "Delete",
		"embeds.btn_cancel":                 "Cancel",
		"embeds.snippet_heading":            "Embed Code",
		"embeds.snippet_hint":               "Paste this snippet where you want the embed to appear. Links open in a new tab (target=\"_blank\") and iframe height adjusts automatically.",
		"embeds.preview_heading":            "Live Preview",
		"embeds.preview_after_create":       "Create this embed to get its copy-paste snippet and live responsive preview.",

		// Slots & Menus
		"slots.title":             "Slots & Widgets",
		"slots.intro":             "Slots are designated insertion areas built into your active theme. Place, edit, and reorder components (such as Search Form, Latest Posts, or Social Share) here. Slots with no custom placements automatically fall back to the theme's default components.",
		"slots.add_title":         "Add Component to Slot",
		"slots.edit_title":        "Edit Slot Placement",
		"slots.field.slot":        "Slot",
		"slots.field.component":   "Component",
		"slots.field.params":      "Params (JSON)",
		"slots.field.order":       "Sort Order",
		"slots.fill_defaults":     "Insert default JSON",
		"slots.btn.add":           "Add to Slot",
		"slots.btn.save":          "Save Changes",
		"slots.btn.cancel":        "Cancel",
		"slots.btn.edit":          "Edit",
		"slots.btn.remove":        "Remove",
		"slots.empty":             "No custom slot placements configured. The active theme's default components are currently shown.",
		"slots.theme_slots_title": "Theme Slot Reference",
		"slots.theme_slots_desc":  "Insertion slots declared by the active theme's theme.json.",
		"slots.col.context":       "Pages",
		"slots.col.state":         "Status",
		"slots.col.defaults":      "Theme Defaults",
		"slots.state.custom":      "Customized",
		"slots.state.default":     "Theme default",
		"menus.theme_locations":   "Locations used by the active theme",

		// Auto locale & Installer wizard
		"settings.general.admin_locale_auto": "Auto (browser language)",
		"install.page_title":                 "Install TypeDock",
		"install.heading":                    "TypeDock Setup Wizard",
		"install.subtitle":                   "Configure storage, database, site info, and your administrator account in 3 steps.",
		"install.language":                   "Language",
		"install.step1":                      "Environment, Storage & DB",
		"install.step2":                      "Site & Theme",
		"install.step3":                      "Admin Account",
		"install.env_check":                  "Environment Check",
		"install.storage_heading":            "Storage Directory (storage/)",
		"install.storage_local_title":        "Standard Mode (Inside App Directory — Default)",
		"install.storage_local_desc":         "Works immediately with zero extra setup. Direct web access is blocked with HTTP 403 via .htaccess.",
		"install.storage_external_title":     "Secure Mode (Outside Webroot)",
		"install.storage_writable":           "Writable",
		"install.storage_external_desc":      "Isolates database, backups, and secrets outside public_html and saves the path to config.json.",
		"install.storage_external_label":     "External storage path (absolute path or relative to app root)",
		"install.storage_external_hint":      "config.json will be generated automatically and applied without restarting FastCGI.",
		"install.db_heading":                 "Database",
		"install.db_driver":                  "Database Driver",
		"install.db_sqlite":                  "SQLite (WAL mode — zero config, fastest)",
		"install.db_mysql":                   "MySQL 8 / MariaDB",
		"install.db_postgres":                "PostgreSQL 14+",
		"install.db_libsql":                  "Turso / libSQL (Hrana HTTP)",
		"install.db_host":                    "Host",
		"install.db_port":                    "Port",
		"install.db_database":                "Database Name",
		"install.db_username":                "Username",
		"install.db_password":                "Password",
		"install.db_url_label":               "Connection URL (optional; required for libSQL)",
		"install.db_url_placeholder":         "libsql://your-db.turso.io or postgres://...",
		"install.db_auth_token":              "libSQL / Turso Auth Token",
		"install.btn_test_db":                "Test Storage & DB Connection",
		"install.step1_progress":             "Step 1 / 3",
		"install.btn_next_site":              "Next: Site & Theme",
		"install.btn_back":                   "Back",
		"install.btn_next_admin":             "Next: Admin Account",
		"install.site_heading":               "Site Details",
		"install.site_name":                  "Site Name",
		"install.site_name_default":          "My TypeDock Site",
		"install.site_desc":                  "Site Description",
		"install.site_desc_default":          "Fast, minimal-attack-surface CMS powered by Go",
		"install.theme_heading":              "Choose Starter Theme",
		"install.theme_default_desc":         "Declarative Pongo2 theme",
		"install.with_demo":                  "Seed sample welcome post, About page, categories, and primary menu",
		"install.admin_heading":              "Initial Administrator Account",
		"install.admin_name":                 "Display Name",
		"install.admin_email":                "Email Address (Login ID)",
		"install.admin_password":             "Password (min 8 characters)",
		"install.admin_password_confirm":     "Confirm Password",
		"install.summary_heading":            "Review Configuration",
		"install.summary_site":               "Site",
		"install.summary_theme":              "Theme",
		"install.summary_db":                 "Database",
		"install.summary_storage":            "Storage",
		"install.btn_submit":                 "Install TypeDock",
		"install.pw_strength_prefix":         "Strength: ",
		"install.pw_weak":                    "Weak (at least 8 characters required)",
		"install.pw_fair":                    "Fair",
		"install.pw_good":                    "Good",
		"install.pw_strong":                  "Strong",
		"install.pw_very_strong":             "Very strong",
		"install.pw_mismatch":                "Passwords do not match",
		"install.test_running":               "Testing storage & database connection...",
		"install.test_outside_webroot":       " [outside webroot]",
		"install.test_failed":                "Connection failed",
		"install.test_request_failed":        "Test request failed: ",
	},
	"ja": {
		// Navigation sections
		"nav.section.overview":   "概要",
		"nav.section.content":    "コンテンツ",
		"nav.section.appearance": "外観",
		"nav.section.site":       "サイト設定",
		"nav.section.plugins":    "モジュール・プラグイン機能",
		"nav.section.account":    "アカウント",

		// Navigation items
		"nav.dashboard":        "ダッシュボード",
		"nav.posts":            "投稿",
		"nav.pages":            "固定ページ",
		"nav.media":            "メディア",
		"nav.categories":       "カテゴリー",
		"nav.tags":             "タグ",
		"nav.themes":           "テーマ",
		"nav.theme_settings":   "テーマ設定",
		"nav.menus":            "メニュー",
		"nav.slots":            "スロット配置",
		"nav.menus_and_slots":  "メニュー・スロット",
		"nav.embeds":           "埋め込み (Embeds)",
		"nav.plugins":          "モジュール & プラグイン",
		"nav.external_sources": "外部データ連携",
		"nav.users":            "ユーザー",
		"nav.settings":         "設定",
		"settings.tab.general": "一般設定",
		"nav.mail":             "メール設定",
		"nav.seo":              "SEO・フィード",
		"nav.api":              "API キー",
		"nav.update":           "システム & 更新",
		"nav.security":         "セキュリティ (2FA)",
		"nav.logout":           "ログアウト",
		"nav.view_site":        "サイトを表示 →",

		// Modules & Plugins
		"plugins.page_title":       "モジュール & プラグイン",
		"plugins.modules_title":    "標準モジュール (Built-in Modules)",
		"plugins.modules_desc":     "本体バイナリに同梱された高速ネイティブ機能です。有効化・無効化と設定のみ行えます（追加・削除不可）。",
		"plugins.modules_col":      "モジュール",
		"plugins.dropin_title":     "プラグイン (Plugins)",
		"plugins.dropin_desc":      "plugins/ 配下で動作するドロップイン JS プラグイン（200ms goja サンドボックス実行）。",
		"plugins.dropin_col":       "プラグイン",
		"plugins.upload_title":     "プラグインをインストール (.zip)",
		"plugins.upload_desc":      "plugin.json と plugin.js を含む ZIP アーカイブをアップロードします。",
		"plugins.upload_btn":       "アップロードしてインストール",
		"plugins.col.capabilities": "提供機能",
		"plugins.col.status":       "状態",
		"plugins.col.actions":      "操作",
		"plugins.status.enabled":   "有効",
		"plugins.status.disabled":  "無効",
		"plugins.btn.configure":    "設定",
		"plugins.btn.enable":       "有効化",
		"plugins.btn.disable":      "無効化",
		"plugins.badge.builtin":    "標準同梱",
		"plugins.badge.js":         "JS プラグイン",
		"plugins.empty_modules":    "登録された標準モジュールはありません。",
		"plugins.empty_plugins":    "プラグインが見つかりません。plugins/<slug>/ に配置するか、下のフォームから ZIP をアップロードしてください。",
		"plugins.back_all":         "← モジュール & プラグイン一覧",

		// Dashboard
		"dash.title":           "ダッシュボード",
		"dash.published_posts": "公開済みの投稿",
		"dash.draft_posts":     "下書きの投稿",
		"dash.pages":           "固定ページ",
		"dash.media":           "メディアファイル",
		"dash.recent_posts":    "最近の投稿",
		"dash.new_post":        "+ 新規投稿",
		"dash.empty":           "まだ投稿がありません。最初の記事を作成しましょう！",

		// Posts / Pages list
		"list.all":         "すべて",
		"list.published":   "公開済み",
		"list.draft":       "下書き",
		"list.scheduled":   "予約公開",
		"list.trash":       "ゴミ箱",
		"list.search":      "検索...",
		"list.filter":      "絞り込み",
		"list.new_post":    "+ 新規投稿",
		"list.new_page":    "+ 新規固定ページ",
		"list.col.title":   "タイトル",
		"list.col.slug":    "スラッグ",
		"list.col.status":  "ステータス",
		"list.col.author":  "作成者",
		"list.col.updated": "更新日時",
		"list.col.actions": "操作",
		"list.empty":       "該当する項目がありません。",
		"list.edit":        "編集",
		"list.restore":     "復元",
		"list.delete":      "完全削除",
		"list.trash_btn":   "ゴミ箱へ",
		"list.confirm_del": "完全に削除しますか？",

		// Post / Page Editor
		"editor.new_post":          "新規投稿",
		"editor.edit_post":         "投稿を編集",
		"editor.new_page":          "新規固定ページ",
		"editor.edit_page":         "固定ページを編集",
		"editor.status":            "ステータス",
		"editor.publish_date":      "公開日時",
		"editor.preview":           "プレビュー",
		"editor.view_live":         "公開ページ",
		"editor.save":              "保存",
		"editor.title_placeholder": "タイトルを入力...",
		"editor.slug":              "スラッグ",
		"editor.ai_assistant":      "AI ライティング支援",
		"editor.ai_outline":        "構成案を作成",
		"editor.ai_summary":        "要約・抜粋を作成",
		"editor.ai_meta":           "メタ説明文を作成",
		"editor.ai_polish":         "導入文を改善",
		"editor.ai_prompt":         "プロンプト",
		"editor.ai_generate":       "生成する",
		"editor.ai_copy":           "コピー",
		"editor.ai_apply_excerpt":  "抜粋に反映",
		"editor.ai_apply_meta":     "Meta Description に反映",
		"editor.categories":        "カテゴリー",
		"editor.manage_categories": "カテゴリーを管理",
		"editor.no_categories":     "カテゴリーがまだありません。",
		"editor.create_one":        "新規作成",
		"editor.tags":              "タグ",
		"editor.manage_tags":       "タグを管理",
		"editor.no_tags":           "タグがまだありません。",
		"editor.tags_placeholder":  "タグを検索または新規追加（Enter / カンマで確定）...",
		"editor.tags_search_only":  "タグを検索...",
		"editor.tags_popular":      "よく使うタグ",
		"editor.tags_show_all":     "すべてのタグを表示",
		"editor.tags_create_fmt":   "「%s」を新しいタグとして追加",
		"editor.tags_new_badge":    "新規",
		"editor.tags_empty_match":  "一致するタグがありません。",
		"editor.excerpt_seo":       "抜粋 & SEO 設定",
		"editor.excerpt":           "抜粋",
		"editor.excerpt_ph":        "記事の短い要約...",
		"editor.excerpt_hint":      "任意。空欄のままにすると記事本文のリード文は非表示になり、一覧カードや OGP では本文の冒頭が自動で使われます。",
		"editor.seo_title":         "SEO タイトル",
		"editor.seo_title_ph":      "空欄 = 記事タイトルを使用",
		"editor.meta_description":  "Meta Description",
		"editor.canonical_url":     "Canonical URL（正規URL）",
		"editor.canonical_url_ph":  "https://example.com/original（空欄 = 自動）",
		"editor.noindex":           "検索エンジンにインデックスさせない（noindex）",
		"editor.noindex_hint":      "meta robots に noindex を出力し、XML サイトマップからも除外します。",
		"editor.og_image":          "アイキャッチ / OGP 画像",
		"editor.choose_image":      "画像を選択",
		"editor.clear":             "クリア",
		"editor.revisions":         "リビジョン履歴",
		"editor.restore_revision":  "この版に復元",
		"editor.confirm_restore":   "このリビジョンに復元しますか？（現在の内容は安全のためリビジョンとして保存されます）",

		// General Settings
		"settings.general.title":                 "一般設定",
		"settings.general.site_name":             "サイト名",
		"settings.general.site_desc":             "サイトの説明",
		"settings.general.favicon":               "サイトアイコン（ファビコン）",
		"settings.general.favicon_choose":        "アイコンを選択",
		"settings.general.favicon_reset":         "デフォルトに戻す",
		"settings.general.favicon_default_badge": "デフォルトの TypeDock アイコンを使用中",
		"settings.general.favicon_hint":          "ブラウザのタブやブックマークに表示されます。PNG / WebP / ICO 対応（正方形 32×32〜512×512 推奨）。未設定の場合はデフォルトの TypeDock アイコンが使われます。",
		"settings.general.site_lang":             "公開サイトの言語",
		"settings.general.admin_locale":          "管理画面の表示言語",
		"settings.general.timezone":              "タイムゾーン（公開・予約日時の基準）",
		"settings.general.home_mode":             "トップページの表示",
		"settings.general.home_archive":          "最新の投稿一覧",
		"settings.general.home_page":             "固定ページ",
		"settings.general.home_page_id":          "トップに使う固定ページ",
		"settings.general.none":                  "— 選択なし —",
		"settings.general.archive_slug":          "投稿一覧スラッグ",
		"settings.general.archive_label":         "投稿一覧ラベル",
		"settings.general.permalink_mode":        "記事 URL 構造（パーマリンク）",
		"settings.general.permalink_archive":     "投稿一覧プレフィックス (/{posts_slug}/{post-slug})",
		"settings.general.permalink_category":    "カテゴリプレフィックス (/{category}/{post-slug})",
		"settings.general.permalink_hint":        "カテゴリモードでは記事が /{category}/{slug}（カテゴリ未設定時は /{posts_slug}/{slug}）、カテゴリ一覧が /{category} になります。同スラッグの固定ページを作るとハブページとして優先表示され、旧 /{posts_slug}/{slug} は自動 301 リダイレクトされます。個別の転送ルールは Redirects モジュールで管理できます。",
		"settings.general.per_page":              "1ページあたりの表示件数",
		"settings.general.embed_hosts":           "追加の埋め込み許可ホスト",
		"settings.general.embed_hosts_hint":      "1行に1ホスト名またはカンマ区切りで指定します（例: www.docswell.com）。標準プロバイダ（YouTube / Vimeo / Speaker Deck / CodePen / Spotify）に加えて iframe 埋め込みを許可します。",
		"settings.general.save":                  "設定を保存",
		"editor.parent_page":                     "親ページ",
		"editor.sort_order":                      "表示順 (Sort Order)",
		"editor.sort_order_hint":                 "小さい数値ほどページツリーや子ページ一覧で先に表示されます（デフォルト: 0）。",
		"editor.parent_none":                     "— なし（トップ階層 / スラッシュ直書き可） —",
		"editor.slug_page_hint":                  "親ページ未指定時は slug に「/」を直接含められます（例: company/about, legal/privacy）。",
		"editor.slug_child_hint":                 "親ページ配下のページです。末尾のセグメントのみ入力すると親パスが自動で連結されます。",
		"editor.public_url_preview":              "公開 URL",

		// Mail Settings
		"mail.title":              "メール設定",
		"mail.transport_title":    "メール送信設定",
		"mail.transport_desc":     "Form Block の通知メールやシステムメール送信に使う SMTP または sendmail を設定します。",
		"mail.driver":             "送信方式",
		"mail.driver.disabled":    "無効（送信しない）",
		"mail.driver.smtp":        "SMTP（推奨）",
		"mail.driver.sendmail":    "ローカル sendmail（/usr/sbin/sendmail）",
		"mail.from_email":         "送信元メールアドレス (From)",
		"mail.from_name":          "送信元名",
		"mail.notify_email":       "デフォルト通知先メールアドレス",
		"mail.notify_email_hint":  "カンマ区切りで複数指定可。Form Block 側で個別指定がない場合にここへ通知されます。",
		"mail.smtp_host":          "SMTP ホスト",
		"mail.smtp_port":          "ポート",
		"mail.smtp_enc":           "暗号化",
		"mail.smtp_user":          "SMTP ユーザー名",
		"mail.smtp_pass":          "SMTP パスワード",
		"mail.smtp_pass_saved":    "保存済み（変更しない場合は空欄）",
		"mail.smtp_pass_ph":       "SMTP パスワードを入力",
		"mail.smtp_pass_clear":    "保存済みパスワードを削除",
		"mail.sendmail_path":      "sendmail コマンドパス",
		"mail.sendmail_hint":      "多くの共用 Linux サーバーでそのまま利用できます（From はサーバードメインのアドレスを推奨）。",
		"mail.save":               "メール設定を保存",
		"mail.test_title":         "テストメール送信",
		"mail.test_desc":          "上の設定を保存したあと、テストメールを送信して疎通を確認できます。",
		"mail.test_btn":           "テスト送信",
		"mail.provider_active":    "有効なメール配信プラグイン",
		"mail.provider_desc":      "現在、外部メール送信は provides: [\"mail\"] フック経由でこのプラグインが担当しています。下の送信元・デフォルト通知先は引き続きプラグインへ渡され、プラグイン無効化時は SMTP/sendmail にフォールバックします。",
		"mail.provider_configure": "プラグイン設定",
		"mail.provider_tip":       "Brevo・Mailjet・Resend などの HTTP API を使う場合は、provides: [\"mail\"] を宣言した JS プラグインを導入できます（docs/plugin-mail-provider.md 参照）。",

		// Users & 2FA
		"users.title":                      "ユーザー & 2FA セキュリティ",
		"users.add":                        "ユーザーを追加",
		"users.col.name":                   "名前",
		"users.col.email":                  "メールアドレス",
		"users.col.role":                   "権限",
		"users.col.2fa":                    "2FA",
		"users.you":                        "You",
		"users.2fa_enabled":                "2FA 有効",
		"users.2fa_off":                    "2FA 未設定",
		"users.2fa_setup":                  "2FA を設定",
		"users.2fa_manage":                 "管理",
		"users.2fa_card_title":             "あなたの二要素認証（2FA / TOTP）",
		"users.2fa_card_desc":              "Google Authenticator や 1Password などの認証アプリでログインを保護します。",
		"users.2fa_enabled_msg":            "あなたのアカウントでは二要素認証（2FA）が有効になっています。",
		"users.2fa_disable_btn":            "2FA を無効化",
		"users.2fa_disable_confirm":        "あなたのアカウントの 2FA を無効化しますか？",
		"users.2fa_disable_password_label": "現在のパスワード（2FA 無効化に必要）",
		"users.2fa_scan_hint":              "認証アプリでこの QR コードを読み取るか、シークレットキーを手動入力して 6 桁コードで確認してください。",
		"users.2fa_manual_secret":          "手動設定シークレット (Base32)",
		"users.2fa_otpauth_uri":            "otpauth:// URI を表示",
		"users.2fa_code_label":             "6 桁の確認コード",
		"users.2fa_enable_btn":             "確認して 2FA を有効化",

		// Embeds
		"embeds.title":                      "埋め込み (Embeds)",
		"embeds.subtitle":                   "新着お知らせや固定ページ一覧を、外部サイトやSaaSのトップページに JS + iframe で埋め込めます。",
		"embeds.new":                        "+ 新規作成",
		"embeds.new_title":                  "埋め込みを新規作成",
		"embeds.edit_title":                 "埋め込みを編集",
		"embeds.back_to_list":               "一覧へ戻る",
		"embeds.clear_all_cache":            "全キャッシュを削除",
		"embeds.clear_cache":                "キャッシュを削除",
		"embeds.list_heading":               "作成済みの埋め込み",
		"embeds.col_name":                   "名前 / エンドポイント",
		"embeds.col_template":               "テンプレート",
		"embeds.col_source":                 "データソース",
		"embeds.col_origins":                "許可オリジン",
		"embeds.col_cache":                  "キャッシュ TTL",
		"embeds.col_status":                 "ステータス",
		"embeds.col_actions":                "操作",
		"embeds.status_active":              "公開中",
		"embeds.status_disabled":            "無効",
		"embeds.copy_code":                  "コードをコピー",
		"embeds.copied":                     "コピーしました",
		"embeds.delete_confirm":             "この埋め込みを削除しますか？外部ページに貼り付け済みの埋め込みは表示されなくなります。",
		"embeds.empty":                      "まだ埋め込みが作成されていません。お知らせ一覧やカード一覧を作成して外部ページに貼り付けましょう。",
		"embeds.templates_heading":          "インストール済みテンプレート (embeds/)",
		"embeds.no_templates":               "embeds/ 配下にテンプレートが見つかりません。",
		"embeds.templates_hint":             "embeds/<slug>/ 配下に embed.json・template.html・style.css を配置すると、独自の埋め込みテンプレートとして選択できます。",
		"embeds.section_basic":              "基本設定",
		"embeds.section_source":             "データソース",
		"embeds.section_style":              "外観・CSS 設定",
		"embeds.section_delivery":           "配信・オリジン・キャッシュ",
		"embeds.field_name":                 "名前",
		"embeds.field_slug":                 "スラッグ",
		"embeds.field_slug_hint":            "data-typedock-embed=\"slug\" および /embeds/{slug}/iframe で使用されます（半角英数字とハイフン）。",
		"embeds.field_status":               "ステータス",
		"embeds.field_template":             "テンプレート",
		"embeds.field_source_type":          "データ種別",
		"embeds.source_posts":               "投稿（新着お知らせ・記事）",
		"embeds.source_pages":               "固定ページ（一覧・子ページ）",
		"embeds.field_count":                "表示件数 (1〜50)",
		"embeds.field_category":             "カテゴリー絞り込み（任意）",
		"embeds.field_tag":                  "タグ絞り込み（任意）",
		"embeds.field_parent_page":          "親ページ絞り込み（任意）",
		"embeds.option_all":                 "すべて",
		"embeds.option_all_pages":           "すべての公開ページ",
		"embeds.field_inherit_theme":        "有効テーマの基本スタイル（キーカラー・フォント）と assets/embeds.css を継承する",
		"embeds.field_inherit_theme_hint":   "有効テーマの --td-* 変数（色・フォント）を継承し、themes/<active>/assets/embeds.css が存在すれば読み込みます。",
		"embeds.field_show_date":            "日付を表示",
		"embeds.field_show_category":        "カテゴリーバッジを表示",
		"embeds.field_show_excerpt":         "抜粋を表示（カード用）",
		"embeds.field_accent_color":         "アクセントカラー（上書き）",
		"embeds.field_text_color":           "文字色（上書き）",
		"embeds.field_bg_color":             "iframe 背景色（空欄で透過）",
		"embeds.field_card_bg_color":        "カード背景色",
		"embeds.field_border_color":         "ボーダー色",
		"embeds.field_border_radius":        "角丸 (border-radius)",
		"embeds.field_font_family":          "フォントファミリー（上書き）",
		"embeds.field_custom_css":           "カスタム CSS（iframe 内専用）",
		"embeds.field_custom_css_hint":      "この埋め込みの iframe 内だけに適用されます。埋め込み元の親ページには影響しません。",
		"embeds.field_allowed_origins":      "許可オリジン (CSP frame-ancestors)",
		"embeds.field_allowed_origins_hint": "デフォルトの * は全サイトで埋め込み可能。制限する場合はカンマ区切りで指定してください（例: https://example.com, https://*.example.com）。",
		"embeds.field_cache_ttl":            "キャッシュ TTL（秒）",
		"embeds.field_cache_ttl_hint":       "デフォルトは 3600 秒（60分）。記事の公開・更新や設定変更時に自動パージされます。0 でキャッシュ無効。",
		"embeds.create_btn":                 "埋め込みを作成",
		"embeds.save_btn":                   "変更を保存",
		"embeds.btn_edit":                   "編集",
		"embeds.btn_delete":                 "削除",
		"embeds.btn_cancel":                 "キャンセル",
		"embeds.snippet_heading":            "埋め込みコード",
		"embeds.snippet_hint":               "表示したい場所に貼り付けてください。リンクは別タブ（target=\"_blank\"）で開き、iframe の高さは自動調整されます。",
		"embeds.preview_heading":            "ライブプレビュー",
		"embeds.preview_after_create":       "作成すると、ここに埋め込みコードとレスポンシブプレビューが表示されます。",

		// Slots & Menus
		"slots.title":             "スロット配置",
		"slots.intro":             "テーマ内にあらかじめ用意された差し込みスロットに、検索フォーム・最新記事・SNSシェアなどのコンポーネントを自由に設置・編集・並び替えできる機能です。未配置のスロットにはテーマ既定のコンポーネントが自動的に表示されます。",
		"slots.add_title":         "スロットにコンポーネントを追加",
		"slots.edit_title":        "スロット配置を編集",
		"slots.field.slot":        "配置先スロット",
		"slots.field.component":   "コンポーネント",
		"slots.field.params":      "パラメータ (JSON)",
		"slots.field.order":       "並び順",
		"slots.fill_defaults":     "デフォルト JSON を入力",
		"slots.btn.add":           "スロットに追加",
		"slots.btn.save":          "変更を保存",
		"slots.btn.cancel":        "キャンセル",
		"slots.btn.edit":          "編集",
		"slots.btn.remove":        "削除",
		"slots.empty":             "カスタム配置はまだありません。現在は有効テーマの既定コンポーネントが表示されています。",
		"slots.theme_slots_title": "現在のテーマで利用できるスロット一覧",
		"slots.theme_slots_desc":  "有効なテーマの theme.json で定義されている差し込みエリアです。",
		"slots.col.context":       "表示対象",
		"slots.col.state":         "適用状態",
		"slots.col.defaults":      "テーマ既定コンポーネント",
		"slots.state.custom":      "カスタム配置中",
		"slots.state.default":     "テーマ既定",
		"menus.theme_locations":   "有効テーマが参照するロケーション",

		// 自動言語判定 & インストールウィザード
		"settings.general.admin_locale_auto": "自動（ブラウザの言語に従う）",
		"install.page_title":                 "TypeDock インストール",
		"install.heading":                    "TypeDock セットアップウィザード",
		"install.subtitle":                   "ストレージ配置・データベース・サイト設定・管理者アカウントを 3 ステップで初期構築します。",
		"install.language":                   "表示言語",
		"install.step1":                      "環境・ストレージ・DB",
		"install.step2":                      "サイト・テーマ",
		"install.step3":                      "管理者アカウント",
		"install.env_check":                  "環境チェック",
		"install.storage_heading":            "ストレージ（storage/）の配置先",
		"install.storage_local_title":        "標準モード（アプリ直下・デフォルト）",
		"install.storage_local_desc":         "追加設定なしでそのまま稼働します。.htaccess により外部アクセスは HTTP 403 でブロックされます。",
		"install.storage_external_title":     "セキュアモード（公開ディレクトリ外）",
		"install.storage_writable":           "書込可",
		"install.storage_external_desc":      "DB・バックアップ・秘密鍵を public_html の外に完全隔離し、config.json へ保存します。",
		"install.storage_external_label":     "公開ディレクトリ外のストレージパス（絶対パスまたはアプリからの相対パス）",
		"install.storage_external_hint":      "config.json が自動生成され、FastCGI の再起動なしですぐ切り替わります。",
		"install.db_heading":                 "データベース",
		"install.db_driver":                  "データベースドライバ",
		"install.db_sqlite":                  "SQLite（WAL モード・設定不要・最速）",
		"install.db_mysql":                   "MySQL 8 / MariaDB",
		"install.db_postgres":                "PostgreSQL 14+",
		"install.db_libsql":                  "Turso / libSQL（Hrana HTTP）",
		"install.db_host":                    "ホスト",
		"install.db_port":                    "ポート",
		"install.db_database":                "データベース名",
		"install.db_username":                "ユーザー名",
		"install.db_password":                "パスワード",
		"install.db_url_label":               "接続 URL（任意 / libSQL の場合は必須）",
		"install.db_url_placeholder":         "libsql://your-db.turso.io または postgres://...",
		"install.db_auth_token":              "libSQL / Turso Auth Token",
		"install.btn_test_db":                "ストレージ & DB 接続テスト",
		"install.step1_progress":             "Step 1 / 3",
		"install.btn_next_site":              "次へ（サイト設定）",
		"install.btn_back":                   "戻る",
		"install.btn_next_admin":             "次へ（管理者作成）",
		"install.site_heading":               "サイト基本情報",
		"install.site_name":                  "サイト名",
		"install.site_name_default":          "My TypeDock Site",
		"install.site_desc":                  "サイトの説明（ディスクリプション）",
		"install.site_desc_default":          "Go 製・最小攻撃面の高速モダン CMS",
		"install.theme_heading":              "初期テーマを選択",
		"install.theme_default_desc":         "宣言的 Pongo2 テーマ",
		"install.with_demo":                  "サンプル記事・About ページ・カテゴリ・メニューを初期投入する",
		"install.admin_heading":              "初期管理者アカウント",
		"install.admin_name":                 "管理者表示名",
		"install.admin_email":                "メールアドレス（ログイン ID）",
		"install.admin_password":             "パスワード（8 文字以上）",
		"install.admin_password_confirm":     "パスワード（確認）",
		"install.summary_heading":            "インストール内容の確認",
		"install.summary_site":               "サイト名",
		"install.summary_theme":              "テーマ",
		"install.summary_db":                 "データベース",
		"install.summary_storage":            "ストレージ",
		"install.btn_submit":                 "TypeDock をインストール",
		"install.pw_strength_prefix":         "強度: ",
		"install.pw_weak":                    "弱（8文字以上必要）",
		"install.pw_fair":                    "普通",
		"install.pw_good":                    "良好",
		"install.pw_strong":                  "強力",
		"install.pw_very_strong":             "非常に強力",
		"install.pw_mismatch":                "確認パスワードが一致しません",
		"install.test_running":               "接続・書込テスト中...",
		"install.test_outside_webroot":       " [公開ディレクトリ外]",
		"install.test_failed":                "接続失敗",
		"install.test_request_failed":        "テストリクエスト失敗: ",
	},
}

func isSupportedAdminLocale(code string) bool {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return false
	}
	for _, opt := range SupportedAdminLocales {
		if opt.Code == code {
			return true
		}
	}
	return false
}

// detectLocaleFromAcceptLanguage parses an HTTP Accept-Language header and
// returns the highest-priority supported admin locale, defaulting to "en".
func detectLocaleFromAcceptLanguage(header string) string {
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
		if q <= 0 {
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
		if isSupportedAdminLocale(it.tag) {
			return it.tag
		}
		if primary, _, found := strings.Cut(it.tag, "-"); found && isSupportedAdminLocale(primary) {
			return primary
		}
	}
	return "en"
}

// resolveAdminLocale picks the effective admin/installer UI locale.
// Precedence: ?lang= query > explicit cookie > site.admin_locale (if not "auto") > Accept-Language > "en".
func resolveAdminLocale(r *http.Request, siteInfo content.SiteInfo) string {
	if r != nil {
		if q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("lang"))); isSupportedAdminLocale(q) {
			return q
		}
		if c, err := r.Cookie(adminLocaleCookieName); err == nil {
			if val := strings.ToLower(strings.TrimSpace(c.Value)); isSupportedAdminLocale(val) {
				return val
			}
		}
	}
	if val := strings.ToLower(strings.TrimSpace(siteInfo.AdminLocale)); val != "" && val != "auto" && isSupportedAdminLocale(val) {
		return val
	}
	if r != nil {
		return detectLocaleFromAcceptLanguage(r.Header.Get("Accept-Language"))
	}
	return "en"
}

func translateAdmin(locale, key string) string {
	if dict, ok := adminTranslations[locale]; ok {
		if v, exists := dict[key]; exists {
			return v
		}
	}
	if v, exists := adminTranslations["en"][key]; exists {
		return v
	}
	return key
}

func (h *Handler) handleSetLocale(w http.ResponseWriter, r *http.Request) {
	loc := strings.ToLower(strings.TrimSpace(r.FormValue("locale")))
	cookiePath := core.BasePath(r.Context())
	if cookiePath == "" {
		cookiePath = "/"
	}
	if loc == "auto" {
		http.SetCookie(w, &http.Cookie{
			Name:     adminLocaleCookieName,
			Value:    "",
			Path:     cookiePath,
			MaxAge:   -1,
			HttpOnly: true,
			Secure:   core.IsHTTPS(r),
			SameSite: http.SameSiteLaxMode,
		})
	} else {
		if !isSupportedAdminLocale(loc) {
			loc = "en"
		}
		http.SetCookie(w, &http.Cookie{
			Name:     adminLocaleCookieName,
			Value:    loc,
			Path:     cookiePath,
			MaxAge:   86400 * 365,
			HttpOnly: true,
			Secure:   core.IsHTTPS(r),
			SameSite: http.SameSiteLaxMode,
		})
	}
	ref := r.FormValue("redirect")
	if !core.IsLocalPath(ref) {
		ref = core.URL(r.Context(), "/admin/dashboard")
	}
	http.Redirect(w, r, ref, http.StatusFound)
}
