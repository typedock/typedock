# Getting Started & Deployment

TypeDock ships as a single static Go binary (`CGO_ENABLED=0`) alongside drop-in `public/`, `themes/`, and `plugins/` directories. The same binary runs in three primary modes (plus a standard CGI compatibility fallback):

1. **Docker (Zero-Touch Container)** — Persistent-volume single container with environment-driven bootstrap.
2. **Stateless Containers (Cloud Run / AWS ECS Express Mode)** — Ephemeral containers backed by managed SQL + GCS/S3 object storage with zero persistent volumes.
3. **Standalone HTTP** — Direct HTTP server for local development, VPS, or reverse-proxy setups.
4. **Apache FastCGI (`mod_fcgid`)** — Drop-in upload for shared hosting (Linux `amd64`/`arm64` and FreeBSD `amd64`).

---

## 1. Docker (Recommended for Cloud & VPS)

Use the official multi-arch image (`ghcr.io/typedock/typedock`):

```bash
docker run -d \
  --name typedock \
  -p 8080:8080 \
  -v typedock_storage:/app/storage \
  -v typedock_uploads:/app/public/uploads \
  -e APP_URL=https://example.com \
  -e TYPEDOCK_SITE_NAME="Acme Journal" \
  -e TYPEDOCK_ADMIN_EMAIL=admin@example.com \
  -e TYPEDOCK_ADMIN_PASSWORD=replace-with-strong-password \
  ghcr.io/typedock/typedock:latest
```

When `TYPEDOCK_ADMIN_EMAIL` and `TYPEDOCK_ADMIN_PASSWORD` are set on an empty database, TypeDock automatically runs migrations, seeds initial options, creates the admin user, and skips the web installer. On subsequent restarts, existing users are detected and bootstrapping becomes a no-op.

### Adding Custom Themes & Plugins in Docker

Mount directories directly under `/app/themes/` or `/app/plugins/`:

```yaml
volumes:
  - typedock_storage:/app/storage
  - typedock_uploads:/app/public/uploads
  - ./themes/client-brand:/app/themes/client-brand:ro
  - ./plugins/custom-crm:/app/plugins/custom-crm:ro
```

---

## 1b. Choosing a Container Runtime Mode (`standard` / `managed` / `stateless`)

Choose the mode based on whether your container has a persistent volume and whether you manage files locally or in object storage:

- **`standard`** (leave `TYPEDOCK_MODE` unset, or set `TYPEDOCK_MODE=standard`): Traditional local volumes for SQLite, uploads, themes, and plugins.
- **`managed`** (`TYPEDOCK_MODE=managed`): Single-process container with a persistent volume (SQLite or external DB) plus environment-managed object storage (R2/S3/GCS) and `pkgstore` for ZIP-installed themes/plugins/embeds. In-process web jobs (scheduled posts, webhooks, periodic hooks) stay active; container replacement preserves media and packages automatically.
- **`stateless`** (`TYPEDOCK_MODE=stateless`): Ephemeral horizontally-scaled containers (Cloud Run, AWS ECS Express) with no persistent disk, external SQL DB required, object storage + `pkgstore`, and external `-cli queue-work`.

### Managed Mode Example (Persistent Volume + SQLite + Cloudflare R2)

Mount a writable persistent volume at `/app/storage` and inject `APP_KEY`, `SESSION_SECRET`, `S3_ACCESS_KEY`, and `S3_SECRET_KEY` via your secret store:

```dotenv
TYPEDOCK_MODE=managed
APP_ENV=production
APP_URL=https://www.example.com
TYPEDOCK_DATA_DIR=/app/storage
TYPEDOCK_WORK_DIR=/tmp/typedock
DB_DRIVER=sqlite
DB_SQLITE_PATH=/app/storage/cms.db
TYPEDOCK_MEDIA_URI=s3://example-private/
S3_AUTH=sigv4
S3_ENDPOINT=https://ACCOUNT_ID.r2.cloudflarestorage.com
S3_REGION=auto
S3_PATH_STYLE=true
# Optional public CDN URL (only if CDN exposes public media/assets and NOT private packages/.../source.zip)
# TYPEDOCK_MEDIA_BASE_URL=https://media.example.com
```

Initialize on first boot using `TYPEDOCK_ADMIN_EMAIL` + `TYPEDOCK_ADMIN_PASSWORD` (headless bootstrap) or run `-cli migrate` and `-cli seed`.

---

## 1c. Stateless Containers (Cloud Run & AWS ECS Express Mode)

For container platforms with ephemeral filesystems and horizontal scaling, set **`TYPEDOCK_MODE=stateless`**. TypeDock keeps the exact same single pure-Go binary (`CGO_ENABLED=0`) with no cloud SDK bloat:

- **Database** (`mysql`, `postgres`, or `libsql`) stores posts, settings, sessions, plugin KV, and lightweight `runtime.zip` bundles for custom themes/plugins/embeds.
- **Object Storage** (`gs://` via GCS XML API or `s3://` via S3 API) stores uploaded media, public package `assets/` (CSS/JS/images/fonts), and unmodified `source.zip` originals.
- **Cold-start speed**: Only the lightweight `runtime.zip` (templates, manifests, server JS — no heavy images/fonts) is extracted to `/tmp/typedock` on boot.
- **Multi-instance cache sync**: Content and package mutations advance `sync.*_gen` tokens in `site_options`, keeping Embed, Search, and package state aligned across instances within seconds.
- **Health checks**: Use `/healthz` for liveness and `/readyz` for readiness (verifies DB reachability, up-to-date schema migrations, active theme, active plugins, and active embed templates without scanning remote object storage).

### Option A: Google Cloud Run + Cloud SQL for MySQL + GCS

1. Provision a private Cloud SQL for MySQL instance, a private GCS bucket, and a service account with Cloud SQL Client, Secret Manager Accessor, and bucket object read/write permissions.
2. Configure environment variables (inject `APP_KEY`, `SESSION_SECRET`, and `DB_URL` from Secret Manager):
   ```dotenv
   TYPEDOCK_MODE=stateless
   APP_ENV=production
   APP_URL=https://www.example.com
   TYPEDOCK_WORK_DIR=/tmp/typedock
   TYPEDOCK_MEDIA_URI=gs://example-private/site-a/
   S3_AUTH=gcp-metadata
   # Optional CDN base URL (omit to stream /uploads/ and /assets/ through Cloud Run)
   # TYPEDOCK_MEDIA_BASE_URL=https://cdn.example.com/site-a/
   DB_DRIVER=mysql
   DB_MAX_OPEN_CONNS=5
   DB_MAX_IDLE_CONNS=2
   TYPEDOCK_SKIP_STARTUP_INIT=true
   ```
   Example `DB_URL`: `user:password@unix(/cloudsql/PROJECT:REGION:INSTANCE)/typedock?charset=utf8mb4` (or set `DB_SOCKET=/cloudsql/PROJECT:REGION:INSTANCE` with `DB_USERNAME`, `DB_PASSWORD`, `DB_DATABASE`).
3. Run one-shot initialization using **Cloud Run Jobs** with the same image:
   ```bash
   # Preflight check
   /app/typedock -root /app -cli doctor
   # Check & apply schema migrations (uses advisory DB lock)
   /app/typedock -root /app -cli migrate -status
   /app/typedock -root /app -cli migrate
   # Create initial admin (inject TYPEDOCK_ADMIN_PASSWORD only on this job, never on the web service)
   /app/typedock -root /app -cli seed -email admin@example.com -demo=false
   ```
4. Deploy the Cloud Run Web service (listens automatically on `PORT`) with startup/readiness probe set to `/readyz` and liveness probe set to `/healthz`.
5. If using scheduled posts, webhooks, or external source refresh, schedule a Cloud Run Job running `/app/typedock -root /app -cli queue-work` via Cloud Scheduler.

### Option B: AWS ECS Express Mode + Aurora Serverless v2 + S3

1. Provision an **Aurora Serverless v2** cluster (**minimum 0.5 ACU recommended; 0 ACU auto-pause is not recommended** due to cold-resume latency on health checks) and a private S3 bucket.
2. Grant the **ECS Task IAM Role** scoped `s3:GetObject`, `s3:PutObject`, `s3:DeleteObject`, and `s3:ListBucket` permissions on the bucket prefix.
3. Configure environment variables (inject `APP_KEY`, `SESSION_SECRET`, and `DB_URL` from AWS Secrets Manager):
   ```dotenv
   TYPEDOCK_MODE=stateless
   APP_ENV=production
   APP_URL=https://www.example.com
   TYPEDOCK_WORK_DIR=/tmp/typedock
   TYPEDOCK_MEDIA_URI=s3://example-private/site-a/
   S3_AUTH=aws-ecs
   S3_REGION=ap-northeast-1
   TRUSTED_PROXIES=10.0.0.0/16
   # Optional CloudFront base URL
   # TYPEDOCK_MEDIA_BASE_URL=https://cdn.example.com/site-a/
   DB_DRIVER=mysql
   DB_MAX_OPEN_CONNS=5
   DB_MAX_IDLE_CONNS=2
   TYPEDOCK_SKIP_STARTUP_INIT=true
   ```
   Example `DB_URL`: `user:password@tcp(cluster.example.ap-northeast-1.rds.amazonaws.com:3306)/typedock?charset=utf8mb4&tls=true` (or `sslmode=require` for PostgreSQL).
4. Run initial migration and admin creation via one-shot `aws ecs run-task` overriding the command to `-root /app -cli migrate` and `-root /app -cli seed -email admin@example.com -demo=false`.
5. Schedule `-root /app -cli queue-work` with EventBridge Scheduler → ECS `RunTask` when background queue features are used.

### Upgrades, Migration, Backups & Recovery (`managed` & `stateless`)

- **Migrating from legacy `TYPEDOCK_STATELESS`**:
  - Replace `TYPEDOCK_STATELESS=true` with `TYPEDOCK_MODE=stateless` across the web service and all scheduled/one-shot jobs on the same release.
  - Remove `TYPEDOCK_STATELESS=false` (and any `"stateless"` key in `config.json`) to run in `standard` mode. Never set both `TYPEDOCK_STATELESS` and `TYPEDOCK_MODE` together.
  - Moving an existing `standard` site to `managed` is a planned migration (audit local uploads, migrate media keys, reinstall custom ZIP packages into `pkgstore`, and verify settings/KV on a staging copy). Changing environment variables alone does not move existing local files into R2/S3.
- **SQLite planned backup & restore (`managed` mode)**:
  1. Stop the TypeDock process cleanly and verify exit code `0` (TypeDock drains active HTTP requests and in-flight queue ticks within 10s before closing SQLite; abort automated cutover if the process exited non-zero or was force-killed).
  2. Snapshot the stopped volume or take a consistent SQLite copy after checkpointing WAL (never copy only `cms.db` while uncheckpointed `-wal` files remain active). Record the matching object storage objects, secret key versions (`APP_KEY`, `SESSION_SECRET`), and container image digest.
  3. Restore into a clean volume and empty `TYPEDOCK_WORK_DIR`, keeping old writers stopped until DB integrity, posts, media, form submissions/KV, and package releases are verified.
- **Zero-downtime upgrades (`stateless` mode)**:
  1. Take a managed database snapshot.
  2. Run `-cli migrate -status` and `-cli migrate` in a one-shot job using the **new** container image.
  3. If a major release updates the `runtime.zip` schema, run `-cli packages rebuild` to regenerate runtime bundles from the `source.zip` originals in object storage.
  4. Roll out the new image to the Web service (orchestrator waits for `/readyz`) **and update the scheduled `queue-work` job image at the same time**.
- **Backups**: The built-in `Backup & Export` plugin and `-cli backup` are disabled in `managed` and `stateless` modes (existing DB config/history is preserved). Protect the site using database/volume snapshots, object storage versioning/replication, and secret key backups.
- **Admin recovery**: File-based `<DataDir>/.recovery` and the interactive web installer are disabled in `managed` and `stateless` modes. Use email password reset (`/admin/forgot-password`) or run `-cli user reset-password / unlock / disable-2fa`.
- **Theme / package ZIP limits**: Admin ZIP uploads are subject to runtime HTTP limits (e.g. 32 MiB on Cloud Run HTTP/1). For media-heavy themes exceeding this limit, host large static media directly on your CDN and reference those URLs in the theme.
- **CLI plugin installation**: You can manage JavaScript plugins in `pkgstore` using `-cli packages list`, `-cli packages install -file /path/to/plugin.zip`, `-cli packages install plugin/<slug>[@<version>]`, `-cli packages enable|disable|update|remove plugin/<slug>`, or declarative `typedock.json` / `typedock.lock` runs (`-cli packages install` / `update`). Existing active releases, bundled plugins, reserved native modules, and entries still present in `plugins.enabled` are rejected without modifying state.

---

## 2. Standalone Binary (Local or VPS)

Download `typedock_<version>_<os>_<arch>.tar.gz` (or `.zip` on Windows) from [GitHub Releases](https://github.com/typedock/typedock/releases):

```bash
tar -xzf typedock_0.4.0_linux_amd64.tar.gz
./typedock -http :8080
```

- Visit `http://localhost:8080/admin/install` to complete the 3-step browser setup wizard.
- Or pass `TYPEDOCK_ADMIN_EMAIL` and `TYPEDOCK_ADMIN_PASSWORD` to bootstrap headlessly.
- Place behind Caddy, Nginx, or Cloudflare for TLS termination. By default, TypeDock trusts forwarded headers (`X-Forwarded-Proto`, `X-Forwarded-For`, `CF-Connecting-IP`, `Cf-Visitor`) from loopback and private-network proxy peers (e.g. local Nginx/Caddy or Docker bridge). If TypeDock is exposed directly to an external CDN such as Cloudflare without a local reverse proxy in front, configure `TRUSTED_PROXIES` (or `trusted_proxies` in `config.json`) with the CDN's published IP ranges.

---

## 3. Shared Hosting (Apache FastCGI)

TypeDock detects FastCGI automatically when launched by Apache `mod_fcgid`.

1. Download the FastCGI bundle for your server:
   - Linux shared hosts: `typedock-fcgi_<version>_linux_amd64.zip` (or `.tar.gz`)
   - FreeBSD shared hosts: `typedock-fcgi_<version>_freebsd_amd64.zip` (or `.tar.gz`)
2. Extract the archive into your webroot (domain root or any subdirectory such as `public_html/blog/`).
3. Ensure permissions:
   ```bash
   chmod 755 app.fcgi
   chmod 700 storage
   ```
4. Open your site URL in a browser and follow the 3-step installer. TypeDock detects your subdirectory base path automatically, suggests an external storage directory outside `public_html/` when writable, and splits secrets into `<data_dir>/config.json` (`0600`) so DB credentials do not sit inside the webroot.

### Scheduled Jobs (Cron) on Shared Hosting

In standalone/Docker mode, TypeDock runs an in-process background ticker. On FastCGI shared hosting, configure a cron job (e.g., every 5 minutes) to publish scheduled posts and process queued webhooks:

```bash
*/5 * * * * /path/to/webroot/app.fcgi -root /path/to/webroot -cli queue-work >/dev/null 2>&1
```

### Restarting FastCGI After Binary Replacement

Use exact process matching so SSH sessions are never terminated:

```bash
pkill -x app.fcgi || true
```

### Emergency Admin Account Recovery (Password / Lockout / 2FA)

- **Via Email** (when both Mail Settings and a valid canonical `APP_URL` are configured): Open `/admin/forgot-password` from the login page to request a 30-minute single-use password reset link. (Email resets clear lockouts and revoke sessions, while preserving existing 2FA enrollment. In CGI / multi-worker FastCGI setups, per-account reset throttling and account lockouts are DB-backed, while IP-based rate limits are process-local — configure upstream rate limiting at Apache/Nginx/Cloudflare for production deployments.)
- **Via CLI** (SSH / VPS / Docker):
  ```bash
  ./typedock -cli user list
  ./typedock -cli user unlock -email admin@example.com
  ./typedock -cli user reset-password -email admin@example.com -generate
  ./typedock -cli user disable-2fa -email admin@example.com
  ```
- **Via FTP / File Manager (Shared Hosting without SSH)**:
  1. Create a plain-text file named `.recovery` inside your configured `DataDir` (for example `storage/.recovery` or `<site>-storage/.recovery` outside `public_html`) containing a single line with a random secret of **at least 24 characters**.
  2. Within **30 minutes** of uploading the file, open `/admin/recovery` in your browser and enter that code.
  3. Select the target account and choose the recovery actions (new password, clear lockout, and/or disable 2FA). TypeDock immediately deletes `.recovery` and revokes existing sessions when applying recovery (or deletes `.recovery` after 5 invalid code attempts).

---

## 4. Shared Hosting (Standard CGI Fallback)

If your shared host does not support `mod_fcgid` (FastCGI) and only allows standard `.cgi` execution (`mod_cgi` / `mod_cgid`), TypeDock can still run in CGI mode as a fallback workaround using the same binary.

> [!WARNING]
> **CGI is a compatibility workaround, not a primary deployment target.** Because CGI spawns a fresh process on every dynamic request, Docker, Standalone HTTP, and FastCGI (`app.fcgi`) are strongly recommended whenever available. Use CGI only for low-traffic sites on CGI-only shared hosts.

### Setup Steps

1. Download and extract the `typedock-fcgi_<version>_<os>_<arch>.zip` (or `.tar.gz`) bundle into your webroot (e.g., `public_html/` or `public_html/blog/`).
2. Rename the binary to `app.cgi` and set permissions:
   ```bash
   mv app.fcgi app.cgi
   chmod 755 app.cgi
   chmod 700 storage
   ```
   - If your host only allows CGI binaries inside `/cgi-bin/`, keep `app.cgi` there and invoke it via a wrapper passing `-root /path/to/site` so TypeDock locates `themes/`, `plugins/`, and `config.json`.
3. Replace `.htaccess` in your webroot with the following CGI configuration:
   ```apache
   # TypeDock .htaccess - Standard CGI fallback (Apache + mod_cgi / mod_cgid)
   Options +ExecCGI -Indexes
   AddHandler cgi-script .cgi

   <IfModule mod_rewrite.c>
       RewriteEngine On

       # Preserve Authorization header across CGI rewrites (needed for REST API Bearer keys)
       RewriteCond %{HTTP:Authorization} ^(.*)
       RewriteRule .* - [E=HTTP_AUTHORIZATION:%1]

       # Block direct web access to runtime data, backups, config, and hidden dotfiles
       RewriteRule ^(storage|config\.json|\.secrets\.json|\.git)(/|$) - [F,L]

       # Never rewrite app.cgi onto itself
       RewriteRule ^app\.cgi(/.*)?$ - [L]

       # Serve public static assets directly from Apache without invoking CGI
       RewriteCond %{REQUEST_URI} /(admin/(dist|assets)|uploads|themes/[^/]+/assets)/
       RewriteCond %{REQUEST_FILENAME} -f
       RewriteRule ^ - [L]

       # Route everything else to app.cgi
       RewriteRule ^(.*)$ app.cgi/$1 [QSA,L]
   </IfModule>

   <FilesMatch "^(\.env.*|\..*|config\.json|.*\.(sql|db|db-wal|db-shm|sqlite|sh|log|ini|bak|swp|prev))$">
       <IfModule mod_authz_core.c>
           Require all denied
       </IfModule>
       <IfModule !mod_authz_core.c>
           Order allow,deny
           Deny from all
       </IfModule>
   </FilesMatch>
   ```
4. Open your site URL in a browser and complete the 3-step installer. TypeDock detects `GATEWAY_INTERFACE=CGI/...` automatically (or you can force it with `-cgi`), detects subdirectory base paths, and respects `HTTPS` / `HTTP_AUTHORIZATION`.

### Database Recommendation: Use MySQL / MariaDB instead of SQLite

> [!IMPORTANT]
> **In CGI mode, use MySQL / MariaDB rather than SQLite whenever available.**
> In CGI mode, every dynamic request opens and closes the database from a separate short-lived process. Many low-cost shared hosts also mount user home directories over NFS, where SQLite's WAL mode and file locking can fail or degrade severely. Select **MySQL** during the installer (`DB_DRIVER=mysql`) using the database provided by your shared host.

### Scheduled Jobs (Cron) in CGI Mode (Required)

Because CGI processes exit immediately after sending each HTTP response, the in-process piggyback queue middleware is automatically disabled in CGI mode. Configure a cron job for scheduled publishing, session pruning, and webhooks:

```bash
*/5 * * * * /path/to/webroot/app.cgi -root /path/to/webroot -cli queue-work >/dev/null 2>&1
```

### Startup & Resource Tuning for CGI

- **Skip per-request startup init (`skip_startup_init`)**: By default, TypeDock runs `EnsureDirs()`, `Migrate()`, and env-bootstrap checks on every boot. Once your site is installed, set `"skip_startup_init": true` in `config.json` (or `SetEnv TYPEDOCK_SKIP_STARTUP_INIT 1` in `.htaccess`) so CGI requests skip directory checks and schema migration queries:
  ```json
  {
    "skip_startup_init": true
  }
  ```
  When `skip_startup_init` is `true`, always run `./app.cgi -cli migrate` manually after upgrading the TypeDock binary or before first launch on an empty database.
- **Thread limits**: In CGI mode, TypeDock automatically forces `GOMAXPROCS=1` so the Go runtime does not spawn excessive OS threads against shared-hosting `RLimitNPROC` / CloudLinux LVE limits.
- **Memory limits**: Be aware that the static binary embeds database drivers and the JS plugin runtime; hosts with very tight `RLimitMEM` caps (e.g. 64 MB) may reject CGI execution.
