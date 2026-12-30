# Configuration & Environment Variables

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
| `TRUSTED_PROXIES` | *(loopback & private IPs)* | Comma-separated proxy IPs/CIDRs allowed to supply `X-Forwarded-For`, `X-Real-IP`, `CF-Connecting-IP`, `X-Forwarded-Proto`, and `Cf-Visitor` (`trusted_proxies` in `config.json`). Supports `private` (default loopback/RFC1918), `none` (never trust), `*` (trust all), or explicit CIDRs (e.g. ALB VPC CIDR or Cloudflare IP ranges). FastCGI/CGI gateways are always trusted. |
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
| `TYPEDOCK_EMBEDS_DIR` | `<root>/embeds` | Embed templates directory. |
| `TYPEDOCK_WORK_DIR` | `<tmp>/typedock` (`managed` / `stateless`) | Ephemeral working directory for caches, temporary upload processing, and extracted `runtime.zip` bundles in `managed` and `stateless` modes. Must be separate from `TYPEDOCK_DATA_DIR`. |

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
| `DB_URL` | `""` | Full connection DSN/URL (MySQL DSN including `unix(...)` / `tls=true`, `postgres://...`, or `libsql://...`). Cannot be combined with `DB_SOCKET`. |
| `DB_SOCKET` | `""` | MySQL Unix domain socket path (e.g. `/cloudsql/PROJECT:REGION:INSTANCE`). Combined with `DB_USERNAME`, `DB_PASSWORD`, and `DB_DATABASE`. |
| `DB_TLS` | `""` | TLS/SSL mode when building a DSN from `DB_HOST` (MySQL `tls` config such as `true` / `preferred`; PostgreSQL `sslmode` such as `require` / `verify-full`). |
| `DB_MAX_OPEN_CONNS` | `10` | Maximum open connections in the MySQL/PostgreSQL pool. Size for `(max instances × pool) + jobs`. |
| `DB_MAX_IDLE_CONNS` | `5` | Maximum idle connections in the MySQL/PostgreSQL pool. |
| `DB_AUTH_TOKEN` | `""` | Auth token for libSQL / Turso HTTP transport. |

## Runtime Modes (`TYPEDOCK_MODE`)

`TYPEDOCK_MODE` selects how TypeDock persists data, media, packages, and background jobs. Mode is controlled strictly via environment variable (never inferred from Docker, `PORT`, DB driver, or storage URI, and never editable from the Admin UI or `config.json`).

| Mode | Typical Use | Database | Media & Packages | In-Process Web Jobs | FastCGI / CGI |
|---|---|---|---|---|---|
| `standard` *(default)* | Shared hosting, traditional VPS, local-volume Docker | SQLite or external DB | Local disk / Settings → Media (S3/R2) / direct files | Entrypoint default | Supported |
| `managed` | Persistent-volume container (1 process + SQLite or external DB + R2/S3) | SQLite (on persistent `TYPEDOCK_DATA_DIR`) or external DB | Environment object storage (`TYPEDOCK_MEDIA_URI`) + `pkgstore` | Enabled in HTTP | Rejected |
| `stateless` | Ephemeral containers (Cloud Run, ECS Express) | External DB required (`mysql`, `postgres`, `libsql`) | Environment object storage (`TYPEDOCK_MEDIA_URI`) + `pkgstore` | Disabled (run external `-cli queue-work`) | Rejected |

**Resolution & migration rules:**
- Unset `TYPEDOCK_MODE` defaults to `standard`.
- When set, `TYPEDOCK_MODE` trims surrounding whitespace and requires an exact lowercase match (`standard`, `managed`, or `stateless`). Empty, uppercase, boolean, or unknown values exit non-zero before generating keys or touching files.
- Legacy `TYPEDOCK_STATELESS` (any value, including `false` or empty) and legacy `"stateless"` keys in `config.json` are rejected with migration instructions: replace `TYPEDOCK_STATELESS=true` with `TYPEDOCK_MODE=stateless`, or remove `TYPEDOCK_STATELESS` / `"stateless": false` to use `standard`.

| Variable | Default | Description |
|---|---|---|
| `TYPEDOCK_MODE` | `standard` | Runtime mode: `standard`, `managed`, or `stateless`. `managed` and `stateless` are rejected under FastCGI/CGI and disable web installer, `.recovery`, self-update/rollback, and built-in Backup & Export. |
| `TYPEDOCK_MEDIA_URI` | `""` | Required in `managed` and `stateless` modes. Object storage bucket and optional site prefix (`gs://bucket/prefix/` or `s3://bucket/prefix/`). |
| `TYPEDOCK_MEDIA_BASE_URL` | `""` | Optional public CDN base URL (e.g. `https://cdn.example.com/site-a/`). Must be HTTPS in production. When blank, `/uploads/` and `/assets/` are streamed directly from TypeDock. |
| `S3_AUTH` | `gcp-metadata` for `gs://`, `sigv4` for `s3://` | Object storage auth provider: `gcp-metadata` (Cloud Run service account token via GCS XML API), `aws-ecs` (ECS Fargate Task Role via `AWS_CONTAINER_CREDENTIALS_RELATIVE_URI` + SigV4 `X-Amz-Security-Token`), or `sigv4` (static keys). |
| `S3_ENDPOINT` | auto (`storage.googleapis.com` or `s3.<region>.amazonaws.com`) | Custom S3-compatible endpoint URL (e.g. Cloudflare R2 `https://<ACCOUNT_ID>.r2.cloudflarestorage.com`). |
| `S3_REGION` | `AWS_REGION` / `us-east-1` / `auto` | AWS/S3 signing region (`auto` for Cloudflare R2). |
| `S3_ACCESS_KEY` / `S3_SECRET_KEY` | `""` | Static credentials required when `S3_AUTH=sigv4`. |
| `S3_PATH_STYLE` | `true` for `gs://`, `false` for `s3://` | Force path-style S3 URLs (`true` / `1`; recommended for R2 and MinIO). |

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

| Variable | Default | Description |
|---|---|---|
| `UPDATE_MANIFEST_URL` | `""` | HTTPS URL to a release manifest JSON (defaults to official GitHub Releases). |
| `UPDATE_PUBLIC_KEYS` | *(embedded keyring)* | Comma-separated hybrid public keys (`tdpk1:...`) to override the embedded keyring for custom mirrors or key rotation. |
| `UPDATE_PUBLIC_KEY` | `""` | Single hybrid public key (`tdpk1:...`, shorthand merged with `UPDATE_PUBLIC_KEYS`). |

## Signed Official Plugin Registry (Hybrid Ed25519 + ML-DSA-65)

Official plugin catalog lookups (`Admin → Plugins → Official Plugins` and `-cli packages install/update`) verify `catalog.json` + `catalog.json.sig` under the dedicated `typedock-registry-catalog-v2` signature context using registry-specific public keys (independent of `UPDATE_PUBLIC_KEYS`). When no trusted registry keys are configured, registry lookups fail closed while local ZIP installation and existing plugins remain available.

| Variable | Default | Description |
|---|---|---|
| `TYPEDOCK_REGISTRY_URL` | `https://registry.typedock.com/v2` | HTTPS base URL of the signed v2 plugin registry catalog and ZIP distribution. |
| `TYPEDOCK_REGISTRY_PUBLIC_KEYS` | *(embedded registry keyring)* | Comma- or newline-separated hybrid public keys (`tdpk1:...`) trusted for plugin registry catalog signatures. |
