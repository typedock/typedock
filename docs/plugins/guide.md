# Plugin Development Guide

TypeDock uses a **two-tier plugin architecture**:

1. **Native Go Core Modules** (bundled in the binary, toggled from Admin): high-I/O modules such as `backup`, `import-wordpress`, `image-optimizer`, and `cloud-storage`.
2. **Drop-in JavaScript Plugins** (`plugins/<slug>/`): executed inside an isolated [`goja`](https://github.com/dop251/goja) ES sandbox with strict two-layer execution timeouts (**200ms** JS CPU budget + **15s** hard total wall-clock ceiling across JS, SQL, HTTP, mail, and event dispatch; **2s** CPU / **60s** wall-clock for External Source providers), exception isolation, and no Go recompilation required.

## Directory Structure

```text
plugins/<slug>/
├── plugin.json    # Manifest (required)
└── plugin.js      # JavaScript entrypoint (default: plugin.js)
```

Valid slugs match `^[a-z0-9][a-z0-9_-]{0,63}$`.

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
  "admin_csp": ""
}
```

- **`provides`**: Optional list of exclusive capability contracts (e.g. `["captcha"]`, `["mail"]`). TypeDock prevents conflicting plugins from claiming the same capability simultaneously.
- **`admin_csp`**: Optional Content-Security-Policy string applied to the plugin's sandboxed admin iframe.

## Host API (`ctx`)

Your `plugin.js` runs with a global `ctx` object providing scoped host capabilities:

- **Identity & Utilities**: `ctx.slug`, `ctx.newId()`, `ctx.now()`, `ctx.escapeHtml(s)`, `ctx.base64Encode(s)`, `ctx.base64Decode(s)`
- **Options**: `ctx.getOption(key, def)`, `ctx.setOption(key, val)`, `ctx.getSiteOption(key, def)`, `ctx.setSiteOption(key, val)`
- **Data & Caching**: `ctx.db` (guarded SQL queries, 5s per-query timeout bounded by the remaining 15s wall-clock ceiling), `ctx.cache`, `ctx.log`
- **Outbound HTTP**: `ctx.http()` (`get`, `post`, `request({ method, url, body, headers, timeoutMs })` — SSRF-guarded client with `TypeDock-Plugin/<slug>` User-Agent; CPU timeout pauses during DNS validation and HTTP I/O, while each request is capped at 10s default / 15s max and bounded by the remaining 15s total wall-clock ceiling)
- **Routing & Admin UI**: `ctx.registerRoute(method, subPath, fn)`, `ctx.registerAdminRoute(method, subPath, fn)`, `ctx.registerAdminMenu(label, subPath)`
- **Components & Blocks**: `ctx.registerComponent(...)` / `ctx.registerBlock(...)`
- **Slots**: `ctx.listThemeSlots()`, `ctx.listSlotPlacements(compType)`, `ctx.addToSlot(...)`, `ctx.removeFromSlot(id)`
- **Redirects**: `ctx.addRedirectResolver(fn)`
- **Capabilities & Mail (1-to-1 exclusive)**: `ctx.hasCapability(name)`, `ctx.registerCapability(name, fn)`, `ctx.callCapability(name, payload)`, `ctx.mailConfigured()`, `ctx.defaultNotifyEmail()`, `ctx.sendMail(opts)`
- **Event Bus (1-to-N multi-subscriber)**: `ctx.on(event, fn)`, `ctx.emit(event, payload)`, `ctx.listListeners(event)`
- **Background Webhook Queue**: `ctx.queueAvailable()`, `ctx.enqueueWebhook({ url, headers, body })` (enqueues a persistent `webhook:dispatch` job with up to 3 retries)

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

For an end-to-end capability example, see [Mail Provider Plugin Specification](mail-provider.md) and the bundled reference plugins under `plugins/`.

## Installing a Plugin

Drop the plugin directory into `plugins/<slug>/` (or mount it at `/app/plugins/<slug>` in Docker), then enable it under **Admin → Plugins**.
