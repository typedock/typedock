# TypeDock

**Simple as WordPress. Built for the agent era — with a minimal attack surface.**

TypeDock is an open-source, single-binary CMS written in pure Go (`CGO_ENABLED=0`). It is designed for agencies, teams, and site builders who want a fast, low-maintenance CMS that clients can still run anywhere — from `$5` shared hosting (FastCGI) to zero-touch Docker containers.

## Why TypeDock

WordPress themes execute arbitrary PHP and plugins can reach anywhere in the runtime. In an era of automated vulnerability scanning and AI-assisted attacks, maintaining that surface for client sites is expensive and fragile.

TypeDock narrows the attack surface by design:

- **Single static Go binary, zero runtime dependencies** — No PHP runtime, no Composer/Node dependency tree on the server, and native Go performance out of the box.
- **Declarative themes with zero code execution** — Themes are Pongo2 templates, CSS, and a typed `theme.json` manifest (`settings`, `menus`, `slots`, declarative `fetch`). Coding agents can scaffold custom client themes safely against an explicit contract.
- **Sandboxed drop-in JavaScript plugins** — Third-party and custom plugins run inside a [`goja`](https://github.com/dop251/goja) ES sandbox with strict execution timeouts, exception isolation, manifest-declared capabilities (`provides`), and iframe-isolated admin UIs.
- **Structured content & Markdown output** — Posts and pages are stored as Tiptap 3 JSON ASTs, rendered safely on the server to HTML and clean Markdown (`/{postsSlug}/{slug}.md`).
- **Deploy anywhere** — Runs as a standalone HTTP server, an Apache `mod_fcgid` FastCGI binary on shared hosting (Linux & FreeBSD, with a standard CGI fallback), a zero-touch Docker container (`standard` or `managed` with SQLite + S3/R2), or a **Stateless container** on Google Cloud Run / AWS ECS Express Mode (`TYPEDOCK_MODE=stateless` with managed SQL + GCS/S3).
- **Bring your own database** — Starts zero-config with embedded SQLite (WAL mode) and scales to MySQL, PostgreSQL, or libSQL/Turso.

## Core Capabilities

- **Content & Editorial**: Posts, hierarchical pages, hub pages, revisions, scheduling, categories, tags, menus, media library, and full-text search.
- **Reader Gate & Paywalls (Zero User DB)**: Per-post passcodes, reusable scopes (`passcode` / `form` / `external`), `reader_gate` paywall blocks, leak-safe AST truncation, Google Paywall JSON-LD, and `goja` JWT/JWKS + CAPI hooks.
- **Auth & Security**: Cookie sessions, RBAC (4 roles + granular permissions), API keys, TOTP 2FA with QR setup, brute-force lockout, CSRF protection, and strict CSP headers.
- **Native Core Modules**: Built-in Go modules (toggleable from the admin panel) for Backups, WordPress WXR Import, Image Optimization, and S3/R2 Cloud Storage.
- **Drop-in JS Plugins**: Bundled plugins for Forms, URL Redirects, Social Share/Follow, Cloudflare Turnstile, Advanced Blocks, and OpenAI-compatible AI Writing Assistant — plus `provides: ["mail"]` hooks for custom email APIs.
- **External Sources**: Pull read-only content from GitHub repositories, Contentful, or generic JSON APIs and render them through your theme.
- **SEO & Feeds**: Custom permalinks, sitemaps, `robots.txt`, Open Graph / Twitter metadata, RSS feeds, and clean `.md` endpoints.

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

Mount custom themes or plugins directly into `/app/themes/<slug>` or `/app/plugins/<slug>`.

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
go test ./...

# Build static Linux amd64 FastCGI binary
./build.sh
```

## CLI Commands

```bash
./typedock -cli version           # Print version
./typedock -cli doctor            # Diagnose DB, migrations, storage, and secrets
./typedock -cli migrate -status   # Check pending schema migrations
./typedock -cli migrate           # Run database migrations (with advisory lock)
./typedock -cli packages list     # List installed plugins, enabled state, and origin (offline)
./typedock -cli packages install -file ./plugin.zip  # Install a new plugin from a local ZIP (disabled)
./typedock -cli packages install plugin/form         # Install a signed plugin from the official registry (disabled)
./typedock -cli packages install                     # Install exact pinned plugins from typedock.json + typedock.lock
./typedock -cli packages update [plugin/<slug>]      # Update disabled registry plugins or reconcile typedock.json
./typedock -cli packages enable plugin/form          # Enable an installed plugin
./typedock -cli packages disable plugin/form         # Disable an installed plugin
./typedock -cli packages remove plugin/form          # Remove a disabled managed plugin (preserves settings & KV)
./typedock -cli packages rebuild  # Rebuild stateless runtime.zip bundles from source.zip
./typedock -cli queue-work        # Process scheduled posts and queued jobs (cron / scheduled job)
./typedock -cli check-update      # Check configured update manifest
./typedock -cli update            # Apply signed binary update (traditional mode)
./typedock -cli rollback          # Roll back to previous binary backup (traditional mode)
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
- [AI Agent Authoring Guide](docs/ai/agent-guide.md)
- [AI-Assisted WordPress Migration Guide](docs/ai/wordpress-migration.md)

## Contributing & Security

- Please read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request.
- To report a security vulnerability privately, see [SECURITY.md](SECURITY.md).

## License

TypeDock is released under the [Apache 2.0 License](LICENSE).
