(function () {
  var prefix = "post:";
  var pageSize = 100;

  function record(event) {
    var eventPrefix = prefix + event.id + ":";
    var key = eventPrefix + String(event.version).padStart(20, "0");
    var versions = ctx.kv.list({ prefix: eventPrefix, reverse: true, limit: 1 });
    if (versions.length && versions[0].key >= key) return;
    var entry = { status: event.status };
    if (event.status !== "deleted" && event.status !== "trash") {
      entry.group = event.translation_group_id;
      entry.locale = event.locale;
      entry.slug = event.slug;
    }
    ctx.kv.set(key, entry);
    // Keep the newest version even when another worker writes at the same time.
    var stored = ctx.kv.list({ prefix: eventPrefix, reverse: true, limit: 100 });
    stored.slice(1).forEach(function (item) { ctx.kv.delete(item.key); });
  }

  function postPrefix(key) {
    return key.slice(0, key.lastIndexOf(":") + 1);
  }

  ctx.on("post.saved", record);
  ctx.on("post.deleted", record);
  ctx.registerAdminMenu("Translation Progress");
  ctx.registerAdminRoute("GET", "/", function (req) {
    var cursor = req.query.cursor || "";
    var entries = ctx.kv.list({ prefix: prefix, cursor: cursor, reverse: true, limit: pageSize + 1 });
    var groups = Object.create(null);
    var lastPost = "";
    entries.slice(0, pageSize).forEach(function (entry) {
      var currentPost = postPrefix(entry.key);
      if (currentPost === lastPost) return;
      lastPost = currentPost;
      var post = JSON.parse(entry.value);
      if (post.group) (groups[post.group] || (groups[post.group] = [])).push(post);
    });

    var esc = ctx.escapeHtml;
    function label(key) { return esc(req.t(key)); }
    var h = '<!doctype html><html lang="' + esc(req.locale) + '"><meta charset="utf-8">' +
      '<meta name="viewport" content="width=device-width, initial-scale=1">' +
      '<title>' + label("heading") + '</title><body><main><h1>' + label("heading") +
      '</h1><p>' + label("coverage") + '</p>';
    var groupIDs = Object.keys(groups).sort();
    if (groupIDs.length === 0) h += '<p>' + label("empty") + '</p>';
    groupIDs.forEach(function (groupID) {
      h += '<table><caption><code>' + esc(groupID) + '</code></caption><thead><tr><th scope="col">' +
        label("locale") + '</th><th scope="col">' + label("slug") + '</th><th scope="col">' +
        label("status") + '</th></tr></thead><tbody>';
      groups[groupID].sort(function (a, b) { return a.locale.localeCompare(b.locale); }).forEach(function (post) {
        h += '<tr><td>' + esc(post.locale) + '</td><td>' + esc(post.slug) + '</td><td>' +
          label("status." + post.status) + '</td></tr>';
      });
      h += '</tbody></table>';
    });
    if (cursor) h += '<p><a href="?">' + label("first") + '</a></p>';
    if (entries.length > pageSize) {
      h += '<p><a href="?cursor=' + esc(encodeURIComponent(lastPost)) + '">' +
        label("next") + '</a></p>';
    }
    return { headers: { "Cache-Control": "private, no-store" }, body: h + '</main></body></html>' };
  });
})();
