// TypeDock Bundled Plugin: GitHub Docs External Source Provider
// Registers the "github_docs" External Source v2 provider (collection mode).

function boot(ctx) {
  ctx.registerSourceProvider("github_docs", {
    label: "GitHub Docs (Markdown)",
    description: "Fetches Markdown documentation trees from a GitHub repository via the GitHub API.",
    mode: "collection",
    configSchema: [
      {
        key: "repo",
        label: "Repository (owner/repo)",
        type: "text",
        required: true,
        placeholder: "typedock/typedock",
        help: "GitHub repository in owner/repo format."
      },
      {
        key: "branch",
        label: "Branch / Ref",
        type: "text",
        default: "main",
        placeholder: "main",
        help: "Git branch, tag, or commit SHA (defaults to main)."
      },
      {
        key: "path",
        label: "Docs Directory",
        type: "text",
        default: "docs",
        placeholder: "docs",
        help: "Subdirectory containing Markdown files (leave blank for repository root)."
      },
      {
        key: "api_base",
        label: "GitHub API Base URL",
        type: "url",
        placeholder: "https://api.github.com",
        help: "Optional override for GitHub Enterprise or custom proxies."
      }
    ],
    credentialSchema: [
      {
        key: "token",
        label: "Personal Access Token",
        type: "password",
        placeholder: "ghp_... (optional for public repos)",
        help: "Recommended to increase GitHub API rate limits or access private repositories."
      }
    ],
    fetchList: function (api) {
      var cfg = resolveConfig(api);
      var headers = authHeaders(api);
      var entries = [];

      // 1. Prefer Git Trees API (recursive) so nested documentation hierarchies load in 1 request.
      try {
        var treeURL = cfg.apiBase + "/repos/" + cfg.repo + "/git/trees/" + encodeURIComponent(cfg.branch) + "?recursive=1";
        var resp = api.fetch(treeURL, headers);
        var data = resp.json();
        if (data && Array.isArray(data.tree)) {
          for (var i = 0; i < data.tree.length; i++) {
            var node = data.tree[i];
            if (!node || node.type !== "blob" || !node.path) continue;
            if (!isMarkdownPath(node.path)) continue;
            if (cfg.dirPrefix !== "" && node.path.indexOf(cfg.dirPrefix) !== 0) continue;
            entries.push({
              repoPath: node.path,
              htmlURL: "https://github.com/" + cfg.repo + "/blob/" + cfg.branch + "/" + node.path
            });
          }
        }
      } catch (e) {
        // Fallback to single-directory Contents API
        var contentsPath = cfg.dirPath ? ("/" + cfg.dirPath) : "";
        var contentsURL = cfg.apiBase + "/repos/" + cfg.repo + "/contents" + contentsPath + "?ref=" + encodeURIComponent(cfg.branch);
        var cResp = api.fetch(contentsURL, headers);
        var cData = cResp.json();
        if (Array.isArray(cData)) {
          for (var j = 0; j < cData.length; j++) {
            var f = cData[j];
            if (!f || f.type !== "file" || !isMarkdownPath(f.name || f.path)) continue;
            entries.push({
              repoPath: f.path,
              htmlURL: f.html_url || ("https://github.com/" + cfg.repo + "/blob/" + cfg.branch + "/" + f.path)
            });
          }
        }
      }

      var items = [];
      for (var k = 0; k < entries.length; k++) {
        var entry = entries[k];
        var rel = cfg.dirPrefix !== "" && entry.repoPath.indexOf(cfg.dirPrefix) === 0
          ? entry.repoPath.slice(cfg.dirPrefix.length)
          : entry.repoPath;
        var itemPath = stripMarkdownExt(rel);
        var normalized = normalizeDocPath(itemPath);
        var group = extractGroup(normalized);
        var fileSlug = lastSegment(normalized);

        items.push({
          id: entry.repoPath,
          slug: fileSlug,
          path: normalized,
          title: humanizeSegment(fileSlug === "index" ? (group || cfg.repo) : fileSlug),
          url: entry.htmlURL,
          group: group,
          group_label: group ? humanizeSegment(lastSegment(group)) : "",
          order: extractOrderPrefix(fileSlug),
          raw: { repo_path: entry.repoPath }
        });
      }

      return {
        items: items,
        total: items.length
      };
    },
    fetchDetail: function (api, itemPath) {
      var cfg = resolveConfig(api);
      var headers = authHeaders(api);
      var clean = trimSlashes(itemPath || "");
      var candidates = [];

      if (clean === "" || clean === "index") {
        candidates.push("index.md");
        candidates.push("README.md");
      } else {
        candidates.push(clean + ".md");
        candidates.push(clean + "/index.md");
        candidates.push(clean + "/README.md");
      }

      var fileDTO = null;
      var lastErr = null;
      for (var i = 0; i < candidates.length; i++) {
        var repoPath = cfg.dirPath ? (cfg.dirPath + "/" + candidates[i]) : candidates[i];
        var url = cfg.apiBase + "/repos/" + cfg.repo + "/contents/" + encodePathSegments(repoPath) + "?ref=" + encodeURIComponent(cfg.branch);
        try {
          var resp = api.fetch(url, headers);
          var parsed = resp.json();
          if (parsed && typeof parsed.content === "string") {
            fileDTO = parsed;
            break;
          }
        } catch (err) {
          lastErr = err;
        }
      }

      if (!fileDTO) {
        if (lastErr && String(lastErr).indexOf("404") === -1) {
          throw lastErr;
        }
        return null;
      }

      var rawText = fileDTO.content;
      if (fileDTO.encoding === "base64") {
        rawText = api.base64Decode(fileDTO.content);
      }

      var parsedDoc = parseFrontmatter(rawText);
      var fm = parsedDoc.meta;
      var mdBody = parsedDoc.body;

      var normalizedPath = clean === "" ? "index" : clean;
      var group = fm.group || extractGroup(normalizedPath);
      var fileSlug = lastSegment(normalizedPath);
      var title = fm.title || extractFirstHeading(mdBody) || humanizeSegment(fileSlug === "index" ? (group || cfg.repo) : fileSlug);
      var excerpt = fm.description || fm.excerpt || extractFirstParagraph(mdBody);
      var publicMount = api.publicMountPath || (api.mountPath ? ((api.basePath || "") + api.mountPath) : "");
      var rewrittenMD = rewriteRelativeMarkdownLinks(mdBody, publicMount, normalizedPath);

      return {
        id: fileDTO.path || normalizedPath,
        slug: fileSlug,
        path: normalizedPath,
        title: title,
        excerpt: excerpt,
        body_html: api.renderMarkdown(rewrittenMD),
        markdown: mdBody,
        url: fileDTO.html_url || ("https://github.com/" + cfg.repo + "/blob/" + cfg.branch + "/" + (fileDTO.path || "")),
        author: fm.author || "",
        published_at: fm.published_at || fm.date || "",
        updated_at: fm.updated_at || "",
        group: group,
        group_label: fm.group_label || (group ? humanizeSegment(lastSegment(group)) : ""),
        order: fm.order ? parseInt(fm.order, 10) || 0 : extractOrderPrefix(fileSlug),
        tags: fm.tags || [],
        meta: fm
      };
    }
  });
}

function resolveConfig(api) {
  var cfg = api.config || {};
  var repo = trimSlashes(cfg.repo || "");
  if (!repo) {
    throw new Error("github_docs requires config.repo (owner/repo)");
  }
  var branch = (cfg.branch || "main").trim() || "main";
  var dirPath = trimSlashes(cfg.path !== undefined ? cfg.path : "docs");
  var apiBase = (cfg.api_base || "https://api.github.com").replace(/\/+$/, "");
  return {
    repo: repo,
    branch: branch,
    dirPath: dirPath,
    dirPrefix: dirPath ? (dirPath + "/") : "",
    apiBase: apiBase
  };
}

function authHeaders(api) {
  var h = {
    "Accept": "application/vnd.github+json"
  };
  var tok = api.credentials && api.credentials.token ? String(api.credentials.token).trim() : "";
  if (tok) {
    h["Authorization"] = "Bearer " + tok;
  }
  return h;
}

function trimSlashes(s) {
  return String(s || "").trim().replace(/^\/+|\/+$/g, "");
}

function encodePathSegments(p) {
  var parts = trimSlashes(p).split("/");
  var out = [];
  for (var i = 0; i < parts.length; i++) {
    out.push(encodeURIComponent(parts[i]));
  }
  return out.join("/");
}

function isMarkdownPath(p) {
  return /\.md$/i.test(String(p || ""));
}

function stripMarkdownExt(p) {
  return String(p || "").replace(/\.md$/i, "");
}

function normalizeDocPath(p) {
  var clean = trimSlashes(p);
  if (/^(readme|index)$/i.test(clean)) {
    return "index";
  }
  return clean;
}

function extractGroup(p) {
  var clean = trimSlashes(p);
  var idx = clean.lastIndexOf("/");
  if (idx <= 0) return "";
  return clean.slice(0, idx);
}

function lastSegment(p) {
  var clean = trimSlashes(p);
  var idx = clean.lastIndexOf("/");
  return idx >= 0 ? clean.slice(idx + 1) : clean;
}

function extractOrderPrefix(seg) {
  var m = /^(\d+)[-_]/.exec(String(seg || ""));
  return m ? parseInt(m[1], 10) : 0;
}

function humanizeSegment(seg) {
  var s = String(seg || "").replace(/^\d+[-_]/, "").replace(/[-_]+/g, " ").trim();
  if (!s) return "";
  return s.replace(/\b\w/g, function (c) { return c.toUpperCase(); });
}

function parseFrontmatter(text) {
  var raw = String(text || "").replace(/\r\n/g, "\n");
  var meta = {};
  if (raw.indexOf("---\n") !== 0) {
    return { meta: meta, body: raw };
  }
  var endIdx = raw.indexOf("\n---", 4);
  if (endIdx === -1) {
    return { meta: meta, body: raw };
  }
  var block = raw.slice(4, endIdx);
  var body = raw.slice(endIdx + 4).replace(/^\n+/, "");
  var lines = block.split("\n");
  for (var i = 0; i < lines.length; i++) {
    var line = lines[i].trim();
    if (!line || line.charAt(0) === "#") continue;
    var sep = line.indexOf(":");
    if (sep <= 0) continue;
    var key = line.slice(0, sep).trim();
    var val = line.slice(sep + 1).trim();
    if (key === "tags" && val.charAt(0) === "[" && val.charAt(val.length - 1) === "]") {
      var inner = val.slice(1, -1);
      var list = inner.split(",");
      var tags = [];
      for (var t = 0; t < list.length; t++) {
        var tag = unquote(list[t].trim());
        if (tag) tags.push(tag);
      }
      meta.tags = tags;
    } else {
      meta[key] = unquote(val);
    }
  }
  return { meta: meta, body: body };
}

function unquote(s) {
  if ((s.charAt(0) === '"' && s.charAt(s.length - 1) === '"') ||
      (s.charAt(0) === "'" && s.charAt(s.length - 1) === "'")) {
    return s.slice(1, -1);
  }
  return s;
}

function extractFirstHeading(md) {
  var m = /^#\s+(.+)$/m.exec(String(md || ""));
  return m ? m[1].trim() : "";
}

function extractFirstParagraph(md) {
  var lines = String(md || "").split("\n");
  for (var i = 0; i < lines.length; i++) {
    var line = lines[i].trim();
    if (!line || line.charAt(0) === "#" || line.charAt(0) === ">" || line.indexOf("```") === 0) continue;
    return line.length > 180 ? line.slice(0, 180) + "..." : line;
  }
  return "";
}

function rewriteRelativeMarkdownLinks(md, mountPath, currentPath) {
  if (!mountPath) return md;
  var base = mountPath.replace(/\/+$/, "");
  var currentDir = extractGroup(currentPath === "index" ? "" : currentPath);

  return String(md || "").replace(/\]\(([^)\s]+)\)/g, function (match, href) {
    if (!href || /^(https?:|mailto:|tel:|#|\/)/i.test(href)) {
      return match;
    }
    var hashIdx = href.indexOf("#");
    var pathPart = hashIdx >= 0 ? href.slice(0, hashIdx) : href;
    var hashPart = hashIdx >= 0 ? href.slice(hashIdx) : "";
    if (!/\.md$/i.test(pathPart)) {
      return match;
    }
    var stripped = pathPart.replace(/\.md$/i, "");
    var resolved = resolveRelativePath(currentDir, stripped);
    if (resolved === "" || resolved === "index" || /^readme$/i.test(resolved)) {
      return "](" + base + hashPart + ")";
    }
    return "](" + base + "/" + resolved + hashPart + ")";
  });
}

function resolveRelativePath(baseDir, rel) {
  var parts = baseDir ? baseDir.split("/") : [];
  var relParts = String(rel || "").split("/");
  for (var i = 0; i < relParts.length; i++) {
    var seg = relParts[i];
    if (!seg || seg === ".") continue;
    if (seg === "..") {
      if (parts.length > 0) parts.pop();
    } else {
      parts.push(seg);
    }
  }
  return parts.join("/");
}
