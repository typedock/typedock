function boot(ctx) {
  var RULE_PREFIX = "rule:";
  var MAX_RULES = 500;
  var KV_PAGE_SIZE = 500;
  var MAX_LOAD_PAGES = 20;
  var MAX_REGEX_LEN = 256;

  function esc(s) {
    return ctx.escapeHtml(String(s || ""));
  }

  function isSafeTargetURL(raw) {
    var u = String(raw || "").trim();
    if (!u || /[\r\n\x00-\x1f]/.test(u)) return false;
    if (u.charAt(0) === "/" && u.indexOf("//") !== 0) return true;
    var lower = u.toLowerCase();
    return lower.indexOf("https://") === 0 || lower.indexOf("http://") === 0;
  }

  function normalizeStatus(raw) {
    var s = parseInt(String(raw || "301").trim(), 10);
    if (s === 301 || s === 302 || s === 307 || s === 308) return s;
    if (s >= 300 && s <= 399) return s;
    return 301;
  }

  function parseBoolFlag(raw) {
    var v = String(raw || "").trim().toLowerCase();
    return v === "1" || v === "true" || v === "yes" || v === "regex";
  }

  function validateRule(srcRaw, dstRaw, statusRaw, isRegex) {
    var src = String(srcRaw || "").trim();
    var dst = String(dstRaw || "").trim();
    if (!src || !dst) return null;
    if (/[\r\n\x00-\x1f]/.test(src)) return null;
    if (!isSafeTargetURL(dst)) return null;
    if (isRegex) {
      if (src.length > MAX_REGEX_LEN) return null;
      try {
        new RegExp(src);
      } catch (e) {
        return null;
      }
    } else if (src.charAt(0) !== "/") {
      src = "/" + src;
    }
    return {
      source_path: src,
      target_url: dst,
      status_code: normalizeStatus(statusRaw),
      is_regex: !!isRegex
    };
  }

  function parseCSV(text) {
    var src = String(text || "");
    if (src.charCodeAt(0) === 0xfeff) {
      src = src.slice(1);
    }
    var rows = [];
    var row = [];
    var field = "";
    var inQuotes = false;
    for (var i = 0; i < src.length; i++) {
      var ch = src.charAt(i);
      if (inQuotes) {
        if (ch === '"') {
          if (i + 1 < src.length && src.charAt(i + 1) === '"') {
            field += '"';
            i++;
          } else {
            inQuotes = false;
          }
        } else {
          field += ch;
        }
      } else {
        if (ch === '"' && field === "") {
          inQuotes = true;
        } else if (ch === ",") {
          row.push(field);
          field = "";
        } else if (ch === "\r") {
          if (i + 1 < src.length && src.charAt(i + 1) === "\n") {
            i++;
          }
          row.push(field);
          rows.push(row);
          row = [];
          field = "";
        } else if (ch === "\n") {
          row.push(field);
          rows.push(row);
          row = [];
          field = "";
        } else {
          field += ch;
        }
      }
    }
    if (field !== "" || row.length > 0) {
      row.push(field);
      rows.push(row);
    }
    return rows;
  }

  function compareCreatedAtAsc(a, b) {
    var ta = a.created_at ? String(a.created_at) : "";
    var tb = b.created_at ? String(b.created_at) : "";
    return ta < tb ? -1 : (ta > tb ? 1 : 0);
  }

  function compareCreatedAtDesc(a, b) {
    var ta = a.created_at ? String(a.created_at) : "";
    var tb = b.created_at ? String(b.created_at) : "";
    return tb < ta ? -1 : (tb > ta ? 1 : 0);
  }

  function csvCell(val) {
    var s = val === null || val === undefined ? "" : String(val);
    if (s.indexOf('"') >= 0 || s.indexOf(",") >= 0 || s.indexOf("\n") >= 0 || s.indexOf("\r") >= 0) {
      return '"' + s.replace(/"/g, '""') + '"';
    }
    return s;
  }

  function detectHeaderColumns(firstRow) {
    var map = { src: -1, dst: -1, status: -1, regex: -1 };
    var matched = 0;
    for (var i = 0; i < firstRow.length; i++) {
      var h = String(firstRow[i] || "").trim().toLowerCase().replace(/[\s-]+/g, "_");
      if (h === "source_path" || h === "source" || h === "from" || h === "old" || h === "old_path" || h === "old_url") {
        map.src = i;
        matched++;
      } else if (h === "target_url" || h === "target" || h === "to" || h === "destination" || h === "new" || h === "new_url") {
        map.dst = i;
        matched++;
      } else if (h === "status_code" || h === "status" || h === "code") {
        map.status = i;
        matched++;
      } else if (h === "is_regex" || h === "regex") {
        map.regex = i;
        matched++;
      }
    }
    if (matched >= 2 && map.src >= 0 && map.dst >= 0) {
      return map;
    }
    return null;
  }

  function loadRules() {
    var rules = [];
    var cursor = "";
    for (var page = 0; page < MAX_LOAD_PAGES; page++) {
      var opts = { prefix: RULE_PREFIX, limit: KV_PAGE_SIZE };
      if (cursor) {
        opts.cursor = cursor;
      }
      var entries = ctx.kv.list(opts);
      if (!entries || entries.length === 0) {
        break;
      }
      for (var i = 0; i < entries.length; i++) {
        try {
          var r = JSON.parse(entries[i].value || "{}");
          if (r && r.id && r.source_path) {
            rules.push(r);
          }
        } catch (e) {}
      }
      if (entries.length < KV_PAGE_SIZE) {
        break;
      }
      cursor = entries[entries.length - 1].key;
    }
    return rules;
  }

  ctx.addRedirectResolver(function (reqPath, rawQuery) {
    var rules = loadRules();
    // 1. Exact path match first
    for (var i = 0; i < rules.length; i++) {
      var rule = rules[i];
      if (!rule.is_regex && rule.source_path === reqPath) {
        rule.hits = (rule.hits || 0) + 1;
        ctx.kv.set(RULE_PREFIX + rule.id, rule);
        return { target: rule.target_url, status: rule.status_code || 301 };
      }
    }

    // 2. Regex rules evaluated in creation order (ASC)
    var regexRules = [];
    for (var j = 0; j < rules.length; j++) {
      if (rules[j].is_regex) {
        regexRules.push(rules[j]);
      }
    }
    regexRules.sort(compareCreatedAtAsc);
    for (var k = 0; k < regexRules.length; k++) {
      var rr = regexRules[k];
      try {
        var re = new RegExp(rr.source_path);
        if (re.test(reqPath)) {
          var target = reqPath.replace(re, rr.target_url);
          rr.hits = (rr.hits || 0) + 1;
          ctx.kv.set(RULE_PREFIX + rr.id, rr);
          return { target: target, status: rr.status_code || 301 };
        }
      } catch (e) {
        // Ignore invalid regex rule
      }
    }
    return null;
  });

  ctx.registerAdminMenu("Redirects");

  ctx.registerAdminRoute("GET", "/", function (req) {
    var rules = loadRules();
    rules.sort(compareCreatedAtDesc);
    var base = (req.basePath || "") + "/admin/plugins/redirect/_frame";
    var rowsHtml = "";
    for (var i = 0; i < rules.length; i++) {
      var r = rules[i];
      rowsHtml += "<tr>" +
        "<td><code>" + esc(r.source_path) + "</code>" + (r.is_regex ? ' <span class="tag">regex</span>' : "") + "</td>" +
        "<td><code>" + esc(r.target_url) + "</code></td>" +
        "<td>" + esc(r.status_code) + "</td>" +
        "<td>" + esc(r.hits || 0) + "</td>" +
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
    var errMsg = req.query.err ? '<div class="err">' + esc(req.query.err) + '</div>' : "";
    return '<!doctype html><html><head><meta charset="utf-8"><style>' +
      'body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}' +
      '.hdr{display:flex;justify-content:space-between;align-items:center;gap:12px;flex-wrap:wrap;margin-bottom:14px}' +
      'h2{margin:0;font-size:18px}.grid{display:flex;flex-wrap:wrap;gap:10px;align-items:flex-end;margin-bottom:18px}' +
      'label{display:block;font-size:12px;font-weight:600;margin-bottom:4px}' +
      'input[type=text],select,textarea{padding:7px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:13px;font-family:inherit}' +
      'textarea{width:100%;box-sizing:border-box;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px}' +
      'button,.btn{display:inline-block;background:#0f172a;color:#fff;border:0;padding:8px 14px;border-radius:6px;cursor:pointer;font-size:13px;text-decoration:none}' +
      '.btn-sec{background:#f1f5f9;color:#0f172a;border:1px solid #cbd5e1;padding:6px 12px;font-size:12.5px}' +
      'button.del{background:#ef4444;padding:4px 10px;font-size:12px}' +
      'table{width:100%;border-collapse:collapse;font-size:13px}th,td{padding:9px 10px;border-bottom:1px solid #e2e8f0;text-align:left}' +
      '.tag{background:#e0f2fe;color:#0369a1;font-size:11px;padding:2px 6px;border-radius:4px}' +
      '.ok{background:#dcfce7;color:#166534;padding:9px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}' +
      '.err{background:#fee2e2;color:#991b1b;padding:9px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}' +
      'details.csv-box{background:#f8fafc;border:1px solid #e2e8f0;border-radius:8px;padding:12px 14px;margin-bottom:20px}' +
      'details.csv-box summary{cursor:pointer;font-weight:600;font-size:13.5px;color:#0f172a}' +
      '.csv-form{margin-top:12px;display:flex;flex-direction:column;gap:10px}' +
      '.hint{font-size:12px;color:#475569;line-height:1.5}' +
      'code{background:#e2e8f0;padding:1px 5px;border-radius:4px;font-size:12px}' +
      '</style></head><body>' +
      '<div class="hdr"><h2>Redirect Rules (' + rules.length + ' / ' + MAX_RULES + ')</h2>' +
      '<a class="btn btn-sec" href="' + esc(base + "/export.csv") + '">Export CSV &#8681;</a></div>' +
      msg + errMsg +
      '<form method="post" action="' + esc(base + "/create") + '" class="grid">' +
      '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
      '<div><label>Source Path</label><input type="text" name="source_path" required placeholder="/old-page"></div>' +
      '<div><label>Target URL / Path</label><input type="text" name="target_url" required placeholder="/new-page"></div>' +
      '<div><label>Status</label><select name="status_code"><option value="301">301</option><option value="302">302</option><option value="307">307</option><option value="308">308</option></select></div>' +
      '<div style="padding-bottom:6px"><label><input type="checkbox" name="is_regex" value="1"> Regex</label></div>' +
      '<div><button type="submit">Add Rule</button></div></form>' +
      '<details class="csv-box"><summary>CSV Bulk Import</summary>' +
      '<form method="post" action="' + esc(base + "/import") + '" enctype="multipart/form-data" class="csv-form">' +
      '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
      '<div class="hint">Format: <code>source_path,target_url,status_code,is_regex</code> (header optional; <code>status_code</code> defaults to <code>301</code>, <code>is_regex</code> defaults to <code>0</code>). Target must be a root-relative path (<code>/...</code>) or <code>http(s)://</code> URL.</div>' +
      '<div><label>CSV File (.csv)</label><input type="file" name="csv_file" accept=".csv,text/csv"></div>' +
      '<div><label>Or Paste CSV</label><textarea name="csv_text" rows="5" placeholder="source_path,target_url,status_code,is_regex&#10;/old-page,/new-page,301,0&#10;^/blog/(.*)$,/posts/$1,302,1"></textarea></div>' +
      '<div style="display:flex;gap:12px;align-items:center;flex-wrap:wrap">' +
      '<label style="margin:0;display:flex;align-items:center;gap:6px">Duplicate Source:' +
      '<select name="duplicate_mode"><option value="skip">Skip existing</option><option value="overwrite">Overwrite existing</option></select></label>' +
      '<button type="submit">Import CSV</button></div>' +
      '</form></details>' +
      '<table><thead><tr><th>Source</th><th>Target</th><th>Status</th><th>Hits</th><th></th></tr></thead><tbody>' + rowsHtml + '</tbody></table>' +
      '</body></html>';
  });

  ctx.registerAdminRoute("POST", "/create", function (req) {
    var base = (req.basePath || "") + "/admin/plugins/redirect/_frame";
    var isRegex = req.form.is_regex === "1";
    var clean = validateRule(req.form.source_path, req.form.target_url, req.form.status_code, isRegex);
    if (!clean) {
      return { redirect: base + "/?err=" + encodeURIComponent("Invalid redirect rule (check target URL or regex pattern)."), status: 302 };
    }
    var rules = loadRules();
    if (rules.length >= MAX_RULES) {
      return { redirect: base + "/?err=" + encodeURIComponent("Redirect rule limit reached (" + MAX_RULES + ")."), status: 302 };
    }
    var id = ctx.newId();
    ctx.kv.set(RULE_PREFIX + id, {
      id: id,
      source_path: clean.source_path,
      target_url: clean.target_url,
      status_code: clean.status_code,
      is_regex: clean.is_regex,
      hits: 0,
      created_at: ctx.now()
    });
    return { redirect: base + "/?msg=Rule+added", status: 302 };
  });

  ctx.registerAdminRoute("POST", "/import", function (req) {
    var base = (req.basePath || "") + "/admin/plugins/redirect/_frame";
    var rawCSV = "";
    if (req.files && req.files.csv_file && req.files.csv_file.text) {
      rawCSV = String(req.files.csv_file.text);
    } else if (req.form && req.form.csv_text) {
      rawCSV = String(req.form.csv_text);
    }
    if (!rawCSV.trim()) {
      return { redirect: base + "/?err=" + encodeURIComponent("Please upload a CSV file or paste CSV content."), status: 302 };
    }

    var rows = parseCSV(rawCSV);
    if (rows.length === 0) {
      return { redirect: base + "/?err=" + encodeURIComponent("No rows found in CSV."), status: 302 };
    }

    var colMap = detectHeaderColumns(rows[0]);
    var startIdx = colMap ? 1 : 0;
    var overwrite = (req.form && req.form.duplicate_mode) === "overwrite";

    var existingRules = loadRules();
    var existingByKey = {};
    for (var i = 0; i < existingRules.length; i++) {
      var er = existingRules[i];
      existingByKey[(er.is_regex ? "R:" : "E:") + er.source_path] = er;
    }
    var totalCount = existingRules.length;

    var added = 0;
    var updated = 0;
    var skipped = 0;
    var now = ctx.now();

    for (var rIdx = startIdx; rIdx < rows.length; rIdx++) {
      var cols = rows[rIdx];
      if (!cols || cols.length === 0) continue;
      var firstCell = String(cols[0] || "").trim();
      if (cols.length === 1 && (firstCell === "" || firstCell.charAt(0) === "#")) continue;
      if (firstCell.charAt(0) === "#") continue;

      var rawSrc = colMap ? cols[colMap.src] : cols[0];
      var rawDst = colMap ? cols[colMap.dst] : cols[1];
      var rawStatus = colMap ? (colMap.status >= 0 ? cols[colMap.status] : "301") : cols[2];
      var rawRegex = colMap ? (colMap.regex >= 0 ? cols[colMap.regex] : "0") : cols[3];

      var clean = validateRule(rawSrc, rawDst, rawStatus, parseBoolFlag(rawRegex));
      if (!clean) {
        skipped++;
        continue;
      }

      var dedupKey = (clean.is_regex ? "R:" : "E:") + clean.source_path;
      var dup = existingByKey[dedupKey];
      if (dup) {
        if (overwrite) {
          dup.target_url = clean.target_url;
          dup.status_code = clean.status_code;
          ctx.kv.set(RULE_PREFIX + dup.id, dup);
          updated++;
        } else {
          skipped++;
        }
        continue;
      }

      if (totalCount >= MAX_RULES) {
        skipped++;
        continue;
      }

      var newRule = {
        id: ctx.newId(),
        source_path: clean.source_path,
        target_url: clean.target_url,
        status_code: clean.status_code,
        is_regex: clean.is_regex,
        hits: 0,
        created_at: now
      };
      ctx.kv.set(RULE_PREFIX + newRule.id, newRule);
      existingByKey[dedupKey] = newRule;
      totalCount++;
      added++;
    }

    var summary = "CSV import complete: " + added + " added, " + updated + " updated, " + skipped + " skipped.";
    return { redirect: base + "/?msg=" + encodeURIComponent(summary), status: 302 };
  });

  ctx.registerAdminRoute("GET", "/export.csv", function (req) {
    var rules = loadRules();
    rules.sort(compareCreatedAtDesc);
    var lines = new Array(rules.length + 1);
    lines[0] = "source_path,target_url,status_code,is_regex";
    for (var i = 0; i < rules.length; i++) {
      var r = rules[i];
      lines[i + 1] =
        csvCell(r.source_path) + "," +
        csvCell(r.target_url) + "," +
        (r.status_code || 301) + "," +
        (r.is_regex ? "1" : "0");
    }
    return {
      status: 200,
      contentType: "text/csv; charset=utf-8",
      headers: {
        "Content-Disposition": 'attachment; filename="redirects.csv"'
      },
      body: "\uFEFF" + lines.join("\r\n") + "\r\n"
    };
  });

  ctx.registerAdminRoute("POST", "/delete", function (req) {
    var id = (req.form.id || "").trim();
    if (id) {
      ctx.kv.delete(RULE_PREFIX + id);
    }
    return { redirect: (req.basePath || "") + "/admin/plugins/redirect/_frame/?msg=Rule+deleted", status: 302 };
  });
}
