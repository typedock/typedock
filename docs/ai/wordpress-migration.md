# AI-Assisted WordPress Migration Guide

TypeDock provides two complementary ways to migrate from WordPress without bundling fragile theme- or plugin-specific parsers into the CMS core:

1. **Built-in WordPress WXR Importer (Admin → Settings → Data)** — Best for standard WordPress sites (`post`, `page`, categories, tags, hierarchical pages, multilingual slugs, featured images, and standard Gutenberg blocks). Upload your `.xml` export in Admin with one click.
2. **AI-Assisted Migration via REST API v1** — Best for sites with **custom post types** (e.g., documentation suites like BetterDocs, FAQs, portfolios, events) or **theme-specific blocks and shortcodes** (e.g., Elementor, Divi, SWELL).

Give this guide and your WordPress WXR export (`.xml`) to an AI coding agent so it can build and run a clean, idempotent migration script against TypeDock's REST API v1 — with full Tiptap 3 compatibility, media optimization, and zero direct database writes.

---

## Hard Rules (Contract for AI Agents)

1. **Always use `/api/v1/*` — never write directly to the database**: Using the REST API guarantees valid Tiptap 3 JSON ASTs, page hierarchy slug cascading, revision history, SEO metadata sync, RBAC enforcement, and core media pipelines (image optimization and S3/R2/GCS object storage).
2. **Make every write idempotent**: Always include `external_source` (e.g., `"wordpress"`) and `external_id` (the WordPress `<wp:post_id>`) when creating posts, pages, and media. Re-running the migration updates existing items in place (`200 OK`, `"upserted": true`) instead of creating duplicates.
3. **Import media first, then rewrite URLs**: Download images through `POST /api/v1/media/import` (or upload local files via `POST /api/v1/media`), build a `source_url -> local_url` map, and replace old image URLs in HTML before creating posts or pages.
4. **Convert proprietary blocks into semantic HTML or TypeDock components**: Rewrite theme-specific callouts, accordions, steps, or boxes into clean HTML or TypeDock's `<div data-td-component="..." data-td-params='{...}'></div>` bridge syntax instead of dumping raw vendor markup.
5. **Respect RBAC boundaries**: `body_html` is converted to Tiptap 3 JSON on the server and passed through `FilterUnsafeBlocks` for any user lacking `content:unfiltered_html` (e.g., `custom_html` blocks are stripped automatically).

---

## Prerequisites

1. **Create an API key**: In Admin → **API Keys**, create a Bearer token with the required permissions (`posts:*`, `pages:*`, `categories:manage`, `tags:manage`, `media:upload`, `media:read`).
2. **Configure extra embed hosts (if needed)**: If migrated content embeds third-party iframes beyond the built-in defaults (e.g., SlideShare/Docswell/custom video hosts), add those hostnames under **Admin → Settings → General → Additional Embed Allowed Hosts** (`content.embed_allowed_hosts`).
3. **Configure media settings first (optional)**: If you use image optimization or S3/R2 object storage (in `standard` mode), configure them under **Admin → Settings → Media** *before* importing media — `POST /api/v1/media/import` automatically runs through the upload pipeline.

---

## Step-by-Step API Migration Workflow

All authenticated endpoints expect:

```http
Authorization: Bearer <YOUR_API_KEY>
Content-Type: application/json
```

### Step 1: Discover Site Capabilities (`GET /api/v1/manifest`)

Start by fetching the authenticated site manifest so the agent knows which components, parameter schemas, custom templates, and embed hosts are active on the target TypeDock instance:

```bash
curl -s -H "Authorization: Bearer $API_KEY" \
  https://your-site.example/api/v1/manifest
```

Key fields returned under `data`:
- `component_schemas`: Map of registered component types (e.g., `callout`, `accordion`, `child_pages`, `page_tree`) to their `params`, `defaultParams`, and `requires_capability`.
- `page_templates` / `post_templates`: Available custom layouts in the active theme (e.g., `page-docs`).
- `embed_allowed_hosts`: Extra iframe hosts configured in site settings.
- `endpoints`: Canonical URLs for `posts`, `pages`, `categories`, `tags`, `media`, and `media_import`.

### Step 2: Import Media (`POST /api/v1/media/import`)

Extract referenced image URLs and `<wp:post_type>attachment</wp:post_type>` records from the WXR export, then sideload each image:

```bash
curl -X POST https://your-site.example/api/v1/media/import \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "source_url": "https://old-site.example/wp-content/uploads/2026/01/diagram.png",
    "alt_text": "Architecture diagram",
    "external_source": "wordpress",
    "external_id": "501"
  }'
```

- Returns `201 Created` (`"deduplicated": false`) on first import, and `200 OK` (`"deduplicated": true`) if the same `source_url` or `(external_source, external_id)` was already imported.
- Save `data.url` (for rewriting `<img src="...">` in `body_html`) and `data.id` (for `og_image_id` when migrating `_thumbnail_id` featured images).
- **WordPress resized variants**: If a URL ending in `-1024x576.png` returns 404 on the old host, strip the `-WxH` suffix and retry with the original `<wp:attachment_url>`.
- **SSRF protection**: `POST /api/v1/media/import` only fetches public `http://` / `https://` URLs. For local or offline image backups, use multipart upload via `POST /api/v1/media` (`file=@...`).

### Step 3: Sync Categories & Tags (`POST /api/v1/categories`, `POST /api/v1/tags`)

Both endpoints are idempotent by normalized slug (`201 Created` when new, `200 OK` with `"existing": true` when already present):

```bash
curl -X POST https://your-site.example/api/v1/categories \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"Release Notes","slug":"release-notes","sort_order":10}'

curl -X POST https://your-site.example/api/v1/tags \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"Migration","slug":"migration"}'
```

You can also query existing terms with `GET /api/v1/categories?slug=...` and `GET /api/v1/tags?slug=...`.

### Step 4: Transform Content into `body_html`

When `body` is omitted and `body_html` is provided on `POST` / `PATCH` / `PUT`, TypeDock converts `body_html` into Tiptap 3 JSON server-side via `content.HTMLToTiptapJSON`.

#### Supported HTML Elements
- Headings (`<h1>`–`<h6>`), paragraphs (`<p>`), lists (`<ul>`, `<ol>`, `<li>`), blockquotes (`<blockquote>`), horizontal rules (`<hr>`).
- Inline marks: `<strong>`/`<b>`, `<em>`/`<i>`, `<s>`/`<del>`, `<u>`, `<code>`, `<sub>`, `<sup>`, `<mark data-color="yellow|green|blue|red">`, `<a href="..." target="_blank">`.
- Code blocks: `<pre><code class="language-go">...</code></pre>`.
- Tables: `<table>`, `<thead>`, `<tbody>`, `<tr>`, `<th>`, `<td>` (preserving `colspan` and `rowspan`).
- Images: `<figure class="wp-block-image aligncenter"><img src="/uploads/..." alt="..." width="640" /><figcaption>Caption text</figcaption></figure>` (maps `align`, `width`, and `caption` onto the Tiptap `image` node).
- Embeds: `<figure class="wp-block-embed">...</figure>` or `<iframe src="https://..."></iframe>`.

#### Component Bridge Syntax (`data-td-component`)

To convert theme-specific blocks (such as callout boxes, FAQs, or accordions) into native TypeDock components, emit a bridge element matching a component from `GET /api/v1/manifest`:

```html
<div data-td-component="callout" data-td-params='{"variant":"tip","title":"Note","body":"Upload PDFs up to 50 MB."}'></div>
```

```html
<div data-td-component="accordion" data-td-params='{"title":"Can I change my plan later?","body":"Yes, you can upgrade or downgrade anytime from Billing."}'></div>
```

> **Tip (Multilingual Slugs):** WordPress WXR exports often store non-ASCII slugs percent-encoded (e.g. `%e8%b3%87%e6%96%99`). URL-decode `<wp:post_name>` before passing `slug` so TypeDock preserves clean Unicode URLs.

### Step 5: Upsert Pages & Posts (`POST /api/v1/pages`, `POST /api/v1/posts`)

Create parent pages before child pages so `parent_slug` resolves cleanly:

```bash
# 1. Create (or upsert) root hub page
curl -X POST https://your-site.example/api/v1/pages \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "title": "Documentation",
    "slug": "docs",
    "sort_order": 1,
    "template": "page-docs",
    "status": "published",
    "body_html": "<p>Welcome to our documentation hub.</p><div data-td-component=\"child_pages\" data-td-params='\''{\"order\":\"sort_order\"}'\''></div>",
    "external_source": "wordpress",
    "external_id": "kb-docs"
  }'

# 2. Create (or upsert) child page using parent_slug & sort_order
curl -X POST https://your-site.example/api/v1/pages \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "title": "Uploading Documents",
    "slug": "uploading-documents",
    "parent_slug": "docs",
    "sort_order": 10,
    "template": "page-docs",
    "status": "published",
    "published_at": "2026-01-15 09:00:00",
    "og_image_id": "<MEDIA_ID>",
    "body_html": "<h2>Steps</h2><p>Select your file and click Upload.</p><div data-td-component=\"callout\" data-td-params='\''{\"variant\":\"tip\",\"body\":\"PDF files are recommended.\"}'\''></div>",
    "external_source": "wordpress",
    "external_id": "1042",
    "external_url": "https://old-site.example/docs/uploading-documents/"
  }'
```

Useful lookup queries during migration or verification:
- `GET /api/v1/pages?external_source=wordpress&external_id=1042`
- `GET /api/v1/pages?slug=docs/uploading-documents`
- `GET /api/v1/posts?external_source=wordpress&external_id=101`

---

## Suggested Prompt for Your AI Coding Agent

You can pass this file alongside your WXR export to an AI coding agent with a prompt like:

> Read `docs/ai/wordpress-migration.md` and analyze `./export.xml`.
> 1. Fetch `GET $TYPEDOCK_URL/api/v1/manifest` (with `Authorization: Bearer $API_KEY`) to inspect available components and templates.
> 2. Propose a mapping plan (custom post types -> pages/posts, hierarchy, `sort_order`, theme-specific blocks -> `data-td-component`, and any unconvertible shortcodes or extra embed hosts).
> 3. After I approve the plan, write an idempotent migration script that imports images via `POST /api/v1/media/import`, rewrites image URLs, and upserts all content via `/api/v1/pages` and `/api/v1/posts` using `external_source: "wordpress"` and `external_id`.
> 4. Print a final summary with any failed images, unmapped shortcodes, and URL changes requiring redirects.

---

## Post-Migration Verification Checklist

- [ ] **No leftover external image URLs**: Confirm migrated Tiptap bodies reference `/uploads/...` (or your configured CDN URL), not the legacy WordPress domain.
- [ ] **Page hierarchy & ordering**: Check parent/child URLs and `sort_order` in Admin and on hub pages (`page_tree` / `child_pages`).
- [ ] **Embedded iframes & shortcodes**: Verify third-party embeds render (check `content.embed_allowed_hosts`) and replace any legacy form/widget shortcodes (e.g., HubSpot/Contact Form 7) with TypeDock Forms or native components.
- [ ] **301 Redirects**: If any legacy URLs changed path (e.g., custom post type archives or trailing-slash differences), register 301 rules using the bundled `redirect` plugin (`plugins/redirect/` — supports bulk CSV import/export in Admin).
- [ ] **Draft / Private review**: Verify draft and private WordPress items were imported as `draft` and not accidentally published.
