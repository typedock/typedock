import { Image } from '@tiptap/extension-image'
import { uploadImage } from '../ui/image-upload.js'

export const CustomImage = Image.extend({
  name: 'image',
  draggable: true,

  addAttributes() {
    return {
      ...this.parent?.(),
      width: {
        default: null,
        parseHTML: (el) => {
          const w = el.getAttribute('width') || el.style.width
          if (!w) return null
          const n = parseInt(String(w), 10)
          return Number.isFinite(n) ? n : null
        },
        renderHTML: (attrs) => (attrs.width ? { width: attrs.width } : {}),
      },
      align: {
        default: 'center',
        parseHTML: (el) => el.getAttribute('data-align') || 'center',
        renderHTML: (attrs) => ({ 'data-align': attrs.align || 'center' }),
      },
      caption: {
        default: '',
        parseHTML: (el) => {
          const fig = el.closest('figure')
          return fig?.querySelector('figcaption')?.textContent || ''
        },
        renderHTML: () => ({}),
      },
      mediaId: {
        default: null,
        parseHTML: (el) => el.getAttribute('data-media-id'),
        renderHTML: (attrs) => (attrs.mediaId ? { 'data-media-id': attrs.mediaId } : {}),
      },
    }
  },

  addNodeView() {
    return ({ node, editor, getPos }) => {
      let currentNode = node

      const updateSelf = (attrs) => {
        if (typeof getPos !== 'function') return
        const pos = getPos()
        if (typeof pos !== 'number') return
        const live = editor.state.doc.nodeAt(pos)
        if (!live || live.type.name !== 'image') return
        const tr = editor.state.tr.setNodeMarkup(pos, undefined, {
          ...live.attrs,
          ...attrs,
        })
        editor.view.dispatch(tr)
      }

      const figure = document.createElement('figure')
      figure.className = `editor-image editor-image--${currentNode.attrs.align || 'center'}`
      figure.contentEditable = 'false'

      // Prevent HTML5 drag on the figure from hijacking resize handle drags or
      // text selection inside the caption input.
      figure.addEventListener('dragstart', (e) => {
        const target = e.target
        if (
          target instanceof Element &&
          target.closest('.image-resize-handle, .image-align-bar, .image-caption')
        ) {
          e.preventDefault()
          e.stopPropagation()
        }
      })

      const alignBar = document.createElement('div')
      alignBar.className = 'image-align-bar'
      const labels = { left: '◀', center: '◆', right: '▶' }
      const titles = { left: 'Align left', center: 'Center', right: 'Align right' }
      ;['left', 'center', 'right'].forEach((a) => {
        const btn = document.createElement('button')
        btn.type = 'button'
        btn.dataset.align = a
        btn.textContent = labels[a]
        btn.title = titles[a]
        if (a === currentNode.attrs.align) btn.classList.add('is-active')
        btn.addEventListener('mousedown', (e) => {
          e.preventDefault()
          e.stopPropagation()
        })
        btn.addEventListener('click', (e) => {
          e.preventDefault()
          e.stopPropagation()
          updateSelf({ align: a })
        })
        alignBar.appendChild(btn)
      })

      const wrapper = document.createElement('div')
      wrapper.className = 'image-wrapper'

      const img = document.createElement('img')
      img.src = currentNode.attrs.src
      img.alt = currentNode.attrs.alt || ''
      if (currentNode.attrs.width) img.style.width = `${currentNode.attrs.width}px`
      img.draggable = false
      wrapper.appendChild(img)

      const handle = document.createElement('div')
      handle.className = 'image-resize-handle'
      handle.title = 'Drag to resize'
      handle.draggable = false
      wrapper.appendChild(handle)

      const detachResize = attachResize({
        handle,
        figure,
        img,
        getAlign: () => currentNode.attrs.align || 'center',
        getMaxWidth: () => {
          const domWidth = editor.view?.dom?.clientWidth
          return domWidth && domWidth > 100 ? Math.min(1600, Math.round(domWidth)) : 1600
        },
        onCommit: (newWidth) => {
          updateSelf({ width: newWidth })
        },
      })

      const caption = document.createElement('figcaption')
      caption.className = 'image-caption'

      const captionInput = document.createElement('input')
      captionInput.type = 'text'
      captionInput.className = 'image-caption-input'
      captionInput.placeholder = 'Add caption…'
      captionInput.setAttribute('aria-label', 'Image caption')
      captionInput.value = currentNode.attrs.caption || ''
      captionInput.draggable = false

      const disableFigureDrag = () => figure.setAttribute('draggable', 'false')
      const restoreFigureDrag = () => figure.setAttribute('draggable', 'true')

      captionInput.addEventListener('mousedown', (e) => {
        disableFigureDrag()
        e.stopPropagation()
      })
      captionInput.addEventListener('click', (e) => {
        e.stopPropagation()
      })
      captionInput.addEventListener('focus', () => {
        disableFigureDrag()
      })
      captionInput.addEventListener('input', () => {
        updateSelf({ caption: captionInput.value })
      })
      captionInput.addEventListener('blur', () => {
        restoreFigureDrag()
        const trimmed = captionInput.value.trim()
        if (captionInput.value !== trimmed) captionInput.value = trimmed
        if (trimmed !== (currentNode.attrs.caption || '')) {
          updateSelf({ caption: trimmed })
        }
      })
      const moveAfterImage = () => {
        if (typeof getPos !== 'function') {
          editor.commands.focus()
          return
        }
        const pos = getPos()
        if (typeof pos !== 'number') {
          editor.commands.focus()
          return
        }
        const live = editor.state.doc.nodeAt(pos)
        if (!live) {
          editor.commands.focus()
          return
        }
        const afterPos = pos + live.nodeSize
        const nextNode = editor.state.doc.nodeAt(afterPos)
        if (nextNode && nextNode.isTextblock) {
          editor.chain().setTextSelection(afterPos + 1).focus().run()
        } else {
          editor
            .chain()
            .insertContentAt(afterPos, { type: 'paragraph' })
            .setTextSelection(afterPos + 1)
            .focus()
            .run()
        }
      }

      captionInput.addEventListener('keydown', (e) => {
        e.stopPropagation()
        if (e.isComposing || e.keyCode === 229) return
        if (e.key === 'Enter') {
          e.preventDefault()
          captionInput.blur()
          moveAfterImage()
        } else if (e.key === 'Escape') {
          e.preventDefault()
          captionInput.blur()
          editor.commands.focus()
        }
      })

      caption.appendChild(captionInput)
      figure.append(alignBar, wrapper, caption)

      return {
        dom: figure,
        update: (updatedNode) => {
          if (updatedNode.type.name !== 'image') return false
          currentNode = updatedNode
          if (img.getAttribute('src') !== updatedNode.attrs.src) {
            img.src = updatedNode.attrs.src
          }
          const nextAlt = updatedNode.attrs.alt || ''
          if (img.alt !== nextAlt) img.alt = nextAlt
          const nextWidth = updatedNode.attrs.width ? `${updatedNode.attrs.width}px` : ''
          if (!figure.classList.contains('is-resizing') && img.style.width !== nextWidth) {
            img.style.width = nextWidth
          }
          const resizing = figure.classList.contains('is-resizing')
          figure.className = `editor-image editor-image--${updatedNode.attrs.align || 'center'}${resizing ? ' is-resizing' : ''}`
          alignBar.querySelectorAll('button').forEach((btn) => {
            btn.classList.toggle('is-active', btn.dataset.align === updatedNode.attrs.align)
          })
          const nextCaption = updatedNode.attrs.caption || ''
          if (document.activeElement !== captionInput && captionInput.value !== nextCaption) {
            captionInput.value = nextCaption
          }
          return true
        },
        stopEvent: (event) => {
          const target = event.target
          if (!(target instanceof Node)) return false
          return (
            target === handle ||
            handle.contains(target) ||
            target === alignBar ||
            alignBar.contains(target) ||
            target === caption ||
            caption.contains(target)
          )
        },
        ignoreMutation: (mutation) => {
          if (mutation.type === 'selection') return true
          if (
            mutation.target === figure ||
            mutation.target === img ||
            mutation.target === caption ||
            caption.contains(mutation.target)
          ) {
            return true
          }
          return false
        },
        destroy: () => {
          detachResize()
        },
      }
    }
  },
})

function attachResize({ handle, figure, img, getAlign, getMaxWidth, onCommit }) {
  let resizing = false
  let startX = 0
  let startW = 0
  let activeW = 0
  let activePointerId = null
  const MIN = 80

  const calcWidth = (clientX) => {
    const dx = clientX - startX
    const factor = getAlign() === 'center' ? 2 : 1
    const maxW = Math.max(MIN, getMaxWidth())
    return Math.round(Math.min(maxW, Math.max(MIN, startW + dx * factor)))
  }

  const onMove = (ev) => {
    if (!resizing) return
    ev.preventDefault()
    activeW = calcWidth(ev.clientX)
    img.style.width = `${activeW}px`
  }

  const finish = () => {
    if (!resizing) return
    resizing = false
    window.removeEventListener('pointermove', onMove)
    window.removeEventListener('pointerup', finish)
    window.removeEventListener('pointercancel', finish)
    window.removeEventListener('mousemove', onMove)
    window.removeEventListener('mouseup', finish)
    if (activePointerId !== null && typeof handle.releasePointerCapture === 'function') {
      try {
        handle.releasePointerCapture(activePointerId)
      } catch (_) {
        // ignore if pointer already released
      }
    }
    activePointerId = null
    figure.classList.remove('is-resizing')
    figure.setAttribute('draggable', 'true')
    if (activeW && activeW !== Math.round(startW)) {
      onCommit(activeW)
    }
  }

  const start = (ev) => {
    if (resizing) return
    if (ev.button !== undefined && ev.button !== 0) return
    ev.preventDefault()
    ev.stopPropagation()

    resizing = true
    startX = ev.clientX
    const rectW = img.getBoundingClientRect().width
    const styleW = parseFloat(img.style.width)
    startW = rectW > 0 ? rectW : Number.isFinite(styleW) && styleW > 0 ? styleW : img.naturalWidth || 300
    activeW = Math.round(startW)

    figure.setAttribute('draggable', 'false')
    figure.classList.add('is-resizing')

    if (typeof ev.pointerId === 'number' && typeof handle.setPointerCapture === 'function') {
      activePointerId = ev.pointerId
      try {
        handle.setPointerCapture(ev.pointerId)
      } catch (_) {
        // jsdom / synthetic events may not support capture
      }
    }

    if (ev.type === 'pointerdown') {
      window.addEventListener('pointermove', onMove)
      window.addEventListener('pointerup', finish)
      window.addEventListener('pointercancel', finish)
    } else {
      window.addEventListener('mousemove', onMove)
      window.addEventListener('mouseup', finish)
    }
  }

  const onDragStart = (ev) => {
    ev.preventDefault()
    ev.stopPropagation()
  }

  const onMouseDown = (ev) => {
    if (resizing) {
      ev.preventDefault()
      ev.stopPropagation()
      return
    }
    start(ev)
  }

  handle.addEventListener('pointerdown', start)
  handle.addEventListener('mousedown', onMouseDown)
  handle.addEventListener('dragstart', onDragStart)

  return () => {
    finish()
    handle.removeEventListener('pointerdown', start)
    handle.removeEventListener('mousedown', onMouseDown)
    handle.removeEventListener('dragstart', onDragStart)
  }
}

export { uploadImage }
