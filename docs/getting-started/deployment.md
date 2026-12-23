# Getting Started & Deployment

TypeDock ships as a single static Go binary (`CGO_ENABLED=0`) alongside drop-in `public/`, `themes/`, and `plugins/` directories. The same binary runs in three primary modes (plus a standard CGI compatibility fallback):

1. **Docker (Zero-Touch Container)** — Environment-driven bootstrap, ready immediately on first boot.
2. **Standalone HTTP** — Direct HTTP server for local development, VPS, or reverse-proxy setups.
3. **Apache FastCGI (`mod_fcgid`)** — Drop-in upload for shared hosting (Linux `amd64`/`arm64` and FreeBSD `amd64`).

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
