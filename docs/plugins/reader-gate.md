# TypeDock — Reader Gate & Paywall Guide

TypeDock's **Reader Gate** provides password-protected posts, lead-magnet whitepapers, and external membership paywalls **without adding a reader/user account database** to TypeDock core.

Instead of managing reader accounts, TypeDock evaluates **scopes** (entitlement tokens such as `post:<id>`, `lead:whitepapers`, or `plan:pro`) inside the server-side content renderer.

---

## 1. Three-Tier Access Model

| Tier | Target Use Case | Setup Required |
| --- | --- | --- |
| **Tier 1a — Per-Post Passcode** | Client previews, single password-protected posts | Insert a **Reader Gate** block in the editor and enter a passcode (no admin setup) |
| **Tier 1b — Reusable Reader Scopes** | Shared passcodes across multiple posts, or email-gate lead magnets (submit one form → unlock all whitepapers) | Create a scope under **Admin → Reader Scopes**, then pick it inside any **Reader Gate** block |
| **Tier 2 & 3 — Drop-in JS Plugins (`goja`)** | Order-ID verification, external IdPs (Auth0, Clerk, Firebase, Supabase, Stripe, Cloudflare Workers) via JWT/JWKS | Write a small `goja` plugin using `ctx.registerReaderResolver`, `ctx.crypto.verifyJWT`, and `ctx.reader.grant` |

---

## 2. Using Reader Gate in the Editor & Admin (No Code)

### Placing the `reader_gate` Block

In the Tiptap post/page editor, insert the **Reader Gate (`🔒`)** component block:

- **Mid-article**: Everything above the block is public teaser content; everything below is locked behind the gate.
- **Line 1**: Locks the entire post body (no teaser).

When a reader is authorized, the gate UI disappears and all nodes after the gate are wrapped in `<div class="typedock-paywall-content">...</div>`.

### Block Parameters

| Parameter | Description |
| --- | --- |
| `scopes` | One or more reusable scopes from **Admin → Reader Scopes** (OR condition). |
| `scope_patterns` | Optional comma-separated scope IDs or prefix wildcards (e.g. `plan:*, lead:whitepapers`). |
| `passcode` | Optional per-post passcode. Hashed with `bcrypt` on save (`passcode_hash` / `passcode_ver`); plaintext is never persisted. Leave blank on resave to keep the existing passcode. |
| `clear_passcode` | Removes an existing per-post passcode when checked. |
| `heading` | Optional custom gate heading. When blank, TypeDock automatically composes a default heading from the selected conditions (e.g., passcode + linked scope display names). |
| `description` | Optional custom helper text displayed inside the gate card. |

### Managing Reusable Scopes (**Admin → Reader Scopes**)

Navigate to **Admin → Reader Scopes** (`/admin/reader-scopes`, available to `admin` and `editor` roles) to define reusable access rules:

- **Display Name** (e.g. `Whitepaper Subscribers`): Shown in the editor selector and auto-generated gate heading.
- **Scope Identifier** (e.g. `lead:whitepapers`, `plan:pro`): Lowercase `a-z`, `0-9`, `:`, `.`, `_`, `-`. The `post:` prefix is reserved for core per-post passcodes.
- **Unlock Method**:
  - `passcode`: Shared passcode hashed with `bcrypt`. Changing the passcode rotates its version (`passcode_ver`) and **immediately invalidates** existing pass cookies for that scope.
  - `form`: Links a form slug from the bundled **Form Block** plugin (`plugins/form`). When `cta_url` is blank, TypeDock embeds the form directly inside the gate card and automatically reloads the page once the AJAX submission succeeds (unless the form configures an explicit `redirect_url`). Submitting the form triggers the `form.submitted` event, and TypeDock core automatically sets the signed pass cookie (`td_reader_pass`) unlocking all posts gated by that scope.
    > **Data retention note**: While the Reader Gate core itself stores no reader accounts or PII (only scope rules, bcrypt hashes, and signed scope cookies), the bundled **Form Block** plugin persists submitted form fields (such as name and email) along with the submitter's IP address in `plugin_kv` for its submissions inbox. Review and purge submissions according to your site's privacy policy, or use an external form URL (`cta_url`) / external auth plugin if you do not want form PII persisted in TypeDock.
  - `external`: Renders a CTA button (`cta_label` + `cta_url`) pointing to an external login/checkout flow. You may use `{return_to}` (or `{{return_to}}`) in `cta_url` (e.g. `https://members.example.com/login?next={return_to}`), which TypeDock URL-encodes automatically.
- **Pass Cookie Lifetime (days)**: TTL for the signed `td_reader_pass` cookie (default: 30 days).

---

## 3. Building Reader Auth Plugins (`goja`)

External authentication keys, JWKS URLs, and custom verification rules live in drop-in JS plugins (storing config in `ctx.getOption` / `ctx.kv`), while Go core handles cryptographic JWT/JWKS verification, signed `HttpOnly` pass cookies, and strict scope boundary enforcement.

### 3.1 Declaring `reader_scopes` in `plugin.json` (Security Ceiling)

A plugin **cannot** grant or emit any reader scope unless declared in `plugin.json`:

```json
{
  "slug": "member-jwt",
  "name": "External Member JWT",
  "version": "1.0.0",
  "description": "Verifies external member JWTs and maps claims to plan:* scopes.",
  "entry": "plugin.js",
  "reader_scopes": ["plan:*"]
}
```

Go core enforces the following rules at manifest load time and runtime:

1. **Deny-by-default**: Omitting `"reader_scopes"` means the plugin can grant zero scopes.
2. **No bare wildcard**: `"*"` is forbidden; wildcards must include a namespace prefix (`"lead:*"`, `"plan:*"`).
3. **Reserved core prefix**: `"post:*"` is reserved for Go core per-post passcodes and is rejected for all plugins.
4. **Runtime filtering**: Any scope emitted outside the plugin's declared `reader_scopes` is silently dropped by Go core with a warning log.
5. **Admin visibility**: Declared `reader_scopes` are shown as read-only `scope: ...` badges on **Admin → Modules & Plugins**.

### 3.2 Host APIs for Reader Plugins

#### `ctx.registerReaderResolver(fn)`

Registers a per-request entitlement resolver executed when evaluating gated pages or `GET /api/reader/me`.

**Input `req`:**

```js
{
  path: "/posts/pro-article",
  query: { order_id: "..." },        // single-value map of query params
  headers: { authorization: "..." }, // lowercased headers (Cookie excluded)
  cookies: { my_ext_jwt: "..." },    // request cookies (td_session / td_reader_pass / td_csrf excluded)
  ip: "203.0.113.10"
}
```

**Return value (return `null` / `undefined` when not matched):**

```js
{
  authenticated: true,
  member_id: "mem_123",              // optional opaque ID (never stored in DB)
  nickname: "Alice",                 // optional display label for /api/reader/me (never SSR'd)
  scopes: ["plan:pro"],              // ephemeral scopes for this request
  attributes: { plan_tier: "pro" },  // optional analytics metadata (PII keys stripped by core)
  grant_scopes: ["lead:buyer"],      // optional scopes to persist into td_reader_pass cookie
  grant_ttl: 2592000,                // optional TTL in seconds (alias: grant_ttl_seconds)
  redirect_url: "/posts/pro-article",// optional clean local redirect path after cookie promotion
  unlock_method: "order_id"          // optional label recorded in reader.unlocked event
}
```

#### `ctx.crypto.verifyJWT(token, opts)`

Verifies a JWS/JWT inside Go core (zero external dependencies; rejects `alg: none` and asymmetric/HMAC key confusion; pauses the `goja` CPU timer during JWKS HTTP fetch):

```js
var res = ctx.crypto.verifyJWT(token, {
  // Choose one key source:
  jwks_url: "https://idp.example.com/.well-known/jwks.json", // SSRF-guarded & memory-cached
  // secret: "shared-hs256-secret",                          // for HS256
  // public_key_pem: "-----BEGIN PUBLIC KEY-----\n...",      // for EdDSA / ES256 / RS256

  alg: "RS256",                       // optional: "HS256" | "EdDSA" | "ES256" | "RS256"
  issuer: "https://idp.example.com",  // optional iss check
  audience: "typedock",               // optional aud check
  clock_skew: 60                      // optional seconds (default: 60)
});
// Returns { ok: true, header: {...}, claims: {...} } or { ok: false, error: "..." }
```

#### `ctx.reader.grant(scopes, ttlSeconds, meta)`

Persists allowed scopes into the signed `td_reader_pass` cookie from a public plugin route (`ctx.registerRoute`):

```js
var out = ctx.reader.grant(["plan:pro"], 86400 * 30, {
  member_id: "mem_123",
  nickname: "Alice",
  unlock_method: "callback",
  attributes: { plan_tier: "pro" }
});
// Returns { ok: true, granted: ["plan:pro"], dropped: [] }
```

---

## 4. Plugin Recipes

### Recipe A: Tier 2 — Order ID Verification & Clean Redirect

Verify a query parameter (e.g. redirected from an e-commerce thank-you page), promote it into a signed `HttpOnly` cookie, and redirect to strip the parameter from the URL bar:

```json
{
  "slug": "order-unlock",
  "name": "Order ID Reader Unlock",
  "version": "1.0.0",
  "reader_scopes": ["lead:*"]
}
```

```js
function init(ctx) {
  function isValidOrderID(id) {
    // Example checksum rule: ORD-<4 digits>-<sum mod 10>
    var m = /^ORD-(\d{4})-(\d)$/.exec(String(id || ""));
    if (!m) return false;
    var sum = 0;
    for (var i = 0; i < 4; i++) sum += parseInt(m[1][i], 10);
    return (sum % 10) === parseInt(m[2], 10);
  }

  ctx.registerReaderResolver(function (req) {
    var orderId = req.query && req.query.order_id;
    if (!orderId || !isValidOrderID(orderId)) return null;

    return {
      authenticated: true,
      grant_scopes: ["lead:buyer"],
      grant_ttl: 86400 * 30,
      redirect_url: req.path, // strips ?order_id=... cleanly
      unlock_method: "order_id",
      attributes: { segment: "buyer" }
    };
  });
}
```

### Recipe B: Tier 3 — External IdP / JWKS Verification

Verify a JWT issued by an external auth provider (cookie or `Authorization: Bearer`) and map claims to `plan:*` scopes:

```json
{
  "slug": "external-jwt-auth",
  "name": "External JWT Auth",
  "version": "1.0.0",
  "reader_scopes": ["plan:*"]
}
```

```js
function init(ctx) {
  ctx.registerReaderResolver(function (req) {
    var token = (req.cookies && req.cookies.member_jwt) || "";
    var authz = (req.headers && req.headers.authorization) || "";
    if (!token && authz.indexOf("Bearer ") === 0) {
      token = authz.slice(7);
    }
    if (!token) return null;

    var jwksURL = ctx.getOption("jwks_url", "");
    if (!jwksURL) return null;

    var res = ctx.crypto.verifyJWT(token, {
      jwks_url: jwksURL,
      issuer: ctx.getOption("issuer", ""),
      audience: ctx.getOption("audience", "typedock")
    });
    if (!res || !res.ok || !res.claims) return null;

    var tier = String(res.claims.plan_tier || "free").toLowerCase();
    var scopes = [];
    if (tier === "pro" || tier === "enterprise") {
      scopes.push("plan:" + tier);
    }
    if (scopes.length === 0) return null;

    return {
      authenticated: true,
      member_id: String(res.claims.sub || ""),
      nickname: String(res.claims.nickname || ""),
      scopes: scopes,
      attributes: {
        plan_tier: tier,
        billing_cycle: String(res.claims.billing_cycle || "")
      }
    };
  });
}
```

---

## 5. Analytics & Server-Side CAPI

### Client-Side Analytics (`td_reader_hint` + `GET /api/reader/me`)

To keep CDN caching 100% intact for normal public pages, TypeDock **never SSRs reader identity (`nickname`, `member_id`) into page HTML**. Instead:

- When a reader holds a local pass, TypeDock sets a lightweight non-`HttpOnly` flag cookie `td_reader_hint=1` alongside the `HttpOnly` `td_reader_pass`.
- Theme/tag scripts only call `GET /api/reader/me` (`Cache-Control: private, no-store`, `Vary: Cookie`) when `td_reader_hint=1` is present, avoiding unnecessary requests for anonymous visitors:

```js
if (document.cookie.indexOf("td_reader_hint=1") !== -1) {
  fetch("/api/reader/me", { credentials: "same-origin" })
    .then(function (r) { return r.json(); })
    .then(function (me) {
      if (!me.authenticated) return;
      // Forward non-PII attributes to GA4 / GTM / dataLayer
      window.dataLayer = window.dataLayer || [];
      window.dataLayer.push({
        event: "reader_context",
        reader_scopes: me.scopes,
        plan_tier: me.attributes && me.attributes.plan_tier
      });
    });
}
```

### Server-Side CAPI Events (`reader.unlocked` & `reader.viewed`)

Go core publishes two cross-plugin events on the standard `ctx.on(...)` event bus, suitable for forwarding to Meta CAPI, Google Analytics Measurement Protocol, or internal webhooks via `ctx.enqueueWebhook`:

- **`reader.unlocked`**: Fired when a reader unlocks via passcode, form submission, `ctx.reader.grant`, or resolver `grant_scopes`.
- **`reader.viewed`**: Fired when an authorized reader views a gated post.

**Payload schema:**

```json
{
  "event_id": "evt_01J...",
  "post_id": "01J...",
  "post_slug": "pro-article",
  "post_title": "Pro Article",
  "path": "/posts/pro-article",
  "unlock_method": "passcode",
  "reader": {
    "member_id": "mem_123",
    "scopes": ["plan:pro"],
    "attributes": { "plan_tier": "pro" }
  },
  "request": {
    "url": "https://example.com/posts/pro-article",
    "referrer": "https://example.com/",
    "user_agent": "Mozilla/5.0...",
    "client_ip": "203.0.113.10"
  }
}
```

> Go core automatically strips PII-like keys (`email`, `phone`, `tel`, `address`, `password`, `token`, `secret`, `ssn`, `credit_card`) from `attributes` before attaching them to cookies, `/api/reader/me`, or CAPI events.

```js
function init(ctx) {
  ctx.on("reader.unlocked", function (ev) {
    var endpoint = ctx.getOption("capi_endpoint", "");
    if (!endpoint) return { ok: true };
    return ctx.enqueueWebhook({
      url: endpoint,
      headers: { "Content-Type": "application/json" },
      body: { event: "reader.unlocked", data: ev }
    });
  });
}
```

---

## 6. Security, Caching, Leak Prevention & SEO

- **Fail-safe AST truncation**: All public render paths truncate at `reader_gate` by default (`AllowGated == false`). Unauthorized requests never leak gated content through HTML, Markdown (`/{postsSlug}/{slug}.md`), RSS (`/feed`), Table of Contents (`toc`), or public search (`/search`, which indexes `posts.public_text` for gated posts).
- **CDN cache isolation**: Gated posts and gated `.md` endpoints emit `Cache-Control: private, no-store` and `Vary: Cookie`. Normal (non-gated) posts remain unaffected for full-page CDN caching.
- **Bounded Fail-Close rate limiting & CAPTCHA**: `POST /_reader/unlock` is protected by an IP-keyed strict bounded rate limiter (`NewStrictRateLimiter`, fail-close when memory capacity is reached under DDoS) and automatically invokes any active `provides: ["captcha"]` plugin (such as `plugins/turnstile-captcha`).
- **Google Paywall Structured Data**: Gated posts emit `isAccessibleForFree: false` and `hasPart` pointing to `.typedock-paywall-content` in `BlogPosting` JSON-LD.

### Public Endpoints Reference

| Endpoint | Method | Purpose |
| --- | --- | --- |
| `/api/reader/me` | `GET` | Returns current reader context JSON (`authenticated`, `member_id`, `nickname`, `scopes`, `attributes`) with `Cache-Control: private, no-store`. |
| `/_reader/unlock` | `POST` | Validates per-post or scope passcode (`post_id`, `passcode`, `return_to`), sets `td_reader_pass` & `td_reader_hint=1`, and redirects back. |
| `/_reader/logout` | `POST` | Clears `td_reader_pass` and `td_reader_hint` cookies and redirects back. |
