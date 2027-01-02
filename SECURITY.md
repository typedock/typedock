# Security Policy

Security and a minimal attack surface are core design goals of TypeDock. We appreciate responsible disclosure of any potential vulnerability.

## Supported Versions

Security fixes are maintained on the latest pre-1.0 minor release.

| Version | Supported |
|---|---|
| `0.10.x` (latest minor) | Yes |
| Older pre-1.0 releases | Best effort |

## Architectural Security Boundaries

TypeDock enforces several structural boundaries to reduce risk for agency and production deployments:

- **No code execution in themes**: Themes use declarative `theme.json` manifests and Pongo2 templates without arbitrary Go/PHP execution.
- **Sandboxed JS plugins**: Drop-in JavaScript plugins execute inside a `goja` runtime with strict two-layer execution timeouts (200ms JS CPU budget + 15s wall-clock ceiling), exception isolation, isolated quota-bounded KV storage (`ctx.kv`), and SSRF-guarded HTTP host APIs. Plugin admin pages run in sandboxed iframes with configurable CSP (`admin_csp`).
- **Cryptographically signed releases & plugin catalog**: Self-updates and official plugin registry catalogs are verified against embedded pure-Go hybrid post-quantum signatures (`Ed25519 + ML-DSA-65`, NIST FIPS 204) with context separation and rollback protection.
- **Server-side AST rendering**: Editorial content is stored as structured Tiptap 3 JSON and rendered through server-side block filters and AST-based sanitizers rather than raw unsanitized HTML.
- **Direct storage & secret isolation**: Sensitive configuration can be split outside the web root into `<data_dir>/config.json` (`0600`) or injected solely via environment variables in `managed`/`stateless` modes, and runtime files (`storage/`, `config.json`, `.secrets.json`, SQLite files) are blocked from web access via `.htaccess` in FastCGI/CGI deployments and kept outside the public static handler in standalone mode.

## Reporting a Vulnerability

**Please do not report security vulnerabilities through public GitHub Issues or Pull Requests.**

Instead, please report them privately using one of the following methods:

1. **GitHub Security Advisories (preferred)**: Open a private vulnerability report at `https://github.com/typedock/typedock/security/advisories/new`.
2. **Email**: Contact the maintainers via `security@typedock.com` with:
   - Affected version and deployment mode (Standalone, Docker, or FastCGI)
   - Clear reproduction steps or proof-of-concept
   - Impact assessment and any suggested remediation

We aim to acknowledge reports within 72 hours and provide an initial assessment or remediation timeline promptly. Once a fix is released, we will coordinate disclosure and credit the reporter (unless anonymity is requested).
