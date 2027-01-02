# Theme Development Guide

TypeDock themes are **declarative and code-free**. A theme is simply a directory under `themes/<slug>/` containing a `theme.json` manifest, Pongo2 templates, and static CSS/JS assets.

Themes reload automatically via file `mtime` caching — edit a template and refresh your browser with no rebuild or restart.

## Directory Structure

Use `themes/default/` as the living reference implementation:

```text
themes/<slug>/
├── theme.json                 # Manifest: metadata, settings, menus, slots
├── assets/
│   ├── css/style.css          # Stylesheets (served at /themes/<slug>/assets/...)
│   ├── js/                    # Optional client-side JS
│   └── screenshot.svg         # Optional admin preview image (svg or png)
├── layouts/
│   ├── base.html              # Master layout
│   ├── home.html              # Optional dedicated homepage layout
│   ├── archive.html           # Home / post list / category / tag archive
│   ├── single.html            # Single post view
│   ├── page.html              # Static / hierarchical / hub page
│   ├── author.html            # Author archive
│   ├── search.html            # Search results
│   └── 404.html               # Not found page
├── partials/
│   ├── header.html
│   ├── footer.html
│   ├── breadcrumb.html
│   └── pagination.html
└── components/                # Optional overrides for slot components
    ├── latest-posts.html
    ├── category-list.html
    └── ...
```

## `theme.json` Manifest

```json
{
  "name": "My Client Theme",
  "version": "1.0.0",
  "description": "Custom declarative theme for Acme Corp.",
  "author": "Your Studio",
  "settings": {
    "colors": {
      "label": "Colors",
      "fields": {
        "accent": {
          "type": "color",
          "label": "Accent Color",
          "default": "#10b981",
          "hint": "Used for links and primary actions."
        }
      }
    }
  },
  "menus": {
    "header": {
      "label": "Header Navigation",
      "description": "Main top navigation links."
    }
  },
  "slots": {
    "sidebar": {
      "label": "Sidebar",
      "context": ["post", "page", "archive"],
      "defaults": [
        { "component": "search_form" },
        { "component": "latest_posts", "params": { "count": 5 } }
      ]
    }
  }
}
```

### Supported Setting Field Types

`color`, `select`, `boolean`, `text`, `textarea`, `image`, `number`.

### Automatic CSS Variables

Every setting field defined in `theme.json` is rendered into `:root` CSS custom properties by `ThemeStyleRenderer` using the naming pattern:

```css
--td-<group>-<field>
```

For example, `settings.colors.fields.accent` becomes `var(--td-colors-accent)`. Admins can adjust values safely in the admin UI without touching CSS files.

## Excerpts & Template Filters

`post.excerpt` (and `page.excerpt`) contains **only** the author-written excerpt and is empty when left blank. This keeps single post ledes (`{% if post.excerpt %}`) from duplicating the opening paragraph.

For listing cards (`archive.html`, `home.html`, `search.html`, `author.html`, `related-posts.html`), fall back to `post.body_text` with the built-in `excerpt` filter (default `160` characters, strips HTML and truncates safely by Unicode rune):

```django
{% if post.excerpt %}
    <p class="post-card-excerpt">{{ post.excerpt }}</p>
{% elif post.body_text %}
    <p class="post-card-excerpt">{{ post.body_text|excerpt:140 }}</p>
{% endif %}
```

Other built-in Pongo2 filters: `short_date` (`YYYY-MM-DD`) and `slug_path` (segment-preserving URL encoding).

## Search Template Contract

`search.html` receives the existing `query`, `posts`, `total_items`, `search_type`, and `pagination` variables plus:

- `scope`: `all`, `post`, `page`, or `source:<slug>`
- `selected_category`, `selected_tag`, `selected_parent`, `sort`
- `categories`, `tags`: filter options (`name`, `slug`)
- `posts[].search_snippet`: plain-text KWIC snippet around the query match
- `searchable_sources`: mounted searchable External Sources (`slug`, `name`, `mount_path`, `mode`, `search_url`, `api_url`)
- `source_results`: SSR-ready cached collection-source groups (`source`, `items`, `has_more`, `total`, `more_url`)
- `active_source`, `source_items`: selected source scope data
- `search_provider`: active provider slug (`core` or plugin slug)

Themes can also call `GET /api/public/search` (same-origin by default, `X-Robots-Tag: noindex, nofollow`) for live search UI or Bento-style layouts.

## Installing & Updating a Theme

You can install or update themes in two ways:

1. **Direct placement (Traditional / FastCGI / Docker volumes)**: Place your theme folder under `themes/<slug>/` (or mount it at `/app/themes/<slug>` in Docker), then activate it under **Admin → Appearance → Themes**.
2. **ZIP upload from the Admin UI (`standard`, `managed`, and `stateless`)**: Under **Admin → Appearance → Themes**, upload a `.zip` archive containing `theme.json` at the root or inside a single top-level directory (`themes:manage` permission required).
   - Use **Replace with ZIP** on an existing theme to validate template syntax and update it atomically while preserving `theme.settings.<slug>`.
   - In **`managed` and `stateless` modes (`TYPEDOCK_MODE=managed` or `TYPEDOCK_MODE=stateless`)**, TypeDock stores the unmodified `source.zip` and public `assets/` in object storage (GCS/S3/R2) and extracts only the lightweight `runtime.zip` (templates, manifests, locales) to `TYPEDOCK_WORK_DIR` (`/tmp/typedock`) for fast cold starts, with one-click **Revert to Previous** and **Restore Bundled** controls.
   - Always reference theme CSS, JS, images, and fonts through the `{{ asset('css/style.css') }}` helper so URLs automatically resolve to immutable hashed asset URLs (and `TYPEDOCK_MEDIA_BASE_URL` when a CDN is configured).
   - **Upload size limit**: Browser ZIP uploads are capped at 32 MiB (matching Cloud Run's HTTP/1 request body limit). If a theme requires large videos or very heavy image libraries, host those files externally on your CDN and reference them directly.
