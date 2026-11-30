function boot(ctx) {
  function esc(s) {
    return ctx.escapeHtml(String(s || ""));
  }

  function getSettings() {
    return {
      x: String(ctx.getOption("x", "") || ""),
      bluesky: String(ctx.getOption("bluesky", "") || ""),
      github: String(ctx.getOption("github", "") || ""),
      youtube: String(ctx.getOption("youtube", "") || ""),
      instagram: String(ctx.getOption("instagram", "") || ""),
      enableShareX: ctx.getOption("enable_share_x", true) !== false,
      enableShareBluesky: ctx.getOption("enable_share_bluesky", true) !== false,
      enableShareFacebook: ctx.getOption("enable_share_facebook", true) !== false
    };
  }

  ctx.registerAdminMenu("Social");

  function renderSlotBox(base, csrfToken, compType, defaultSlot, themeSlots) {
    var placements = ctx.listSlotPlacements ? ctx.listSlotPlacements(compType) : [];
    var labelMap = {};
    for (var i = 0; i < themeSlots.length; i++) {
      labelMap[themeSlots[i].key] = themeSlots[i].label || themeSlots[i].key;
    }

    var pills = "";
    for (var j = 0; j < placements.length; j++) {
      var pl = placements[j];
      var sLabel = labelMap[pl.slot] ? (labelMap[pl.slot] + " (" + pl.slot + ")") : pl.slot;
      pills += '<span class="pill">' + esc(sLabel) +
        '<form method="post" action="' + esc(base + "/slots/remove") + '" style="display:inline;margin:0">' +
        '<input type="hidden" name="_csrf_token" value="' + esc(csrfToken) + '">' +
        '<input type="hidden" name="id" value="' + esc(pl.id) + '">' +
        '<button type="submit" class="pill-rm" title="Remove from slot">&times;</button></form></span>';
    }
    if (!pills) {
      pills = '<span class="muted">Not placed in any slot yet.</span>';
    }

    var options = "";
    for (var k = 0; k < themeSlots.length; k++) {
      var opt = themeSlots[k];
      var sel = (opt.key === defaultSlot) ? " selected" : "";
      options += '<option value="' + esc(opt.key) + '"' + sel + '>' + esc((opt.label || opt.key) + " (" + opt.key + ")") + '</option>';
    }

    return '<div class="slot-box">' +
      '<div class="slot-row"><span class="slot-lbl">Active Slots:</span><div class="pills">' + pills + '</div></div>' +
      '<form method="post" action="' + esc(base + "/slots/add") + '" class="slot-add">' +
      '<input type="hidden" name="_csrf_token" value="' + esc(csrfToken) + '">' +
      '<input type="hidden" name="component" value="' + esc(compType) + '">' +
      '<select name="slot">' + options + '</select>' +
      '<button type="submit" class="btn-sec">+ Add to Slot</button>' +
      '</form></div>';
  }

  ctx.registerAdminRoute("GET", "/", function (req) {
    var s = getSettings();
    var base = (req.basePath || "") + "/admin/plugins/social/_frame";
    var flash = "";
    if (req.query && req.query.saved === "1") flash = '<div class="ok">Settings saved.</div>';
    else if (req.query && req.query.slot === "added") flash = '<div class="ok">Component added to slot.</div>';
    else if (req.query && req.query.slot === "removed") flash = '<div class="ok">Component removed from slot.</div>';

    var themeSlots = ctx.listThemeSlots ? ctx.listThemeSlots() : [];
    var followSlotsHTML = renderSlotBox(base, req.csrfToken, "social_follow", "sidebar", themeSlots);
    var shareSlotsHTML = renderSlotBox(base, req.csrfToken, "social_share", "after_content", themeSlots);

    return '<!doctype html><html><head><meta charset="utf-8"><style>' +
      'body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff;max-width:740px}' +
      '.sec{border:1px solid #e2e8f0;border-radius:10px;padding:18px 20px;margin-bottom:20px;background:#fff}' +
      '.sec-head{display:flex;align-items:baseline;gap:8px;flex-wrap:wrap;margin:0 0 4px}' +
      '.sec-head h2{margin:0;font-size:16px}' +
      '.sec-desc{margin:0 0 14px;font-size:12.5px;color:#475569;line-height:1.5}' +
      'code{background:#f1f5f9;padding:1px 6px;border-radius:4px;font-size:12px;color:#0f172a}' +
      'label{display:block;font-size:13px;font-weight:600;margin:10px 0 4px}' +
      'input[type=text],input[type=url],select{padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:13.5px}' +
      'input[type=url]{width:100%;max-width:480px;box-sizing:border-box}' +
      '.chk{display:flex;align-items:center;gap:8px;margin:8px 0;font-weight:500}' +
      'button{background:#0f172a;color:#fff;border:0;padding:9px 16px;border-radius:6px;cursor:pointer;font-size:13.5px;font-weight:500}' +
      '.btn-sec{background:#f1f5f9;color:#0f172a;border:1px solid #cbd5e1;padding:7px 12px;font-size:12.5px}' +
      '.ok{background:#dcfce7;color:#166534;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}' +
      '.slot-box{margin-top:16px;padding-top:14px;border-top:1px dashed #e2e8f0}' +
      '.slot-row{display:flex;align-items:center;gap:8px;flex-wrap:wrap;margin-bottom:10px;font-size:12.5px}' +
      '.slot-lbl{font-weight:600;color:#334155}' +
      '.pills{display:flex;gap:6px;flex-wrap:wrap;align-items:center}' +
      '.pill{display:inline-flex;align-items:center;gap:6px;background:#e0f2fe;color:#0369a1;padding:3px 9px;border-radius:999px;font-size:12px;font-weight:500}' +
      '.pill-rm{background:none;border:0;color:#0369a1;padding:0;font-size:14px;line-height:1;cursor:pointer;font-weight:700}' +
      '.muted{color:#64748b;font-size:12.5px}' +
      '.slot-add{display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin:0}' +
      '</style></head><body>' +
      flash +
      '<form method="post" action="' + esc(base + "/save") + '" id="social-settings-form">' +
      '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +

      '<div class="sec">' +
      '<div class="sec-head"><h2>🌐 <code>social_follow</code> Component Settings</h2></div>' +
      '<p class="sec-desc">Configure your social profile URLs displayed by the <strong>Social Follow Links</strong> component (<code>social_follow</code>). Place it in a Slot (e.g. <code>sidebar</code> / <code>footer_widgets</code>) or insert via <code>/</code> in the editor.</p>' +
      '<label>X (Twitter) URL</label><input type="url" name="x" value="' + esc(s.x) + '" placeholder="https://x.com/username">' +
      '<label>Bluesky URL</label><input type="url" name="bluesky" value="' + esc(s.bluesky) + '" placeholder="https://bsky.app/profile/handle">' +
      '<label>GitHub URL</label><input type="url" name="github" value="' + esc(s.github) + '" placeholder="https://github.com/username">' +
      '<label>YouTube URL</label><input type="url" name="youtube" value="' + esc(s.youtube) + '" placeholder="https://youtube.com/@channel">' +
      '<label>Instagram URL</label><input type="url" name="instagram" value="' + esc(s.instagram) + '" placeholder="https://instagram.com/username">' +
      '</div>' +

      '<div class="sec">' +
      '<div class="sec-head"><h2>📣 <code>social_share</code> Component Settings</h2></div>' +
      '<p class="sec-desc">Choose which share buttons are rendered by the <strong>Social Share Buttons</strong> component (<code>social_share</code>). Place it in the <code>after_content</code> slot below to show share buttons under every post.</p>' +
      '<label class="chk"><input type="checkbox" name="enable_share_x" value="1"' + (s.enableShareX ? ' checked' : '') + '> X / Twitter</label>' +
      '<label class="chk"><input type="checkbox" name="enable_share_bluesky" value="1"' + (s.enableShareBluesky ? ' checked' : '') + '> Bluesky</label>' +
      '<label class="chk"><input type="checkbox" name="enable_share_facebook" value="1"' + (s.enableShareFacebook ? ' checked' : '') + '> Facebook</label>' +
      '</div>' +

      '<div style="margin-bottom:24px"><button type="submit">Save Settings</button></div>' +
      '</form>' +

      '<div class="sec">' +
      '<div class="sec-head"><h2>🧩 Slot Placements</h2></div>' +
      '<p class="sec-desc">Add or remove <code>social_follow</code> and <code>social_share</code> directly from your active theme slots without leaving this page.</p>' +
      '<div style="font-size:13px;font-weight:600;margin-bottom:4px">🌐 Social Follow Links (<code>social_follow</code>)</div>' +
      followSlotsHTML +
      '<div style="font-size:13px;font-weight:600;margin:18px 0 4px">📣 Social Share Buttons (<code>social_share</code>)</div>' +
      shareSlotsHTML +
      '</div>' +
      '</body></html>';
  });

  ctx.registerAdminRoute("POST", "/save", function (req) {
    ctx.setOption("x", (req.form.x || "").trim());
    ctx.setOption("bluesky", (req.form.bluesky || "").trim());
    ctx.setOption("github", (req.form.github || "").trim());
    ctx.setOption("youtube", (req.form.youtube || "").trim());
    ctx.setOption("instagram", (req.form.instagram || "").trim());
    ctx.setOption("enable_share_x", req.form.enable_share_x === "1");
    ctx.setOption("enable_share_bluesky", req.form.enable_share_bluesky === "1");
    ctx.setOption("enable_share_facebook", req.form.enable_share_facebook === "1");
    return { redirect: (req.basePath || "") + "/admin/plugins/social/_frame/?saved=1", status: 302 };
  });

  ctx.registerAdminRoute("POST", "/slots/add", function (req) {
    var slotName = (req.form.slot || "").trim();
    var compType = (req.form.component || "").trim();
    var sortOrder = (compType === "social_share" && slotName === "after_content") ? -1 : 10;
    if (ctx.addToSlot && slotName && (compType === "social_share" || compType === "social_follow")) {
      ctx.addToSlot(slotName, compType, sortOrder);
    }
    return { redirect: (req.basePath || "") + "/admin/plugins/social/_frame/?slot=added", status: 302 };
  });

  ctx.registerAdminRoute("POST", "/slots/remove", function (req) {
    var id = (req.form.id || "").trim();
    if (ctx.removeFromSlot && id) {
      ctx.removeFromSlot(id);
    }
    return { redirect: (req.basePath || "") + "/admin/plugins/social/_frame/?slot=removed", status: 302 };
  });

  ctx.registerComponent("social_share", "Social Share Buttons", function (params, renderCtx) {
    var s = getSettings();
    var title = (params && params.title) || (renderCtx && renderCtx.post && renderCtx.post.title) || "";
    var url = (params && params.url) || (renderCtx && renderCtx.post && renderCtx.post.url) || (renderCtx && renderCtx.currentUrl) || (renderCtx && renderCtx.currentPath) || "/";
    var encTitle = encodeURIComponent(title);
    var encUrl = encodeURIComponent(url);
    var btnStyle = "display:inline-flex;align-items:center;padding:6px 12px;border:1px solid #cbd5e1;border-radius:6px;text-decoration:none;font-size:13px;font-weight:500;color:inherit;background:transparent";
    var links = [];
    if (s.enableShareX) {
      links.push('<a class="td-social-btn" style="' + btnStyle + '" target="_blank" rel="noopener noreferrer" href="https://twitter.com/intent/tweet?text=' + encTitle + '&amp;url=' + encUrl + '">Share on X</a>');
    }
    if (s.enableShareBluesky) {
      links.push('<a class="td-social-btn" style="' + btnStyle + '" target="_blank" rel="noopener noreferrer" href="https://bsky.app/intent/compose?text=' + encodeURIComponent(title + " " + url) + '">Bluesky</a>');
    }
    if (s.enableShareFacebook) {
      links.push('<a class="td-social-btn" style="' + btnStyle + '" target="_blank" rel="noopener noreferrer" href="https://www.facebook.com/sharer/sharer.php?u=' + encUrl + '">Facebook</a>');
    }
    if (links.length === 0) return "";
    return '<div class="td-social-share" style="display:flex;flex-wrap:wrap;gap:8px;margin:16px 0">' + links.join("") + '</div>';
  }, {
    icon: "📣",
    description: "Share buttons for X, Bluesky, and Facebook.",
    params: [
      { name: "title", label: "Custom Share Text", type: "text", default: "", hint: "Optional — defaults to current post title." },
      { name: "url", label: "Custom URL", type: "text", default: "", hint: "Optional — defaults to current post URL." }
    ]
  });

  ctx.registerComponent("social_follow", "Social Follow Links", function (params) {
    var s = getSettings();
    var profiles = [
      { key: "x", label: "X", url: s.x },
      { key: "bluesky", label: "Bluesky", url: s.bluesky },
      { key: "github", label: "GitHub", url: s.github },
      { key: "youtube", label: "YouTube", url: s.youtube },
      { key: "instagram", label: "Instagram", url: s.instagram }
    ];
    var items = [];
    for (var i = 0; i < profiles.length; i++) {
      var p = profiles[i];
      if (p.url && (p.url.indexOf("https://") === 0 || p.url.indexOf("http://") === 0)) {
        items.push('<a class="td-social-link" target="_blank" rel="noopener noreferrer" href="' + esc(p.url) + '">' + esc(p.label) + '</a>');
      }
    }
    if (items.length === 0) return "";
    return '<div class="td-social-follow" style="display:flex;flex-wrap:wrap;gap:10px">' + items.join("") + '</div>';
  }, {
    icon: "🌐",
    description: "Links to your configured social profiles.",
    params: []
  });
}
