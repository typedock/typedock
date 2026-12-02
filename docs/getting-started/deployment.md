# Getting Started & Deployment

TypeDock ships as a single static Go binary (`CGO_ENABLED=0`) alongside drop-in `public/`, `themes/`, and `plugins/` directories. The same binary runs in four modes:

1. **Docker (Zero-Touch Container)** — Environment-driven bootstrap, ready immediately on first boot.
2. **Standalone HTTP** — Direct HTTP server for local development, VPS, or reverse-proxy setups.
3. **Apache FastCGI (`mod_fcgid`)** — Persistent worker upload for shared hosting (Linux `amd64`/`arm64` and FreeBSD `amd64`).
4. **Standard CGI (`mod_cgi` / `mod_cgid`)** — Compatibility fallback for shared hosting that does not support FastCGI.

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
tar -xzf typedock_0.1.0_linux_amd64.tar.gz
./typedock -http :8080
```

- Visit `http://localhost:8080/admin/install` to complete the 3-step browser setup wizard.
- Or pass `TYPEDOCK_ADMIN_EMAIL` and `TYPEDOCK_ADMIN_PASSWORD` to bootstrap headlessly.
- Place behind Caddy, Nginx, or Cloudflare for TLS termination; TypeDock automatically honors `X-Forwarded-Proto` and `Cf-Visitor` for secure cookies.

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
4. Open your site URL in a browser and follow the 3-step installer. TypeDock detects your subdirectory base path automatically and suggests an external storage directory outside `public_html/` when writable.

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

---

## 4. Shared Hosting (Standard CGI Fallback)

If your shared host does not support `mod_fcgid` (FastCGI) and only allows standard `.cgi` execution (`mod_cgi` / `mod_cgid`), TypeDock works in CGI mode using the same binary.

> [!NOTE]
> FastCGI (`app.fcgi`), Standalone HTTP, and Docker are recommended whenever available because they keep DB connections, template caches, and plugin runtimes warm in memory. Use CGI mode for compatibility on CGI-only shared hosts with low-to-moderate traffic.

1. Download and extract the shared-hosting bundle (`typedock-fcgi_<version>_<os>_<arch>.zip` or `.tar.gz`) into your webroot (e.g., `public_html/` or `public_html/blog/`).
2. Switch from the FastCGI files to the bundled CGI `.htaccess` and binary name:
   ```bash
   mv app.fcgi app.cgi
   mv .htaccess.cgi .htaccess
   chmod 755 app.cgi
   chmod 700 storage
   ```
3. Visit your site URL in a browser and complete the 3-step installer. TypeDock detects `GATEWAY_INTERFACE=CGI/...` automatically (or you can invoke with `-cgi`), detects subdirectory base paths, and respects `HTTPS` / `HTTP_AUTHORIZATION`.
   - If your host only allows CGI binaries inside `/cgi-bin/`, keep `app.cgi` there and use a thin shell wrapper or pass `-root /path/to/site` so TypeDock locates `themes/`, `plugins/`, and `config.json`.

### Scheduled Jobs (Cron) in CGI Mode (Required)

Because CGI processes exit immediately after sending each HTTP response, the in-process piggyback queue middleware is automatically disabled in CGI mode. Configure a cron job for scheduled publishing, session pruning, and webhooks:

```bash
*/5 * * * * /path/to/webroot/app.cgi -root /path/to/webroot -cli queue-work >/dev/null 2>&1
```

### Performance & Shared-Host Tuning for CGI

- **Skip per-request startup init (`skip_startup_init`)**: By default, TypeDock runs `EnsureDirs()`, `Migrate()`, and env-bootstrap checks on startup. Once your site is installed, you can set `"skip_startup_init": true` in `config.json` (or `SetEnv TYPEDOCK_SKIP_STARTUP_INIT 1` in `.htaccess`) so every CGI request skips directory creation and schema migration checks:
  ```json
  {
    "skip_startup_init": true
  }
  ```
  > [!IMPORTANT]
  > When `skip_startup_init` is `true`, always run `./app.cgi -cli migrate` manually (or via your deploy script) after upgrading the TypeDock binary or before first launch on an empty database.
- **Thread limits**: In CGI mode, TypeDock automatically forces `GOMAXPROCS=1` so the Go runtime does not spawn excessive OS threads against shared-hosting `RLimitNPROC` / CloudLinux LVE limits.
- **Static assets**: `.htaccess` serves `admin/dist/`, `admin/assets/`, `uploads/`, and `themes/*/assets/` directly from Apache without spawning `app.cgi`.
- **SQLite vs MySQL on NFS**: If your shared host mounts home directories over NFS, prefer MySQL/MariaDB over SQLite (WAL mode requires local POSIX file locking).
