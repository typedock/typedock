# Plugin Development Guide

TypeDock uses a **two-tier plugin architecture**:

1. **Native Go Core Modules** (bundled in the binary, toggled from Admin): high-I/O modules such as `backup`, `import-wordpress`, `image-optimizer`, and `cloud-storage`.
2. **Drop-in JavaScript Plugins** (`plugins/<slug>/`): executed inside an isolated [`goja`](https://github.com/dop251/goja) ES sandbox with strict two-layer execution timeouts (**200ms** JS CPU budget + **15s** hard total wall-clock ceiling across JS, KV, HTTP, mail, and event dispatch; **2s** CPU / **60s** wall-clock for External Source providers), exception isolation, and no Go recompilation required.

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
- **Components & Blocks**: `ctx.registerComponent(...)` / `ctx.registerBlock(...)` (cannot override built-in core component types)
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
- Bundled reference plugins under `plugins/` (such as `plugins/form/` and `plugins/redirect/`)

## Installing a Plugin

Drop the plugin directory into `plugins/<slug>/` (or mount it at `/app/plugins/<slug>` in Docker), then enable it under **Admin → Plugins**.
