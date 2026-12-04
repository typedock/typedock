(function (root, factory) {
  var api = factory();
  if (typeof module !== 'undefined' && module.exports) {
    module.exports = api;
  }
  if (root) {
    root.TypeDockTagPicker = api;
  }
})(typeof window !== 'undefined' ? window : globalThis, function () {
  function normalizeTagName(raw) {
    return String(raw || '')
      .trim()
      .replace(/^[#＃]+/, '')
      .trim();
  }

  function escapeHtml(str) {
    return String(str || '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;');
  }

  function initTagPicker(rootEl, initialTags, opts) {
    if (!rootEl) return null;
    opts = opts || {};

    var canCreate = opts.canCreate !== undefined ? !!opts.canCreate : rootEl.dataset.canCreate === '1';
    var popularLimit = opts.popularLimit || 12;
    var labels = {
      popular: opts.popularLabel || rootEl.dataset.popularLabel || 'Popular tags',
      showAll: opts.showAllLabel || rootEl.dataset.showAllLabel || 'Show all tags',
      createFmt: opts.createFmt || rootEl.dataset.createFmt || 'Create "%s" as a new tag',
      newBadge: opts.newBadge || rootEl.dataset.newBadge || 'NEW',
      emptyMatch: opts.emptyMatch || rootEl.dataset.emptyMatch || 'No matching tags.',
    };

    var catalog = Array.isArray(initialTags)
      ? initialTags.map(function (t) {
          return {
            id: String(t.id || ''),
            name: String(t.name || ''),
            slug: String(t.slug || ''),
            postCount: Number(t.postCount || 0),
            selected: !!t.selected,
          };
        })
      : [];

    var selectedIds = new Set();
    catalog.forEach(function (t) {
      if (t.selected && t.id) selectedIds.add(t.id);
    });
    // Pending new tags (created on form submit via new_tags[])
    var pendingNew = [];

    var inputsWrap = rootEl.querySelector('.td-tag-inputs');
    var chipsWrap = rootEl.querySelector('.td-tag-chips');
    var inputEl = rootEl.querySelector('.td-tag-input');
    var dropdownEl = rootEl.querySelector('.td-tag-dropdown');
    var popularEl = rootEl.querySelector('.td-tag-popular');
    var allDetailsEl = rootEl.querySelector('.td-tag-all');
    var allSummaryEl = rootEl.querySelector('.td-tag-all-summary');
    var allListEl = rootEl.querySelector('.td-tag-all-list');
    var countEl = opts.countEl || document.getElementById('td-tags-count');

    var activeIndex = -1;
    var currentOptions = [];

    function findExistingByName(name) {
      var lower = name.toLowerCase();
      for (var i = 0; i < catalog.length; i++) {
        if (catalog[i].name.trim().toLowerCase() === lower) return catalog[i];
      }
      return null;
    }

    function hasPendingName(name) {
      var lower = name.toLowerCase();
      return pendingNew.some(function (n) {
        return n.toLowerCase() === lower;
      });
    }

    function selectExisting(id) {
      if (!id) return false;
      if (selectedIds.has(id)) return false;
      selectedIds.add(id);
      render();
      return true;
    }

    function deselectExisting(id) {
      if (!selectedIds.has(id)) return false;
      selectedIds.delete(id);
      render();
      return true;
    }

    function addTagByText(rawText) {
      var name = normalizeTagName(rawText);
      if (!name) return false;
      if (name.length > 100) name = name.slice(0, 100).trim();
      if (!name) return false;

      var existing = findExistingByName(name);
      if (existing) {
        return selectExisting(existing.id);
      }
      if (!canCreate) return false;
      if (hasPendingName(name)) return false;

      pendingNew.push(name);
      render();
      return true;
    }

    function removePending(name) {
      var lower = name.toLowerCase();
      var next = pendingNew.filter(function (n) {
        return n.toLowerCase() !== lower;
      });
      if (next.length === pendingNew.length) return false;
      pendingNew = next;
      render();
      return true;
    }

    function commitMultiple(rawText) {
      var parts = String(rawText || '').split(/[,、，]/);
      var changed = false;
      for (var i = 0; i < parts.length; i++) {
        if (addTagByText(parts[i])) changed = true;
      }
      return changed;
    }

    function buildOptions(query) {
      var q = normalizeTagName(query);
      var qLower = q.toLowerCase();
      var matches = [];

      for (var i = 0; i < catalog.length; i++) {
        var t = catalog[i];
        if (selectedIds.has(t.id)) continue;
        if (
          !qLower ||
          t.name.toLowerCase().indexOf(qLower) !== -1 ||
          t.slug.toLowerCase().indexOf(qLower) !== -1
        ) {
          matches.push({ type: 'existing', tag: t });
        }
      }

      // Prioritize prefix matches and higher postCount when searching
      matches.sort(function (a, b) {
        if (qLower) {
          var aStarts = a.tag.name.toLowerCase().indexOf(qLower) === 0 ? 0 : 1;
          var bStarts = b.tag.name.toLowerCase().indexOf(qLower) === 0 ? 0 : 1;
          if (aStarts !== bStarts) return aStarts - bStarts;
        }
        if (b.tag.postCount !== a.tag.postCount) return b.tag.postCount - a.tag.postCount;
        return a.tag.name.localeCompare(b.tag.name);
      });

      var limited = matches.slice(0, 30);

      if (q && canCreate && !/[,、，]/.test(q) && !findExistingByName(q) && !hasPendingName(q)) {
        limited.push({ type: 'create', name: q });
      }
      return limited;
    }

    function renderDropdown(open) {
      if (!dropdownEl) return;
      if (!open) {
        dropdownEl.hidden = true;
        currentOptions = [];
        activeIndex = -1;
        return;
      }
      var query = inputEl ? inputEl.value : '';
      currentOptions = buildOptions(query);
      if (activeIndex >= currentOptions.length) {
        activeIndex = currentOptions.length - 1;
      }
      if (activeIndex < 0 && currentOptions.length > 0) {
        activeIndex = 0;
      }

      if (currentOptions.length === 0) {
        if (normalizeTagName(query)) {
          dropdownEl.innerHTML =
            '<div class="td-tag-dropdown-empty">' + escapeHtml(labels.emptyMatch) + '</div>';
          dropdownEl.hidden = false;
        } else {
          dropdownEl.hidden = true;
        }
        return;
      }

      var html = '';
      for (var i = 0; i < currentOptions.length; i++) {
        var opt = currentOptions[i];
        var activeCls = i === activeIndex ? ' is-active' : '';
        if (opt.type === 'existing') {
          var countBadge =
            opt.tag.postCount > 0
              ? '<span class="td-tag-opt-count">' + opt.tag.postCount + '</span>'
              : '';
          html +=
            '<button type="button" class="td-tag-option' +
            activeCls +
            '" data-opt-index="' +
            i +
            '">' +
            '<span class="td-tag-opt-name">#' +
            escapeHtml(opt.tag.name) +
            '</span>' +
            '<span class="td-tag-opt-meta">' +
            (opt.tag.slug && opt.tag.slug !== opt.tag.name.toLowerCase()
              ? '<span class="td-tag-opt-slug">' + escapeHtml(opt.tag.slug) + '</span>'
              : '') +
            countBadge +
            '</span>' +
            '</button>';
        } else {
          var createLabel = labels.createFmt.replace('%s', opt.name);
          html +=
            '<button type="button" class="td-tag-option td-tag-option--create' +
            activeCls +
            '" data-opt-index="' +
            i +
            '">' +
            '<span>＋ ' +
            escapeHtml(createLabel) +
            '</span>' +
            '</button>';
        }
      }
      dropdownEl.innerHTML = html;
      dropdownEl.hidden = false;
    }

    function selectOption(index) {
      var opt = currentOptions[index];
      if (!opt) return false;
      if (opt.type === 'existing') {
        selectExisting(opt.tag.id);
      } else if (opt.type === 'create') {
        commitMultiple(opt.name);
      }
      if (inputEl) {
        inputEl.value = '';
        inputEl.focus();
      }
      renderDropdown(false);
      return true;
    }

    function renderInputs() {
      if (!inputsWrap) return;
      var html = '';
      selectedIds.forEach(function (id) {
        html += '<input type="hidden" name="tag_ids[]" value="' + escapeHtml(id) + '">';
      });
      for (var i = 0; i < pendingNew.length; i++) {
        html += '<input type="hidden" name="new_tags[]" value="' + escapeHtml(pendingNew[i]) + '">';
      }
      inputsWrap.innerHTML = html;
    }

    function renderChips() {
      if (!chipsWrap) return;
      var byId = {};
      catalog.forEach(function (t) {
        byId[t.id] = t;
      });
      var html = '';
      selectedIds.forEach(function (id) {
        var t = byId[id];
        if (!t) return;
        html +=
          '<span class="td-tag-chip" data-tag-id="' +
          escapeHtml(t.id) +
          '">#' +
          escapeHtml(t.name) +
          '<button type="button" class="td-tag-chip-remove" data-remove-id="' +
          escapeHtml(t.id) +
          '" aria-label="Remove ' +
          escapeHtml(t.name) +
          '">×</button></span>';
      });
      for (var i = 0; i < pendingNew.length; i++) {
        var name = pendingNew[i];
        html +=
          '<span class="td-tag-chip td-tag-chip--new" data-new-tag="' +
          escapeHtml(name) +
          '">#' +
          escapeHtml(name) +
          '<em class="td-tag-chip-badge">' +
          escapeHtml(labels.newBadge) +
          '</em>' +
          '<button type="button" class="td-tag-chip-remove" data-remove-new="' +
          escapeHtml(name) +
          '" aria-label="Remove ' +
          escapeHtml(name) +
          '">×</button></span>';
      }
      chipsWrap.innerHTML = html;
    }

    function renderPopular() {
      if (!popularEl) return;
      if (catalog.length === 0) {
        popularEl.hidden = true;
        return;
      }
      var ranked = catalog.slice().sort(function (a, b) {
        if (b.postCount !== a.postCount) return b.postCount - a.postCount;
        return a.name.localeCompare(b.name);
      });
      var top = ranked.slice(0, popularLimit).filter(function (t) {
        return !selectedIds.has(t.id);
      });
      if (top.length === 0) {
        popularEl.hidden = true;
        return;
      }
      var html = '<span class="td-tag-popular-label">' + escapeHtml(labels.popular) + ':</span>';
      for (var i = 0; i < top.length; i++) {
        html +=
          '<button type="button" class="td-tag-quick-btn" data-add-id="' +
          escapeHtml(top[i].id) +
          '">+ #' +
          escapeHtml(top[i].name) +
          '</button>';
      }
      popularEl.innerHTML = html;
      popularEl.hidden = false;
    }

    function renderAllTags() {
      if (!allDetailsEl || !allSummaryEl || !allListEl) return;
      if (catalog.length <= popularLimit) {
        allDetailsEl.hidden = true;
        return;
      }
      allDetailsEl.hidden = false;
      allSummaryEl.textContent = labels.showAll + ' (' + catalog.length + ')';
      var html = '';
      for (var i = 0; i < catalog.length; i++) {
        var t = catalog[i];
        var isSel = selectedIds.has(t.id);
        html +=
          '<button type="button" class="td-tag-all-item' +
          (isSel ? ' is-selected' : '') +
          '" data-toggle-id="' +
          escapeHtml(t.id) +
          '" aria-pressed="' +
          (isSel ? 'true' : 'false') +
          '">#' +
          escapeHtml(t.name) +
          (t.postCount > 0 ? ' <span class="td-tag-opt-count">' + t.postCount + '</span>' : '') +
          '</button>';
      }
      allListEl.innerHTML = html;
    }

    function renderCount() {
      if (!countEl) return;
      var total = selectedIds.size + pendingNew.length;
      countEl.textContent = total > 0 ? '(' + total + ')' : '';
    }

    function render() {
      renderInputs();
      renderChips();
      renderPopular();
      renderAllTags();
      renderCount();
    }

    // Event wiring
    if (chipsWrap) {
      chipsWrap.addEventListener('click', function (e) {
        var btn = e.target.closest('button.td-tag-chip-remove');
        if (!btn) return;
        if (btn.dataset.removeId) {
          deselectExisting(btn.dataset.removeId);
        } else if (btn.dataset.removeNew) {
          removePending(btn.dataset.removeNew);
        }
      });
    }

    if (popularEl) {
      popularEl.addEventListener('click', function (e) {
        var btn = e.target.closest('button[data-add-id]');
        if (!btn) return;
        selectExisting(btn.dataset.addId);
      });
    }

    if (allListEl) {
      allListEl.addEventListener('click', function (e) {
        var btn = e.target.closest('button[data-toggle-id]');
        if (!btn) return;
        var id = btn.dataset.toggleId;
        if (selectedIds.has(id)) deselectExisting(id);
        else selectExisting(id);
      });
    }

    if (dropdownEl) {
      dropdownEl.addEventListener('mousedown', function (e) {
        e.preventDefault();
      });
      dropdownEl.addEventListener('click', function (e) {
        var btn = e.target.closest('button[data-opt-index]');
        if (!btn) return;
        selectOption(Number(btn.dataset.optIndex));
      });
    }

    if (inputEl) {
      inputEl.addEventListener('focus', function () {
        if (catalog.length > 0 || normalizeTagName(inputEl.value)) {
          renderDropdown(true);
        }
      });

      inputEl.addEventListener('input', function () {
        activeIndex = 0;
        renderDropdown(true);
      });

      inputEl.addEventListener('blur', function () {
        setTimeout(function () {
          renderDropdown(false);
        }, 120);
      });

      inputEl.addEventListener('paste', function (e) {
        var pasted = e.clipboardData && e.clipboardData.getData('text/plain');
        if (pasted && /[,、，]/.test(pasted)) {
          e.preventDefault();
          var combined = (inputEl.value ? inputEl.value + ',' : '') + pasted;
          commitMultiple(combined);
          inputEl.value = '';
          renderDropdown(false);
        }
      });

      inputEl.addEventListener('keydown', function (e) {
        if (e.isComposing || e.keyCode === 229) return;

        if (e.key === 'ArrowDown') {
          if (dropdownEl && dropdownEl.hidden) {
            renderDropdown(true);
          }
          if (currentOptions.length > 0) {
            e.preventDefault();
            activeIndex = (activeIndex + 1) % currentOptions.length;
            renderDropdown(true);
          }
        } else if (e.key === 'ArrowUp') {
          if (currentOptions.length > 0) {
            e.preventDefault();
            activeIndex = (activeIndex - 1 + currentOptions.length) % currentOptions.length;
            renderDropdown(true);
          }
        } else if (e.key === 'Enter') {
          e.preventDefault();
          if (/[,、，]/.test(inputEl.value)) {
            commitMultiple(inputEl.value);
            inputEl.value = '';
            renderDropdown(false);
          } else if (dropdownEl && !dropdownEl.hidden && activeIndex >= 0 && currentOptions[activeIndex]) {
            selectOption(activeIndex);
          } else if (normalizeTagName(inputEl.value)) {
            commitMultiple(inputEl.value);
            inputEl.value = '';
            renderDropdown(false);
          }
        } else if (e.key === ',') {
          e.preventDefault();
          if (normalizeTagName(inputEl.value)) {
            commitMultiple(inputEl.value);
            inputEl.value = '';
            renderDropdown(false);
          }
        } else if (e.key === 'Escape') {
          renderDropdown(false);
        } else if (e.key === 'Backspace' && inputEl.value === '') {
          if (pendingNew.length > 0) {
            pendingNew.pop();
            render();
          } else if (selectedIds.size > 0) {
            var lastId = null;
            selectedIds.forEach(function (id) {
              lastId = id;
            });
            if (lastId) deselectExisting(lastId);
          }
        }
      });
    }

    var form = rootEl.closest('form');
    if (form && inputEl) {
      form.addEventListener('submit', function () {
        if (normalizeTagName(inputEl.value)) {
          commitMultiple(inputEl.value);
          inputEl.value = '';
        }
      });
    }

    render();

    return {
      getSelectedIds: function () {
        return Array.from(selectedIds);
      },
      getPendingNew: function () {
        return pendingNew.slice();
      },
      addTagByText: addTagByText,
    };
  }

  function autoInit() {
    if (typeof document === 'undefined') return;
    var rootEl = document.getElementById('td-tag-picker');
    var dataEl = document.getElementById('td-tags-data');
    if (!rootEl) return;
    var tags = [];
    if (dataEl && dataEl.textContent) {
      try {
        tags = JSON.parse(dataEl.textContent);
      } catch (_) {
        tags = [];
      }
    }
    initTagPicker(rootEl, tags);
  }

  if (typeof document !== 'undefined') {
    if (document.readyState === 'loading') {
      document.addEventListener('DOMContentLoaded', autoInit);
    } else {
      autoInit();
    }
  }

  return { initTagPicker: initTagPicker, normalizeTagName: normalizeTagName };
});
