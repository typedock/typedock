# Changelog

All notable changes to TypeDock will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.10.1] - 2027-01-02

### Added
- **Upload Security Hardening, Pure-Go WebP Conversion & Responsive Thumbnails** (#58, `internal/media/`, `internal/plugin/native/image_optimizer.go`, `internal/content/media_rewrite.go`, `internal/frontend/handler.go`, `internal/admin/`):
  - Hardened media upload validation (strict format/frame checks preserving APNGs, EXIF orientation normalization, and metadata stripping).
  - Added pure-Go WebP conversion (`CGO_ENABLED=0`) and responsive thumbnail generation with `srcset` rewriting across local disk and S3/R2/GCS object storage while skipping backup thumbnail duplication.

### Changed
- **OSS Documentation, Screenshots & Contribution Policies** (#60, `README.md`, `docs/assets/`, `SECURITY.md`, `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, `.github/`):
  - Overhauled `README.md` with light/dark logo header, status badges, Retina WebP admin screenshots, architecture diagram, comparison table, intentional non-goals, and measured footprint metrics.
  - Updated `SECURITY.md` supported versions to `0.10.x`, added `CODE_OF_CONDUCT.md`, documented issue-first and AI-assisted contribution guidelines in `CONTRIBUTING.md` and `.github/PULL_REQUEST_TEMPLATE.md`, and added `.github/ISSUE_TEMPLATE/config.yml`.

### Fixed
- **Admin Plugins List Layout & Live Capability Inspection** (#59, `internal/admin/plugins.go`, `internal/admin/templates/plugins_index.html`, `internal/plugin/inspect.go`, `internal/plugin/manager.go`): Improved plugins list table layout, overflow containment, capability badges, and status alignment; preferred live plugin capabilities and released locks before inspection.
- **Redirect CSV Export & `ctx.kv.list()` CPU Timeout Prevention** (#61, `plugins/redirect/plugin.js`, `plugins/redirect/plugin.json`, `internal/plugin/sandbox.go`): Replaced `localeCompare` sorting and per-row array/closure allocations in `plugins/redirect` (bumped to `2.0.1`) and switched `ctx.kv.list()` to return native Goja JS arrays/objects, preventing `200ms` JS CPU timeouts when exporting 500+ redirect rules.
- **Tiptap 3 & `parse5` npm Security Updates** (#62, `package.json`, `package-lock.json`, `public/admin/dist/editor.bundle.js`): Upgraded all `@tiptap/*` packages to `^3.35.4` (resolving `GHSA-j95f-988m-3j2f` and `GHSA-cp6q-959q-f8rh`), resolved `parse5` (`GHSA-wp8c-jm64-5g84`), and rebuilt the tracked editor bundle.

## [0.10.0] - 2026-12-30

### Added
- **Unified Runtime Modes (`TYPEDOCK_MODE`: `standard` / `managed` / `stateless`) & Graceful HTTP Shutdown** (#55, `internal/core/mode.go`, `internal/core/config.go`, `internal/queue/queue.go`, `main.go`, `docs/getting-started/`):
  - Replaced `TYPEDOCK_STATELESS` / `config.json` `"stateless"` with explicit environment-only `TYPEDOCK_MODE` (`standard` default, `managed` for persistent-volume single-process containers with SQLite or external DB + object storage + `pkgstore` + web jobs, and `stateless` for ephemeral multi-replica containers with external DB + object storage + `pkgstore` + external `-cli queue-work`), with clear migration errors when legacy flags are present and fail-closed startup validation before touching disk or generating secrets.
  - Added generation-tracked graceful HTTP shutdown (`SIGINT`/`SIGTERM`, 10s budget) and reload draining across in-flight HTTP requests, background/piggyback queue ticks, and database closes, plus strict `/readyz` readiness checks covering active plugins and embeds.
- **Core Admin Settings Consolidation (Settings → Media & Settings → Data) & TypeDock Backup ZIP Content Import** (#56, `internal/admin/settings_media.go`, `internal/admin/settings_data.go`, `internal/backup/content_import.go`, `internal/plugin/manager.go`, `internal/state/`, `main.go`):
  - **Settings → Media (`/admin/settings/media`, `settings:manage`)**: Consolidated object storage and upload image optimization into a unified Settings tab. In `standard` mode, added a Local Disk vs. S3/Cloudflare R2 storage backend selector (`plugin.cloud-storage.enabled` with backward-compatible fallback to legacy `plugins.enabled`, preserving credentials when switching to local) and connection test; in `managed`/`stateless` modes, displays read-only environment storage status (never exposing secrets) plus connection testing while rejecting save/batch-optimize POSTs with `403`. Added an explicit ON/OFF toggle (`plugin.image-optimizer.enabled`) with legacy `plugins.enabled` fallback and `standard`-only batch local optimization.
  - **Settings → Data (`/admin/settings/data`, `settings:manage`)**: Consolidated WordPress WXR import, a new **TypeDock Backup ZIP Content & Media Importer** (`backup.ImportContentFromArchive`), and `standard`-mode Site Backups & Scheduling into one tab. The backup ZIP content importer verifies archives via `VerifyArchive`, requires overwrite confirmation, uploads archive `uploads/` through `media.Service` (supporting direct `standard` → `managed`/`stateless` migration to R2/S3/GCS), rewrites body/OG/favicon references, preserves existing media files and S3/R2 objects non-destructively (reusing existing local/remote records when omitted from partial archives), and never touches users, sessions, API keys, `APP_KEY`, mail settings, storage secrets, or theme/plugin packages.

### Changed
- **Drop-in JS Plugins Only on `/admin/plugins`** (#56, `internal/admin/plugins.go`, `internal/admin/templates/plugins_index.html`, `internal/plugin/native/register.go`, `internal/state/export.go`, `internal/state/reconcile.go`): Removed the Built-in Modules section from `/admin/plugins`, added `302` redirects from legacy `/admin/plugins/{cloud-storage,image-optimizer,import-wordpress,backup}` URLs to the new Media and Data settings pages, preserved reserved slug protection against third-party plugin takeover, silently ignored legacy native slugs remaining in `plugins.enabled`, and preserved `-cli export-state` / `-cli apply` compatibility (including effective legacy activation states) for `plugin.cloud-storage.*`, `plugin.image-optimizer.*`, and `plugin.backup.*`.

## [0.9.0] - 2026-12-29

### Added
- **Official Plugin Catalog UI, Signed Registry v2 Client & Full Package Management CLI** (#52, #53, `internal/registry/`, `internal/plugin/provenance.go`, `internal/plugin/lock.go`, `internal/plugin/manager.go`, `internal/plugin/sandbox.go`, `internal/pkgstore/store.go`, `internal/db/option_lock.go`, `internal/update/signing.go`, `cmd/tdsign/main.go`, `internal/admin/plugins.go`, `internal/admin/templates/plugins_index.html`, `internal/cli/packages.go`, `internal/cli/manifest_lock.go`, `main.go`, `docs/`):
  - **Admin Official Plugins Tab**: Added Installed / Official Plugins tab switching under `/admin/plugins?view=official` with local client-private search, localized display (admin locale → default locale → fallback), upfront disclosures with before/after update diffs and verified `disclosures_hash` confirmation, one-click install into disabled state via `POST /admin/plugins/registry/install` (PRG + flash, works with JS disabled), explicit confirmation updates via `POST /admin/plugins/registry/update`, revocation warnings without auto-deletion, and zero registry traffic on public routes or the Installed tab.
  - **Context-Separated Hybrid Signing & Verified Registry v2 Client**: Added `SignHybridWithContext` / `VerifyHybridAnyWithContext` (`typedock-registry-catalog-v2` distinct from `typedock-release-v1`) and `-context` flag to `tdsign`; embedded the dedicated 2026 official registry hybrid public key (`internal/registry/registry_keyring.json`, #53); added `internal/registry` with independent fail-closed registry keyring (`TYPEDOCK_REGISTRY_PUBLIC_KEYS`), schema v2 validation, expiry checks, restart-persistent CAS-guarded monotonic generation & content-hash rollback protection (`registry.verified_state`), strict `registry_id` update verification, 15-minute search cache with mandatory fresh verification on install/update, same-host download enforcement, and exact byte-length + SHA-256 verification.
  - **Provenance Tracking, Locking & Package Lifecycle CLI**: Added per-slug site-scoped provenance (`plugins.provenance.<slug>`) with filesystem file-hash tamper detection and stateless active-release verification, shared cross-process filesystem & portable DB lease locks (`DB.AcquireOptionLock`) across install/upload/enable/disable/update/rollback/remove, logical stateless removal (`DeactivateAll`), `renderCtx.post.updated_at` / `published_at` exposure for Goja components, and `-cli packages <list|install|enable|disable|update|remove|rebuild>` including offline `-file <path>`, online `plugin/<slug>[@<version>]`, and declarative `typedock.json` + atomic `typedock.lock` workflows.

### Fixed
- **Admin Users Table Layout & RBAC Sidebar Navigation** (#51, `internal/admin/templates/users_index.html`, `internal/admin/templates/base.html`, `internal/admin/templates/_appearance_tabs.html`, `internal/admin/templates.go`): Prevented horizontal overflow clipping on the Admin Users index table with long slugs (stacking the layout on narrow containers) and aligned sidebar navigation links with the current user's role permissions.

## [0.8.1] - 2026-12-25

### Added
- **DB Schema Compatibility Guard & Migration Hardening** (#46, #48, `internal/core/version.go`, `internal/db/migrations.go`): Added startup and migration compatibility checks rejecting unknown future migrations and `db.min_compatible_version` newer than the running binary across normal, stateless, and `SkipStartupInit` modes; added idempotent DDL handling, cross-process SQLite migration locking with heartbeat refresh, and dropped the unused `snapshots` table (`20240001000039_DropUnusedSnapshotsTable`).
- **REST API v1 Contract Standardization** (#48, `internal/api/dto.go`, `internal/api/errors.go`, `internal/api/revisions_terms.go`, `internal/auth/apikey.go`): Standardized snake_case response DTOs (omitting internal fields), added a canonical error code catalog, computed revision list `total` and `has_more` after visibility filtering, and required explicit non-wildcard API key scopes in the Admin UI and `RequireScopes`.
- **Plugin & Theme Manifest Compatibility Contracts** (#48, `internal/theme/manifest.go`, `internal/plugin/manifest.go`, `internal/plugin/manager.go`, `internal/seo/seo.go`): Added `api_version` and `requires_typedock` validation before replacing active packages, allowed `seo.*` reads via plugin options, and standardized snake_case `seo` template metadata fields.

### Fixed
- **Editor & Admin Editing Safety** (#46, `admin/src/editor/`, `internal/admin/`): Restricted autosave to drafts, blocked silent data loss on unparseable Tiptap JSON, added `Subscript`/`Superscript` extensions, preserved existing values on form edits (including deep menu hierarchies and page-2 dropdown targets), re-rendered form state on validation errors with user-scoped `localStorage` draft recovery (stripping `reader_gate` passcodes), and enforced publish RBAC across all post/revision paths with version-conflict checks.
- **Reader Gate Security & Legacy Data Protection** (#46, `internal/content/`, `internal/backup/restore.go`, `main.go`): Rejected nested `reader_gate` blocks on save, propagated stop state through tables/cells and unknown nodes in HTML/Markdown/plain-text renderers, recomputed `has_reader_gate` and `public_text` on startup and backup restore, and filtered legacy gated rows from public search items and totals.
- **Backup, Restore, Secrets & Multi-Worker Install Safety** (#46, `internal/db/snapshot.go`, `internal/backup/`, `internal/core/config.go`, `internal/admin/install.go`, `internal/cli/backup.go`): Switched SQLite snapshots to `VACUUM INTO` (`0600`) with CLI warning output on fallback, wrapped DB restore in a transaction with rollback journaling for extracted/overwritten files (preserving rollback backups on error), prevented overwriting existing `.secrets.json` files during startup or external install/restore, and hardened multi-worker install locking.
- **API, Plugin, Embed, Import & Config Hardening** (#46, #48, `internal/api/`, `internal/plugin/sandbox.go`, `internal/embed/`, `internal/pkgstore/`, `internal/core/config.go`): Rebuilt Tiptap JSON on Markdown updates and rejected ambiguous multi-format payloads, preserved unspecified external reference fields on partial PATCH, normalized scheduled/published timestamps to UTC, enforced locale checks on concurrent external ID upserts, serialized plugin VM execution, added embed include cycle/depth limits, enforced ZIP extension allowlists and admin-only embed template access, imported WordPress password-protected posts as drafts, defaulted PostgreSQL (`postgres`/`postgresql`/`pgsql`) `DB_PORT` to `5432`, and unified environment boolean parsing.

## [0.8.0] - 2026-12-24

### Added
- **Stateless Container Mode for Enterprise Ephemeral Deployments** (#44, `internal/core/config.go`, `internal/core/media_url.go`, `internal/s3client/auth.go`, `internal/media/`, `internal/pkgstore/`, `internal/content/media_rewrite.go`, `main.go`, `Dockerfile`, `docs/getting-started/`): Added `TYPEDOCK_STATELESS=true` for running TypeDock cleanly on ephemeral container platforms such as Google Cloud Run + Cloud SQL + GCS and AWS ECS Express Mode + Aurora Serverless v2 + S3 without persistent disks:
  - **Container Configuration & Cloud-Native Auth**: Added `TYPEDOCK_DB_URL` / `DATABASE_URL` (`postgres://`, `mysql://`, `libsql://`), `TYPEDOCK_MEDIA_URI` (`gs://`, `s3://`), `TYPEDOCK_MEDIA_BASE_URL` (CDN origin with optional path prefix), `TYPEDOCK_WORK_DIR`, `DB_MAX_OPEN_CONNS` / `DB_MAX_IDLE_CONNS`, pure-Go `gcp-metadata` (Cloud Run ADC via GCS JSON API) and `aws-ecs` (ECS container credentials + IMDSv2) auth providers, and fail-closed startup validation.
  - **Object Storage Media & Canonical Editor URLs**: Added DB migration `20240001000038_AddStatelessPackagesAndMediaStorage` (`media.storage_driver`, `media.storage_key`, `package_releases`), PK-indexed `/uploads/...` object streaming with ETag/304 and unregistered-key 404 guards, HTML/Markdown/OGP/Favicon URL rewriting, and site-relative `canonical_url` persistence in the Tiptap editor so switching CDN hosts never breaks existing posts.
  - **Three-Tier Package Store & Cross-Instance Sync**: Separated unmodified `source.zip` and versioned public assets (`assets/{themes,embeds,plugins}/{slug}/{hash}/...`, 1:1 with bucket keys for direct CDN origin delivery) in object storage from lightweight versioned `runtime.zip` (`format_version: 1`) in `package_releases`, with atomic `UPDATE ... CASE` activation/rollback, warm extraction caching without repeated BLOB reads, `site_options` generation tokens (`sync.content_gen`, `sync.packages_gen`, `sync.external_gen`), and shared request-boundary package sync middleware covering `/plugins/{slug}/...`, redirects, admin, and API routes.
  - **Operations & Lifecycle Guards**: Added `GET /readyz` (checking DB ping, schema currency, and strict active theme restoration via `LoadActiveStrict()`), session-pinned `MigrateWithLock()`, `-cli migrate -status`, `-cli packages rebuild`, `-cli queue-work` / `-cli doctor` stateless checks, and disabled local-filesystem flows (web installer, `.recovery`, self-updater, Backup & Export plugin, and in-process piggyback queue) in stateless mode.
- **Theme & Embed Template ZIP Upload & Replace (Traditional & Stateless)** (#44, `internal/admin/packages.go`, `internal/theme/manifest.go`, `internal/embed/manifest.go`, `internal/admin/templates/`): Added ZIP upload and safe replace workflows for Themes (`/admin/themes`) and Embed Templates (`/admin/embeds`) across both traditional (FastCGI/standalone, atomic staging swap) and stateless modes, with Zip Slip / symlink / uncompressed-size guards, `source_types` compatibility checks against existing embeds, and stateless rollback / bundled restore actions.
- **Deferred Admin Login Update Check with 48-Hour Recommendation Delay** (#42, `internal/admin/update.go`, `internal/update/updater.go`, `public/admin/assets/js/admin.js`, `tests/js/update-check.test.mjs`): Added a non-blocking asynchronous update check for administrators after login with a 48-hour post-release recommendation delay, 12-hour L1/L2 caching with ETag `304` revalidation, 1-hour error cooldown, `sessionStorage` throttling, and `expected_version` verification before applying updates.

### Changed
- **Multilingual Settings UX & Single-Language Default Locale Switching** (#43, `internal/admin/templates/settings_general.html`, `internal/admin/install.go`, `internal/content/site_locales.go`, `internal/i18n/locales.go`): Split General Settings, Public site languages, and collapsible Admin UI translations into distinct cards, added 30 curated public language presets plus custom BCP 47 input across General Settings and the install wizard, and allowed switching the default public language safely while strictly in single-language mode with resumable migration tracking.

## [0.7.1] - 2026-12-23

### Added
- **Portable Multi-DB Backup & Restore, S3 Scheduling, CLI & Install Wizard Restore** (#39, `internal/backup/`, `internal/s3client/`, `internal/cli/backup.go`, `internal/plugin/native/backup.go`, `internal/plugin/native/cloud_storage.go`, `internal/admin/install.go`): Replaced the SQLite-only backup module with a portable ZIP + `manifest.json` + JSONL backup/restore engine supporting SQLite, MySQL, PostgreSQL, libSQL, and cross-DB migrations with 11 selectable components, Zip Slip/symlink/checksum guards, transparent secret re-sealing, and automatic 2FA reset when restoring users without secrets. Extracted a shared pure-Go S3 client with multipart uploads and optional `cloud-storage` key prefixes, added `typedock -cli backup <create|list|verify|restore>`, added scheduled daily/weekly S3 backups with retention pruning and failure notifications, and added Step 2 "Restore from Backup (.zip)" in `/admin/install` (chunked browser uploads and pre-placed `storage/backups/` archives).
- **Admin Account Recovery (Email, Shared-Hosting `.recovery` File & CLI) and User Unlock** (#40, `internal/auth/recovery.go`, `internal/admin/recovery.go`, `internal/cli/user.go`, `internal/admin/handler.go`, `internal/db/migrations.go`): Added three recovery paths plus admin unlock controls:
  - **Email Password Reset** (`/admin/forgot-password`, `/admin/reset-password`): Active when both Mail Settings and a valid canonical `APP_URL` are configured; stores SHA-256 hashed 30-minute single-use tokens (`20240001000037_AddPasswordResetsTokenHashIndex`), uses optimistic CAS password updates, preserves 2FA enrollment, enforces DB-backed per-account throttling across CGI/FastCGI workers, and localizes emails to the recipient's admin locale.
  - **SSH-less Shared Hosting Emergency Recovery** (`<DataDir>/.recovery` + `/admin/recovery`): 30-minute single-use regular-file recovery code (min 24 chars, cross-process `.recovery.lock` attempt accounting, auto-deleted on apply or after 5 failed attempts) allowing account selection, password reset, lockout clearing, and 2FA disabling with consistent session revocation.
  - **CLI Recovery & Admin Unlock**: Added `typedock -cli user <list|reset-password|unlock|disable-2fa>`, `POST /admin/users/{id}/unlock` (`users:manage` permission) with locked badges/buttons on `/admin/users` and `/admin/users/{id}/edit`, automatic unlock on password updates, bcrypt 72-byte validation without truncation, and `CleanupError` reporting for partial post-update cleanup failures.

## [0.7.0] - 2026-12-20

### Added
- **Multilingual Public Content & Admin Localization** (#35, `internal/content/site_locales.go`, `internal/content/translation.go`, `internal/db/locales.go`, `internal/i18n/`, `internal/frontend/locales.go`, `internal/admin/content_locales.go`, `themes/`, `plugins/translation-progress/`): Added localized public content and translation groups, per-site public languages, shared theme/plugin translation dictionaries, per-account admin language, opt-in fallback for untranslated content, localized SEO/canonical links, and plugin translation extension points.
- **Component Markdown Representations**: Added `RenderMarkdown` support to component definitions and a `markdown` callback in `ctx.registerComponent` / `ctx.registerBlock` metadata so plugin-provided component blocks appear in public Markdown (`.md`) exports. Bundled `advanced-blocks` (`faq_item`, `callout`, `cta_button`, `speech_bubble`) now provide Markdown output (`plugins/advanced-blocks` bumped to `1.2.0`), while reader-gated components remain truncated for unauthorized requests.

### Changed
- **External Source Save Flow**: Creating or updating an External Source now redirects back to that source's edit screen instead of the list screen, keeping the editor in place after saving.
- **Federated & Faceted Search**: Extended public `/search` with category/tag/parent page filters, `sort`, bounded pagination, `q`-empty facet filtering, minimum query validation, KWIC `search_snippet` values, DB search semaphore, and cached/singleflighted results. Added `external_sources.searchable`, cache-only collection External Source search, query-mode rate limiting, cached collection source snippets on `scope=all`, `scope=source:<slug>`, and the same-origin-protected `GET /api/public/search` JSON API. Added the `provides: ["search"]` plugin capability contract (`search` / `upsert` / `delete`), incremental index sync with reader-gate-safe `public_text`, `typedock -cli search export` NDJSON/JSON export, updated default/kinari search templates, and plugin/theme documentation.
- **Dependency Updates** (#37): Updated GitHub Actions (`actions/checkout` v7, `actions/setup-go` v7, `actions/setup-node` v7, `goreleaser-action` v7, artifact actions), `undici`, `prosemirror-view`, `source-map-js`, `vite`, and `vitest` / `@vitest/mocker`.

### Fixed
- **Locale Consistency** (#35, `internal/content/`, `internal/frontend/`, `internal/admin/`, `internal/seo/`): Fixed cross-language routing, menu/page-tree locale handling, translation-group consistency, and localized frontend/admin fallbacks.
- **Search Hardening**: Kept query-mode Sources opt-in during migration, replaced filesystem search-result caching with a bounded in-memory cache, added provider locale/group/URL consistency, explicit public API `locale` selection, locale-safe External Source links, `MaxPage` pagination caps, normalized `public_text` search (including legacy Markdown), External Source sorting, active-locale/namespaced export filtering, and taxonomy/permalink search-cache invalidation.

## [0.6.0] - 2026-12-17

### Added
- **Declarative JSON Site State (`apply` / `export-state`, CLI-only)** (#33, `internal/state/`, `internal/cli/state.go`, `cli_state.go`, `schemas/site-state.schema.json`): Added idempotent declarative configuration management via `typedock -cli apply -file <path> [-dry-run] [-json]` (exit code `2` on planned diff for CI drift checks) and `typedock -cli export-state [-out <path>] [-json]`, covering site/SEO options, active theme and theme settings, plugin enablement/options, taxonomies, pages/posts (with `body_markdown_file`, `external_source`, `published_at`, `scheduled_at`, and explicit slug adoption), nested menus (`page`/`post`/`category`/`url` targets), theme slots, and external sources.
  - **Safe Prune & Non-Destructive Defaults**: Deletions only run in sections with explicit `prune: true` and are automatically skipped if any item in that collection encounters validation or apply errors. Menus and slots preserve unspecified entries when `prune` is false.
  - **Allowlisted Secret Refs & Redaction**: `${env:...}` interpolation is restricted to `TYPEDOCK_SECRET_*` variables, rejects plaintext credentials and symlinks escaping the state directory, and masks both secret-named keys and env-resolved non-secret keys as `[REDACTED]` across dry-run diffs, apply diffs, and `export-state`.
- **Service Accounts, Scoped CLI API Keys & Headless Bootstrap Key File** (#33, `internal/auth/`, `internal/cli/apikey.go`, `internal/cli/private_file.go`, `bootstrap.go`, `internal/db/migrations.go`): Added DB migration `20240001000031_AddServiceAccountsAndAuditLog`, non-interactive service accounts (`users.kind = 'service'`, blocked at login, session creation, session load, and password update), `typedock -cli apikey <create|list|revoke>` with mandatory scopes, expiry, purpose metadata, and `-out <file>` (`0600` symlink-safe atomic write omitting plaintext from stdout), plus zero-touch `TYPEDOCK_BOOTSTRAP_API_KEY_FILE` / `TYPEDOCK_BOOTSTRAP_SCOPES` / `TYPEDOCK_BOOTSTRAP_API_KEY_EXPIRES` bootstrap support.
- **Machine-Readable API Contracts & Structured Errors** (#33, `internal/api/openapi.go`, `internal/api/errors.go`, `schemas/`): Added authenticated `GET /api/v1/openapi.json` (OpenAPI 3.1 with zero-drift test against `schemas/openapi.json`), JSON Schemas (`schemas/site-state.schema.json`, `schemas/post-payload.schema.json`, `schemas/theme.schema.json`, `schemas/plugin.schema.json`), structured `APIError` responses (`code`, `field`, `hint`, `required_scope`, `retryable`), `available_scopes` / `effective_scopes` on `GET /api/v1/manifest`, status downgrade `warnings`, and `?validate_only=1` dry-run validation.
- **Atomic Optimistic Locking, Revision APIs, Taxonomy PATCH & Audit Log** (#33, `internal/content/post.go`, `internal/api/locking_audit.go`, `internal/api/revisions_terms.go`, `internal/audit/`): Added `posts.version` with `ETag` / `If-Match` conditional SQL updates (`412 Precondition Failed` with `current_version`/`current_etag` on concurrent conflict) and version bumps on `Trash`/`Restore`/`PublishDueScheduled`/`cascadeChildPageSlugs`; added `GET /api/v1/{posts|pages}/{id}/revisions`, `POST .../revisions/{rev_id}/restore`, `PATCH /api/v1/{categories|tags}/{id}`, and append-only `audit_logs` exposed via `GET /api/v1/audit` (dedicated `audit:read` scope, PII-free actor names).
- **Verification & Diagnostic CLI (`doctor`, `check`, `theme validate`, `plugin validate`)** (#33, `internal/cli/doctor.go`, `internal/cli/check.go`): Added CLI verification subcommands with `-json` output and CI-friendly exit codes (`0` ok, `2` warnings, `1` errors) covering DB/migrations/dirs/theme/plugins/API key expiry/pending queue checks as well as published SEO metadata, missing image `alt` text, and broken internal link checks.
- **Built-in `/llms.txt` Endpoint & SEO Settings Toggle** (#32, `internal/seo/llms.go`, `internal/seo/handler.go`, `internal/admin/seo.go`, `internal/admin/templates/settings_seo.html`): Added `GET /llms.txt` (with `APP_BASE_PATH` support, Markdown link listing, active external sources, Reader Gate respect, and `seo.llms_txt_enabled` / `seo.robots_disallow_all` controls) and reserved `llms.txt` in routing and external mount path validation.

### Changed
- **Default Archive Home Page `<title>` Tag** (#32, `internal/frontend/handler.go`, `internal/seo/seo.go`): Changed the default archive home page title from `Posts - {SiteName}` to `{SiteName}` (or `{SiteName} - {Description}` when a site description is set) while keeping paginated/archive subpages clearly titled.
- **Canonical Static Home Page Routing** (#32, `internal/frontend/handler.go`, `internal/seo/seo.go`, `internal/seo/llms.go`): When `home_mode` is set to `page` with a selected `home_page_id`, requests to `/{homePageSlug}` now 301-redirect to `/` (preserving query strings and `APP_BASE_PATH`), and the duplicate `/{homePageSlug}` URL is excluded from `sitemap.xml` and `llms.txt` while `/` carries the canonical entry.
- **Deterministic Post Pagination (`PostService.ListAll`)** (#33, `internal/content/post.go`, `internal/state/`, `internal/cli/check.go`): Added deterministic `p.id ASC` ordering and chunked pagination across state export, reconciliation, and CLI link/SEO checks, removing the previous 10,000-row ceiling.
- **Documentation Fixes** (#33, `README.md`, `docs/getting-started/configuration.md`): Aligned README license reference with `LICENSE` (MIT) and updated configuration docs for split `<DataDir>/config.json` and headless bootstrap variables.

### Security
- **API Scope Isolation & Revisions Access Control** (#33, `internal/api/revisions_terms.go`, `internal/api/handler.go`, `internal/auth/rbac.go`): Closed revisions list IDOR by enforcing content visibility (`canReadPost`) and filtering `reader_gate` blocks from historical revisions for callers without edit permission, enforced per-key `edit_any`/`edit_own` scope ceilings (`canEditWithKey`) on service accounts, and hardened private CLI file outputs (`export-state -out`, `apikey create -out`, bootstrap key file) against symlink overwrites with `0600` atomic writes.

### Fixed
- **Editor Component Block Parameter Preservation & External Source Switching** (#32, `admin/src/editor/extensions/component-block.js`, `public/admin/dist/editor.bundle.js`, `internal/component/registry.go`, `tests/js/component-modal.test.mjs`): Fixed editing an existing Tiptap component block (such as `external_source`) so editing and re-saving preserves existing parameters without dropping fields or mixing parameters across different External Sources, and rebuilt the tracked editor bundle.

## [0.5.0] - 2026-12-15

### Added
- **Reader Gate & Paywall System (Zero Reader Account DB)** (#29, `internal/reader/`, `internal/content/reader_gate.go`, `internal/db/migrations.go`, `internal/frontend/handler.go`, `internal/seo/seo.go`): Added a server-side `reader_gate` Tiptap component block with DB migration `20240001000030_AddReaderGate`, supporting per-post passcodes, reusable shared scopes, embedded Form Block lead magnets, and external membership paywalls without maintaining a reader account database in TypeDock core.
  - **Fail-Safe Default Truncation**: Public HTML, Markdown (`/{postsSlug}/{slug}.md`), RSS `/feed`, Table of Contents headings, and public `/search` (`posts.public_text`) automatically stop at `reader_gate` unless authorized for the current request. Authorized gated sections are wrapped in `.typedock-paywall-content` with Google Paywall JSON-LD (`isAccessibleForFree: false`, `hasPart`) and `Cache-Control: private, no-store` / `Vary: Cookie`.
  - **Signed Pass Cookies & Immediate Passcode Revocation**: HMAC-SHA256-signed `HttpOnly` `td_reader_pass` (plus non-`HttpOnly` `td_reader_hint=1` for edge/CDN bypass) with `POST /_reader/unlock`, `POST /_reader/logout`, `GET /api/reader/me`, multi-grant accumulation within a single HTTP response, bcrypt hashing with `passcode_ver` rotation on change (without rotating on repeated saves with an unchanged passcode), `APP_BASE_PATH`-aware `return_to` redirects, and localized reader-facing gate copy (`ja` / `en`).
- **Reusable Reader Scopes Admin UI** (#29, `internal/admin/reader_scopes.go`, `internal/admin/templates/reader_scopes_index.html`, `admin/src/editor/extensions/component-block.js`): Added **Admin → Reader Scopes** (`/admin/reader-scopes`) for managing `passcode`, `form` (auto-granting scopes on `form.submitted` with automatic page reload on embedded form submission), and `external` (supporting `{return_to}` and `{{return_to}}` CTA placeholders) scopes, dynamically surfaced in the `reader_gate` editor modal (`multiselect` + `password` fields).
- **External Auth Plugin Hooks, Manifest Scope Ceilings & Zero-Dependency JWT/JWKS** (#29, `internal/plugin/reader_bridge.go`, `internal/reader/jwt.go`): Added `ctx.registerReaderResolver(fn)`, `ctx.reader.grant(scopes, ttlSeconds, meta)`, `ctx.crypto.verifyJWT(token, opts)` (`HS256`, `EdDSA`, `ES256`, `RS256` via Go stdlib with SSRF-guarded cached JWKS fetching), manifest `"reader_scopes"` ceiling enforcement (rejecting bare `"*"` and core-reserved `"post:*"`), and PII-sanitized `reader.unlocked` / `reader.viewed` CAPI events with active plugin context propagation.
- **Bundled `form` Plugin Upgrade (`2.0.1`)** (#29, `plugins/form/plugin.js`, `plugins/form/plugin.json`): Dispatches a bubbling `td:form:submitted` DOM event after successful inline AJAX submissions so embedded Reader Gate forms automatically reload and reveal unlocked content while preserving explicit `redirect_url` redirects.
- **Documentation** (#29, `docs/plugins/reader-gate.md`, `docs/plugins/guide.md`, `docs/architecture/security.md`, `docs/ai/agent-guide.md`, `README.md`): Added the full Reader Gate & Paywall architecture and plugin development guide (including Tier 1–3 examples, CAPI event patterns, and Form Block data retention notes).

### Security
- **Bounded In-Memory IP Rate Limiter** (#29, `internal/core/ratelimit.go`, `internal/core/ratelimit_test.go`): Added a hard `maxKeys` cap (default `10,000`) with opportunistic expired-entry pruning and oldest-bucket eviction to prevent unbounded memory growth under distributed brute-force / DDoS floods, applied to `/_reader/unlock` alongside optional captcha verification.

### Fixed
- **UTF-8-Safe Capitalization & String Truncation** (#30, `internal/core/text.go`, `internal/core/text_test.go`, `internal/auth/session.go`, `internal/external/service.go`, `internal/frontend/external_sources.go`, `internal/plugin/markdown.go`, `internal/queue/queue.go`, `internal/theme/`): Added `core.CapitalizeFirst`, `core.HumanizeKey`, and `core.TruncateUTF8Bytes` and replaced raw byte slicing (`s[:1]`, `s[:N]`) across session metadata, external source labels, markdown headings, queue errors, and theme templates so multi-byte UTF-8 characters are never split mid-rune.

## [0.4.1] - 2026-12-15

### Added
- **Pure-Go Hybrid PQC Release Signing (`Ed25519 + ML-DSA-65`)** (#18, `internal/update/signing.go`, `cmd/tdsign/`, `.github/workflows/release.yml`): Replaced Minisign with standard-library hybrid Ed25519 + ML-DSA-65 (`crypto/ed25519` + `crypto/mldsa`) release signing, registered the official 2026 release public key, bound version and signature metadata into signed payloads, enforced fail-closed keyring loading, and isolated build, signing (`environment: release`), and publication into separate GitHub Actions jobs pinned to full commit SHAs.
- **External Source Live Draft Testing & Mapping Diagnostics** (#27, `internal/external/test_draft.go`, `internal/external/providers.go`, `internal/admin/external_sources.go`): Added pre-save connection testing directly beside Save/Cancel on the External Source form (with in-memory-only credential isolation and `ClearCredentials` precedence matching `Service.Update`), clearer `items, data.items` placeholder and credential/field-mapping hints, and structured JSON path / response format diagnostics (`ErrResponseFormat`).
- **Dynamic Slot Component Forms** (#27, `internal/admin/templates/slots_index.html`, `internal/admin/ui_helpers.go`, `internal/admin/handler.go`): Rendered schema-driven form controls (`text`, `number`, `boolean`, `select`, `textarea`, plus interactive link rows for `link_list`) on `/admin/slots` with live menu locations enriched for the `menu` component and a collapsible "Advanced: Edit JSON directly" panel synced bidirectionally.
- **Structured Menu Editor & Editor `+` Block Inserter** (#27, `internal/admin/templates/menus_edit.html`, `admin/src/editor/ui/slash-menu.js`): Upgraded the Menu editor to support theme location selection (+ custom keys), entity targets (`page`, `post`, `category` by ID + `url`, preserving targets outside query limits), parent-with-children group reordering, and parent/child indentation; added a persistent `+` block inserter button on empty editor paragraphs and localized editor placeholders/labels.
- **Media Library Search & Detail Modal** (#27, `internal/admin/templates/media_index.html`, `internal/admin/templates.go`): Added filename search (`?q=`), human-readable byte sizes, extension-preserving middle filename truncation, 1-click Copy URL, and a native `<dialog>` detail modal.

### Changed
- **Admin Lists, Dashboard Alert & Japanese Localization** (#27, `internal/admin/templates/`, `internal/admin/i18n.go`): Fixed `.alert` flex layout on the Dashboard security notice, updated Posts/Pages lists with localized statuses (`公開`), non-breaking date/time formatting, quiet slugs under titles, direct View/Preview actions, `⋯` Trash menu, and subtle hierarchical page indentation, and unified remaining hardcoded English admin UI labels under symmetrical `en`/`ja` translations.
- **Documentation Refresh** (`docs/`, `README.md`): Updated plugin, AI, configuration, deployment, and security documentation for `v0.4.x`.

## [0.4.0] - 2026-12-12

### Added
- **Isolated Plugin KV Store & Legacy Data Migration** (#17, `internal/plugin/kv.go`, `internal/db/migrations.go`): Added quota-bounded, plugin-scoped `plugin_kv` storage (`ctx.kv.get`, `set`, `delete`, `list` with prefix filtering, reverse ordering, cursor pagination, portable `LIKE ... ESCAPE '!'`, and duplicate-key-only upsert retry) with DB migrations `20240001000028_CreatePluginKV` and retryable `20240001000029_MigrateLegacyPluginTablesToKV` to copy existing `form` and `redirect` records on upgrade.
- **Two-Tier Split `config.json` & Exposure Warning** (#17, `internal/core/config.go`, `internal/admin/install.go`, `internal/admin/templates/dashboard.html`): Split runtime configuration so secrets (DB credentials, `app_key`, mail/storage secrets) can reside outside the web root in `<DataDir>/config.json` (`0600`) referenced by a secret-free pointer in `<RootDir>/config.json`, preserving explicitly configured SQLite paths and surfacing an Admin dashboard warning when secrets remain inside the web root.
- **Multi-Key Minisign Keyring Rotation** (#17, `internal/update/minisign.go`, `internal/update/updater.go`, `build.sh`): Added support for verifying self-update archives against multiple trusted Minisign public keys (`UPDATE_PUBLIC_KEYS` / `-ldflags`) to enable zero-downtime signing key rotation.
- **Redirect Plugin CSV Import & Export** (#17, `plugins/redirect/plugin.js`): Added CSV bulk import (file upload or pasted CSV, duplicate skip/overwrite modes, URL and regex validation) alongside full CSV export in the bundled `redirect` plugin.
- **AST-Based Sanitizers, Rate Limiter & Trusted Proxy Controls** (#17, `internal/content/sanitize.go`, `internal/core/ratelimit.go`, `internal/core/request.go`, `internal/core/errors.go`): Added HTML/CSS/URL sanitizers (`SanitizeEmbedHTML`, `SanitizeCSS`, `SanitizeSafeURL`), environment-aware `PublicError`, in-memory IP rate limiting, and explicit `trusted_proxies` (`X-Forwarded-For` / `CF-Connecting-IP`) validation.

### Changed
- **Breaking (Plugins)**: Removed raw SQL access (`ctx.db()`, `internal/plugin/db_guard.go`, and `plugin.json` SQL `migrations`) from the JS plugin sandbox; JS plugins must now persist data via `ctx.kv`.
- **Bundled Plugin Upgrades (`2.0.0`)**: Rewrote `plugins/form` and `plugins/redirect` onto `ctx.kv` and bumped both `plugin.json` versions to `2.0.0` so the self-updater automatically replaces legacy `ctx.db()` scripts on upgrade. `redirect` loads rules via cursor pagination so upgrades with >500 legacy rules remain active and exportable while retaining the 500-rule creation limit.
- **Breaking (API & CLI)**: `GET /api/v1/manifest` now requires authentication; `/api/v1` and `/healthz` no longer expose version numbers or internal filesystem paths; `-cli seed` no longer uses a hardcoded default admin password.
- **Safe Editor Embed & Bookmark Placeholders**: Replaced raw `innerHTML` preview rendering in `admin/src/editor/extensions/embed.js` and `bookmark.js` with safe placeholder cards and rebuilt `public/admin/dist/editor.bundle.js`.

### Security
- **Authentication, Sessions & Access Control** (#17, `internal/auth/`, `internal/admin/`, `internal/api/`): Encrypted TOTP secrets at rest with AES-256-GCM (maintaining transparent legacy plaintext compatibility), added TOTP replay protection, HMAC-signed pending 2FA setup tokens, password + TOTP re-verification on 2FA disable, 15-minute pending-2FA sessions with token rotation, session revocation on password/role changes, pre-parse CSRF cookie validation, fail-closed API key permissions, login/2FA IP rate limiting, installer TOCTOU protection, and `settings:manage` enforcement on `/admin/api/queue/tick`.
- **Self-Updater, Mailer, Storage & Media Hardening** (#17, `internal/update/`, `internal/mail/`, `internal/db/`, `internal/storage/`, `internal/media/`): Blocked DB/UI overrides of updater trust anchors, enforced HTTPS and downgrade/decompression guards on updates, restricted `sendmail` binaries to an allowlist while rejecting `-`-prefixed recipients, added SMTP SSRF validation and removed silent STARTTLS downgrade, validated libSQL Hrana `base_url` and S3 redirects against SSRF, and added `image.DecodeConfig` dimension checks against decompression bombs.
- **Plugin Sandbox & Content Sanitization** (#17, `internal/plugin/`, `internal/content/`, `internal/admin/`): Enforced symlink containment for plugin/theme paths, blocked undeclared capabilities and core component hijacking, stripped sensitive response headers from plugin routes, made iframe sanitization idempotent using `golang.org/x/net/html`, and consistently applied `content.embed_allowed_hosts` across admin post saves, autosaves, and revision restores.

## [0.3.2] - 2026-12-11

### Added
- **Page `sort_order` & Configurable Embed Allowlist** (#16, `internal/db/migrations.go`, `internal/content/`, `internal/component/page_providers.go`, `internal/admin/`, `internal/frontend/handler.go`): Added DB migration `20240001000027_AddPostSortOrder` with `sort_order` support across `PostService`, `child_pages`/`page_tree` ordering, and the Admin page editor, plus `content.embed_allowed_hosts` in General Settings (`content.ParseEmbedAllowedHosts`, `TiptapRenderer.ExtraEmbedHosts`) for allowlisting additional iframe embed hosts alongside built-in providers.
- **Upgraded WordPress WXR Importer & Shared HTML-to-Tiptap Converter** (#16, `internal/content/html_to_tiptap.go`, `internal/media/import.go`, `internal/plugin/native/import_wordpress.go` bumped to `1.1.0`): Added shared `content.HTMLToTiptapJSON` (preserving images with alignment/width/captions, inline whitespace around images, tables, marks, deterministic YouTube/Vimeo embed players via `ResolveKnownEmbed`, and `<div data-td-component="..." data-td-params='{...}'>` component blocks), SSRF-safe deduplicated `media.Service.ImportFromURL`, 2-pass topological page hierarchy restoration (`wp:post_parent` + `wp:menu_order`), percent-decoded multilingual slugs, resized `-WxH` image fallback, featured image (`_thumbnail_id` -> `og_image_id`) import, skipped CPT/shortcode warnings, and `imports` batch history.
- **Migration-Ready REST API v1** (#16, `internal/api/handler.go`, `internal/content/post.go`): Added `GET/POST/DELETE /api/v1/categories` and `/api/v1/tags` (idempotent `POST`), `POST /api/v1/media/import`, `body_html` conversion on post/page create/update (with `FilterUnsafeBlocks` RBAC enforcement), `parent_slug` and `sort_order` fields, atomic `external_source`/`external_id` idempotent upserts (`POST` creates or updates cleanly without duplicate races) and query lookup, and enriched `GET /api/v1/manifest` (`component_schemas`, `page_templates`, `post_templates`, `embed_allowed_hosts`).
- **AI-Assisted WordPress Migration Guide** (#16, `docs/ai/wordpress-migration.md`, `docs/ai/agent-guide.md`, `README.md`): Documented the end-to-end API workflow for migrating complex WordPress themes (such as SWELL) and custom post types (such as BetterDocs) using AI coding agents, with plugin-level WXR transform hooks tracked in #15.

### Changed
- Shared `content.ResolveKnownEmbed` between Admin oEmbed (`internal/admin/api.go`) and `HTMLToTiptapJSON` (`internal/content/html_to_tiptap.go`), enforcing host validation before matching YouTube and Vimeo embed URLs.

## [0.3.1] - 2026-12-09

### Added
- **Multi-Subscriber Plugin Event Bus & Webhook Queue API** (`internal/plugin/events.go`, `internal/plugin/sandbox.go`, `main.go`): Added non-exclusive 1-to-N event hooks (`ctx.on(event, fn)`, `ctx.emit(event, payload)`, `ctx.listListeners(event)`) with per-listener payload/fault isolation and self-recursion guards, plus `ctx.queueAvailable()` and `ctx.enqueueWebhook({ url, headers, body })` backed by the persistent `webhook:dispatch` queue.
- **Form Block Built-in Webhooks & `form.submitted` Event Hook** (`plugins/form/` bumped to `1.1.0`): Added per-form Webhook URL configuration with a **Send Test Webhook** button, selectable **Immediate (Sync)** (default, CGI-friendly) or **Background Queue** (async with 3x retry) delivery mode, `webhook_status` tracking in the submissions inbox and CSV export, active listener status banner, and `form.submitted` event emission so external notification/integration plugins (Google Apps Script, Slack, CRM, etc.) work side-by-side without forking `plugins/form`.
- **CI Lint & Real MySQL/PostgreSQL Verification** (#13, `.golangci.yml`, `.golangci.new.yml`, `.github/workflows/ci.yml`, `internal/repolint/`, `internal/db/`): Added strict (`gofmt`, `govet`, `staticcheck`, `unused`) and new-issues-only (`errcheck` with `check-blank`, `dupl`) lint configs, repo-level duplicate-helper / test-naming / flash-redirect / SQL-literal rebind checks, and parallel MySQL 8.4 and PostgreSQL 16 CI test jobs.

### Changed
- Consolidated duplicated text/URL helpers into `internal/core/text.go`, stopped embedding `*sql.DB`/`*sql.Tx` on `db.DB`/`db.Tx` so dialect rebinding cannot be bypassed, renamed phase-named test files/functions after the behavior they protect, and routed native plugin flash redirects through query-escaped `redirectWithMsg`.

### Fixed
- **JS Plugin Sandbox False 200ms Timeout & Hard Wall-Clock Ceiling** (`internal/core/urlguard.go`, `internal/plugin/db_guard.go`, `internal/plugin/sandbox.go`, `internal/plugin/external_provider.go`): Moved `ValidateExternalURLContext` (DNS lookup) inside `pauseTimerDuring`, paused the JS CPU timer (200ms) across plugin DB/option/HTTP I/O with race-free remaining-budget tracking, and added a **hard total wall-clock ceiling** (`DefaultMaxWallTime = 15s`, `SourceProviderMaxWallTime = 60s`) plus per-query SQL (5s) and per-request HTTP (10s default, 1s–15s `timeoutMs`) context deadlines so slow or chained SQL/HTTP/DNS calls cannot run unboundedly.
- **Write Error Propagation & Ownership Guards** (#13, `internal/admin/`, `internal/api/`, `internal/content/`, `internal/plugin/native/`): Reported failed settings saves and category/tag sync errors instead of discarding them, retained saved post IDs when related writes fail, registered post write routes with action permissions (`posts:edit_own` / `posts:delete_own`) and centralized `loadPostFor`, and displayed error flash messages on the Image Optimizer settings page.

## [0.3.0] - 2026-12-06

### Added
- **Embeds (Phase 1)** (`internal/embed/`, `embeds/`): Cross-origin JS + iframe embeds for posts and pages with theme-independent file-based templates (`embeds/text-list/`, `embeds/card-grid/`, `TYPEDOCK_EMBEDS_DIR`), DB migration `20240001000025_CreateEmbeds`, `embeds:manage` RBAC permission, 4-layer CSS cascade, public endpoints (`GET /embeds/typedock-embed.js` and `GET /embeds/{slug}/iframe` with dynamic `CSP: frame-ancestors`), L1+L2 caching (`ETag`/`304`) with automatic purge on content/theme updates, and Admin UI (`/admin/embeds`) featuring one-click snippet copy and responsive live preview.
- **External Source v2 — Flexible `mount_path` Routing & Sitemap** (#5, `internal/external/`, `internal/frontend/external_sources.go`, `internal/seo/`): DB migration `20240001000026_ExternalSourcesV2`, longest-prefix `mount_path` routing with reserved-path validation and exact-match static Hub/LP page precedence, nested paths, group archives, raw Markdown `.md` (`text/markdown`) delivery, template fallback chains (`source-{slug}-*` -> `source-{provider}-*` -> `source-*` -> `archive.html`/`page.html`), and `GET /sitemap-sources.xml` with static-page deduplication and 5,000-URL cap.
- **Plugin-Based Source Provider API & Bundled `github-docs` Plugin** (`internal/plugin/external_provider.go`, `plugins/github-docs/`): Added `ctx.registerSourceProvider(key, spec)` in the JS sandbox and `NativeContext.RegisterSourceProvider` in Go with `api.fetch`, `api.updateCredentials`, `api.renderMarkdown`, `api.publicMountPath`/`api.publicURL`, optional `fetchSitemap`, and automatic cleanup on plugin disable/reload. Shipped `plugins/github-docs/` (`github_docs` provider supporting Trees/Contents API, frontmatter extraction, and `APP_BASE_PATH`-aware relative `.md` link rewriting).
- **External Source Scale Modes, Scheduled Refresh & Webhook Revalidate** (`internal/cache/`, `internal/queue/`, `internal/api/`, `internal/admin/`): Dual `collection` and `query` scale modes, `HTTPFetcher.Do` (`Method`, `Body`, `ForceRevalidate`), cross-worker `Store.MarkStale` preserving ETag/304 & `stale-if-error` fallback, periodic source warming in `queue.Tick()` (including `-cli queue-work`), per-source webhook endpoint `POST /api/v1/sources/{slug}/revalidate` (`?warm=1` / `{"warm": true}`), and schema-driven Admin UI (`/admin/external-sources/new`, `/admin/external-sources/{id}/edit`, on-demand warm).

### Changed
- **Breaking**: Replaced fixed `/sources/{slug}` public external source routes with configurable `mount_path` routing. Existing external sources retain an empty `mount_path` (component-only) until configured in Admin UI.
- **Breaking**: Slimmed built-in Go core External Source providers to `rss` and `generic_json` (enhanced with `detail_endpoint` templates and extended field mappings), moving `github_docs` to the bundled `plugins/github-docs/` plugin.
- Bundled `embeds/**/*` and `plugins/github-docs/**/*` in `.goreleaser.yaml` and `Dockerfile`. (Note: self-updater automatic sync for `embeds/` templates is deferred to v0.3.1+; upgrading instances using Embeds should copy `embeds/` from the release archive.)

### Security
- Enforced plugin ownership on External Source provider registration and unregistration (`RegisterPluginProvider` / `UnregisterProvider`) and rejected duplicate provider keys so another plugin cannot override an existing provider to receive decrypted `api.credentials`.
- Hardened `embed.SanitizeCustomCSS` by stripping `<` and repeated `-->` sequences so nested payloads cannot reconstruct `</style>` or `<script>` tags inside embed iframes.

## [0.2.6] - 2026-12-05

### Added
- Favicon management (`site.favicon_url`) in Admin General Settings with media picker & live preview, `.ico` upload support (`image/x-icon` / `image/vnd.microsoft.icon`), default TypeDock SVG favicon (`public/admin/assets/img/favicon.svg`), automatic `<link rel="icon">` injection across public themes and admin UI, and `/favicon.ico` route handling.
- Pooled `GzipMiddleware` (`internal/core/gzip.go`) with `sync.Pool` writers and immutable caching (`Cache-Control: public, max-age=31536000, immutable`) for versioned `?v=` static assets.
- Database performance migration `20240001000024_AddPerformanceIndexes` adding 10 composite/covering indexes across `posts`, `post_categories`, `post_tags`, `menu_items`, `sessions`, `media`, `revisions`, and `jobs`, plus SQLite `cache_size` / `temp_store` / `mmap_size` PRAGMA tuning.
- `test-js` (`npm run test:js`) job in `.github/workflows/ci.yml` and Vitest unit tests covering `APP_BASE_PATH` and editor URL sanitization.

### Changed
- Added cross-process generation-checked in-memory caching for `SiteService.All()` (`internal/content/site.go`), mtime-cached theme manifests and targeted dependency `os.Stat` freshness checks (`internal/theme/manifest.go`, `internal/theme/engine.go`), batch preloading in `MenuService.ResolveTree` (`internal/content/menu.go`), static-path bypass in `RedirectMiddleware`, and bounded L1 cache eviction (`maxL1Entries = 512`) in `internal/cache/store.go`.
- Removed unused legacy admin scripts (`media-upload.js`, `term-slug-preview.js`, `user-profile.js`) and wired `APP_BASE_PATH` prefixing cleanly through admin templates and editor JS (`bookmark.js`, `embed.js`, `image-upload.js`, `media-picker.js`).

### Security
- Hardened plugin `ScopedDB.ValidateSQL` with a single-pass lexical comment/string sanitizer and AST-like table reference extractor blocking comma joins, subqueries, parenthesized tables, schema prefixes, string-embedded comment markers (`'--'`, `'/*'`), conditional comments (`/*!`), backslash quote escapes, and dollar-quoted strings.
- Isolated plugin `ctx.getSiteOption` to public `site.*` / `seo.*` / own `plugin.<slug>.*` keys, stripped `Cookie`/`Authorization` headers from plugin HTTP requests, and added `sync.RWMutex` around plugin route dispatch and reload.
- Enforced media ownership checks on `/admin/media/{id}/delete`, REST API `requirePerm` + `MaxBytesReader` + SSRF-safe thumbnail/webhook validation, `post_type` immutability on post updates, protocol-relative URL rejection, restricted-block stripping on revision restores, and password/TOTP re-authentication on 2FA disable.
- Persisted 2FA brute-force attempt tracking atomically in `users.login_attempts` / `users.locked_until` so rate limiting and account lockout work consistently across Standalone, FastCGI, and CGI workers.

### Fixed
- Fixed `Tx.Exec` / `Tx.Query` / `Tx.QueryRow` missing placeholder rebinding (`?` -> `$1`) on PostgreSQL transactions (`internal/db/db.go`).
- Fixed data race in `fallbackLoader` during concurrent dynamic `{% include var %}` template rendering (`internal/theme/engine.go`).
- Fixed L1 cache eviction loop stalling when the oldest entry had an empty-string key `""` (`internal/cache/store.go`).
- Fixed async editor node selection (`setNodeSelection(pos)`) and URL scheme validation in `bookmark.js` / `embed.js`.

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
