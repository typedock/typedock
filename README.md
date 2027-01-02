<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="public/admin/assets/img/typedock_logo_white.svg">
  <source media="(prefers-color-scheme: light)" srcset="public/admin/assets/img/typedock_logo.svg">
  <img alt="TypeDock" src="public/admin/assets/img/typedock_logo.svg" height="56">
</picture>

<p><strong>Simple as WordPress. Built for the agent era — with a minimal attack surface.</strong></p>

<p>
  <a href="https://github.com/typedock/typedock/actions/workflows/ci.yml"><img src="https://github.com/typedock/typedock/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/typedock/typedock/releases"><img src="https://img.shields.io/github/v/release/typedock/typedock?include_prereleases" alt="Release"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.27+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="Apache 2.0 License"></a>
  <a href="https://github.com/typedock/typedock/pkgs/container/typedock"><img src="https://img.shields.io/badge/GHCR-typedock-2496ED?logo=docker&logoColor=white" alt="GHCR Docker Image"></a>
</p>

<p>
  <a href="#quick-start">Quick Start</a> ·
  <a href="#how-typedock-compares">Comparison</a> ·
  <a href="#architecture-at-a-glance">Architecture</a> ·
  <a href="#footprint--performance">Footprint</a> ·
  <a href="#documentation">Documentation</a> ·
  <a href="https://typedock.com">Website</a>
</p>

</div>

---

TypeDock is an open-source, single-binary CMS written in pure Go (`CGO_ENABLED=0`). It is designed for agencies, teams, and site builders who want a fast, low-maintenance CMS that runs anywhere — from `$5` shared hosting (Apache FastCGI) to zero-touch Docker containers and stateless Cloud Run / AWS ECS deployments.

<p align="center">
  <img src="docs/assets/readme-editor.webp" alt="TypeDock Admin — Tiptap 3 Block Editor" width="100%">
</p>

<details>
<summary>More screenshots: Default Editorial Theme &amp; Sandboxed JS Plugins</summary>
<p align="center">
  <img src="docs/assets/readme-theme.webp" alt="TypeDock Default Theme — 2027 Editorial Frontend" width="100%">
</p>
<p align="center">
  <img src="docs/assets/readme-plugins.webp" alt="TypeDock Admin — Sandboxed Goja JavaScript Plugins" width="100%">
</p>
</details>

## Why TypeDock

WordPress themes execute arbitrary PHP and plugins can reach anywhere in the runtime. In an era of automated vulnerability scanning and AI-assisted attacks, maintaining that surface for client sites is expensive and fragile.

TypeDock narrows the attack surface by design:

- **Single static Go binary, zero runtime dependencies** — Pure Go (`CGO_ENABLED=0`) with minimal dependencies. No PHP runtime, no Composer/Node dependency tree on the server, and native Go performance out of the box.
- **Declarative themes with zero code execution** — Themes are Pongo2 templates, CSS, and a typed `theme.json` manifest (`settings`, `menus`, `slots`). Coding agents can scaffold custom client themes safely against an explicit contract.
- **Sandboxed drop-in JavaScript plugins** — Extensions run inside a [`goja`](https://github.com/dop251/goja) ES sandbox with two-layer timeouts (200ms CPU / 15s wall-clock), SSRF-guarded HTTP, quota-bounded KV storage (`ctx.kv`), declared capabilities (`provides`), and iframe-isolated admin UIs.
- **Cryptographically signed updates & plugin catalog** — Self-updates and the official plugin catalog are verified in pure Go using hybrid post-quantum signatures (**Ed25519 + ML-DSA-65**, NIST FIPS 204) with rollback protection.
- **Built for AI agents & automation** — Tiptap 3 JSON ASTs render cleanly to sanitized HTML, Markdown (`/{postsSlug}/{slug}.md`), and `/llms.txt`. Manage sites declaratively with `-cli apply` / `export-state` (with CI drift detection) or automate via an OpenAPI 3.1 REST API with scoped service accounts and `ETag`/`If-Match` optimistic locking.
- **Deploy anywhere, bring your own database** — Runs as a standalone HTTP server, Apache `mod_fcgid` FastCGI (Linux & FreeBSD, with CGI fallback), persistent Docker (`standard` / `managed`), or horizontally scaled **Stateless containers** (`TYPEDOCK_MODE=stateless` on Cloud Run / AWS ECS). Starts zero-config with embedded SQLite (WAL) and scales to MySQL, PostgreSQL, or libSQL/Turso.

## Architecture at a Glance

```mermaid
flowchart LR
    Editors["Editors & Admins (Tiptap 3 / SSR Admin)"] --> Core
    Agents["AI Agents & CI (REST API v1 / -cli apply)"] --> Core

    subgraph Core["TypeDock Single Static Go Binary (CGO_ENABLED=0)"]
        Router["HTTP / FastCGI / CGI — RBAC, 2FA, Rate Limit, CSP"]
        AST["Tiptap 3 JSON AST — Sanitizer & Reader Gate"]
        Themes["Declarative Themes — Pongo2 + theme.json (No Code Exec)"]
        Sandbox["Sandboxed JS Plugins — goja, 200ms CPU, SSRF Guard, KV"]
        Router --> AST
        Router --> Themes
        Router --> Sandbox
    end

    Core --> DB["SQLite / MySQL / PostgreSQL / libSQL"]
    Core --> Storage["Local Disk / S3 / Cloudflare R2 / GCS"]
    Core --> Public["Public Output — HTML, .md, /llms.txt, RSS, Sitemap"]
```

## How TypeDock Compares

| | **TypeDock** | **WordPress** | **Ghost** | **Strapi / Payload** | **Hugo** |
|---|---|---|---|---|---|
| **Runtime** | Single Go binary (`CGO_ENABLED=0`) | PHP + web server | Node.js | Node.js / TypeScript | Static build binary |
| **Theme execution** | Declarative (zero code exec) | Arbitrary PHP | Handlebars | Custom frontend app | Static templates |
| **Plugin isolation** | Sandboxed JS (`goja`) + iframe CSP | Full runtime access | Limited integrations | Full Node.js access | N/A |
| **Databases** | SQLite, MySQL, PostgreSQL, libSQL | MySQL / MariaDB | MySQL (prod) | Postgres / MySQL / SQLite | None (files) |
| **Shared hosting (`$5`)** | Yes (Apache FastCGI) | Yes | No | No | Static hosting |
| **Stateless cloud (Cloud Run / ECS)** | Yes (`TYPEDOCK_MODE=stateless`) | Complex | Complex | Yes | Static CDN |
| **Built-in `.md` & `/llms.txt`** | Yes | Plugin required | No | Custom build | Custom output |

### Intentional Non-Goals

To keep TypeDock fast, predictable, and easy to audit, some things are intentionally out of scope:

- **No arbitrary server-side code in themes** — Keeps theme maintenance and AI-assisted theme generation safe.
- **No reader account database in core** — Paywalls and gated content use stateless signed scopes (`Reader Gate`) or external auth providers via plugins rather than storing reader PII in core tables.
- **No heavy Node.js server runtime** — Node is only used by contributors rebuilding the Tiptap editor bundle; production servers never run Node.js.
- **Not a generic headless schema builder** — TypeDock focuses on editorial sites (posts, hierarchical pages, multilingual content, media, external sources, and composable blocks/slots) rather than replacing general-purpose backend-as-a-service platforms.

## Footprint & Performance

Measured on `linux/amd64` with the release static binary (`CGO_ENABLED=0`, `-trimpath -ldflags="-s -w"`) running against embedded SQLite with demo content seeded:

| Metric | Measured Value |
|---|---|
| Static binary size (`linux/amd64`) | **33.3 MiB** (~12.5 MiB gzipped) |
| First boot (SQLite init + migrations + demo seed) | **~104 ms** |
| Warm restart to `/healthz` 200 OK (median, 5 runs) | **~22 ms** |
| Idle memory (VmRSS, median) | **~25 MiB** (~31 MiB after 100 rendered HTML requests) |
| Rendered homepage (`GET /`, loopback) | **~1.8 ms** p50 (~5.0 ms p95) |

*Figures are single-machine reference measurements for footprint visibility, not cross-platform load-test claims.*

## Core Capabilities

- **Content & Editorial**: Posts, hierarchical pages, hub pages, Tiptap 3 block editor with draft recovery, revisions, scheduling, categories, tags, menus, media library, and federated/faceted full-text search.
- **Multilingual Publishing**: Localized public content with translation groups, 30 curated language presets (plus custom BCP 47 codes), opt-in untranslated fallback, localized SEO/canonicals, and per-account admin localization.
- **Reader Gate & Paywalls (Zero Reader DB)**: Per-post passcodes, reusable scopes (`passcode` / `form` / `external`), `reader_gate` paywall blocks, fail-safe AST truncation across HTML/Markdown/RSS/search, Google Paywall JSON-LD, and `goja` JWT/JWKS + CAPI hooks.
- **Auth & Security**: Cookie sessions, RBAC (4 roles + granular permissions), scoped API keys & service accounts, TOTP 2FA with QR setup, brute-force lockout, CSRF protection, strict CSP headers, append-only audit logs, and email / CLI / SSH-less `.recovery` account recovery.
- **Built-in Media & Data Operations**: Always-available core settings under **Settings → Media** and **Settings → Data** for S3/R2/GCS object storage, pure-Go WebP conversion & responsive thumbnails, portable cross-DB backups with S3 scheduling, WordPress WXR import, and TypeDock Backup ZIP content import.
- **Drop-in JS Plugins & Signed Official Catalog**: Bundled plugins for Forms, URL Redirects, Social Share/Follow, Cloudflare Turnstile, Advanced Blocks, Translation Progress, GitHub Docs, and OpenAI-compatible AI Writing Assistant — plus `provides: ["mail" | "captcha" | "search"]` contracts and one-click verified installs from the official catalog.
- **External Sources & Embeds**: Pull read-only content from GitHub repositories, Contentful, or generic JSON APIs and render them through declarative themes and embed templates.
- **SEO, Feeds & AI Surfaces**: Custom permalinks, sitemaps, `robots.txt`, Open Graph / Twitter metadata, RSS feeds, clean `.md` endpoints, and `/llms.txt`.

## Quick Start

### 1. Docker (Zero-Touch Setup)

Docker deployments support headless environment bootstrapping — pass your initial admin credentials and TypeDock initializes the database and starts ready to serve with no web wizard required:

```bash
docker run -d \
  --name typedock \
  -p 8080:8080 \
  -v typedock_storage:/app/storage \
  -v typedock_uploads:/app/public/uploads \
  -e APP_URL=http://localhost:8080 \
  -e TYPEDOCK_SITE_NAME="My Site" \
  -e TYPEDOCK_ADMIN_EMAIL=admin@example.com \
  -e TYPEDOCK_ADMIN_PASSWORD=change-me-in-production \
  -e TYPEDOCK_SEED_DEMO=true \
  ghcr.io/typedock/typedock:latest
```

Or use the included `docker-compose.yml`:

```bash
cp .env.example .env
docker compose up -d
```

Mount custom themes or plugins directly into `/app/themes/<slug>` or `/app/plugins/<slug>`. For `managed` (SQLite + S3/R2) or `stateless` (Cloud Run / AWS ECS) container deployments, see [Getting Started & Deployment](docs/getting-started/deployment.md).

### 2. Standalone Binary (VPS / Local)

Download a release archive from [GitHub Releases](https://github.com/typedock/typedock/releases), extract it, and run:

```bash
./typedock -http :8080
```

Open `http://localhost:8080/admin/install` to complete the 3-step setup wizard (or pass `TYPEDOCK_ADMIN_EMAIL` and `TYPEDOCK_ADMIN_PASSWORD` for headless initialization).

### 3. Shared Hosting (Apache FastCGI)

1. Download the `typedock-fcgi_*` release archive for your host OS (`linux_amd64`, `linux_arm64`, or `freebsd_amd64`).
2. Extract it into your domain root or any subdirectory (e.g., `public_html/` or `public_html/blog/`).
3. Ensure `app.fcgi` has executable permissions (`chmod 755 app.fcgi`).
4. Visit your site URL in a browser — TypeDock auto-detects FastCGI mode and your subdirectory base path, then guides you through the web installer.

> On CGI-only shared hosts where `mod_fcgid` is unavailable, TypeDock also supports standard CGI as a fallback workaround (MySQL recommended). See [Standard CGI Fallback](docs/getting-started/deployment.md#4-shared-hosting-standard-cgi-fallback).

## Building from Source

Requires Go 1.27+:

```bash
# Run locally in standalone mode
go run . -http :8080

# Run full test suite
go test -race ./...

# Build static Linux amd64 FastCGI binary
./build.sh
```

## CLI Commands

```bash
./typedock -cli version                              # Print version
./typedock -cli doctor                               # Diagnose DB, migrations, storage, and secrets
./typedock -cli check                                # Check SEO metadata, alt text, and internal links
./typedock -cli migrate -status                      # Check pending schema migrations
./typedock -cli migrate                              # Run database migrations (with advisory lock)
./typedock -cli export-state -out site.json          # Export declarative site state
./typedock -cli apply -file site.json -dry-run       # Plan/apply declarative state (exit 2 on diff)
./typedock -cli packages list                        # List installed plugins, enabled state, and origin
./typedock -cli packages install plugin/form         # Install a signed plugin from the official registry
./typedock -cli packages install -file ./plugin.zip  # Install a plugin from a local ZIP (disabled)
./typedock -cli packages install                     # Install exact pinned plugins from typedock.json + typedock.lock
./typedock -cli packages update [plugin/<slug>]      # Update disabled registry plugins or reconcile typedock.json
./typedock -cli packages enable plugin/form          # Enable an installed plugin
./typedock -cli packages disable plugin/form         # Disable an installed plugin
./typedock -cli packages remove plugin/form          # Remove a disabled managed plugin (preserves settings & KV)
./typedock -cli packages rebuild                     # Rebuild stateless runtime.zip bundles from source.zip
./typedock -cli backup create                        # Create a portable multi-DB backup ZIP
./typedock -cli apikey list                          # Manage scoped API keys & service accounts
./typedock -cli user list                            # Manage users, lockouts, and 2FA recovery
./typedock -cli queue-work                           # Process scheduled posts and queued jobs (cron / scheduled job)
./typedock -cli check-update                         # Check configured update manifest
./typedock -cli update                               # Apply PQC-signed binary update (standard mode)
./typedock -cli rollback                             # Roll back to previous binary backup (standard mode)
```

## Documentation

Documentation lives in [`docs/`](docs/) and is published at [typedock.com](https://typedock.com):

- [Getting Started & Deployment](docs/getting-started/deployment.md)
- [Configuration & Environment Variables](docs/getting-started/configuration.md)
- [Security Architecture](docs/architecture/security.md)
- [Theme Development Guide](docs/themes/guide.md)
- [Plugin Development Guide](docs/plugins/guide.md)
- [Reader Gate & Paywall Guide](docs/plugins/reader-gate.md)
- [Mail Provider Plugin Specification](docs/plugins/mail-provider.md)
- [Search Provider Plugin Specification](docs/plugins/search-provider.md)
- [AI Agent Authoring Guide](docs/ai/agent-guide.md)
- [AI-Assisted WordPress Migration Guide](docs/ai/wordpress-migration.md)

## Contributing & Security

- Please read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request. For non-trivial features or refactors, open an issue to align on scope before writing code.
- All participants are expected to follow our [Code of Conduct](CODE_OF_CONDUCT.md).
- To report a security vulnerability privately, see [SECURITY.md](SECURITY.md).

## License

TypeDock is released under the [Apache 2.0 License](LICENSE).
