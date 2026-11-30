function boot(ctx) {
  var db = ctx.db();
  var table = db.table("rules");

  db.exec(
    "CREATE TABLE IF NOT EXISTS " + table + " (" +
    "id TEXT PRIMARY KEY, " +
    "source_path TEXT NOT NULL, " +
    "target_url TEXT NOT NULL, " +
    "status_code INTEGER NOT NULL DEFAULT 301, " +
    "is_regex INTEGER NOT NULL DEFAULT 0, " +
    "hits INTEGER NOT NULL DEFAULT 0, " +
    "created_at TEXT NOT NULL)"
  );

  function esc(s) {
    return ctx.escapeHtml(String(s || ""));
  }

  ctx.addRedirectResolver(function (reqPath, rawQuery) {
    var exact = db.query(
      "SELECT id, target_url, status_code FROM " + table + " WHERE is_regex = 0 AND source_path = ? LIMIT 1",
      reqPath
    );
    if (exact.length > 0) {
      db.exec("UPDATE " + table + " SET hits = hits + 1 WHERE id = ?", exact[0].id);
      return { target: exact[0].target_url, status: exact[0].status_code };
    }

    var regexRules = db.query("SELECT id, source_path, target_url, status_code FROM " + table + " WHERE is_regex = 1 ORDER BY created_at ASC");
    for (var i = 0; i < regexRules.length; i++) {
      var rule = regexRules[i];
      try {
        var re = new RegExp(rule.source_path);
        if (re.test(reqPath)) {
          var target = reqPath.replace(re, rule.target_url);
          db.exec("UPDATE " + table + " SET hits = hits + 1 WHERE id = ?", rule.id);
          return { target: target, status: rule.status_code };
        }
      } catch (e) {
        // Ignore invalid regex rule
      }
    }
    return null;
  });

  ctx.registerAdminMenu("Redirects");

  ctx.registerAdminRoute("GET", "/", function (req) {
    var rules = db.query("SELECT id, source_path, target_url, status_code, is_regex, hits, created_at FROM " + table + " ORDER BY created_at DESC");
    var base = (req.basePath || "") + "/admin/plugins/redirect/_frame";
    var rowsHtml = "";
    for (var i = 0; i < rules.length; i++) {
      var r = rules[i];
      rowsHtml += "<tr>" +
        "<td><code>" + esc(r.source_path) + "</code>" + (r.is_regex ? ' <span class="tag">regex</span>' : "") + "</td>" +
        "<td><code>" + esc(r.target_url) + "</code></td>" +
        "<td>" + esc(r.status_code) + "</td>" +
        "<td>" + esc(r.hits) + "</td>" +
        '<td><form method="post" action="' + esc(base + "/delete") + '" style="margin:0">' +
        '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
        '<input type="hidden" name="id" value="' + esc(r.id) + '">' +
        '<button type="submit" class="del">Delete</button></form></td>' +
        "</tr>";
    }
    if (!rowsHtml) {
      rowsHtml = '<tr><td colspan="5" style="color:#64748b">No redirect rules yet.</td></tr>';
    }
    var msg = req.query.msg ? '<div class="ok">' + esc(req.query.msg) + '</div>' : "";
    return '<!doctype html><html><head><meta charset="utf-8"><style>' +
      'body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}' +
      'h2{margin:0 0 14px;font-size:18px}.grid{display:flex;flex-wrap:wrap;gap:10px;align-items:flex-end;margin-bottom:20px}' +
      'label{display:block;font-size:12px;font-weight:600;margin-bottom:4px}' +
      'input[type=text],select{padding:7px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:13px}' +
      'button{background:#0f172a;color:#fff;border:0;padding:8px 14px;border-radius:6px;cursor:pointer;font-size:13px}' +
      'button.del{background:#ef4444;padding:4px 10px;font-size:12px}' +
      'table{width:100%;border-collapse:collapse;font-size:13px}th,td{padding:9px 10px;border-bottom:1px solid #e2e8f0;text-align:left}' +
      '.tag{background:#e0f2fe;color:#0369a1;font-size:11px;padding:2px 6px;border-radius:4px}' +
      '.ok{background:#dcfce7;color:#166534;padding:9px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}' +
      '</style></head><body><h2>Redirect Rules</h2>' + msg +
      '<form method="post" action="' + esc(base + "/create") + '" class="grid">' +
      '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
      '<div><label>Source Path</label><input type="text" name="source_path" required placeholder="/old-page"></div>' +
      '<div><label>Target URL / Path</label><input type="text" name="target_url" required placeholder="/new-page"></div>' +
      '<div><label>Status</label><select name="status_code"><option value="301">301</option><option value="302">302</option><option value="307">307</option><option value="308">308</option></select></div>' +
      '<div style="padding-bottom:6px"><label><input type="checkbox" name="is_regex" value="1"> Regex</label></div>' +
      '<div><button type="submit">Add Rule</button></div></form>' +
      '<table><thead><tr><th>Source</th><th>Target</th><th>Status</th><th>Hits</th><th></th></tr></thead><tbody>' + rowsHtml + '</tbody></table>' +
      '</body></html>';
  });

  ctx.registerAdminRoute("POST", "/create", function (req) {
    var src = (req.form.source_path || "").trim();
    var dst = (req.form.target_url || "").trim();
    var status = parseInt(req.form.status_code || "301", 10);
    if (status < 300 || status > 399) status = 301;
    var isRegex = req.form.is_regex === "1" ? 1 : 0;
    if (src && dst) {
      if (!isRegex && src.charAt(0) !== "/") src = "/" + src;
      db.exec(
        "INSERT INTO " + table + " (id, source_path, target_url, status_code, is_regex, hits, created_at) VALUES (?, ?, ?, ?, ?, 0, ?)",
        ctx.newId(), src, dst, status, isRegex, ctx.now()
      );
    }
    return { redirect: (req.basePath || "") + "/admin/plugins/redirect/_frame/?msg=Rule+added", status: 302 };
  });

  ctx.registerAdminRoute("POST", "/delete", function (req) {
    var id = (req.form.id || "").trim();
    if (id) {
      db.exec("DELETE FROM " + table + " WHERE id = ?", id);
    }
    return { redirect: (req.basePath || "") + "/admin/plugins/redirect/_frame/?msg=Rule+deleted", status: 302 };
  });
}
