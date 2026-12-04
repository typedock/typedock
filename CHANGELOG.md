# Changelog

All notable changes to TypeDock will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.2.5] - 2026-12-04

### Added
- Merged `FAQPage` JSON-LD output (`internal/seo/seo.go`) aggregated from `faq_item` blocks in posts and pages with a per-block `schema` boolean toggle (`plugins/advanced-blocks` bumped to `1.1.0`).
- Inline tag creation and scalable tag picker combobox in the post editor (`public/admin/assets/js/tag-picker.js`, `TagService.FindOrCreateByName`, RBAC-gated via `tags:manage`) supporting name/slug search, IME composition guards, comma-separated entry/paste, top-12 popular tags quick-add, collapsible all-tags list, and `target="_blank"` category/tag management links.
- Version-gated bundled JS plugin synchronization and rollback in the self-updater (`internal/update/updater.go`): installs missing official plugins and atomically upgrades bundled plugins with strictly newer `plugin.json` versions while backing up to `plugins-prev` and leaving unchanged, locally forked, or third-party plugins untouched.
- Block-type conversion from paragraphs/text blocks to a code block in the editor floating toolbar (`admin/src/editor/ui/floating-toolbar.js`), preserving non-text blocks (images, FAQ/component blocks) on spanning selections.

### Fixed
- Fixed unreadable dark-on-dark code block text in the Tiptap editor by inheriting code block text color inside `.typedock-editor pre code`.
- Fixed component parameter modal closing unexpectedly when dragging text selection from a `<textarea>` outside the modal backdrop, and enabled slash-menu matching by component type slug (e.g. `/faq`, `/faq_item`).

## [0.2.4] - 2026-12-04

### Added
- Pure-Go Hrana over WebSocket (`wss://` / `ws://`, `hrana3`/`hrana2`) transport for libSQL (`internal/db/libsql_ws.go`) with automatic WS-to-HTTP fallback and endpoint caching for `libsql://` URLs, HTTP `baton` + `base_url` and WebSocket transactions, `sql.Named` (`named_args`) parameter binding, and unpadded Base64 BLOB decoding (`CGO_ENABLED=0`).
- Component `textarea` parameter support in the Tiptap block editor (`admin/src/editor/extensions/component-block.js`), safe plugin Markdown helper `ctx.renderMarkdown(text)` (`internal/plugin/markdown.go`), and HTML-standard `<details><summary>` `faq_item` accordion block in `plugins/advanced-blocks`.
- Knowledge Base components `child_pages` (cards/list of direct child pages) and `page_tree` (nested hierarchy navigation with `aria-current="page"`), plus static page search on `/search` with `?type=all|post|page` filter tabs and `Page` badges in `default` and `kinari` themes.
- Custom post/page template selection (`page-*.html` / `single-*.html` auto-discovery, optional display labels via `theme.json` `"templates"`, admin editor selector with automatic ancestor template inheritance for child pages, and safe fallback to `page.html`/`single.html`), along with a bundled 3-column BetterDocs-style `page-docs.html` layout for `default` and `kinari`.

### Fixed
- Fixed Bunny Database / distributed libSQL install migration failures (`no such table: migrations`) by propagating Hrana `replication_index` for read-your-writes consistency across HTTP requests, and hardened WebSocket transaction failure/disconnect handling so broken or failed-commit streams are never returned to the pool or reconnected mid-transaction.
- Fixed MySQL 8 installation failure (Error 1071 `Specified key was too long` on `ix_posts_slug`) by aligning `posts.slug` to `VARCHAR(500)` (2000 bytes in `utf8mb4` < 3072-byte InnoDB limit), added quote-aware MySQL/PostgreSQL DML rewriting (`INSERT OR IGNORE`, `INSERT OR REPLACE`, `ON CONFLICT(...) DO UPDATE` / `DO NOTHING`), applied `TranslateDDL` to plugin DDL in `ScopedDB.Exec`, and switched MySQL DSN assembly to `mysql.NewConfig().FormatDSN()`.

## [0.2.3] - 2026-12-03

### Added
- Zero-config GitHub Releases self-update from the Admin UI (`/admin/settings/update`) and CLI (`-cli check-update`, `-cli update`, `-cli rollback`): defaults to `https://api.github.com/repos/typedock/typedock/releases/latest`, verifies downloaded `.tar.gz`/`.zip` archives against `checksums.txt` / GitHub `digest` (SHA-256) with optional minisign verification, atomically swaps both the binary and `admin/(dist|assets)/*` while preserving user themes/plugins/config/storage, restores both binary and admin assets on rollback, and auto-restarts FastCGI workers after apply/rollback.
- `body_text` post view field and Pongo2 `|excerpt` filter (`content.PlainTextFromPost`, `content.TruncatePlainText`, `content.StripHTMLToPlainText`) so themes control automatic excerpt previews cleanly.

### Changed
- Moved automatic excerpt fallback out of `PostService.Create` into theme templates (`default` and `kinari`), SEO meta descriptions, and RSS feeds so author-written excerpts are distinguishable from auto-generated previews (preventing duplicate lede + opening paragraph on single post pages).
- Updated SemVer 2.0.0 version comparison in the self-updater to properly compare numeric/alphanumeric prerelease identifiers and ignore build metadata.

### Fixed
- Fixed LiteSpeed `lscgid` CGI execution (`Premature end of response header.` / `accept4: invalid argument`) by prioritizing `GATEWAY_INTERFACE=CGI/...` detection in `core.IsCGI()` and verifying `getpeername(0) == ENOTCONN` (FastCGI Spec §2.2) in `core.IsFastCGI()` so connected Unix domain sockets (`cgid.sock`) are not misdetected as listening FastCGI sockets.
- Preserved literal `<` / `>` characters (e.g. `x < 10`) in plain-text excerpt truncation by separating plain-text truncation from HTML tag stripping.

## [0.2.2] - 2026-12-02

### Added
- Tiptap 3 table editing support in the block editor (`@tiptap/extension-table` with row/column insertion and deletion, header row/column toggles, cell merge/split, slash command `/table`, context toolbar, and HTML/Markdown/TSV paste support for WordPress/Excel/Google Sheets).
- Server-side table rendering (`internal/content/renderer.go`), WordPress WXR table import (`internal/plugin/native/wpimport`), and responsive table styles for the `default` and `kinari` themes.
- Automatic mtime/size-based cache-busting query strings (`?v=<mtime>-<size>`) for admin and theme static assets via `core.AssetVersion` / `core.SafeAssetVersion` / `core.AppendVersionQuery` and the `asset()` template helper.

### Fixed
- Fixed Tiptap image resize handle dragging and alignment controls by using direct `tr.setNodeMarkup(getPos(), ...)` updates, Pointer Events with capture, and NodeView `stopEvent` isolation.
- Fixed image caption placeholder click/focus and IME handling by replacing nested `contenteditable` with a dedicated `<input>` inside `<figcaption>`, and made `Enter` in captions move the cursor to the next paragraph (inserting a new paragraph after the image when none exists).

## [0.2.1] - 2026-12-02

### Added
- Standard CGI (`net/http/cgi`) fallback runtime mode via `-cgi` flag and automatic `GATEWAY_INTERFACE=CGI/...` detection, with `runtime.GOMAXPROCS(1)` throttling, `PiggybackMiddleware` bypass, `/app.cgi` path/layout handling, and CGI environment fallbacks (`DOCUMENT_ROOT`, `SCRIPT_FILENAME`, `SCRIPT_NAME`, `HTTPS`, `REQUEST_SCHEME`, `HTTP_AUTHORIZATION`, `REDIRECT_HTTP_AUTHORIZATION`).
- `skip_startup_init` (`config.json`) / `TYPEDOCK_SKIP_STARTUP_INIT` option to skip per-boot `EnsureDirs()`, `Migrate()`, and `bootstrapFromEnv()` checks after initial setup.
- Deployment, configuration, and security documentation updates covering CGI fallback setup, inline `.htaccess`, MySQL/MariaDB recommendation over SQLite, required cron (`-cli queue-work`), and `skip_startup_init` tuning.

## [0.2.0] - 2026-12-01

### Added
- Shared 2-tier HTTP cache (`internal/cache`): L1 in-memory + L2 atomic file-backed cache (`storage/cache/`), cross-process `.generation` invalidation, `singleflight` request coalescing, `ETag`/`Last-Modified` (`304 Not Modified`) revalidation, and `Stale-If-Error` with retry cooldown. Wired into External Sources and OGP link-preview fetches.
- Built-in `rss` External Source provider supporting RSS 2.0, Atom 1.0, YouTube channel/playlist feeds (`yt:videoId`, `media:group/media:thumbnail`, `media:description`), and Media RSS using Go's standard library (`CGO_ENABLED=0`).
- Source-level `expose_pages` toggle (`20240001000022_AddExternalSourceExposePages`) allowing External Sources to run as component-only (returning 404 on `/sources/{slug}*` and linking externally by default, as default for `rss`) or generate public CMS pages.
- Declarative theme template (`themes/default/components/external-source.html`) and fallback renderer for the `external_source` component with `cards` (including clean text-only cards when an item has no image) and `list` layouts, full `Params` schema, and `link_mode` (`internal` / `external`) override.

### Changed
- Added `Params` / `DefaultParams` to `link_list` and optional heading rendering in `themes/default/components/link-list.html`; merged `DefaultParams` into the Slot admin defaults helper.
- Enforced component `RequiresCapability` checks in Slot admin add/update/list handlers.

### Fixed
- Fixed duplicate `author_profile` (and `related_posts`) rendering below single posts in `kinari` and `default` themes caused by legacy `after_post` slot seeding alongside `after_content`, and added migration `20240001000023_MigrateLegacyAfterPostSlot` to deduplicate existing databases.
- Applied base-path-aware URL resolution to `author_profile` relative avatar paths.

## [0.1.0] - 2026-11-30

Initial Go single-binary release of TypeDock.

### Added
- Pure Go (`CGO_ENABLED=0`) single-binary runtime supporting Standalone HTTP, Apache FastCGI (`mod_fcgid`), and CLI modes.
- Multi-database support: embedded SQLite (WAL mode), MySQL, PostgreSQL, and libSQL/Turso.
- Declarative theme engine powered by Pongo2 templates, `theme.json` manifests (settings, menus, slots, declarative `fetch`), CSS variables, and mtime caching.
- Two-tier plugin architecture: native Go core modules (Backup, WordPress WXR Import, Image Optimizer, Cloud Storage) and `goja`-sandboxed JavaScript drop-in plugins with `provides` conflict detection and iframe-isolated admin UIs.
- Structured Tiptap 3 JSON content model with safe server-side HTML and Markdown (`/{postsSlug}/{slug}.md`) rendering.
- Full editorial & site management suite: posts, hierarchical pages, hub pages, categories, tags, menus, media library, revisions, scheduling, SEO metadata, sitemaps, RSS, and external content sources (GitHub, Contentful, generic JSON).
- RBAC authentication, cookie sessions, API keys, TOTP 2FA with QR setup, CSRF protection, CSP headers, and brute-force lockout.
- Zero-touch headless environment bootstrap for Docker / container deployments alongside the 3-step browser installer for shared hosting.
- Cross-platform release packaging (Linux, macOS, Windows, and FreeBSD amd64) and multi-arch GHCR Docker images.
