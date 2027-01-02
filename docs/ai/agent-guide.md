# AI Agent Authoring Guide

TypeDock is designed so coding agents can build custom client themes, small extensions, and content migrations **safely against an explicit contract** — without risking server compromise or brittle runtime hacks.

Give this guide (along with `themes/default/theme.json` or `plugins/social/plugin.js`) as context when asking an AI coding agent to scaffold a TypeDock theme or plugin. For migrating existing WordPress sites (including custom post types and theme-specific blocks) via REST API v1, see the [AI-Assisted WordPress Migration Guide](wordpress-migration.md).

---

## Building a Custom Theme with an AI Agent

### Hard Rules (Contract)
1. **No server-side code**: Only create `theme.json`, Pongo2 HTML templates under `layouts/`, `partials/`, and `components/`, and static assets under `assets/`.
2. **Declare every configurable token in `theme.json`**: Expose brand colors, typography, and layout switches under `settings.<group>.fields.<field>` and reference them in CSS via `var(--td-<group>-<field>)`.
3. **Use slots for composable regions**: Declare named slots in `theme.json` (`slots.<name>`) instead of hardcoding sidebar/footer widgets so site editors can reorder components from Admin.
4. **Preserve base path compatibility**: Always route theme asset URLs and links through the theme context helpers (so sites work identically at domain root `/` and subdirectories like `/blog/`).
5. **Keep markup accessible and fast**: Prefer semantic HTML and clean CSS over heavy client-side JS bundles.

### Translated theme text

Place flat string dictionaries in `locales/en.json`, `locales/ja.json`, and other lowercase locale files in the theme. Use `{{ t('search.title') }}` in layouts and components. For named placeholders such as `{{query}}` in a dictionary value, use `{{ t('search.results', 'query', query, 'count', total_items) }}` in the template. Use `site.locale` and `site.dir` for the document language and writing direction.

For each key, TypeDock looks for the exact locale and the primary language in the active theme, then in the default theme. It checks the active and default English dictionaries last and displays the key itself if no dictionary contains it.

### Suggested Starting Point
- Inspect `themes/default/` for the complete reference implementation — `theme.json` settings, `--td-*` CSS custom properties, slot-driven layouts, and the full set of templates (`base.html`, `home.html`, `archive.html`, `single.html`, `page.html`, `page-docs.html`, `author.html`, `search.html`, `404.html`).

---

## Building a Drop-in JS Plugin with an AI Agent

### Hard Rules (Contract)
1. **Sandbox-compatible ES only**: Plugins execute in `goja` with strict timeouts. Do not rely on Node.js built-ins (`fs`, `process`, `require` of npm packages) or browser DOM globals.
2. **Use `ctx.*` host APIs exclusively**: Use `ctx.getOption` / `ctx.setOption` for plugin settings, `ctx.kv` (`get`, `set`, `delete`, `list`) for persistent plugin data (raw SQL `ctx.db` is not available), `ctx.http` for external API calls, and `ctx.escapeHtml` when returning HTML fragments.
3. **Declare capabilities and reader scopes explicitly**: If replacing a shared contract (such as `mail` or `captcha`), declare `"provides": ["..."]` in `plugin.json`. If implementing external reader auth / paywall resolvers (`ctx.registerReaderResolver`, `ctx.reader.grant`), declare `"reader_scopes": ["namespace:*"]` in `plugin.json` (bare `"*"` and `"post:*"` are forbidden; undeclared scopes are dropped by Go core).
4. **Isolate admin UI**: Register admin screens via `ctx.registerAdminRoute` + `ctx.registerAdminMenu`; set `admin_csp` in `plugin.json` if the iframe needs external script/frame origins.
5. **Fail gracefully**: Always validate inputs and return structured error objects rather than throwing uncaught exceptions.

### Suggested Reference Plugins
- Editorial components & slots: `plugins/social/` and `plugins/advanced-blocks/`
- Forms & KV submissions storage: `plugins/form/`
- URL redirect resolver & CSV import/export: `plugins/redirect/`
- Capability provider (`provides: ["captcha"]`): `plugins/turnstile-captcha/`
- Custom mail transport (`provides: ["mail"]`): see `docs/plugins/mail-provider.md`
- External reader auth, JWT/JWKS paywalls & CAPI events: see `docs/plugins/reader-gate.md`

---

## Publishing translations with REST API v1

Read `GET /api/v1/manifest` for the enabled public languages and default. Create categories and tags with the target `locale` before assigning them to translated content. To create a translation, send `locale` and the source article's `TranslationGroupID` as `translation_group_id` in a `POST` to the same content collection, `/api/v1/posts` or `/api/v1/pages`. A page's `parent_slug` resolves within that language.

Use `?locale=ja&slug=hello` for a language-specific lookup or `?translation_group_id=<id>` to list visible siblings. Omit `locale` on an update to preserve the current language. A conflict returns HTTP 409 with a machine-readable code and field. An existing resource ID is included when the API key can read it. Use `tags` in the media import JSON or repeated `tags` fields in multipart uploads.

### Untranslated public URLs

The default response for missing translations is HTTP 404. Site administrators can choose to show the published original from **Settings → General → Untranslated content**. Fallback applies when the requested path matches the original's public permalink, no published translation is available in the requested language, and the original belongs to the default language. Static homepages use the configured home page. HTML and Markdown apply the original's reader access rules. Feeds, search, and sitemaps continue to list published translations only for their applicable languages.

Themes can use `is_fallback`, `fallback_from`, `fallback_url`, and `fallback_dir` to explain the language change and annotate the original article. The surrounding page uses the requested locale. The fallback response points its canonical link at the original URL.

## Migrating from WordPress with an AI Agent

- For standard WordPress posts/pages/media, use the built-in WordPress WXR importer under **Admin → Settings → Data**.
- For custom post types, theme-specific Gutenberg blocks, or shortcodes, follow the [AI-Assisted WordPress Migration Guide](wordpress-migration.md) to run an idempotent migration through REST API v1 (`GET /api/v1/manifest`, `POST /api/v1/media/import`, `POST /api/v1/categories`, `POST /api/v1/tags`, and `POST /api/v1/pages` / `/posts` with `body_html` and `external_source` / `external_id`).

### Declarative state on multilingual sites

The `typedock/v1` state format manages content, taxonomies, and menus in the
default public language. `export-state` writes a warning to stderr when
other public languages or their resources are present. Use a full site
backup when you need to preserve translations and their relationships.
