# Changelog

All notable changes to TypeDock will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.1.0] - TBD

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
