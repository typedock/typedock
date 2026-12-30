# Plugin Development Guide

TypeDock extends core features through **Drop-in JavaScript Plugins** (`plugins/<slug>/`, installed via bundled defaults, the official catalog, or ZIP upload):

- Executed inside an isolated [`goja`](https://github.com/dop251/goja) ES sandbox with strict two-layer execution timeouts (**200ms** JS CPU budget + **15s** hard total wall-clock ceiling across JS, KV, HTTP, mail, and event dispatch; **2s** CPU / **60s** wall-clock for External Source providers), exception isolation, and no Go recompilation required.
- Built-in media and data operations (S3/R2 object storage, image optimization, WordPress WXR import, TypeDock backup ZIP import, and `standard`-mode site backups) are always-available core features configured under **Admin → Settings → Media** and **Admin → Settings → Data**. Their former slugs (`cloud-storage`, `image-optimizer`, `import-wordpress`, `backup`) remain reserved and cannot be claimed by third-party plugins.

## Directory Structure

```text
plugins/<slug>/
├── plugin.json    # Manifest (required)
└── plugin.js      # JavaScript entrypoint (default: plugin.js)
```

Valid slugs match `^[a-z0-9][a-z0-9_-]{0,63}$`. Symlinks escaping the plugin directory are rejected.

## `plugin.json` Manifest

```json
{
  "slug": "hello-banner",
  "name": "Hello Banner",
  "version": "1.0.0",
  "description": "Renders an announcement banner component.",
  "author": "Your Studio",
  "entry": "plugin.js",
  "provides": [],
  "reader_scopes": [],
  "admin_csp": ""
}
```

- **`provides`**: Optional list of exclusive capability contracts (e.g. `["captcha"]`, `["mail"]`). TypeDock prevents conflicting plugins from claiming the same capability simultaneously, and blocks plugins from registering a capability they did not declare in `provides`.
- **`reader_scopes`**: Optional list of reader access scope patterns the plugin is allowed to grant or emit (e.g. `["lead:*"]`, `["plan:pro"]`). Deny-by-default when omitted; bare `"*"` and the core-reserved `"post:*"` prefix are rejected. See [Reader Gate & Paywall Guide](reader-gate.md).
- **`admin_csp`**: Optional Content-Security-Policy string applied to the plugin's sandboxed admin iframe.

## Host API (`ctx`)

Your `plugin.js` runs with a global `ctx` object providing scoped host capabilities:

- **Identity & Utilities**: `ctx.slug`, `ctx.newId()`, `ctx.now()`, `ctx.escapeHtml(s)`, `ctx.base64Encode(s)`, `ctx.base64Decode(s)`, `ctx.renderMarkdown(text)`
- **Options**: `ctx.getOption(key, def)`, `ctx.setOption(key, val)`, `ctx.getSiteOption(key, def)` (restricted to public `site.*`, `seo.*`, and own `plugin.<slug>.*` keys), `ctx.setSiteOption(key, val)`
- **Isolated KV Store & Caching**: `ctx.kv` (`get`, `set`, `delete`/`del`, `list` — plugin-scoped persistent key-value store backed by `plugin_kv`; 5s per-operation timeout bounded by the remaining 15s wall-clock ceiling), `ctx.cache`, `ctx.log`
- **Outbound HTTP**: `ctx.http()` (`get`, `post`, `request({ method, url, body, headers, timeoutMs })` — SSRF-guarded client with `TypeDock-Plugin/<slug>` User-Agent; CPU timeout pauses during DNS validation and HTTP I/O, while each request is capped at 10s default / 15s max and bounded by the remaining 15s total wall-clock ceiling)
- **Routing & Admin UI**: `ctx.registerRoute(method, subPath, fn)`, `ctx.registerAdminRoute(method, subPath, fn)`, `ctx.registerAdminMenu(label, subPath)` (sensitive response headers such as `Set-Cookie`, `Access-Control-*`, and `Content-Security-Policy` are stripped automatically)
- **Components & Blocks**: `ctx.registerComponent(...)` / `ctx.registerBlock(...)` (cannot override built-in core component types). Pass `markdown: function(params, renderCtx) { return "..." }` in the optional metadata object to include the block in public `/{postsSlug}/{slug}.md` output; the callback uses the same timeout sandbox and receives the same `renderCtx` fields as the HTML renderer.
- **Slots**: `ctx.listThemeSlots()`, `ctx.listSlotPlacements(compType)`, `ctx.addToSlot(...)`, `ctx.removeFromSlot(id)`
- **Redirects**: `ctx.addRedirectResolver(fn)`
- **Reader Gate & Crypto**: `ctx.registerReaderResolver(fn)`, `ctx.reader.grant(scopes, ttlSeconds, meta)`, `ctx.crypto.verifyJWT(token, opts)` — bounded by manifest `reader_scopes` (see [Reader Gate & Paywall Guide](reader-gate.md))
- **External Source Providers**: `ctx.registerSourceProvider(key, spec)`
- **Capabilities & Mail (1-to-1 exclusive)**: `ctx.hasCapability(name)`, `ctx.registerCapability(name, fn)`, `ctx.callCapability(name, payload)`, `ctx.mailConfigured()`, `ctx.defaultNotifyEmail()`, `ctx.sendMail(opts)`
- **Event Bus (1-to-N multi-subscriber)**: `ctx.on(event, fn)`, `ctx.emit(event, payload)`, `ctx.listListeners(event)` (core & bundled events include `form.submitted`, `reader.unlocked`, and `reader.viewed`)
- **Background Webhook Queue**: `ctx.queueAvailable()`, `ctx.enqueueWebhook({ url, headers, body })` (enqueues a persistent `webhook:dispatch` job with up to 3 retries)

### Translated plugin text

Place flat string dictionaries in `locales/<locale>.json` within the plugin directory. Use lowercase locale filenames. The translator checks the exact locale, the primary language, then English, and returns the key when the dictionaries have no match.

Public routes and component callbacks receive `req.locale` or `renderCtx.locale` for the public locale. Admin iframe routes receive the signed-in account's effective admin locale as `req.locale`. Use `req.t("greeting", { name: "Ada" })` or `renderCtx.t("greeting", { name: "Ada" })` for a dictionary value like `"Hello {{name}}"`. Code without a request can use `ctx.t(locale, key, vars)`. Escape the translated result with `ctx.escapeHtml` when inserting it into HTML text.

### Persistent Storage (`ctx.kv`)

Raw SQL access (`ctx.db`) and `plugin.json` SQL `migrations` were removed in v0.4.0. Plugins persist structured data through `ctx.kv`, which strictly isolates keys by plugin slug with built-in quotas:

- **Methods**:
  - `ctx.kv.get(key)` — returns the stored string value, or `null` if not found.
  - `ctx.kv.set(key, value)` — stores a string, or automatically JSON-encodes objects/arrays.
  - `ctx.kv.delete(key)` (alias `ctx.kv.del(key)`) — deletes a key.
  - `ctx.kv.list({ prefix, limit, reverse, cursor })` — returns an array of `{ key, value, updated_at }` entries ordered lexicographically (or descending when `reverse: true`). Pass the last returned `key` as `cursor` to paginate beyond one page.
- **Quotas**: Key max `255` bytes, value max `64 KiB`, up to `10,000` keys per plugin, and `list` returns up to `100` entries by default (`500` max per call).

```js
// Store and paginate plugin records with ctx.kv
ctx.kv.set("item:" + id, { title: "Hello", created_at: ctx.now() });

var raw = ctx.kv.get("item:" + id);
var item = raw ? JSON.parse(raw) : null;

var all = [];
var cursor = "";
while (true) {
  var page = ctx.kv.list({ prefix: "item:", limit: 200, reverse: true, cursor: cursor });
  for (var i = 0; i < page.length; i++) {
    all.push(JSON.parse(page[i].value));
  }
  if (page.length < 200) break;
  cursor = page[page.length - 1].key;
}
```

### Subscribing to Form Submissions (`form.submitted`)

Unlike exclusive capabilities (`provides: ["mail"]`, `provides: ["captcha"]`), multiple plugins can subscribe to `"form.submitted"` simultaneously without copying or modifying the bundled `form` plugin:

```js
function boot(ctx) {
  ctx.on("form.submitted", function (ev) {
    // ev = { event, test, site, form: { slug, title, fields }, submission: { id, submitted_at, ip, mail_status, webhook_status }, data, fields }
    var endpoint = ctx.getOption("gas_url", "");
    if (!endpoint) return { ok: true };

    var res = ctx.http().post(endpoint, JSON.stringify(ev), {
      "Content-Type": "application/json"
    });
    return { ok: res.ok, error: res.ok ? "" : "HTTP " + res.status };
  });
}
```

For simple webhook endpoints (Google Apps Script, Slack, Zapier, n8n), you can also configure a **Webhook URL** directly inside **Admin → Form Block → Edit**, with a **Send Test Webhook** button and selectable **Sync** (default, works in CGI without cron) or **Queue** (background with retries) delivery.

For complete plugin contracts and recipes, see:
- [Reader Gate & Paywall Guide](reader-gate.md) (passcodes, lead-magnet forms, external JWT/JWKS, and CAPI events)
- [Mail Provider Plugin Specification](mail-provider.md)
- [Search Provider Plugin Guide](search-provider.md) (`provides: ["search"]`, incremental sync, and CLI export)
- Bundled reference plugins under `plugins/` (such as `plugins/form/` and `plugins/redirect/`)

### Content lifecycle events

Subscribe with `ctx.on("post.saved", handler)`, `ctx.on("post.published", handler)`, or `ctx.on("post.deleted", handler)`. These host events cover posts and pages written through the admin, REST API, and scheduled publish worker. Plugins can subscribe to these names through `ctx.on`. The host reserves them for dispatch after a successful content write.

| Event | When it fires |
| --- | --- |
| `post.saved` | After the content row is created or updated, including autosave, revision restore, trash, and restore to draft. Independent writes such as revisions or taxonomy may still report a partial failure. |
| `post.published` | After `post.saved` when content is first published or transitions back to published status. Editing published content emits only `post.saved`. Scheduling emits `post.saved`; the worker emits both events when it publishes the content. |
| `post.deleted` | After permanent deletion. The event sets `status` to `deleted` and carries the metadata of the removed record. |

Each event includes `id`, `post_type`, `slug`, `locale`, `translation_group_id`, `status`, `previous_status`, `updated_at` (UTC), `version`, and `source` (`admin`, `api`, or `scheduler`). On creation, `previous_status` is empty. Deletion receives the next version number. Saving and publishing the same version share a version number. Payloads carry metadata only.

Delivery is best effort. Listeners can receive duplicates or out-of-order events and should use the event name, ID, and version for deduplication. Use a single state-tracking listener for saved and deleted events when both published and unpublished versions matter. Listener failures do not roll back saved content.

The bundled **Translation Progress** plugin uses these events to show language and publication status by translation group in the admin. It starts tracking on activation, reads from its plugin KV store, and follows the same storage quotas as other plugins. The dashboard is an event-driven view and has no backfill of previously saved content.

### Translator capability

Declare `"provides": ["translator"]` in the provider manifest, then register the callback with `ctx.registerCapability("translator", translate)`. The host enables at most one provider for this capability. Consumers call it explicitly:

```js
if (ctx.hasCapability("translator")) {
  var translated = ctx.callCapability("translator", {
    from: "en",
    to: "ja",
    title: "Welcome",
    body_markdown: "## Getting started",
    excerpt: ""
  });
  // translated has title, body_markdown, and excerpt.
}
```

`from` and `to` are normalized language tags. All three text fields are required strings in both directions and can be empty. The combined text limit is 256 KiB per request or response. Invalid fields, a missing provider, and provider failures surface as exceptions to the caller. The provider and any nested calls use the caller's remaining request budget. A capability call returns text for the caller to use. Saving or publishing translated content requires a separate operation.

### Translation fallback slot

The Default and Kinari themes expose the `translation_fallback` slot inside the notice shown on public HTML fallback pages. Place a plugin component in that slot to offer a translation widget or show a cached translation. Component callbacks can read `renderCtx.isFallback`, `renderCtx.fallbackFrom` (the source locale, empty on ordinary pages), and `renderCtx.locale` (the requested locale). On a reader-gated article, the slot renders after the reader unlocks the article and the response keeps its private cache policy.

## Installing and Managing Plugins

You can install and manage JavaScript plugins in four ways:

1. **Admin UI — Official Plugins catalog** (**Admin → Plugins → Official Plugins**):
   - Opens the signed v2 plugin registry catalog (`TYPEDOCK_REGISTRY_URL`, verified with `Ed25519 + ML-DSA-65` under context `typedock-registry-catalog-v2` and independent keys from `TYPEDOCK_REGISTRY_PUBLIC_KEYS` / embedded registry keyring).
   - Search runs locally over the verified catalog without sending search queries or your site URL to external servers.
   - Displays external requests, personal data handling, and required accounts/paid services before installation.
   - One-click **Install** downloads and verifies the ZIP archive into a **disabled** state (`filesystem` or `pkgstore`), then offers **Enable** as a separate step. Updates to registry-managed plugins require disabling first and explicitly confirming version/disclosure changes.
   - Bundled, manually uploaded, locally modified, and unknown plugins are never automatically overwritten or taken over. If the registry is unreachable or no trusted registry keys are configured, existing plugins and local ZIP uploads remain fully usable.

2. **CLI — Official Registry & Declarative Manifests**:

   ```bash
   ./typedock -root /path/to/site -cli packages list
   ./typedock -root /path/to/site -cli packages install plugin/form
   ./typedock -root /path/to/site -cli packages install plugin/form@2.0.1
   ./typedock -root /path/to/site -cli packages enable plugin/form
   ./typedock -root /path/to/site -cli packages disable plugin/form
   ./typedock -root /path/to/site -cli packages update plugin/form
   ./typedock -root /path/to/site -cli packages remove plugin/form
   ```

   For reproducible deployments, place a `typedock.json` file with exact `MAJOR.MINOR.PATCH` versions in the working directory:

   ```json
   {
     "plugins": {
       "form": "2.0.1",
       "redirect": "2.0.0"
     }
   }
   ```

   Run `-cli packages install` (no arguments) to verify and install all listed plugins and write `typedock.lock` atomically, or `-cli packages update` to reconcile manifest version changes. Lock files never bypass catalog signature or revocation checks, and removing an entry from `typedock.json` never auto-deletes installed plugins. `remove` deletes only disabled managed (`registry` or CLI `-file`) plugins while preserving `plugin_kv` and plugin options.

3. **CLI — Local ZIP archive (offline)** (works in `standard`, `managed`, and `stateless` modes):

   ```bash
   ./typedock -root /path/to/site -cli packages install -file ./form-2.0.1.zip
   ```

   - Global flags such as `-root` and `-data` must precede `-cli`. Relative `-file` paths are resolved from the current working directory.
   - Reads a single local regular `.zip` file (no URLs or stdin), validates `plugin.json` and archive safety limits without executing plugin JavaScript, and installs the plugin in a **disabled** state (`filesystem` into `PluginsDir` / `TYPEDOCK_PLUGINS_DIR` in `standard` mode, or `pkgstore` in `managed` and `stateless` modes).
   - Rejects existing bundled, local directory/symlink, active `pkgstore`, reserved native, and `plugins.enabled` conflicts without modifying existing files, settings, or KV data.

4. **Admin UI ZIP upload / Filesystem drop-in**: Upload a plugin `.zip` under **Admin → Plugins** (supports manual in-place replacement), or drop a plugin directory into `plugins/<slug>/` (or `/app/plugins/<slug>` in Docker), then enable it under **Admin → Plugins**.
