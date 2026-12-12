import { Node } from '@tiptap/core'
import { isolateFromProseMirror } from '../ui/dom-isolation.js'
import { adminUrl, isSafeHttpUrl } from '../ui/base-path.js'

export const Bookmark = Node.create({
  name: 'bookmark',
  group: 'block',
  atom: true,
  selectable: true,
  draggable: true,

  addAttributes() {
    return {
      url: { default: '' },
      title: { default: null },
      description: { default: null },
      thumbnail: { default: null },
      favicon: { default: null },
    }
  },

  parseHTML() {
    return [{ tag: 'div[data-bookmark]' }]
  },

  renderHTML({ node }) {
    return [
      'div',
      {
        'data-bookmark': '',
        'data-url': node.attrs.url,
      },
    ]
  },

  addCommands() {
    return {
      setBookmark:
        (url = '') =>
        ({ chain }) =>
          chain()
            .insertContent({ type: 'bookmark', attrs: { url } })
            .run(),
    }
  },

  addNodeView() {
    return ({ node, editor, getPos }) => {
      const dom = document.createElement('div')
      dom.className = 'bookmark-card'
      dom.contentEditable = 'false'
      let lastAttrs = node.attrs

      const fetchCsrf = () =>
        document.querySelector('input[name="_csrf_token"]')?.value || ''

      const remove = () => {
        if (typeof getPos !== 'function') return
        const pos = getPos()
        editor
          .chain()
          .focus()
          .deleteRange({ from: pos, to: pos + node.nodeSize })
          .run()
      }

      const submitUrl = async (rawUrl) => {
        const url = (rawUrl || '').trim()
        if (!isSafeHttpUrl(url)) return
        const liveInput = dom.querySelector('[data-bookmark-input]')
        if (liveInput) {
          liveInput.disabled = true
          liveInput.placeholder = 'Fetching preview…'
        }
        const applyAttrs = (attrs) => {
          if (typeof getPos !== 'function') return
          const pos = getPos()
          if (typeof pos !== 'number') return
          editor
            .chain()
            .focus()
            .setNodeSelection(pos)
            .updateAttributes('bookmark', attrs)
            .run()
        }
        try {
          const resp = await fetch(adminUrl(`/admin/api/ogp?url=${encodeURIComponent(url)}`), {
            credentials: 'same-origin',
            headers: { 'X-CSRF-Token': fetchCsrf() },
          })
          const ogp = resp.ok ? await resp.json() : {}
          applyAttrs({
            url,
            title: ogp.title || url,
            description: ogp.description || null,
            thumbnail: ogp.image && isSafeHttpUrl(ogp.image) ? ogp.image : null,
            favicon: ogp.favicon && isSafeHttpUrl(ogp.favicon) ? ogp.favicon : null,
          })
        } catch (err) {
          applyAttrs({ url, title: url })
        }
      }

      // Capture-phase + stopImmediatePropagation so the click is fully
      // isolated from the surrounding form's implicit submit pathway.
      dom.addEventListener(
        'click',
        (e) => {
          const t = e.target
          if (t.closest('[data-bookmark-confirm]')) {
            e.preventDefault()
            e.stopImmediatePropagation()
            const live = dom.querySelector('[data-bookmark-input]')
            if (live) submitUrl(live.value)
          } else if (t.closest('.bookmark-cancel') || t.closest('.bookmark-delete')) {
            e.preventDefault()
            e.stopImmediatePropagation()
            remove()
          }
        },
        true,
      )
      dom.addEventListener(
        'keydown',
        (e) => {
          if (e.key !== 'Enter') return
          const t = e.target
          if (!t.matches('[data-bookmark-input]')) return
          e.preventDefault()
          e.stopImmediatePropagation()
          submitUrl(t.value)
        },
        true,
      )

      const renderCard = (attrs) => {
        dom.replaceChildren()
        const rawUrl = String(attrs.url || '').trim()
        const safeUrl = isSafeHttpUrl(rawUrl) ? rawUrl : ''

        const container = safeUrl ? document.createElement('a') : document.createElement('div')
        if (safeUrl) {
          container.href = safeUrl
          container.target = '_blank'
          container.rel = 'noopener noreferrer'
        }
        container.className = 'bookmark-link'

        if (attrs.thumbnail && isSafeHttpUrl(attrs.thumbnail)) {
          const thumb = document.createElement('img')
          thumb.src = attrs.thumbnail
          thumb.className = 'bookmark-thumb'
          thumb.loading = 'lazy'
          thumb.alt = ''
          container.appendChild(thumb)
        }

        const info = document.createElement('div')
        info.className = 'bookmark-info'

        const titleEl = document.createElement('div')
        titleEl.className = 'bookmark-title'
        titleEl.textContent = attrs.title || rawUrl
        info.appendChild(titleEl)

        if (attrs.description) {
          const descEl = document.createElement('div')
          descEl.className = 'bookmark-desc'
          descEl.textContent = attrs.description
          info.appendChild(descEl)
        }

        const urlEl = document.createElement('div')
        urlEl.className = 'bookmark-url'
        if (attrs.favicon && isSafeHttpUrl(attrs.favicon)) {
          const fav = document.createElement('img')
          fav.src = attrs.favicon
          fav.className = 'bookmark-favicon'
          fav.alt = ''
          urlEl.appendChild(fav)
        }
        let host = rawUrl
        try {
          host = new URL(rawUrl).hostname
        } catch (_) {}
        urlEl.appendChild(document.createTextNode(host))
        info.appendChild(urlEl)

        container.appendChild(info)
        dom.appendChild(container)

        const del = document.createElement('button')
        del.type = 'button'
        del.className = 'bookmark-delete'
        del.textContent = '×'
        del.title = 'Remove'
        dom.appendChild(del)
      }

      const renderInput = (attrs) => {
        dom.replaceChildren()
        const box = document.createElement('div')
        box.className = 'bookmark-input'

        const input = document.createElement('input')
        input.type = 'url'
        input.placeholder = 'Paste a URL and click Bookmark'
        input.value = attrs.url || ''
        input.setAttribute('data-bookmark-input', '')

        const confirmBtn = document.createElement('button')
        confirmBtn.type = 'button'
        confirmBtn.className = 'btn btn-primary bookmark-confirm'
        confirmBtn.setAttribute('data-bookmark-confirm', '')
        confirmBtn.textContent = 'Bookmark'

        const cancelBtn = document.createElement('button')
        cancelBtn.type = 'button'
        cancelBtn.className = 'bookmark-cancel'
        cancelBtn.title = 'Remove'
        cancelBtn.textContent = '×'

        box.appendChild(input)
        box.appendChild(confirmBtn)
        box.appendChild(cancelBtn)
        dom.appendChild(box)

        isolateFromProseMirror(input)
        requestAnimationFrame(() => {
          requestAnimationFrame(() => {
            dom.querySelector('[data-bookmark-input]')?.focus()
          })
        })
      }

      const render = (attrs) => {
        if (attrs.title || attrs.thumbnail || attrs.description) {
          renderCard(attrs)
        } else {
          renderInput(attrs)
        }
      }

      render(node.attrs)

      return {
        dom,
        stopEvent: () => true,
        ignoreMutation: () => true,
        update: (updatedNode) => {
          if (updatedNode.type.name !== 'bookmark') return false
          if (
            updatedNode.attrs.url === lastAttrs.url &&
            updatedNode.attrs.title === lastAttrs.title &&
            updatedNode.attrs.thumbnail === lastAttrs.thumbnail &&
            updatedNode.attrs.description === lastAttrs.description
          ) {
            lastAttrs = updatedNode.attrs
            return true
          }
          lastAttrs = updatedNode.attrs
          render(updatedNode.attrs)
          return true
        },
      }
    }
  },
})
