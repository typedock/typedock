/*
 * General Settings panel — Favicon / Site icon picker.
 *
 * Binds to the #favicon-field block rendered in settings_general.html.
 */

(function () {
    function boot() {
        const field   = document.getElementById('favicon-field');
        if (!field) return;
        const input   = document.getElementById('favicon-id');
        const pickBtn = document.getElementById('favicon-pick');
        const clear   = document.getElementById('favicon-clear');
        const preview = document.getElementById('favicon-preview');
        const status  = document.getElementById('favicon-status');

        if (!input || !pickBtn || !preview) return;

        const defaultUrl = field.dataset.defaultUrl || '';
        const uploadUrl  = field.dataset.uploadUrl || '';
        const browseUrl  = field.dataset.browseUrl || '';

        function renderImage(src, alt) {
            preview.innerHTML = '';
            const img = document.createElement('img');
            img.src = src;
            img.alt = alt || '';
            img.style.width = '100%';
            img.style.height = '100%';
            img.style.objectFit = 'contain';
            preview.appendChild(img);
        }

        function syncPreview(media) {
            if (media && media.url) {
                renderImage(media.thumbnail_url || media.url, media.alt_text || 'Favicon');
                preview.hidden = false;
                if (clear) clear.hidden = false;
                if (status) status.hidden = true;
            } else if (input.value) {
                if (!preview.querySelector('img')) {
                    preview.innerHTML = '<span class="og-image-pill">Icon selected</span>';
                }
                preview.hidden = false;
                if (clear) clear.hidden = false;
                if (status) status.hidden = true;
            } else {
                if (defaultUrl) {
                    renderImage(defaultUrl, 'TypeDock');
                    preview.hidden = false;
                } else {
                    preview.innerHTML = '';
                    preview.hidden = true;
                }
                if (clear) clear.hidden = true;
                if (status) status.hidden = false;
            }
        }

        pickBtn.addEventListener('click', () => {
            const picker = window.TypeDockMedia;
            if (!picker) {
                alert('Media picker failed to load.');
                return;
            }
            picker.openPicker({
                accept: 'image',
                uploadUrl: uploadUrl || undefined,
                browseUrl: browseUrl || undefined,
                onSelect(media) {
                    input.value = media.id;
                    syncPreview(media);
                },
            });
        });

        if (clear) {
            clear.addEventListener('click', () => {
                input.value = '';
                syncPreview(null);
            });
        }

        syncPreview(null);
    }

    if (document.readyState === 'loading') {
        document.addEventListener('DOMContentLoaded', boot);
    } else {
        boot();
    }
})();
