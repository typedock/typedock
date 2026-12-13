# Security Architecture

TypeDock is built for a world where automated scanners and AI agents continuously probe production websites. Rather than bolting security plugins onto an unrestricted runtime, TypeDock removes entire classes of vulnerabilities by architecture.

## 1. Single Static Binary, Minimal Attack Surface

- Compiled as a single static Go binary (`CGO_ENABLED=0`) with no PHP interpreter, no runtime package manager, and no `eval`-based plugin loader.
- Upgrading core means replacing one binary and running migrations — no transitive dependency tree to patch on production hosts.
- Self-updates verify `checksums.txt` against a **Pure-Go Hybrid Post-Quantum Signature (`Ed25519 + ML-DSA-65`, NIST FIPS 204)** before downloading release archives, using an embedded official public keyring (`internal/update/release_keyring.json`) with zero-downtime key rotation. Update trust anchors (`UPDATE_MANIFEST_URL`, `UPDATE_PUBLIC_KEYS`) can only be overridden via server environment variables or outside-webroot config — never via the database or Admin UI.

## 2. Declarative Themes with Zero Code Execution

- Themes consist strictly of `theme.json`, Pongo2 templates, and static CSS/JS assets.
- Themes cannot execute arbitrary Go or shell code, read environment variables, or query the database directly.
- All dynamic data enters templates through typed core providers, declared slots, and manifest-driven configuration. This makes it safe to generate or iterate on client themes with AI coding agents.

## 3. Sandboxed JavaScript Plugins (`goja`)

- Drop-in plugins run inside an isolated [`goja`](https://github.com/dop251/goja) ES runtime — never with direct OS, filesystem, or raw SQL access.
- Every plugin invocation is bounded by a two-layer execution timeout (**200ms** CPU budget + **15s** total wall-clock ceiling) and panic/exception isolation so a faulty plugin cannot crash the host process.
- Persistent plugin data is isolated per plugin inside the quota-bounded `plugin_kv` store (`ctx.kv`), outbound HTTP requests go through an SSRF-guarded client (negotiating `X25519MLKEM768` FIPS 203 hybrid TLS key exchange by default on Go 1.27), undeclared capabilities and core component overrides are blocked, sensitive HTTP response headers are stripped, symlink escapes are rejected, and plugin admin pages render inside sandboxed iframes with configurable CSP (`admin_csp`).

## 4. Structured Content AST (No Raw HTML Storage)

- Editorial content is stored as structured Tiptap 3 JSON rather than arbitrary pasted HTML.
- Server-side `TiptapRenderer`, `BlockRenderer`, `UnsafeBlockFilter`, and AST-based HTML/CSS/URL sanitizers convert JSON into sanitized HTML and clean Markdown (`/{postsSlug}/{slug}.md`), with idempotent iframe sanitization against the site's allowed embed hosts.

## 5. Authentication, Sessions & Transport Hardening

- **RBAC & Fail-Closed API Auth**: Four built-in roles with granular permission checks across admin routes and REST API endpoints; `GET /api/v1/manifest` requires authentication, and API keys fail closed when permissions are missing or invalid.
- **TOTP 2FA**: Built-in authenticator app enrollment (with QR code), AES-256-GCM encrypted secret storage, TOTP replay protection, HMAC-signed pending setup tokens, 15-minute pending-2FA sessions with token rotation, and password + TOTP re-verification on disable.
- **Brute-force & CSRF protection**: IP rate limiting, account lockout policies, session revocation on password/role change, and pre-parse CSRF cookie/token verification on all state-changing admin forms.
- **Trusted Proxy Controls**: Forwarded headers (`X-Forwarded-For`, `CF-Connecting-IP`, `X-Forwarded-Proto`, `Cf-Visitor`) are only honored from trusted peers (`TRUSTED_PROXIES` / `trusted_proxies` — defaulting to loopback/private reverse-proxy peers and FastCGI/CGI gateways) so public clients cannot spoof client IPs or HTTPS flags.
- **Storage & Secret Isolation**: Runtime configuration supports a two-tier split layout keeping DB credentials and keys outside the web root in `<DataDir>/config.json` (`0600`) with only a secret-free pointer in `<root>/config.json` (plus an Admin dashboard warning if secrets remain inside the web root). In FastCGI and CGI modes, `.htaccess` also returns `403 Forbidden` for `storage/`, `config.json`, `.secrets.json`, `.git`, and database/backup files.
