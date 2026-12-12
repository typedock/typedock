import { Node } from '@tiptap/core'
import { isolateFromProseMirror } from '../ui/dom-isolation.js'
import { adminUrl, isSafeHttpUrl } from '../ui/base-path.js'

function providerLabel(attrs) {
  if (attrs.provider) {
    return String(attrs.provider).toUpperCase()
  }
  if (attrs.url) {
    try {
      return new URL(attrs.url).hostname
    } catch (_) {}
  }
  return 'EMBED'
}

export const Embed = Node.create({
  name: 'embed',
  group: 'block',
  atom: true,
  selectable: true,
  draggable: true,

  addAttributes() {
    return {
      url: { default: '' },
      provider: { default: null },
      html: { default: null },
      width: { default: null },
      height: { default: null },
    }
  },

  parseHTML() {
    return [{ tag: 'div[data-embed]' }]
  },

  renderHTML({ node }) {
    return [
      'div',
      {
        'data-embed': '',
        'data-url': node.attrs.url,
        'data-provider': node.attrs.provider || '',
      },
    ]
  },

  addCommands() {
    return {
      setEmbed:
        (url = '') =>
        ({ chain }) =>
          chain()
            .insertContent({ type: 'embed', attrs: { url } })
            .run(),
    }
  },

  addNodeView() {
    return ({ node, editor, getPos }) => {
      const dom = document.createElement('div')
      dom.className = 'embed-block'
      dom.contentEditable = 'false'
      let lastAttrs = node.attrs

      const remove = () => {
        if (typeof getPos !== 'function') return
        const pos = getPos()
        editor
          .chain()
          .focus()
          .deleteRange({ from: pos, to: pos + node.nodeSize })
          .run()
      }

      // Capture phase + stopImmediatePropagation so neither ProseMirror's
      // own DOM listeners nor the surrounding <form>'s implicit submit
      // pathway ever sees these events.
      dom.addEventListener(
        'click',
        (e) => {
          const t = e.target
          if (t.closest('[data-embed-confirm]')) {
            e.preventDefault()
            e.stopImmediatePropagation()
            const live = dom.querySelector('[data-embed-input]')
            if (live) submitUrl(live.value)
          } else if (t.closest('.embed-cancel') || t.closest('.embed-delete')) {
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
          if (!t.matches('[data-embed-input]')) return
          e.preventDefault()
          e.stopImmediatePropagation()
          submitUrl(t.value)
        },
        true,
      )

      // Render a safe, WordPress-style placeholder card in the admin editor instead of
      // injecting untrusted embed HTML via innerHTML. Full sanitized embed playback is
      // rendered server-side on Preview and published pages.
      const renderEmbed = (attrs) => {
        dom.replaceChildren()

        const wrapper = document.createElement('div')
        wrapper.className = 'embed-wrapper embed-placeholder-card'
        wrapper.style.display = 'flex'
        wrapper.style.flexDirection = 'column'
        wrapper.style.gap = '6px'
        wrapper.style.padding = '14px 16px'
        wrapper.style.border = '1px solid #cbd5e1'
        wrapper.style.borderRadius = '8px'
        wrapper.style.background = '#f8fafc'

        const header = document.createElement('div')
        header.style.display = 'flex'
        header.style.alignItems = 'center'
        header.style.gap = '8px'

        const badge = document.createElement('span')
        badge.className = 'embed-provider-badge'
        badge.textContent = providerLabel(attrs)
        badge.style.display = 'inline-block'
        badge.style.padding = '2px 8px'
        badge.style.borderRadius = '999px'
        badge.style.fontSize = '11px'
        badge.style.fontWeight = '600'
        badge.style.background = '#e2e8f0'
        badge.style.color = '#334155'
        header.appendChild(badge)

        const status = document.createElement('span')
        status.textContent = 'Embedded media (rendered on Preview / Public page)'
        status.style.fontSize = '12px'
        status.style.color = '#64748b'
        header.appendChild(status)
        wrapper.appendChild(header)

        const rawUrl = String(attrs.url || '').trim()
        if (rawUrl && isSafeHttpUrl(rawUrl)) {
          const link = document.createElement('a')
          link.href = rawUrl
          link.target = '_blank'
          link.rel = 'noopener noreferrer'
          link.textContent = rawUrl
          link.style.fontSize = '13px'
          link.style.color = '#0369a1'
          link.style.wordBreak = 'break-all'
          wrapper.appendChild(link)
        } else if (rawUrl) {
          const invalid = document.createElement('span')
          invalid.textContent = rawUrl
          invalid.style.fontSize = '13px'
          invalid.style.color = '#64748b'
          wrapper.appendChild(invalid)
        }

        dom.appendChild(wrapper)

        const delBtn = document.createElement('button')
        delBtn.type = 'button'
        delBtn.className = 'embed-delete'
        delBtn.title = 'Remove'
        delBtn.textContent = '×'
        dom.appendChild(delBtn)
      }

      const submitUrl = async (rawUrl) => {
        const url = (rawUrl || '').trim()
        if (!isSafeHttpUrl(url)) return
        const liveInput = dom.querySelector('input')
        if (liveInput) {
          liveInput.disabled = true
          liveInput.placeholder = 'Fetching embed…'
        }
        const applyAttrs = (attrs) => {
          if (typeof getPos !== 'function') return
          const pos = getPos()
          if (typeof pos !== 'number') return
          editor
            .chain()
            .focus()
            .setNodeSelection(pos)
            .updateAttributes('embed', attrs)
            .run()
        }
        try {
          const resp = await fetch(adminUrl(`/admin/api/oembed?url=${encodeURIComponent(url)}`), {
            credentials: 'same-origin',
          })
          const data = resp.ok ? await resp.json() : {}
          applyAttrs({
            url,
            provider: data.provider_name?.toLowerCase() || null,
            html: typeof data.html === 'string' && data.html.trim() ? data.html : null,
            width: data.width || null,
            height: data.height || null,
          })
        } catch (err) {
          console.error('[embed] oEmbed fetch failed', err)
          applyAttrs({
            url,
            provider: null,
            html: null,
          })
        }
      }

      const renderInput = (attrs) => {
        dom.replaceChildren()
        const box = document.createElement('div')
        box.className = 'embed-input'

        const input = document.createElement('input')
        input.type = 'url'
        input.placeholder = 'Paste a YouTube / Vimeo / Twitter URL and click Embed'
        input.value = attrs.url || ''
        input.setAttribute('data-embed-input', '')

        const confirmBtn = document.createElement('button')
        confirmBtn.type = 'button'
        confirmBtn.className = 'btn btn-primary embed-confirm'
        confirmBtn.setAttribute('data-embed-confirm', '')
        confirmBtn.textContent = 'Embed'

        const cancelBtn = document.createElement('button')
        cancelBtn.type = 'button'
        cancelBtn.className = 'embed-cancel'
        cancelBtn.title = 'Remove'
        cancelBtn.textContent = '×'

        box.appendChild(input)
        box.appendChild(confirmBtn)
        box.appendChild(cancelBtn)
        dom.appendChild(box)

        isolateFromProseMirror(input)
        requestAnimationFrame(() => {
          requestAnimationFrame(() => {
            dom.querySelector('[data-embed-input]')?.focus()
          })
        })
      }

      const render = (attrs) => {
        if (attrs.html || (attrs.url && attrs.provider)) renderEmbed(attrs)
        else if (attrs.url && isSafeHttpUrl(attrs.url) && attrs.html === null && lastAttrs !== attrs) renderEmbed(attrs)
        else renderInput(attrs)
      }

      render(node.attrs)
      return {
        dom,
        stopEvent: () => true,
        ignoreMutation: () => true,
        update: (updatedNode) => {
          if (updatedNode.type.name !== 'embed') return false
          const same =
            updatedNode.attrs.html === lastAttrs.html &&
            updatedNode.attrs.url === lastAttrs.url &&
            updatedNode.attrs.provider === lastAttrs.provider
          lastAttrs = updatedNode.attrs
          if (same) return true
          render(updatedNode.attrs)
          return true
        },
      }
    }
  },
})
