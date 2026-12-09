function boot(ctx) {
  var db = ctx.db();
  var formsTable = db.table("forms");
  var subsTable = db.table("submissions");

  db.exec(
    "CREATE TABLE IF NOT EXISTS " + formsTable + " (" +
    "id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, title TEXT NOT NULL, " +
    "fields_json TEXT NOT NULL, success_message TEXT NOT NULL, " +
    "redirect_url TEXT NOT NULL DEFAULT '', notify_email TEXT NOT NULL DEFAULT '', " +
    "webhook_url TEXT NOT NULL DEFAULT '', webhook_mode TEXT NOT NULL DEFAULT 'sync', created_at TEXT NOT NULL)"
  );
  db.exec(
    "CREATE TABLE IF NOT EXISTS " + subsTable + " (" +
    "id TEXT PRIMARY KEY, form_slug TEXT NOT NULL, payload_json TEXT NOT NULL, " +
    "ip TEXT NOT NULL, mail_status TEXT NOT NULL DEFAULT '', " +
    "webhook_status TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)"
  );
  // Idempotent upgrades for existing installations
  try { db.exec("ALTER TABLE " + formsTable + " ADD COLUMN redirect_url TEXT NOT NULL DEFAULT ''"); } catch (e) {}
  try { db.exec("ALTER TABLE " + formsTable + " ADD COLUMN notify_email TEXT NOT NULL DEFAULT ''"); } catch (e) {}
  try { db.exec("ALTER TABLE " + formsTable + " ADD COLUMN webhook_url TEXT NOT NULL DEFAULT ''"); } catch (e) {}
  try { db.exec("ALTER TABLE " + formsTable + " ADD COLUMN webhook_mode TEXT NOT NULL DEFAULT 'sync'"); } catch (e) {}
  try { db.exec("ALTER TABLE " + subsTable + " ADD COLUMN mail_status TEXT NOT NULL DEFAULT ''"); } catch (e) {}
  try { db.exec("ALTER TABLE " + subsTable + " ADD COLUMN webhook_status TEXT NOT NULL DEFAULT ''"); } catch (e) {}

  // Seed default contact form block on first boot
  var existing = db.query("SELECT id FROM " + formsTable + " WHERE slug = ? LIMIT 1", "contact");
  if (existing.length === 0) {
    var defaultFields = JSON.stringify([
      { name: "name", label: "Name", type: "text", required: true },
      { name: "email", label: "Email", type: "email", required: true },
      { name: "message", label: "Message", type: "textarea", required: true }
    ]);
    db.exec(
      "INSERT INTO " + formsTable + " (id, slug, title, fields_json, success_message, redirect_url, notify_email, webhook_url, webhook_mode, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
      ctx.newId(), "contact", "Contact Us", defaultFields, "Thank you! Your message has been received.", "", "", "", "sync", ctx.now()
    );
  }

  function esc(s) {
    return ctx.escapeHtml(String(s || ""));
  }

  function parseFields(raw) {
    var arr = [];
    try { arr = JSON.parse(raw || "[]"); } catch (e) { arr = []; }
    if (!Array.isArray(arr)) return [];
    var allowedTypes = { text: true, email: true, tel: true, url: true, textarea: true };
    var out = [];
    for (var i = 0; i < arr.length; i++) {
      var f = arr[i] || {};
      var name = String(f.name || "").trim().toLowerCase().replace(/[^a-z0-9_-]/g, "");
      if (!name) continue;
      var label = String(f.label || name).trim() || name;
      var typ = String(f.type || "text").trim().toLowerCase();
      if (!allowedTypes[typ]) typ = "text";
      out.push({ name: name, label: label, type: typ, required: !!f.required });
    }
    return out;
  }

  function resolveRedirectURL(raw, basePath) {
    var u = String(raw || "").trim();
    if (!u) return "";
    if (u.indexOf("https://") === 0 || u.indexOf("http://") === 0) return u;
    if (u.charAt(0) === "/" && u.indexOf("//") !== 0) {
      return (basePath || "") + u;
    }
    return "";
  }

  function normalizeWebhookURL(raw) {
    var u = String(raw || "").trim();
    if (!u) return "";
    if (u.indexOf("https://") === 0 || u.indexOf("http://") === 0) return u;
    return "";
  }

  function normalizeWebhookMode(raw) {
    return String(raw || "").trim().toLowerCase() === "queue" ? "queue" : "sync";
  }

  function csvCell(val) {
    var s = String(val === null || val === undefined ? "" : val);
    if (s.indexOf('"') >= 0 || s.indexOf(",") >= 0 || s.indexOf("\n") >= 0 || s.indexOf("\r") >= 0) {
      return '"' + s.replace(/"/g, '""') + '"';
    }
    return s;
  }

  function parsePayload(raw) {
    try {
      var obj = JSON.parse(raw || "{}");
      return (obj && typeof obj === "object" && !Array.isArray(obj)) ? obj : {};
    } catch (e) {
      return {};
    }
  }

  function buildEventPayload(form, fields, subId, payload, ip, now, mailStatus, webhookStatus, isTest) {
    var formattedFields = [];
    var seen = {};
    for (var i = 0; i < fields.length; i++) {
      var f = fields[i];
      seen[f.name] = true;
      formattedFields.push({
        name: f.name,
        label: f.label || f.name,
        type: f.type || "text",
        value: payload[f.name] !== undefined ? String(payload[f.name]) : ""
      });
    }
    var extraKeys = Object.keys(payload || {});
    for (var j = 0; j < extraKeys.length; j++) {
      var ek = extraKeys[j];
      if (seen[ek]) continue;
      formattedFields.push({
        name: ek,
        label: ek,
        type: "text",
        value: payload[ek] !== undefined ? String(payload[ek]) : ""
      });
    }
    return {
      event: "form.submitted",
      test: !!isTest,
      site: {
        name: String(ctx.getSiteOption("site.name", "TypeDock") || "TypeDock"),
        url: String(ctx.getSiteOption("site.url", "") || "")
      },
      form: {
        slug: form.slug,
        title: form.title || form.slug,
        fields: fields
      },
      submission: {
        id: subId,
        submitted_at: now,
        ip: ip || "",
        mail_status: mailStatus || "",
        webhook_status: webhookStatus || ""
      },
      data: payload || {},
      fields: formattedFields
    };
  }

  function publicDeliveryStatus(raw) {
    var st = String(raw || "");
    if (st === "sent" || st === "queued" || st === "skipped") return st;
    if (st.indexOf("error") === 0) return "error";
    return "skipped";
  }

  function dispatchWebhook(webhookURL, webhookMode, eventPayload) {
    if (!webhookURL) return "skipped";
    var headers = {
      "Content-Type": "application/json",
      "Accept": "application/json",
      "X-TypeDock-Event": "form.submitted"
    };
    if (webhookMode === "queue") {
      if (!ctx.enqueueWebhook) {
        return "error: queue unavailable";
      }
      var qRes = ctx.enqueueWebhook({
        url: webhookURL,
        headers: headers,
        body: eventPayload
      });
      if (qRes && qRes.ok) {
        return "queued";
      }
      var qErr = String((qRes && qRes.error) || "enqueue failed");
      ctx.log().warn("form webhook enqueue failed: " + qErr);
      return "error: " + qErr;
    }
    try {
      var res = ctx.http().post(webhookURL, JSON.stringify(eventPayload), headers);
      if (res && res.ok) {
        return "sent";
      }
      var httpErr = "HTTP " + (res ? res.status : "?");
      ctx.log().warn("form webhook delivery failed: " + httpErr);
      return "error: " + httpErr;
    } catch (err) {
      var msg = String(err && err.message ? err.message : err);
      ctx.log().warn("form webhook delivery error: " + msg);
      return "error: " + msg;
    }
  }

  function renderStatusBadge(raw) {
    var st = String(raw || "");
    if (st === "sent") return '<span class="badge b-green">Sent</span>';
    if (st === "queued") return '<span class="badge b-blue">Queued</span>';
    if (st === "skipped") return '<span class="badge b-gray">Skipped</span>';
    if (st.indexOf("error") === 0) {
      return '<span class="badge b-red" title="' + esc(st) + '">Error</span><div style="font-size:11px;color:#991b1b;max-width:160px;margin-top:2px">' + esc(st.replace(/^error:\s*/, "")) + '</div>';
    }
    return '<span class="badge b-gray">&mdash;</span>';
  }

  function renderFormMarkup(form, basePath) {
    var fields = parseFields(form.fields_json);
    var action = esc((basePath || "") + "/plugins/form/submit");
    var html = '<div class="td-form-wrap">';
    html += '<form method="post" action="' + action + '" class="td-form" data-td-ajax="1" style="display:flex;flex-direction:column;gap:12px;max-width:560px">';
    html += '<input type="hidden" name="form_name" value="' + esc(form.slug) + '">';
    // Honeypot anti-spam field
    html += '<div style="position:absolute;left:-9999px;opacity:0" aria-hidden="true"><label>Website<input type="text" name="_hp_website" tabindex="-1" autocomplete="off"></label></div>';
    for (var i = 0; i < fields.length; i++) {
      var f = fields[i];
      var reqAttr = f.required ? " required" : "";
      var reqMark = f.required ? ' <span style="color:#dc2626">*</span>' : "";
      html += '<label style="display:flex;flex-direction:column;gap:4px;font-size:14px"><span>' + esc(f.label || f.name) + reqMark + '</span>';
      if (f.type === "textarea") {
        html += '<textarea name="' + esc(f.name) + '" rows="4"' + reqAttr + ' style="padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font:inherit"></textarea>';
      } else {
        html += '<input type="' + esc(f.type || "text") + '" name="' + esc(f.name) + '"' + reqAttr + ' style="padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font:inherit">';
      }
      html += "</label>";
    }
    // Automatically embed active captcha capability widget (e.g. Cloudflare Turnstile)
    if (ctx.hasCapability("captcha")) {
      try {
        var capWidget = ctx.callCapability("captcha", { action: "widget" });
        if (capWidget && capWidget.html) {
          html += '<div class="td-form-captcha">' + capWidget.html + '</div>';
        }
      } catch (e) {}
    }
    html += '<div class="td-form-status" role="status" aria-live="polite" style="display:none;padding:10px 14px;border-radius:6px;font-size:14px"></div>';
    html += '<button type="submit" style="align-self:flex-start;padding:9px 18px;border:0;border-radius:6px;background:#0f172a;color:#fff;cursor:pointer;font-weight:600">Send</button></form>';
    html += '<script>(function(){if(window.__tdFormBound)return;window.__tdFormBound=true;document.addEventListener("submit",function(e){var form=e.target;if(!form||!form.matches||!form.matches("form.td-form[data-td-ajax=\'1\']"))return;e.preventDefault();var btn=form.querySelector("button[type=\'submit\']");var st=form.querySelector(".td-form-status");var origLabel=btn?btn.textContent:"Send";if(btn){btn.disabled=true;btn.textContent="Sending...";}if(st){st.style.display="none";st.textContent="";}var body=new URLSearchParams(new FormData(form));fetch(form.action,{method:"POST",headers:{"Accept":"application/json"},body:body}).then(function(r){return r.json().catch(function(){return {ok:false,error:"Submission failed ("+r.status+")"};}).then(function(d){return {ok:r.ok&&d&&d.ok,data:d||{}};});}).then(function(res){if(res.ok){if(res.data.redirect_url){window.location.href=res.data.redirect_url;return;}var box=document.createElement("div");box.className="td-form-success";box.setAttribute("role","status");box.style.cssText="max-width:560px;padding:16px 18px;border-radius:8px;background:#dcfce7;border:1px solid #86efac;color:#166534;font-size:15px;line-height:1.6";box.textContent=res.data.message||"Thank you! Your message has been received.";form.parentNode.replaceChild(box,form);}else{if(st){st.style.display="block";st.style.background="#fee2e2";st.style.color="#991b1b";st.style.border="1px solid #fca5a5";st.textContent=(res.data&&res.data.error)||"Unable to submit form. Please try again.";}if(btn){btn.disabled=false;btn.textContent=origLabel;}if(window.turnstile&&typeof window.turnstile.reset==="function"){try{window.turnstile.reset();}catch(_){}}}}).catch(function(){if(st){st.style.display="block";st.style.background="#fee2e2";st.style.color="#991b1b";st.style.border="1px solid #fca5a5";st.textContent="Network error. Please try again.";}if(btn){btn.disabled=false;btn.textContent=origLabel;}});});})();</script>';
    html += '</div>';
    return html;
  }

  ctx.registerComponent("form", "Form Block", function (params, renderCtx) {
    var formName = (params && (params.name || params.slug)) ? String(params.name || params.slug).trim() : "contact";
    if (!formName) formName = "contact";
    var rows = db.query("SELECT slug, title, fields_json FROM " + formsTable + " WHERE slug = ? LIMIT 1", formName);
    if (rows.length === 0) {
      return '<p class="td-form-missing">Form block not found: ' + esc(formName) + "</p>";
    }
    var basePath = (renderCtx && renderCtx.basePath) || "";
    return renderFormMarkup(rows[0], basePath);
  }, {
    icon: "✉️",
    description: "Embeds a form configured in Form Block.",
    placeable: ["block", "slot"],
    params: [
      {
        name: "name",
        label: "Form Name",
        type: "text",
        default: "contact",
        hint: "Name configured in Form Block (default: contact)"
      }
    ]
  });

  ctx.registerRoute("POST", "/submit", function (req) {
    var accept = (req.headers && req.headers.accept) || "";
    var wantsJSON = accept.indexOf("application/json") >= 0;

    // Honeypot check
    if ((req.form._hp_website || "").trim() !== "") {
      return { status: 400, json: { ok: false, error: "Spam detected" } };
    }
    // Automatic captcha capability verification (when a captcha provider plugin is active)
    if (ctx.hasCapability("captcha")) {
      var capRes = ctx.callCapability("captcha", {
        action: "verify",
        token: (req.form && req.form["cf-turnstile-response"]) || "",
        ip: req.ip || ""
      });
      if (!capRes || !capRes.ok) {
        var errMsg = (capRes && capRes.error) || "Captcha verification failed.";
        if (wantsJSON) {
          return { status: 403, json: { ok: false, error: errMsg } };
        }
        return {
          status: 403,
          contentType: "text/html; charset=utf-8",
          body: '<!doctype html><html><body style="font-family:system-ui;max-width:520px;margin:60px auto;padding:20px">' +
            '<h2>Verification Required</h2><p>' + esc(errMsg) + '</p>' +
            '<p><a href="javascript:history.back()">&larr; Go back</a></p></body></html>'
        };
      }
    }
    var formName = (req.form.form_name || req.form.form_slug || "contact").trim();
    var forms = db.query("SELECT slug, title, fields_json, success_message, redirect_url, notify_email, webhook_url, webhook_mode FROM " + formsTable + " WHERE slug = ? LIMIT 1", formName);
    if (forms.length === 0) {
      return { status: 404, json: { ok: false, error: "Form block not found" } };
    }
    var form = forms[0];
    var fields = parseFields(form.fields_json);

    var payload = {};
    var keys = Object.keys(req.form || {});
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      if (k === "form_name" || k === "form_slug" || k === "_hp_website" || k === "_csrf_token" || k === "cf-turnstile-response") continue;
      payload[k] = req.form[k];
    }

    var now = ctx.now();
    var mailStatus = "skipped";
    var notifySetting = String(form.notify_email || "").trim();
    if (ctx.sendMail && notifySetting.toLowerCase() !== "none") {
      var configured = ctx.mailConfigured ? ctx.mailConfigured() : false;
      var defaultTo = ctx.defaultNotifyEmail ? String(ctx.defaultNotifyEmail() || "").trim() : "";
      var recipient = notifySetting || defaultTo;
      if (configured && recipient) {
        var replyTo = "";
        var lines = [];
        lines.push("Form: " + (form.title || form.slug) + " (" + form.slug + ")");
        lines.push("Submitted: " + now);
        if (req.ip) lines.push("IP: " + req.ip);
        lines.push("----------------------------------------");
        var seen = {};
        for (var fi = 0; fi < fields.length; fi++) {
          var fld = fields[fi];
          seen[fld.name] = true;
          var val = payload[fld.name] !== undefined ? String(payload[fld.name]) : "";
          if (!replyTo && (fld.type === "email" || fld.name === "email") && val.indexOf("@") > 0) {
            replyTo = val.trim();
          }
          if (val.indexOf("\n") >= 0) {
            lines.push(fld.label + ":\n" + val);
          } else {
            lines.push(fld.label + ": " + val);
          }
        }
        var pKeys = Object.keys(payload);
        for (var pi = 0; pi < pKeys.length; pi++) {
          var pk = pKeys[pi];
          if (seen[pk]) continue;
          if (!replyTo && pk === "email" && String(payload[pk]).indexOf("@") > 0) {
            replyTo = String(payload[pk]).trim();
          }
          lines.push(pk + ": " + String(payload[pk]));
        }
        var siteName = String(ctx.getSiteOption("site.name", "TypeDock") || "TypeDock");
        var mailRes = ctx.sendMail({
          to: recipient,
          replyTo: replyTo,
          subject: "[" + siteName + "] " + (form.title || form.slug),
          body: lines.join("\n")
        });
        if (mailRes && mailRes.ok) {
          mailStatus = "sent";
        } else if (mailRes && mailRes.skipped) {
          mailStatus = "skipped";
        } else {
          mailStatus = "error: " + String((mailRes && mailRes.error) || "send failed");
        }
      }
    }

    var subId = ctx.newId();
    // Persist the submission before invoking external webhooks or event listeners
    db.exec(
      "INSERT INTO " + subsTable + " (id, form_slug, payload_json, ip, mail_status, webhook_status, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
      subId, formName, JSON.stringify(payload), req.ip || "", mailStatus, "skipped", now
    );

    var webhookURL = normalizeWebhookURL(form.webhook_url);
    var webhookMode = normalizeWebhookMode(form.webhook_mode);
    var eventPayload = buildEventPayload(form, fields, subId, payload, req.ip || "", now, mailStatus, "skipped", false);
    var webhookStatus = dispatchWebhook(webhookURL, webhookMode, eventPayload);
    if (webhookStatus !== "skipped") {
      db.exec("UPDATE " + subsTable + " SET webhook_status = ? WHERE id = ?", webhookStatus, subId);
    }

    var publicMailStatus = publicDeliveryStatus(mailStatus);
    var publicWebhookStatus = publicDeliveryStatus(webhookStatus);

    // Emit multi-subscriber "form.submitted" event for external notification/integration plugins
    if (ctx.emit) {
      eventPayload.submission.mail_status = publicMailStatus;
      eventPayload.submission.webhook_status = publicWebhookStatus;
      ctx.emit("form.submitted", eventPayload);
    }

    var redirectURL = resolveRedirectURL(form.redirect_url, req.basePath || "");

    if (wantsJSON) {
      var resObj = {
        ok: true,
        id: subId,
        message: form.success_message,
        mail_status: publicMailStatus,
        webhook_status: publicWebhookStatus
      };
      if (redirectURL) resObj.redirect_url = redirectURL;
      return { status: 201, json: resObj };
    }
    if (redirectURL) {
      return { redirect: redirectURL, status: 303 };
    }
    return {
      status: 200,
      contentType: "text/html; charset=utf-8",
      body: '<!doctype html><html><body style="font-family:system-ui;max-width:520px;margin:60px auto;padding:20px">' +
        '<h2>' + esc(form.success_message) + '</h2>' +
        '<p><a href="' + esc((req.basePath || "") + "/") + '">&larr; Return to site</a></p></body></html>'
    };
  });

  ctx.registerAdminMenu("Form Block");

  var sharedStyles =
    'body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}' +
    'h2{margin:0 0 12px;font-size:17px}table{width:100%;border-collapse:collapse;font-size:13px;margin-bottom:22px}' +
    'th,td{padding:9px 10px;border-bottom:1px solid #e2e8f0;text-align:left;vertical-align:top}' +
    'input[type=text],input[type=email],input[type=url],select{padding:7px 9px;border:1px solid #cbd5e1;border-radius:6px;font-size:13px}' +
    'button,.btn{display:inline-block;background:#0f172a;color:#fff;border:0;padding:7px 14px;border-radius:6px;cursor:pointer;font-size:13px;text-decoration:none;font-weight:500}' +
    '.btn-sec{background:#f1f5f9;color:#0f172a;border:1px solid #cbd5e1;padding:5px 10px;font-size:12px}' +
    'button.del{background:#ef4444;padding:5px 10px;font-size:12px}' +
    '.ok{background:#dcfce7;color:#166534;padding:9px 12px;border-radius:6px;margin-bottom:12px;font-size:13px}' +
    '.err{background:#fee2e2;color:#991b1b;padding:9px 12px;border-radius:6px;margin-bottom:12px;font-size:13px}' +
    '.warn{background:#fef3c7;color:#92400e;border:1px solid #fde68a;padding:9px 12px;border-radius:6px;margin-bottom:12px;font-size:13px}' +
    '.guide{background:#f8fafc;border:1px solid #e2e8f0;border-radius:8px;padding:12px 14px;font-size:12.5px;line-height:1.6;margin-bottom:18px;color:#334155}' +
    'code{background:#e2e8f0;padding:1px 5px;border-radius:4px;font-size:12px}' +
    '.note{font-size:12px;color:#475569;margin:0 0 14px}' +
    '.actions{display:flex;gap:6px;align-items:center;flex-wrap:wrap}' +
    '.badge{display:inline-block;padding:2px 7px;border-radius:999px;font-size:11px;font-weight:600}' +
    '.b-green{background:#dcfce7;color:#166534}.b-gray{background:#f1f5f9;color:#475569}.b-blue{background:#e0f2fe;color:#0369a1}.b-red{background:#fee2e2;color:#991b1b}' +
    '.tabs{display:flex;gap:6px;flex-wrap:wrap;align-items:center;margin-bottom:12px}' +
    '.tab{display:inline-block;padding:5px 11px;border-radius:999px;font-size:12px;text-decoration:none;background:#f1f5f9;color:#334155;border:1px solid #e2e8f0}' +
    '.tab.active{background:#0f172a;color:#fff;border-color:#0f172a}' +
    '.sub-dl{margin:0;display:grid;grid-template-columns:auto 1fr;gap:4px 12px;font-size:12.5px}' +
    '.sub-dl dt{font-weight:600;color:#475569;white-space:nowrap}' +
    '.sub-dl dd{margin:0;color:#0f172a;white-space:pre-wrap;word-break:break-word}';

  ctx.registerAdminRoute("GET", "/", function (req) {
    var forms = db.query("SELECT id, slug, title, fields_json, success_message, redirect_url, notify_email, webhook_url, webhook_mode, created_at FROM " + formsTable + " ORDER BY created_at DESC");
    var filterForm = ((req.query && (req.query.form || req.query.name)) || "").trim();
    var allSubs = db.query("SELECT id, form_slug, payload_json, ip, mail_status, webhook_status, created_at FROM " + subsTable + " ORDER BY created_at DESC LIMIT 200");
    var basePath = req.basePath || "";
    var base = basePath + "/admin/plugins/form/_frame";

    var formBySlug = {};
    var countBySlug = {};
    for (var fi = 0; fi < forms.length; fi++) {
      formBySlug[forms[fi].slug] = forms[fi];
      countBySlug[forms[fi].slug] = 0;
    }
    var subs = [];
    for (var si = 0; si < allSubs.length; si++) {
      var sItem = allSubs[si];
      countBySlug[sItem.form_slug] = (countBySlug[sItem.form_slug] || 0) + 1;
      if (!filterForm || sItem.form_slug === filterForm) {
        subs.push(sItem);
      }
    }

    var flash = "";
    if (req.query && req.query.saved === "1") flash = '<div class="ok">Form block saved.</div>';
    else if (req.query && req.query.deleted === "1") flash = '<div class="ok">Form block deleted.</div>';

    var mailConfigured = ctx.mailConfigured ? ctx.mailConfigured() : false;
    var defaultTo = ctx.defaultNotifyEmail ? String(ctx.defaultNotifyEmail() || "").trim() : "";
    var mailBanner = mailConfigured
      ? '<div class="ok">Email notifications active' + (defaultTo ? ' (default recipient: <code>' + esc(defaultTo) + '</code>)' : ' — set a default recipient in <strong>Mail Settings</strong> or per form below') + '.</div>'
      : '<div class="warn"><strong>Email notifications are not configured.</strong> Configure SMTP or sendmail in <strong>Site &rarr; Mail Settings</strong> (<code>/admin/settings/mail</code>) to receive form submissions by email.</div>';

    var capStatus = ctx.hasCapability("captcha")
      ? '<div class="ok">Captcha protection active via registered <code>captcha</code> provider.</div>'
      : '<p class="note">Tip: enable the <strong>Turnstile Captcha</strong> plugin to automatically protect all form blocks.</p>';

    var listenersBanner = "";
    var listeners = ctx.listListeners ? ctx.listListeners("form.submitted") : [];
    if (listeners && listeners.length > 0) {
      var lLabels = [];
      for (var liIdx = 0; liIdx < listeners.length; liIdx++) {
        lLabels.push('<code>' + esc(listeners[liIdx].name || listeners[liIdx].slug) + '</code>');
      }
      listenersBanner = '<div class="ok">Event listeners active for <code>form.submitted</code>: ' + lLabels.join(", ") + '.</div>';
    }

    var formRows = "";
    for (var i = 0; i < forms.length; i++) {
      var fm = forms[i];
      var flds = parseFields(fm.fields_json);
      var fldNames = [];
      for (var k = 0; k < flds.length; k++) fldNames.push(flds[k].label || flds[k].name);
      var editUrl = base + "/forms/edit?name=" + encodeURIComponent(fm.slug);
      var csvUrl = base + "/submissions/export.csv?name=" + encodeURIComponent(fm.slug);
      var compBadge = fm.redirect_url
        ? '<span class="badge b-blue">Redirect &rarr; ' + esc(fm.redirect_url) + '</span>'
        : '<span class="badge b-gray">Inline message</span>';
      var mailBadge = "";
      if (String(fm.notify_email || "").trim().toLowerCase() === "none") {
        mailBadge = ' <span class="badge b-gray">Mail off</span>';
      } else if (String(fm.notify_email || "").trim() !== "") {
        mailBadge = ' <span class="badge b-green">To: ' + esc(fm.notify_email) + '</span>';
      }
      var whBadge = "";
      if (normalizeWebhookURL(fm.webhook_url)) {
        var wm = normalizeWebhookMode(fm.webhook_mode);
        whBadge = ' <span class="badge b-blue" title="' + esc(fm.webhook_url) + '">Webhook (' + esc(wm) + ')</span>';
      }
      var cnt = countBySlug[fm.slug] || 0;
      formRows += "<tr>" +
        "<td><code>" + esc(fm.slug) + "</code></td>" +
        "<td><strong>" + esc(fm.title) + "</strong><div style='margin-top:4px'>" + compBadge + mailBadge + whBadge + "</div></td>" +
        "<td><span style='font-size:12px;color:#475569'>" + esc(fldNames.join(", ") || "(none)") + "</span></td>" +
        "<td><a href='" + esc(base + "/?form=" + encodeURIComponent(fm.slug)) + "' style='color:#2563eb;text-decoration:none;font-weight:600'>" + cnt + "</a></td>" +
        '<td><div class="actions">' +
        '<a class="btn btn-sec" href="' + esc(editUrl) + '">Edit</a>' +
        '<a class="btn btn-sec" href="' + esc(csvUrl) + '">CSV &#8681;</a>' +
        '<form method="post" action="' + esc(base + "/forms/delete") + '" style="margin:0" onsubmit="return confirm(\'Delete form block ' + esc(fm.slug) + '?\')">' +
        '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
        '<input type="hidden" name="name" value="' + esc(fm.slug) + '">' +
        '<button type="submit" class="del">Delete</button></form></div></td></tr>';
    }
    if (!formRows) {
      formRows = '<tr><td colspan="5" style="color:#64748b">No form blocks yet. Create one below.</td></tr>';
    }

    var tabsHTML = '<a class="tab' + (!filterForm ? ' active' : '') + '" href="' + esc(base + "/") + '">All (' + allSubs.length + ')</a>';
    for (var ti = 0; ti < forms.length; ti++) {
      var tf = forms[ti];
      tabsHTML += '<a class="tab' + (filterForm === tf.slug ? ' active' : '') + '" href="' + esc(base + "/?form=" + encodeURIComponent(tf.slug)) + '">' + esc(tf.slug) + ' (' + (countBySlug[tf.slug] || 0) + ')</a>';
    }
    var exportHref = filterForm
      ? (base + "/submissions/export.csv?name=" + encodeURIComponent(filterForm))
      : (base + "/submissions/export.csv");

    var subRows = "";
    for (var j = 0; j < subs.length; j++) {
      var s = subs[j];
      var payloadObj = parsePayload(s.payload_json);
      var fDef = formBySlug[s.form_slug];
      var fieldList = fDef ? parseFields(fDef.fields_json) : [];
      var labelMap = {};
      var orderedKeys = [];
      for (var li = 0; li < fieldList.length; li++) {
        labelMap[fieldList[li].name] = fieldList[li].label || fieldList[li].name;
        if (payloadObj[fieldList[li].name] !== undefined) {
          orderedKeys.push(fieldList[li].name);
        }
      }
      var extraKeys = Object.keys(payloadObj);
      for (var ei = 0; ei < extraKeys.length; ei++) {
        if (!labelMap[extraKeys[ei]]) orderedKeys.push(extraKeys[ei]);
      }

      var dlHTML = '<dl class="sub-dl">';
      for (var ok = 0; ok < orderedKeys.length; ok++) {
        var key = orderedKeys[ok];
        var valStr = String(payloadObj[key] === undefined ? "" : payloadObj[key]);
        var lbl = labelMap[key] || key;
        var valHTML = esc(valStr);
        if (valStr.indexOf("@") > 0 && valStr.indexOf(" ") < 0 && valStr.indexOf("\n") < 0) {
          valHTML = '<a href="mailto:' + esc(valStr) + '" style="color:#2563eb;text-decoration:none">' + esc(valStr) + '</a>';
        }
        dlHTML += '<dt>' + esc(lbl) + '</dt><dd>' + valHTML + '</dd>';
      }
      dlHTML += '</dl>';
      if (orderedKeys.length === 0) {
        dlHTML = '<span style="color:#94a3b8">(empty)</span>';
      }

      subRows += "<tr>" +
        "<td><code>" + esc(s.form_slug) + "</code></td>" +
        "<td>" + dlHTML + "</td>" +
        "<td>" + renderStatusBadge(s.mail_status) + "</td>" +
        "<td>" + renderStatusBadge(s.webhook_status) + "</td>" +
        "<td style='white-space:nowrap;font-size:12px;color:#475569'>" + esc(s.created_at) + (s.ip ? "<div style='color:#94a3b8;font-size:11px'>" + esc(s.ip) + "</div>" : "") + "</td>" +
        '<td><form method="post" action="' + esc(base + "/submissions/delete") + '" style="margin:0">' +
        '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
        '<input type="hidden" name="id" value="' + esc(s.id) + '">' +
        '<input type="hidden" name="form" value="' + esc(filterForm) + '">' +
        '<button type="submit" class="del">Delete</button></form></td></tr>';
    }
    if (!subRows) {
      subRows = '<tr><td colspan="6" style="color:#64748b">No submissions yet.</td></tr>';
    }

    return '<!doctype html><html><head><meta charset="utf-8"><style>' + sharedStyles + '</style></head><body>' +
      flash + mailBanner + listenersBanner + capStatus +
      '<div class="guide"><strong>How to embed a Form Block:</strong><br>' +
      'Open any <strong>Page</strong> or <strong>Post</strong> in the editor, type <code>/</code>, pick <strong>&#9993;&#65039; Form Block</strong> under Components, and click <strong>&#9881;</strong> to set the <strong>Form Name</strong> (e.g. <code>contact</code>).</div>' +
      '<h2>Form Blocks</h2><table><thead><tr><th>Name</th><th>Title &amp; Settings</th><th>Fields</th><th>Submissions</th><th>Actions</th></tr></thead><tbody>' + formRows + '</tbody></table>' +
      '<form method="post" action="' + esc(base + "/forms/create") + '" style="display:flex;gap:8px;flex-wrap:wrap;margin-bottom:26px">' +
      '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
      '<input type="text" name="name" placeholder="name (e.g. inquiry)" required>' +
      '<input type="text" name="title" placeholder="Title (admin label)" required>' +
      '<input type="text" name="success_message" placeholder="Inline success message" value="Thank you for your submission.">' +
      '<button type="submit">Create Form Block</button></form>' +
      '<div style="display:flex;justify-content:space-between;align-items:center;flex-wrap:wrap;gap:10px;margin-bottom:10px">' +
      '<h2 style="margin:0">Submissions' + (filterForm ? ': <code>' + esc(filterForm) + '</code>' : '') + '</h2>' +
      '<a class="btn btn-sec" href="' + esc(exportHref) + '">Download CSV &#8681;</a>' +
      '</div>' +
      '<div class="tabs">' + tabsHTML + '</div>' +
      '<table><thead><tr><th>Form Name</th><th>Submitted Fields</th><th>Mail</th><th>Webhook</th><th>Submitted</th><th></th></tr></thead><tbody>' + subRows + '</tbody></table>' +
      '</body></html>';
  });

  ctx.registerAdminRoute("GET", "/submissions/export.csv", function (req) {
    var filterForm = ((req.query && (req.query.name || req.query.form || req.query.slug)) || "").trim();
    var subs;
    var formFields = [];
    if (filterForm) {
      subs = db.query("SELECT id, form_slug, payload_json, ip, mail_status, webhook_status, created_at FROM " + subsTable + " WHERE form_slug = ? ORDER BY created_at DESC", filterForm);
      var fRows = db.query("SELECT fields_json FROM " + formsTable + " WHERE slug = ? LIMIT 1", filterForm);
      if (fRows.length > 0) {
        formFields = parseFields(fRows[0].fields_json);
      }
    } else {
      subs = db.query("SELECT id, form_slug, payload_json, ip, mail_status, webhook_status, created_at FROM " + subsTable + " ORDER BY created_at DESC");
    }

    var colKeys = [];
    var colLabels = {};
    var seenKey = {};
    for (var i = 0; i < formFields.length; i++) {
      var fk = formFields[i].name;
      colKeys.push(fk);
      colLabels[fk] = formFields[i].label || fk;
      seenKey[fk] = true;
    }

    var parsed = [];
    for (var j = 0; j < subs.length; j++) {
      var p = parsePayload(subs[j].payload_json);
      parsed.push(p);
      var pks = Object.keys(p);
      for (var k = 0; k < pks.length; k++) {
        if (!seenKey[pks[k]]) {
          seenKey[pks[k]] = true;
          colKeys.push(pks[k]);
          colLabels[pks[k]] = pks[k];
        }
      }
    }

    var lines = [];
    var header = filterForm ? ["Submitted At", "IP", "Mail Status", "Webhook Status"] : ["Form Name", "Submitted At", "IP", "Mail Status", "Webhook Status"];
    for (var hi = 0; hi < colKeys.length; hi++) {
      header.push(colLabels[colKeys[hi]] || colKeys[hi]);
    }
    lines.push(header.map(csvCell).join(","));

    for (var ri = 0; ri < subs.length; ri++) {
      var row = filterForm
        ? [subs[ri].created_at, subs[ri].ip, subs[ri].mail_status || "", subs[ri].webhook_status || ""]
        : [subs[ri].form_slug, subs[ri].created_at, subs[ri].ip, subs[ri].mail_status || "", subs[ri].webhook_status || ""];
      var pd = parsed[ri];
      for (var ci = 0; ci < colKeys.length; ci++) {
        row.push(pd[colKeys[ci]] !== undefined ? pd[colKeys[ci]] : "");
      }
      lines.push(row.map(csvCell).join(","));
    }

    var safeName = (filterForm || "all").replace(/[^a-zA-Z0-9_-]/g, "_");
    // UTF-8 BOM for clean Excel compatibility with Japanese text
    var csvBody = "\uFEFF" + lines.join("\r\n") + "\r\n";
    return {
      status: 200,
      contentType: "text/csv; charset=utf-8",
      headers: {
        "Content-Disposition": 'attachment; filename="form-' + safeName + '-submissions.csv"'
      },
      body: csvBody
    };
  });

  ctx.registerAdminRoute("GET", "/forms/edit", function (req) {
    var basePath = req.basePath || "";
    var base = basePath + "/admin/plugins/form/_frame";
    var formName = ((req.query && (req.query.name || req.query.slug)) || "").trim();
    var rows = db.query("SELECT id, slug, title, fields_json, success_message, redirect_url, notify_email, webhook_url, webhook_mode FROM " + formsTable + " WHERE slug = ? LIMIT 1", formName);
    if (rows.length === 0) {
      return { redirect: base + "/", status: 302 };
    }
    var fm = rows[0];
    var fields = parseFields(fm.fields_json);
    var fieldsJSONSafe = JSON.stringify(fields).replace(/<\//g, "<\\/");
    var flash = "";
    if (req.query && req.query.saved === "1") {
      flash += '<div class="ok">Form block updated successfully.</div>';
    }
    if (req.query && req.query.wh_warn === "invalid_url") {
      flash += '<div class="warn">Webhook URL was cleared because only <code>http://</code> and <code>https://</code> URLs are supported.</div>';
    }
    if (req.query && req.query.wh_test === "ok") {
      flash += '<div class="ok">Test webhook succeeded' + (req.query.wh_msg ? ': ' + esc(req.query.wh_msg) : '.') + '</div>';
    } else if (req.query && req.query.wh_test === "err") {
      flash += '<div class="err">Test webhook failed' + (req.query.wh_msg ? ': ' + esc(req.query.wh_msg) : '.') + '</div>';
    }

    var defaultTo = ctx.defaultNotifyEmail ? String(ctx.defaultNotifyEmail() || "").trim() : "";
    var notifyPlaceholder = defaultTo ? ("Blank = use Mail Settings default (" + defaultTo + ")") : "admin@example.com (blank = default, or 'none' to disable)";
    var webhookMode = normalizeWebhookMode(fm.webhook_mode);
    var webhookURL = String(fm.webhook_url || "").trim();
    var queueAvail = ctx.queueAvailable ? ctx.queueAvailable() : false;

    var testCard = "";
    if (webhookURL) {
      testCard =
        '<div class="guide" style="margin-top:20px;max-width:520px">' +
        '<strong>Test Webhook Delivery</strong><br>' +
        'Sends a sample <code>form.submitted</code> JSON payload (with <code>"test": true</code>) immediately to <code>' + esc(webhookURL) + '</code> to verify connectivity.' +
        '<form method="post" action="' + esc(base + "/forms/test-webhook") + '" style="margin-top:10px">' +
        '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
        '<input type="hidden" name="name" value="' + esc(fm.slug) + '">' +
        '<button type="submit" class="btn-sec">Send Test Webhook</button></form></div>';
    }

    return '<!doctype html><html><head><meta charset="utf-8"><style>' + sharedStyles +
      '.fg{margin-bottom:14px}.fg label{display:block;font-size:13px;font-weight:600;margin-bottom:4px}' +
      '.fg input[type=text],.fg input[type=url],.fg select{width:100%;max-width:520px;box-sizing:border-box}' +
      '.hint{font-size:11.5px;color:#64748b;margin-top:3px;max-width:520px}' +
      '.fld-table input[type=text]{width:100%;box-sizing:border-box}' +
      '</style></head><body>' +
      '<p style="margin:0 0 14px;font-size:13px"><a href="' + esc(base + "/") + '" style="color:#475569;text-decoration:none">&larr; Back to Form Blocks</a></p>' +
      '<h2>Edit Form Block: <code>' + esc(fm.slug) + '</code></h2>' +
      '<p class="note">Embed in any Page or Post by inserting <strong>&#9993;&#65039; Form Block</strong> and setting <strong>Form Name</strong> to <code>' + esc(fm.slug) + '</code>.</p>' +
      flash +
      '<form method="post" action="' + esc(base + "/forms/update") + '" id="edit-form">' +
      '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
      '<input type="hidden" name="name" value="' + esc(fm.slug) + '">' +
      '<input type="hidden" name="fields_json" id="fields-json-input" value="' + esc(JSON.stringify(fields)) + '">' +
      '<div class="fg"><label>Title (Admin Label &amp; Email Subject)</label><input type="text" name="title" value="' + esc(fm.title) + '" required></div>' +
      '<div class="fg"><label>Inline Success Message</label><input type="text" name="success_message" value="' + esc(fm.success_message) + '" required>' +
      '<div class="hint">Displayed directly in place without page reload when Redirect URL is blank.</div></div>' +
      '<div class="fg"><label>Thanks Page Redirect URL (Optional)</label><input type="text" name="redirect_url" value="' + esc(fm.redirect_url || "") + '" placeholder="/thanks or https://example.com/thanks">' +
      '<div class="hint">If set, visitors are redirected here after submission (root-relative paths like <code>/thanks</code> automatically include the site base path).</div></div>' +
      '<div class="fg"><label>Notification Email Recipient(s) (Optional)</label><input type="text" name="notify_email" value="' + esc(fm.notify_email || "") + '" placeholder="' + esc(notifyPlaceholder) + '">' +
      '<div class="hint">Comma-separated addresses. Leave blank to use <strong>Mail Settings</strong> default, or type <code>none</code> to disable email for this form.</div></div>' +
      '<div class="fg"><label>Webhook URL (Optional)</label><input type="url" name="webhook_url" value="' + esc(webhookURL) + '" placeholder="https://script.google.com/macros/s/.../exec">' +
      '<div class="hint">Receives a JSON <code>POST</code> (<code>event: "form.submitted"</code>) on every submission (Google Apps Script, Slack, Zapier, n8n, etc.).</div></div>' +
      '<div class="fg"><label>Webhook Delivery Mode</label><select name="webhook_mode">' +
      '<option value="sync"' + (webhookMode === "sync" ? " selected" : "") + '>Immediate (Sync &mdash; works everywhere including CGI)</option>' +
      '<option value="queue"' + (webhookMode === "queue" ? " selected" : "") + '>Background Queue (Async with 3x retry' + (queueAvail ? '' : ' &mdash; queue unavailable') + ')</option>' +
      '</select>' +
      '<div class="hint"><strong>Sync</strong> delivers immediately during submission with no cron setup. <strong>Queue</strong> enqueues a <code>webhook:dispatch</code> job with automatic retries (Standalone ticker, FastCGI piggyback, or cron <code>-cli queue-work</code> in CGI mode).</div></div>' +
      '<h2 style="margin-top:20px">Form Fields</h2>' +
      '<table class="fld-table"><thead><tr><th style="width:18%">Key (name)</th><th style="width:28%">Label</th><th style="width:18%">Type</th><th style="width:10%">Required</th><th style="width:26%">Order / Remove</th></tr></thead>' +
      '<tbody id="fields-tbody"></tbody></table>' +
      '<div style="display:flex;gap:10px;align-items:center">' +
      '<button type="button" class="btn-sec" id="add-field-btn">+ Add Field</button>' +
      '<button type="submit">Save Changes</button>' +
      '</div></form>' +
      testCard +
      '<script>' +
      '(function(){' +
      'var fields=' + fieldsJSONSafe + ';' +
      'var tbody=document.getElementById("fields-tbody");' +
      'var hidden=document.getElementById("fields-json-input");' +
      'function sync(){hidden.value=JSON.stringify(fields);}' +
      'function render(){' +
      '  tbody.innerHTML="";' +
      '  fields.forEach(function(f,idx){' +
      '    var tr=document.createElement("tr");' +
      '    var td1=document.createElement("td");var inName=document.createElement("input");inName.type="text";inName.value=f.name||"";inName.placeholder="field_key";inName.oninput=function(){f.name=inName.value;sync();};td1.appendChild(inName);' +
      '    var td2=document.createElement("td");var inLbl=document.createElement("input");inLbl.type="text";inLbl.value=f.label||"";inLbl.placeholder="Label";inLbl.oninput=function(){f.label=inLbl.value;sync();};td2.appendChild(inLbl);' +
      '    var td3=document.createElement("td");var sel=document.createElement("select");["text","email","tel","url","textarea"].forEach(function(t){var o=document.createElement("option");o.value=t;o.textContent=t;if(f.type===t)o.selected=true;sel.appendChild(o);});sel.onchange=function(){f.type=sel.value;sync();};td3.appendChild(sel);' +
      '    var td4=document.createElement("td");var chk=document.createElement("input");chk.type="checkbox";chk.checked=!!f.required;chk.onchange=function(){f.required=chk.checked;sync();};td4.appendChild(chk);' +
      '    var td5=document.createElement("td");td5.className="actions";' +
      '    var up=document.createElement("button");up.type="button";up.className="btn-sec";up.textContent="↑";up.disabled=idx===0;up.onclick=function(){if(idx>0){var tmp=fields[idx-1];fields[idx-1]=fields[idx];fields[idx]=tmp;sync();render();}};' +
      '    var dn=document.createElement("button");dn.type="button";dn.className="btn-sec";dn.textContent="↓";dn.disabled=idx===fields.length-1;dn.onclick=function(){if(idx<fields.length-1){var tmp=fields[idx+1];fields[idx+1]=fields[idx];fields[idx]=tmp;sync();render();}};' +
      '    var rm=document.createElement("button");rm.type="button";rm.className="del";rm.textContent="Remove";rm.onclick=function(){fields.splice(idx,1);sync();render();};' +
      '    td5.appendChild(up);td5.appendChild(dn);td5.appendChild(rm);' +
      '    tr.appendChild(td1);tr.appendChild(td2);tr.appendChild(td3);tr.appendChild(td4);tr.appendChild(td5);' +
      '    tbody.appendChild(tr);' +
      '  });' +
      '  sync();' +
      '}' +
      'document.getElementById("add-field-btn").onclick=function(){fields.push({name:"field_"+(fields.length+1),label:"New Field",type:"text",required:false});render();};' +
      'document.getElementById("edit-form").onsubmit=function(){sync();return true;};' +
      'render();' +
      '})();' +
      '</script></body></html>';
  });

  ctx.registerAdminRoute("POST", "/forms/update", function (req) {
    var base = (req.basePath || "") + "/admin/plugins/form/_frame";
    var formName = (req.form.name || req.form.slug || "").trim().toLowerCase().replace(/[^a-z0-9_-]/g, "");
    if (!formName) {
      return { redirect: base + "/", status: 302 };
    }
    var title = (req.form.title || formName).trim();
    var msg = (req.form.success_message || "Thank you!").trim();
    var redir = (req.form.redirect_url || "").trim();
    var notify = (req.form.notify_email || "").trim();
    var rawWebhook = (req.form.webhook_url || "").trim();
    var webhookURL = normalizeWebhookURL(rawWebhook);
    var webhookMode = normalizeWebhookMode(req.form.webhook_mode);
    var fields = parseFields(req.form.fields_json || "[]");
    if (fields.length === 0) {
      fields = [{ name: "message", label: "Message", type: "textarea", required: true }];
    }
    db.exec(
      "UPDATE " + formsTable + " SET title = ?, fields_json = ?, success_message = ?, redirect_url = ?, notify_email = ?, webhook_url = ?, webhook_mode = ? WHERE slug = ?",
      title, JSON.stringify(fields), msg, redir, notify, webhookURL, webhookMode, formName
    );
    var warnParam = (rawWebhook && !webhookURL) ? "&wh_warn=invalid_url" : "";
    return { redirect: base + "/forms/edit?name=" + encodeURIComponent(formName) + "&saved=1" + warnParam, status: 302 };
  });

  ctx.registerAdminRoute("POST", "/forms/test-webhook", function (req) {
    var base = (req.basePath || "") + "/admin/plugins/form/_frame";
    var formName = (req.form.name || req.form.slug || "").trim();
    var rows = db.query("SELECT slug, title, fields_json, webhook_url, webhook_mode FROM " + formsTable + " WHERE slug = ? LIMIT 1", formName);
    if (rows.length === 0) {
      return { redirect: base + "/", status: 302 };
    }
    var fm = rows[0];
    var webhookURL = normalizeWebhookURL(fm.webhook_url);
    var editBase = base + "/forms/edit?name=" + encodeURIComponent(fm.slug);
    if (!webhookURL) {
      return { redirect: editBase + "&wh_test=err&wh_msg=" + encodeURIComponent("No valid Webhook URL configured."), status: 302 };
    }
    var fields = parseFields(fm.fields_json);
    var sampleData = {};
    for (var i = 0; i < fields.length; i++) {
      var f = fields[i];
      if (f.type === "email") sampleData[f.name] = "test@example.com";
      else if (f.type === "url") sampleData[f.name] = "https://example.com";
      else if (f.type === "tel") sampleData[f.name] = "090-0000-0000";
      else sampleData[f.name] = "Test " + (f.label || f.name);
    }
    var testPayload = buildEventPayload(fm, fields, "test-" + ctx.newId(), sampleData, req.ip || "", ctx.now(), "skipped", "", true);
    try {
      var res = ctx.http().post(webhookURL, JSON.stringify(testPayload), {
        "Content-Type": "application/json",
        "Accept": "application/json",
        "X-TypeDock-Event": "form.submitted",
        "X-TypeDock-Test": "true"
      });
      if (res && res.ok) {
        return { redirect: editBase + "&wh_test=ok&wh_msg=" + encodeURIComponent("HTTP " + res.status), status: 302 };
      }
      var errDetail = "HTTP " + (res ? res.status : "?");
      if (res && res.body) {
        errDetail += " — " + String(res.body).slice(0, 120);
      }
      return { redirect: editBase + "&wh_test=err&wh_msg=" + encodeURIComponent(errDetail), status: 302 };
    } catch (err) {
      return { redirect: editBase + "&wh_test=err&wh_msg=" + encodeURIComponent(String(err && err.message ? err.message : err)), status: 302 };
    }
  });

  ctx.registerAdminRoute("POST", "/forms/create", function (req) {
    var base = (req.basePath || "") + "/admin/plugins/form/_frame";
    var formName = (req.form.name || req.form.slug || "").trim().toLowerCase().replace(/[^a-z0-9_-]/g, "");
    var title = (req.form.title || formName).trim();
    var msg = (req.form.success_message || "Thank you!").trim();
    var redir = (req.form.redirect_url || "").trim();
    var notify = (req.form.notify_email || "").trim();
    if (formName) {
      var fields = JSON.stringify([
        { name: "name", label: "Name", type: "text", required: true },
        { name: "email", label: "Email", type: "email", required: true },
        { name: "message", label: "Message", type: "textarea", required: true }
      ]);
      db.exec(
        "INSERT OR REPLACE INTO " + formsTable + " (id, slug, title, fields_json, success_message, redirect_url, notify_email, webhook_url, webhook_mode, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
        ctx.newId(), formName, title, fields, msg, redir, notify, "", "sync", ctx.now()
      );
      return { redirect: base + "/forms/edit?name=" + encodeURIComponent(formName) + "&saved=1", status: 302 };
    }
    return { redirect: base + "/", status: 302 };
  });

  ctx.registerAdminRoute("POST", "/forms/delete", function (req) {
    var formName = (req.form.name || req.form.slug || "").trim();
    if (formName) {
      db.exec("DELETE FROM " + formsTable + " WHERE slug = ?", formName);
    }
    return { redirect: (req.basePath || "") + "/admin/plugins/form/_frame/?deleted=1", status: 302 };
  });

  ctx.registerAdminRoute("POST", "/submissions/delete", function (req) {
    if (req.form.id) {
      db.exec("DELETE FROM " + subsTable + " WHERE id = ?", req.form.id);
    }
    var filterForm = (req.form.form || "").trim();
    var back = (req.basePath || "") + "/admin/plugins/form/_frame/" + (filterForm ? ("?form=" + encodeURIComponent(filterForm)) : "");
    return { redirect: back, status: 302 };
  });
}
