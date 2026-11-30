function boot(ctx) {
  function esc(s) {
    return ctx.escapeHtml(String(s || ""));
  }

  function renderWidget(params) {
    var siteKey = String(ctx.getOption("site_key", "") || "").trim();
    if (!siteKey) {
      return "";
    }
    var theme = String((params && params.theme) || ctx.getOption("theme", "auto") || "auto");
    return '<script src="https://challenges.cloudflare.com/turnstile/v0/api.js" async defer></script>' +
      '<div class="cf-turnstile" data-sitekey="' + esc(siteKey) + '" data-theme="' + esc(theme) + '"></div>';
  }

  function verifyToken(token, ip) {
    var secret = String(ctx.getOption("secret_key", "") || "").trim();
    if (!secret) {
      return { ok: true, skipped: true };
    }
    if (!token) {
      return { ok: false, error: "Please complete the captcha verification." };
    }
    var payload = "secret=" + encodeURIComponent(secret) + "&response=" + encodeURIComponent(token);
    if (ip) {
      payload += "&remoteip=" + encodeURIComponent(ip);
    }
    try {
      var resp = ctx.http().post("https://challenges.cloudflare.com/turnstile/v0/siteverify", payload, {
        "Content-Type": "application/x-www-form-urlencoded"
      });
      var parsed = {};
      try { parsed = JSON.parse(resp.body || "{}"); } catch (e) {}
      return {
        ok: !!parsed.success,
        errors: parsed["error-codes"] || [],
        error: parsed.success ? "" : "Captcha verification failed."
      };
    } catch (e) {
      return { ok: false, error: "Captcha verification service unavailable." };
    }
  }

  // Register cross-plugin "captcha" capability so forms automatically embed & verify Turnstile
  ctx.registerCapabilityHandler("captcha", function (req) {
    var action = (req && req.action) || "";
    if (action === "widget") {
      return { ok: true, html: renderWidget(req) };
    }
    if (action === "verify") {
      return verifyToken(String((req && req.token) || ""), String((req && req.ip) || ""));
    }
    return { ok: false, error: "Unknown captcha action" };
  });

  ctx.registerComponent("turnstile_widget", "Turnstile Captcha Widget", function (params) {
    var html = renderWidget(params);
    if (!html) {
      return '<!-- turnstile-captcha: site_key not configured -->';
    }
    return html;
  }, {
    icon: "🛡️",
    description: "Embeds a Cloudflare Turnstile verification widget.",
    params: [
      {
        name: "theme",
        label: "Widget Theme",
        type: "select",
        default: "auto",
        options: [
          { value: "auto", label: "Auto" },
          { value: "light", label: "Light" },
          { value: "dark", label: "Dark" }
        ]
      }
    ]
  });

  ctx.registerRoute("POST", "/verify", function (req) {
    var secret = String(ctx.getOption("secret_key", "") || "").trim();
    if (!secret) {
      return { status: 500, json: { ok: false, error: "Turnstile secret_key is not configured" } };
    }
    var token = (req.form && req.form["cf-turnstile-response"]) || (req.json && req.json.token) || "";
    if (!token) {
      return { status: 400, json: { ok: false, error: "Missing captcha token" } };
    }
    var res = verifyToken(token, req.ip || "");
    return {
      status: res.ok ? 200 : 403,
      json: { ok: !!res.ok, errors: res.errors || [] }
    };
  });

  ctx.registerAdminMenu("Turnstile Captcha");

  ctx.registerAdminRoute("GET", "/", function (req) {
    var siteKey = String(ctx.getOption("site_key", "") || "");
    var secretKey = String(ctx.getOption("secret_key", "") || "");
    var theme = String(ctx.getOption("theme", "auto") || "auto");
    var saved = req.query.saved === "1" ? '<div class="ok">Turnstile settings saved.</div>' : "";
    var action = esc((req.basePath || "") + "/admin/plugins/turnstile-captcha/_frame/save");
    return '<!doctype html><html><head><meta charset="utf-8"><style>' +
      'body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}' +
      'label{display:block;font-size:13px;font-weight:600;margin:12px 0 4px}' +
      'input,select{width:100%;max-width:460px;padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:14px}' +
      'button{margin-top:16px;background:#0f172a;color:#fff;border:0;padding:9px 16px;border-radius:6px;cursor:pointer}' +
      '.ok{background:#dcfce7;color:#166534;padding:9px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}' +
      '.note{font-size:12px;color:#475569;margin:0 0 14px}' +
      '</style></head><body><h2>Cloudflare Turnstile Settings</h2>' +
      '<p class="note">Provides the <code>captcha</code> capability. Enabled forms automatically embed the Turnstile widget and verify submissions.</p>' +
      saved +
      '<form method="post" action="' + action + '">' +
      '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
      '<label>Site Key</label><input type="text" name="site_key" value="' + esc(siteKey) + '" placeholder="0x4AAAAAAA...">' +
      '<label>Secret Key</label><input type="password" name="secret_key" value="' + esc(secretKey) + '" placeholder="0x4AAAAAAA...">' +
      '<label>Widget Theme</label><select name="theme">' +
      '<option value="auto"' + (theme === "auto" ? " selected" : "") + '>Auto</option>' +
      '<option value="light"' + (theme === "light" ? " selected" : "") + '>Light</option>' +
      '<option value="dark"' + (theme === "dark" ? " selected" : "") + '>Dark</option></select>' +
      '<button type="submit">Save Settings</button></form></body></html>';
  });

  ctx.registerAdminRoute("POST", "/save", function (req) {
    ctx.setOption("site_key", (req.form.site_key || "").trim());
    ctx.setOption("secret_key", (req.form.secret_key || "").trim());
    ctx.setOption("theme", (req.form.theme || "auto").trim());
    return { redirect: (req.basePath || "") + "/admin/plugins/turnstile-captcha/_frame/?saved=1", status: 302 };
  });
}
