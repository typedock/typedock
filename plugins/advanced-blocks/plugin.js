function boot(ctx) {
  function esc(s) {
    return ctx.escapeHtml(String(s || ""));
  }

  function safeUrl(u) {
    var s = String(u || "").trim();
    if (s.indexOf("https://") === 0 || s.indexOf("http://") === 0 || s.indexOf("/") === 0 || s.indexOf("#") === 0) {
      return s;
    }
    return "#";
  }

  function renderSpeechBubble(params) {
    var speaker = esc((params && params.speaker) || "Author");
    var text = esc((params && params.text) || "");
    var side = (params && params.side) === "right" ? "right" : "left";
    var avatar = params && params.avatar ? safeUrl(params.avatar) : "";
    var dir = side === "right" ? "row-reverse" : "row";
    var avatarHtml = avatar
      ? '<img src="' + esc(avatar) + '" alt="' + speaker + '" style="width:44px;height:44px;border-radius:50%;object-fit:cover;flex-shrink:0">'
      : '<div style="width:44px;height:44px;border-radius:50%;background:#e2e8f0;display:flex;align-items:center;justify-content:center;font-weight:700;color:#475569;flex-shrink:0">' + speaker.slice(0, 1) + '</div>';
    return '<div class="td-speech-bubble td-speech-' + side + '" style="display:flex;flex-direction:' + dir + ';gap:12px;align-items:flex-start;margin:18px 0">' +
      '<div style="text-align:center;min-width:56px">' + avatarHtml +
      '<div style="font-size:11px;color:#64748b;margin-top:4px">' + speaker + '</div></div>' +
      '<div style="background:#f8fafc;border:1px solid #e2e8f0;border-radius:12px;padding:12px 16px;line-height:1.6;flex:1">' + text + '</div></div>';
  }

  function renderCallout(params) {
    var variant = String((params && params.variant) || "info").toLowerCase();
    var palettes = {
      info: { bg: "#eff6ff", border: "#3b82f6", text: "#1e3a8a" },
      tip: { bg: "#f0fdf4", border: "#22c55e", text: "#14532d" },
      warning: { bg: "#fffbeb", border: "#f59e0b", text: "#78350f" },
      danger: { bg: "#fef2f2", border: "#ef4444", text: "#7f1d1d" }
    };
    var p = palettes[variant] || palettes.info;
    var title = (params && params.title) ? '<div style="font-weight:700;margin-bottom:4px">' + esc(params.title) + '</div>' : "";
    var body = esc((params && params.body) || (params && params.text) || "");
    return '<aside class="td-callout td-callout-' + esc(variant) + '" style="background:' + p.bg + ';border-left:4px solid ' + p.border + ';color:' + p.text + ';padding:14px 16px;border-radius:6px;margin:18px 0">' +
      title + '<div>' + body + '</div></aside>';
  }

  function renderCTAButton(params) {
    var label = esc((params && params.label) || "Learn more");
    var href = esc(safeUrl((params && params.href) || (params && params.url) || "#"));
    var align = (params && params.align) || "left";
    var variant = (params && params.variant) || "primary";
    var style = "display:inline-block;padding:11px 22px;border-radius:8px;text-decoration:none;font-weight:600;";
    if (variant === "outline") {
      style += "border:2px solid #0f172a;color:#0f172a;background:transparent;";
    } else if (variant === "secondary") {
      style += "background:#e2e8f0;color:#0f172a;";
    } else {
      style += "background:#0f172a;color:#ffffff;";
    }
    var targetAttr = (params && params.target === "_blank") ? ' target="_blank" rel="noopener noreferrer"' : "";
    return '<div class="td-cta-wrap" style="text-align:' + esc(align) + ';margin:20px 0">' +
      '<a class="td-cta-btn" href="' + href + '"' + targetAttr + ' style="' + style + '">' + label + '</a></div>';
  }

  function markdownQuote(text, prefix) {
    return String(text || "").replace(/\r\n?/g, "\n").split("\n").map(function (line) {
      return prefix + line;
    }).join("\n");
  }

  function markdownSpeechBubble(params) {
    var speaker = String((params && params.speaker) || "Author").replace(/\s+/g, " ").trim() || "Author";
    var text = String((params && params.text) || "").replace(/\r\n?/g, "\n").trim();
    if (!text) return "";
    return "> **" + speaker + ":** " + text.replace(/\n/g, "\n> ");
  }

  function markdownCallout(params) {
    var title = String((params && params.title) || "Note").replace(/\s+/g, " ").trim();
    var body = String((params && (params.body || params.text)) || "").replace(/\r\n?/g, "\n").trim();
    if (!title && !body) return "";
    var lines = [];
    if (title) lines.push("> **" + title + "**");
    if (title && body) lines.push(">");
    if (body) lines.push(markdownQuote(body, "> "));
    return lines.join("\n");
  }

  function markdownCTAButton(params) {
    var label = String((params && params.label) || "Learn more").replace(/\s+/g, " ").trim() || "Learn more";
    var href = safeUrl((params && params.href) || (params && params.url) || "#");
    return "[" + label.replace(/\]/g, "\\]") + "](" + href + ")";
  }

  function markdownFAQItem(params) {
    var question = String((params && params.question) || "").replace(/\s+/g, " ").trim() || "Frequently asked question?";
    var answer = String((params && params.answer) || "").replace(/\r\n?/g, "\n").trim();
    var heading = "### " + question;
    return answer ? heading + "\n\n" + answer : heading;
  }

  function renderFAQItem(params, renderCtx) {
    var rawQuestion = String((params && params.question) || "").trim();
    var question = esc(rawQuestion || "Frequently asked question?");
    var rawAnswer = String((params && params.answer) || "");
    var answerHtml = ctx.renderMarkdown ? ctx.renderMarkdown(rawAnswer) : ('<p>' + esc(rawAnswer) + '</p>');
    var isOpen = params && (params.open === true || params.open === "true" || params.open === "1");
    var openAttr = isOpen ? " open" : "";
    var includeSchema = !(params && (params.schema === false || params.schema === "false" || params.schema === "0"));

    if (includeSchema && renderCtx && renderCtx.addJsonLd && renderCtx.post && rawQuestion && answerHtml) {
      renderCtx.addJsonLd({
        "@type": "FAQPage",
        "mainEntity": [
          {
            "@type": "Question",
            "name": rawQuestion,
            "acceptedAnswer": {
              "@type": "Answer",
              "text": answerHtml
            }
          }
        ]
      });
    }

    return '<details class="td-faq-item"' + openAttr + '>' +
      '<summary class="td-faq-summary">' + question + '</summary>' +
      '<div class="td-faq-answer">' + answerHtml + '</div>' +
      '</details>';
  }

  ctx.registerBlock("speech_bubble", "Speech Bubble", renderSpeechBubble, {
    icon: "💬",
    description: "Dialogue bubble with speaker name and optional avatar.",
    placeable: ["block", "slot"],
    markdown: markdownSpeechBubble,
    params: [
      { name: "speaker", label: "Speaker", type: "text", default: "Author" },
      { name: "text", label: "Message", type: "text", default: "Hello! Write dialogue text here." },
      {
        name: "side",
        label: "Position",
        type: "select",
        default: "left",
        options: [
          { value: "left", label: "Left" },
          { value: "right", label: "Right" }
        ]
      },
      { name: "avatar", label: "Avatar Image URL", type: "text", default: "", hint: "Optional (e.g. /uploads/... or https://...)" }
    ]
  });

  ctx.registerBlock("callout", "Callout Box", renderCallout, {
    icon: "💡",
    description: "Highlighted info, tip, warning, or danger callout box.",
    placeable: ["block", "slot"],
    markdown: markdownCallout,
    params: [
      {
        name: "variant",
        label: "Style",
        type: "select",
        default: "info",
        options: [
          { value: "info", label: "Info (Blue)" },
          { value: "tip", label: "Tip (Green)" },
          { value: "warning", label: "Warning (Amber)" },
          { value: "danger", label: "Danger (Red)" }
        ]
      },
      { name: "title", label: "Title", type: "text", default: "Note" },
      { name: "body", label: "Body Text", type: "text", default: "Write your callout message here." }
    ]
  });

  ctx.registerBlock("cta_button", "CTA Button", renderCTAButton, {
    icon: "🔘",
    description: "Styled call-to-action button link.",
    placeable: ["block", "slot"],
    markdown: markdownCTAButton,
    params: [
      { name: "label", label: "Button Label", type: "text", default: "Learn more" },
      { name: "href", label: "Link URL", type: "text", default: "https://example.com", hint: "Supports https://, http://, /path, or #anchor" },
      {
        name: "variant",
        label: "Style",
        type: "select",
        default: "primary",
        options: [
          { value: "primary", label: "Primary (Dark)" },
          { value: "secondary", label: "Secondary (Light)" },
          { value: "outline", label: "Outline" }
        ]
      },
      {
        name: "align",
        label: "Alignment",
        type: "select",
        default: "left",
        options: [
          { value: "left", label: "Left" },
          { value: "center", label: "Center" },
          { value: "right", label: "Right" }
        ]
      },
      {
        name: "target",
        label: "Open In",
        type: "select",
        default: "",
        options: [
          { value: "", label: "Same tab" },
          { value: "_blank", label: "New tab" }
        ]
      }
    ]
  });

  ctx.registerBlock("faq_item", "FAQ Accordion", renderFAQItem, {
    icon: "❓",
    description: "Collapsible FAQ item using standard HTML details/summary with Markdown answers and optional FAQPage JSON-LD.",
    placeable: ["block", "slot"],
    markdown: markdownFAQItem,
    params: [
      { name: "question", label: "Question", type: "text", default: "Frequently asked question?" },
      {
        name: "answer",
        label: "Answer (Markdown)",
        type: "textarea",
        default: "Write the answer here. Supports **bold**, [links](https://example.com), and bullet lists.",
        hint: "Supports Markdown: **bold**, *italic*, [links](https://...), `code`, and - lists."
      },
      { name: "open", label: "Open by default", type: "boolean", default: false },
      {
        name: "schema",
        label: "Output FAQPage JSON-LD",
        type: "boolean",
        default: true,
        hint: "Include this Q&A in the page's Schema.org FAQPage structured data."
      }
    ]
  });

  ctx.registerAdminMenu("Advanced Blocks");
  ctx.registerAdminRoute("GET", "/", function () {
    var previewSpeech = renderSpeechBubble({ speaker: "Author", text: "Type / in the Post or Page editor and choose Speech Bubble!", side: "left" });
    var previewCallout = renderCallout({ variant: "tip", title: "Tip", body: "Click the gear icon (⚙) on any inserted block to edit its parameters." });
    var previewCTA = renderCTAButton({ label: "Explore Documentation", href: "#", variant: "primary", align: "left" });
    var previewFAQ = renderFAQItem({
      question: "Can I use formatting inside FAQ answers?",
      answer: "Yes! Write **bold text**, [links](https://example.com), or lists:\n\n- Pure HTML `<details>` / `<summary>`\n- Zero frontend JavaScript required",
      open: true,
      schema: true
    });
    return '<!doctype html><html><head><meta charset="utf-8"><style>' +
      'body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff;max-width:760px}' +
      'h2{margin:0 0 8px;font-size:18px}h3{margin:22px 0 8px;font-size:14px;color:#334155}' +
      '.guide{background:#f8fafc;border:1px solid #e2e8f0;border-radius:8px;padding:14px 16px;font-size:13px;line-height:1.65;margin-bottom:20px}' +
      'code{background:#e2e8f0;padding:2px 6px;border-radius:4px;font-size:12px}' +
      '.card{border:1px solid #e2e8f0;border-radius:8px;padding:14px 16px;margin-bottom:14px}' +
      '.td-faq-item{border:1px solid #e2e8f0;border-radius:8px;margin:12px 0;background:#fff}' +
      '.td-faq-summary{padding:12px 16px;font-weight:600;cursor:pointer}' +
      '.td-faq-answer{padding:0 16px 14px;line-height:1.6;color:#334155}' +
      '.td-faq-answer p:first-child{margin-top:0}.td-faq-answer p:last-child{margin-bottom:0}' +
      '.meta{font-size:12px;color:#64748b;margin-top:6px}</style></head><body>' +
      '<h2>Advanced Blocks</h2>' +
      '<div class="guide"><strong>How to use in Posts &amp; Pages:</strong><br>' +
      '1. Open any Post or Page editor and type <code>/</code> on an empty line.<br>' +
      '2. Under <strong>Components</strong>, select <strong>💬 Speech Bubble</strong>, <strong>💡 Callout Box</strong>, <strong>🔘 CTA Button</strong>, or <strong>❓ FAQ Accordion</strong>.<br>' +
      '3. Click the <strong>⚙</strong> button on the inserted block to customize its text, Markdown, style, and links. All blocks also appear in the public <code>.md</code> export.</div>' +
      '<h3>Live Previews</h3>' +
      '<div class="card"><strong>💬 Speech Bubble</strong> (<code>speech_bubble</code>)' + previewSpeech +
      '<div class="meta">Params: <code>speaker</code>, <code>text</code>, <code>side</code>, <code>avatar</code></div></div>' +
      '<div class="card"><strong>💡 Callout Box</strong> (<code>callout</code>)' + previewCallout +
      '<div class="meta">Params: <code>variant</code> (info/tip/warning/danger), <code>title</code>, <code>body</code></div></div>' +
      '<div class="card"><strong>🔘 CTA Button</strong> (<code>cta_button</code>)' + previewCTA +
      '<div class="meta">Params: <code>label</code>, <code>href</code>, <code>variant</code>, <code>align</code>, <code>target</code></div></div>' +
      '<div class="card"><strong>❓ FAQ Accordion</strong> (<code>faq_item</code>)' + previewFAQ +
      '<div class="meta">Params: <code>question</code>, <code>answer</code> (Markdown), <code>open</code>, <code>schema</code> (FAQPage JSON-LD)</div></div>' +
      '</body></html>';
  });
}
