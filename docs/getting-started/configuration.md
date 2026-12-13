# Configuration & Environment Variables

TypeDock loads configuration from `<root>/config.json` (when present), optionally merges secrets from `<data_dir>/config.json`, and applies environment variable overrides on top. **Environment variables always take precedence over `config.json`.**

### Two-Tier Split `config.json` (Recommended for Shared Hosting)

When `<data_dir>` is placed outside the web root (for example `/home/user/typedock-data`), the installer automatically splits configuration into two files:
- `<root>/config.json`: Secret-free pointer containing only non-sensitive settings such as `data_dir`.
- `<data_dir>/config.json` (`0600`): Sensitive credentials (`db`, `app_key`, mail/storage secrets).

If secrets remain inside a web-accessible `<root>/config.json`, TypeDock displays a warning banner on the Admin dashboard.
TypeDock loads configuration from `<root>/config.json` (when present), optionally merges secrets from `<data_dir>/config.json`, and applies environment variable overrides on top. **Environment variables always take precedence over `config.json`.**

### Two-Tier Split `config.json` (Recommended for Shared Hosting)

When `<data_dir>` is placed outside the web root (for example `/home/user/typedock-data`), the installer automatically splits configuration into two files:
- `<root>/config.json`: Secret-free pointer containing only non-sensitive settings such as `data_dir`.
- `<data_dir>/config.json` (`0600`): Sensitive credentials (`db`, `app_key`, mail/storage secrets).

If secrets remain inside a web-accessible `<root>/config.json`, TypeDock displays a warning banner on the Admin dashboard.

---

## Core Runtime Variables

| Variable | Default | Description |
|---|---|---|
| `APP_ENV` | `production` | Runtime environment (`production` or `development`). In `production`, detailed internal errors are hidden from HTTP responses. |
| `APP_DEBUG` | `false` | Enable verbose debug details (`true` / `1`). |
| `APP_URL` | `""` | Canonical public site URL (e.g. `https://example.com`). |
| `APP_BASE_PATH` | auto-detected | Subdirectory mount path (e.g. `/blog`). Auto-detected under FastCGI and CGI. |
| `TYPEDOCK_HTTP_ADDR` | `:8080` | Standalone HTTP listen address (`-http` flag takes precedence). Also falls back to `PORT`. |
| `TRUSTED_PROXIES` | *(loopback & private IPs)* | Comma-separated proxy IPs/CIDRs allowed to supply `X-Forwarded-For`, `X-Real-IP`, `CF-Connecting-IP`, `X-Forwarded-Proto`, and `Cf-Visitor` (`trusted_proxies` in `config.json`). Supports `none` (never trust), `*` (trust all), or explicit CIDRs (e.g. Cloudflare IP ranges). FastCGI/CGI gateways are always trusted. |
| `TYPEDOCK_SKIP_STARTUP_INIT` | `false` | Skip `EnsureDirs()`, `Migrate()`, and env-bootstrap checks on boot (`skip_startup_init` in `config.json`). Useful for CGI mode after initial setup; run `-cli migrate` manually on upgrades. |
| `APP_KEY` | auto-generated | 256-bit app key (`base64:...`). Auto-persisted to `storage/.secrets.json` if omitted. |
| `SESSION_SECRET` | auto-generated | 256-bit session signing key. Auto-persisted to `storage/.secrets.json` if omitted. |

## Directory Overrides

| Variable | Default | Description |
|---|---|---|
| `TYPEDOCK_DATA_DIR` | `<root>/storage` | Runtime data directory (split `config.json`, SQLite DB, sessions, cache, logs, backups). |
| `TYPEDOCK_PUBLIC_DIR` | `<root>/public` (or `<root>` in flat FastCGI/CGI) | Public assets and uploads directory. |
| `TYPEDOCK_THEMES_DIR` | `<root>/themes` | Themes directory. |
| `TYPEDOCK_PLUGINS_DIR` | `<root>/plugins` | Drop-in JS plugins directory. |

## Database Configuration

TypeDock defaults to zero-config embedded SQLite (WAL mode + busy timeout).

| Variable | Default | Description |
|---|---|---|
| `DB_DRIVER` | `sqlite` | Database backend: `sqlite`, `mysql`, `postgres`, or `libsql`. |
| `DB_SQLITE_PATH` | `<data_dir>/cms.db` | Path to SQLite database file. |
| `DB_HOST` | `127.0.0.1` | Database host (`mysql` / `postgres`). |
| `DB_PORT` | `3306` | Database port (`3306` for MySQL, `5432` for PostgreSQL). |
| `DB_DATABASE` | `""` | Database name. |
| `DB_USERNAME` | `""` | Database user. |
| `DB_PASSWORD` | `""` | Database password. |
| `DB_URL` | `""` | Full connection URL (`postgres://...` or `libsql://...`). |
| `DB_AUTH_TOKEN` | `""` | Auth token for libSQL / Turso HTTP transport. |

## Zero-Touch Headless Bootstrap (Docker / CI)

When **both** `TYPEDOCK_ADMIN_EMAIL` and `TYPEDOCK_ADMIN_PASSWORD` are set and the database has zero users, TypeDock completes installation automatically on startup:

| Variable | Default | Description |
|---|---|---|
| `TYPEDOCK_ADMIN_EMAIL` | *(required for bootstrap)* | Initial administrator email address. |
| `TYPEDOCK_ADMIN_PASSWORD` | *(required for bootstrap)* | Initial administrator password (minimum 8 characters). |
| `TYPEDOCK_ADMIN_NAME` | `Admin` | Display name for the initial administrator. |
| `TYPEDOCK_SITE_NAME` | `TypeDock` | Initial site title. |
| `TYPEDOCK_SITE_DESCRIPTION` | `""` | Initial site tagline/description. |
| `TYPEDOCK_SITE_LANGUAGE` | `en` | Initial content locale (e.g. `en`, `ja`). |
| `TYPEDOCK_ADMIN_LOCALE` | follows `TYPEDOCK_SITE_LANGUAGE` (`en` or `ja`) | Default admin panel language. |
| `TYPEDOCK_THEME` | `default` | Initial active theme slug. |
| `TYPEDOCK_POSTS_SLUG` | `posts` | URL slug for the posts archive. |
| `TYPEDOCK_POSTS_LABEL` | `Posts` | Label for the posts archive. |
| `TYPEDOCK_SEED_DEMO` | `false` | Set to `true` / `1` to create a welcome post, About page, and sample taxonomy. |

Once at least one user exists in the database, bootstrap variables are ignored so restarts are always idempotent.

## Signed Binary Self-Update (Hybrid Ed25519 + ML-DSA-65)

Official TypeDock builds embed the trusted hybrid public keyring (`internal/update/release_keyring.json`) and verify `checksums.txt.sig` (`Ed25519 + ML-DSA-65`, NIST FIPS 204) before downloading release archives. Update trust anchors (`UPDATE_MANIFEST_URL`, `UPDATE_PUBLIC_KEYS`) must be configured via server environment variables or outside-webroot `config.json` and cannot be overridden from the Admin UI or database.

Update trust anchors (`UPDATE_MANIFEST_URL`, `UPDATE_PUBLIC_KEYS`) must be configured via server environment variables or outside-webroot `config.json` and cannot be overridden from the Admin UI or database.

| Variable | Default | Description |
|---|---|---|
| `UPDATE_MANIFEST_URL` | `""` | HTTPS URL to a release manifest JSON (defaults to official GitHub Releases). |
| `UPDATE_PUBLIC_KEYS` | *(embedded keyring)* | Comma-separated hybrid public keys (`tdpk1:...`) to override the embedded keyring for custom mirrors or key rotation. |
| `UPDATE_PUBLIC_KEY` | `""` | Single Single hybrid public key (`tdpk1:...`, shorthand merged with `UPDATE_PUBLIC_KEYS`). |
