// TypeDock Admin JS (minimal)
document.addEventListener('DOMContentLoaded', function () {
    // Copy-to-clipboard buttons. We reuse the same class for "Copy URL" and
    // "Copy ID" so the label on restore comes from the button itself, not a
    // hardcoded string.
    document.querySelectorAll('.copy-url-btn').forEach(function (btn) {
        var originalLabel = btn.textContent;
        btn.addEventListener('click', function () {
            navigator.clipboard.writeText(btn.dataset.url).then(function () {
                var uploadArea = document.getElementById('media-upload-area');
                btn.textContent = btn.dataset.copiedLabel
                    || (uploadArea && uploadArea.dataset.copiedLabel)
                    || 'Copied';
                setTimeout(function () { btn.textContent = originalLabel; }, 2000);
            });
        });
    });

    // Auto-slug from title
    var titleInput = document.getElementById('post-title');
    var slugInput  = document.getElementById('post-slug');
    if (titleInput && slugInput && slugInput.value === '') {
        titleInput.addEventListener('input', function () {
            // Mirrors SlugValidator::titleToSlug(): base letters and digits
            // from any script survive, everything else is a separator. `\w`
            // used to erase a Japanese title down to nothing here, so the
            // field stayed empty and the server fell back to a timestamp.
            //
            // No \p{M}: combining marks are refused server-side, because
            // nothing normalises Unicode and the decomposed form of a
            // character would become a second row answering the same URL.
            // The invisible Hangul fillers are dropped for the same reason
            // SlugValidator names them — they are letters that show nothing.
            slugInput.value = titleInput.value
                .toLowerCase()
                .replace(/[\u115F\u1160\u3164\uFFA0]+/g, '')
                .replace(/[^\p{L}\p{N}\s-]+/gu, '')
                .replace(/[\s_]+/g, '-')
                .replace(/^-+|-+$/g, '')
                .substring(0, 100);
        });
    }

    // Tabs — public API for plugin admin pages.
    //
    //   <div data-tabs>
    //     <div class="tabs">
    //       <button class="tab is-active" data-tab-target="general">General</button>
    //       <button class="tab"           data-tab-target="advanced">Advanced</button>
    //     </div>
    //     <div class="tab-panel is-active" data-tab-panel="general">…</div>
    //     <div class="tab-panel"           data-tab-panel="advanced">…</div>
    //   </div>
    //
    // Scoped to each [data-tabs] so multiple tab groups on one page don't
    // cross-talk. If [data-tab-remember="key"] is set, the last-active tab
    // is persisted in localStorage under that key.
    document.querySelectorAll('[data-tabs]').forEach(function (root) {
        var storageKey = root.getAttribute('data-tab-remember');
        var targets = root.querySelectorAll('[data-tab-target]');
        var panels  = root.querySelectorAll('[data-tab-panel]');

        function activate(name) {
            targets.forEach(function (t) {
                t.classList.toggle('is-active', t.getAttribute('data-tab-target') === name);
            });
            panels.forEach(function (p) {
                p.classList.toggle('is-active', p.getAttribute('data-tab-panel') === name);
            });
            if (storageKey) {
                try { localStorage.setItem('td:tab:' + storageKey, name); } catch (e) {}
            }
        }

        targets.forEach(function (t) {
            t.addEventListener('click', function (e) {
                if (t.tagName === 'A' && t.getAttribute('href')) return; // let links navigate
                e.preventDefault();
                activate(t.getAttribute('data-tab-target'));
            });
        });

        if (storageKey) {
            try {
                var saved = localStorage.getItem('td:tab:' + storageKey);
                if (saved) activate(saved);
            } catch (e) {}
        }
    });
});

// Background worker tick.
//
// On hosting without cron this is the only thing that moves the job queue, so
// every admin page load nudges the worker once — at most once a minute per
// tab. Sites running cron or a resident worker get this for free: the tick
// simply finds nothing left to do. Anonymous pages (login) carry no marker
// meta and never tick.
(function () {
    var endpoint = document.querySelector('meta[name="typedock-queue-tick"]');
    var token    = document.querySelector('meta[name="csrf-token"]');
    if (!endpoint || !token || !token.content) return;

    var KEY = 'typedock:queue-tick';
    var now = Date.now();
    try {
        if (now - Number(sessionStorage.getItem(KEY) || 0) < 60000) return;
        sessionStorage.setItem(KEY, String(now));
    } catch (e) {
        // Storage blocked (private mode): fall through and tick every load.
    }

    // After load, never before — the tick must not delay the page the user
    // actually asked for.
    window.addEventListener('load', function () {
        fetch(endpoint.content, {
            method: 'POST',
            headers: { 'X-CSRF-Token': token.content },
            credentials: 'same-origin',
            keepalive: true
        }).catch(function () {
            // Offline or session expired — the next page load tries again.
        });
    });
})();

// Deferred update check for administrators.
//
// Runs asynchronously after page load/idle so login and admin rendering are never
// blocked by upstream GitHub API latency. Client-side sessionStorage throttles
// repeat checks across page navigations, while the server enforces a 12-hour
// L1+L2 cache with ETag conditional requests and a 48-hour recommendation delay.
(function () {
    var banner = document.getElementById('td-update-banner');
    if (!banner) return;

    var endpoint       = banner.dataset.endpoint || '';
    var updateUrl      = banner.dataset.updateUrl || '';
    var currentVersion = banner.dataset.currentVersion || '';
    var checkNow       = banner.dataset.checkNow === '1';
    var hideBanner     = banner.dataset.hideBanner === '1';
    var manualCheck    = banner.dataset.manualCheck === '1';
    if (!endpoint) return;

    var CACHE_KEY     = 'typedock:update-status:' + endpoint;
    var DISMISS_KEY   = 'typedock:update-dismissed:' + endpoint;
    var CLIENT_TTL_MS = 60 * 60 * 1000; // 1 hour client throttle

    function readStorage(key) {
        try { return sessionStorage.getItem(key); } catch (e) { return null; }
    }

    function writeStorage(key, val) {
        try { sessionStorage.setItem(key, val); } catch (e) {}
    }

    function removeStorage(key) {
        try { sessionStorage.removeItem(key); } catch (e) {}
    }

    function isRecommendedNow(data) {
        if (!data || !data.update_available || !data.latest_version) return false;
        if (data.current_version && currentVersion && data.current_version !== currentVersion) {
            return false;
        }
        if (data.update_recommended === true) return true;
        if (data.recommended_at) {
            var recMs = Date.parse(data.recommended_at);
            if (!isNaN(recMs) && Date.now() >= recMs) return true;
        }
        return false;
    }

    function renderBanner(data) {
        if (hideBanner || !isRecommendedNow(data)) return;
        var latest = String(data.latest_version || '');
        if (!latest || readStorage(DISMISS_KEY) === latest) return;

        var titleTpl  = banner.dataset.labelTitle || 'TypeDock {{version}} is available';
        var detailTpl = banner.dataset.labelDetail || 'Running {{current}}.';
        var actionLbl = banner.dataset.labelAction || 'Review Update';
        var dismissLbl = banner.dataset.labelDismiss || 'Dismiss';

        banner.textContent = '';

        var textWrap = document.createElement('div');
        textWrap.style.minWidth = '0';
        textWrap.style.flex = '1';
        textWrap.style.lineHeight = '1.5';

        var titleEl = document.createElement('div');
        titleEl.style.fontWeight = '700';
        titleEl.textContent = titleTpl.replace('{{version}}', latest);

        var detailEl = document.createElement('div');
        detailEl.textContent = detailTpl
            .replace('{{current}}', String(data.current_version || currentVersion))
            .replace('{{latest}}', latest);

        textWrap.appendChild(titleEl);
        textWrap.appendChild(detailEl);

        var actions = document.createElement('div');
        actions.style.display = 'flex';
        actions.style.alignItems = 'center';
        actions.style.gap = '8px';
        actions.style.flexShrink = '0';

        if (updateUrl) {
            var link = document.createElement('a');
            link.href = updateUrl;
            link.className = 'btn btn-sm btn-primary';
            link.textContent = actionLbl;
            actions.appendChild(link);
        }

        var closeBtn = document.createElement('button');
        closeBtn.type = 'button';
        closeBtn.setAttribute('aria-label', dismissLbl);
        closeBtn.title = dismissLbl;
        closeBtn.textContent = '\u00d7';
        closeBtn.style.background = 'none';
        closeBtn.style.border = 'none';
        closeBtn.style.cursor = 'pointer';
        closeBtn.style.fontSize = '18px';
        closeBtn.style.lineHeight = '1';
        closeBtn.style.padding = '2px 6px';
        closeBtn.style.color = 'inherit';
        closeBtn.addEventListener('click', function () {
            writeStorage(DISMISS_KEY, latest);
            banner.hidden = true;
            banner.style.display = 'none';
        });
        actions.appendChild(closeBtn);

        banner.appendChild(textWrap);
        banner.appendChild(actions);
        banner.hidden = false;
        banner.style.display = 'flex';
    }

    if (manualCheck) {
        removeStorage(CACHE_KEY);
    }

    if (checkNow) {
        removeStorage(CACHE_KEY);
        removeStorage(DISMISS_KEY);
    } else {
        var rawCached = readStorage(CACHE_KEY);
        if (rawCached) {
            try {
                var parsed = JSON.parse(rawCached);
                if (parsed &&
                    parsed.current_version === currentVersion &&
                    typeof parsed.fetched_at === 'number' &&
                    Date.now() - parsed.fetched_at < CLIENT_TTL_MS) {
                    renderBanner(parsed.data);
                    return;
                }
            } catch (e) {
                removeStorage(CACHE_KEY);
            }
        }
    }

    function runCheck() {
        fetch(endpoint, {
            method: 'GET',
            credentials: 'same-origin',
            headers: { 'Accept': 'application/json' }
        }).then(function (resp) {
            if (!resp.ok) return null;
            return resp.json();
        }).then(function (data) {
            if (!data || !data.ok) return;
            writeStorage(CACHE_KEY, JSON.stringify({
                fetched_at: Date.now(),
                current_version: currentVersion,
                data: data
            }));
            renderBanner(data);
        }).catch(function () {
            // Offline or session expired; avoid hammering on immediate reloads.
            writeStorage(CACHE_KEY, JSON.stringify({
                fetched_at: Date.now(),
                current_version: currentVersion,
                data: { ok: true, checked: false }
            }));
        });
    }

    function scheduleDeferredCheck() {
        if (typeof window.requestIdleCallback === 'function') {
            window.requestIdleCallback(runCheck, { timeout: 3000 });
        } else {
            setTimeout(runCheck, 800);
        }
    }

    if (document.readyState === 'complete') {
        scheduleDeferredCheck();
    } else {
        window.addEventListener('load', scheduleDeferredCheck, { once: true });
    }
})();
