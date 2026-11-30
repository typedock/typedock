function boot(ctx) {
  function esc(s) {
    return ctx.escapeHtml(String(s || ""));
  }

  ctx.registerAdminMenu("AI Writing");

  ctx.registerAdminRoute("GET", "/", function (req) {
    var endpoint = String(ctx.getOption("endpoint", "https://api.openai.com/v1/chat/completions") || "");
    var apiKey = String(ctx.getOption("api_key", "") || "");
    var model = String(ctx.getOption("model", "gpt-4o-mini") || "gpt-4o-mini");
    var sysPrompt = String(ctx.getOption("system_prompt", "You are a helpful CMS editorial assistant. Reply clearly in Markdown.") || "");
    var saved = req.query.saved === "1" ? '<div class="ok">API settings saved.</div>' : "";
    var base = (req.basePath || "") + "/admin/plugins/simple-ai-writing/_frame";

    return '<!doctype html><html><head><meta charset="utf-8"><style>' +
      'body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}' +
      'h2{margin:0 0 12px;font-size:17px}label{display:block;font-size:13px;font-weight:600;margin:10px 0 4px}' +
      'input,textarea{width:100%;max-width:600px;padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:13px;box-sizing:border-box}' +
      'button{margin-top:12px;background:#0f172a;color:#fff;border:0;padding:8px 16px;border-radius:6px;cursor:pointer;font-size:13px}' +
      '.ok{background:#dcfce7;color:#166534;padding:9px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}' +
      '.box{border-top:1px solid #e2e8f0;margin-top:24px;padding-top:20px}' +
      'pre{background:#f8fafc;border:1px solid #e2e8f0;border-radius:6px;padding:12px;white-space:pre-wrap;max-width:600px;min-height:80px}' +
      '</style></head><body>' +
      '<h2>OpenAI-Compatible API Settings</h2>' + saved +
      '<form method="post" action="' + esc(base + "/save") + '">' +
      '<input type="hidden" name="_csrf_token" value="' + esc(req.csrfToken) + '">' +
      '<label>API Endpoint</label><input type="url" name="endpoint" value="' + esc(endpoint) + '">' +
      '<label>API Key</label><input type="password" name="api_key" value="' + esc(apiKey) + '" placeholder="sk-...">' +
      '<label>Model</label><input type="text" name="model" value="' + esc(model) + '">' +
      '<label>System Prompt</label><textarea name="system_prompt" rows="2">' + esc(sysPrompt) + '</textarea>' +
      '<div><button type="submit">Save Settings</button></div></form>' +
      '<div class="box"><h2>Draft / Rewrite Assistant</h2>' +
      '<textarea id="ai-prompt" rows="4" placeholder="Enter topic, outline, or paragraph to rewrite..."></textarea>' +
      '<div><button type="button" id="ai-run">Generate</button></div>' +
      '<pre id="ai-out">(output will appear here)</pre></div>' +
      '<script>' +
      'document.getElementById("ai-run").addEventListener("click",function(){' +
      'var out=document.getElementById("ai-out");out.textContent="Generating...";' +
      'fetch("' + esc(base + "/generate") + '",{method:"POST",headers:{"Content-Type":"application/json","X-CSRF-Token":"' + esc(req.csrfToken) + '"},' +
      'body:JSON.stringify({prompt:document.getElementById("ai-prompt").value})})' +
      '.then(function(r){return r.json()}).then(function(d){out.textContent=d.ok?d.text:("Error: "+(d.error||"failed"))})' +
      '.catch(function(e){out.textContent="Error: "+e})});' +
      '</script></body></html>';
  });

  ctx.registerAdminRoute("POST", "/save", function (req) {
    ctx.setOption("endpoint", (req.form.endpoint || "https://api.openai.com/v1/chat/completions").trim());
    ctx.setOption("api_key", (req.form.api_key || "").trim());
    ctx.setOption("model", (req.form.model || "gpt-4o-mini").trim());
    ctx.setOption("system_prompt", (req.form.system_prompt || "").trim());
    return { redirect: (req.basePath || "") + "/admin/plugins/simple-ai-writing/_frame/?saved=1", status: 302 };
  });

  ctx.registerAdminRoute("POST", "/generate", function (req) {
    var apiKey = String(ctx.getOption("api_key", "") || "").trim();
    if (!apiKey) {
      return { status: 400, json: { ok: false, error: "API key is not configured" } };
    }
    var endpoint = String(ctx.getOption("endpoint", "https://api.openai.com/v1/chat/completions") || "").trim();
    var model = String(ctx.getOption("model", "gpt-4o-mini") || "gpt-4o-mini").trim();
    var sysPrompt = String(ctx.getOption("system_prompt", "You are a helpful CMS editorial assistant.") || "");
    var prompt = (req.json && req.json.prompt) || (req.form && req.form.prompt) || "";
    if (!String(prompt).trim()) {
      return { status: 400, json: { ok: false, error: "Prompt is required" } };
    }

    var body = JSON.stringify({
      model: model,
      messages: [
        { role: "system", content: sysPrompt },
        { role: "user", content: String(prompt) }
      ]
    });
    var resp = ctx.http().post(endpoint, body, {
      "Content-Type": "application/json",
      "Authorization": "Bearer " + apiKey
    });
    if (!resp.ok) {
      return { status: 502, json: { ok: false, error: "Upstream API status " + resp.status } };
    }
    var data = {};
    try { data = JSON.parse(resp.body || "{}"); } catch (e) {}
    var text = "";
    if (data.choices && data.choices.length > 0 && data.choices[0].message) {
      text = data.choices[0].message.content || "";
    }
    return { status: 200, json: { ok: true, text: text } };
  });
}
