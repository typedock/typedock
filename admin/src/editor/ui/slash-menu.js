import { openImagePicker } from './image-picker.js'

const STATIC_ITEMS = [
  {
    group: 'Text',
    items: [
      { label: 'Heading 2', icon: 'H2', keywords: ['h2', '見出し'], cmd: (e) => e.chain().focus().toggleHeading({ level: 2 }).run() },
      { label: 'Heading 3', icon: 'H3', keywords: ['h3', '見出し'], cmd: (e) => e.chain().focus().toggleHeading({ level: 3 }).run() },
      { label: 'Heading 4', icon: 'H4', keywords: ['h4', '見出し'], cmd: (e) => e.chain().focus().toggleHeading({ level: 4 }).run() },
      { label: 'Quote', icon: '❝', keywords: ['blockquote', '引用'], cmd: (e) => e.chain().focus().toggleBlockquote().run() },
      { label: 'Bullet list', icon: '•', keywords: ['ul', '箇条書き', 'リスト'], cmd: (e) => e.chain().focus().toggleBulletList().run() },
      { label: 'Numbered list', icon: '1.', keywords: ['ol', '番号リスト'], cmd: (e) => e.chain().focus().toggleOrderedList().run() },
      { label: 'Code block', icon: '</>', keywords: ['code', 'pre', 'コード'], cmd: (e) => e.chain().focus().toggleCodeBlock().run() },
      {
        label: 'Table',
        icon: '⊞',
        keywords: ['table', 'grid', 'テーブル', '表'],
        cmd: (e) => e.chain().focus().insertTable({ rows: 3, cols: 3, withHeaderRow: true }).run(),
      },
      { label: 'Divider', icon: '—', keywords: ['hr', '区切り線'], cmd: (e) => e.chain().focus().setHorizontalRule().run() },
    ],
  },
  {
    group: 'Media',
    items: [
      { label: 'Image', icon: '🖼', keywords: ['img', '画像'], cmd: (e) => openImagePicker(e) },
      { label: 'Bookmark', icon: '🔗', keywords: ['card', 'ブックマーク'], cmd: (e) => e.chain().focus().setBookmark('').run() },
      { label: 'Embed', icon: '📺', keywords: ['youtube', '埋め込み'], cmd: (e) => e.chain().focus().setEmbed('').run() },
    ],
  },
]

export const SlashMenu = {
  init(editor, { addBlockLabel = 'Add block' } = {}) {
    const menu = document.createElement('div')
    menu.className = 'slash-menu'
    menu.hidden = true
    document.body.appendChild(menu)

    const host = editor.view.dom.parentElement
    const plusBtn = document.createElement('button')
    plusBtn.type = 'button'
    plusBtn.className = 'editor-plus-btn'
    plusBtn.setAttribute('aria-label', addBlockLabel)
    plusBtn.setAttribute('aria-haspopup', 'menu')
    plusBtn.setAttribute('aria-expanded', 'false')
    plusBtn.title = addBlockLabel
    plusBtn.textContent = '+'
    plusBtn.hidden = true
    if (host) {
      host.appendChild(plusBtn)
    }

    const state = {
      activeIndex: 0,
      items: [],
      slashFrom: null,
      openedByPlus: false,
      targetPos: null,
    }

    const close = () => {
      menu.hidden = true
      state.items = []
      state.slashFrom = null
      state.openedByPlus = false
      plusBtn.setAttribute('aria-expanded', 'false')
    }

    const updatePlusButton = () => {
      if (!host) return
      const { doc, selection } = editor.state
      const { $from, empty } = selection

      let targetNodePos = null
      let targetDom = null

      // Show on an empty top-level paragraph when focused, OR on the first
      // empty paragraph when the whole document is empty (even before focus).
      if (empty && $from.depth === 1 && $from.parent.type.name === 'paragraph' && $from.parent.content.size === 0) {
        if (editor.isFocused || doc.childCount === 1) {
          targetNodePos = $from.before(1)
        }
      } else if (!editor.isFocused && doc.childCount === 1) {
        const first = doc.firstChild
        if (first && first.type.name === 'paragraph' && first.content.size === 0) {
          targetNodePos = 0
        }
      }

      if (targetNodePos === null) {
        state.targetPos = null
        plusBtn.hidden = true
        return
      }

      state.targetPos = targetNodePos + 1
      try {
        targetDom = editor.view.nodeDOM(targetNodePos)
      } catch (_) {
        targetDom = null
      }

      let topPx = 12
      if (targetDom && typeof targetDom.getBoundingClientRect === 'function') {
        const hostRect = host.getBoundingClientRect()
        const lineRect = targetDom.getBoundingClientRect()
        if (lineRect.height > 0 || hostRect.height > 0) {
          topPx = Math.max(0, lineRect.top - hostRect.top + (lineRect.height - 26) / 2)
        }
      }
      plusBtn.style.top = `${Math.round(topPx)}px`
      plusBtn.hidden = false
    }

    const openFromPlus = () => {
      if (!menu.hidden && state.openedByPlus) {
        close()
        return
      }
      if (typeof state.targetPos === 'number') {
        try {
          editor.chain().focus().setTextSelection(state.targetPos).run()
        } catch (_) {
          editor.chain().focus().run()
        }
      } else {
        editor.chain().focus().run()
      }
      state.items = filterItems('')
      if (state.items.length === 0) return close()
      state.activeIndex = 0
      state.slashFrom = null
      state.openedByPlus = true
      renderMenu(menu, state.items, state.activeIndex)
      positionMenuAtElement(plusBtn, menu)
      menu.hidden = false
      plusBtn.setAttribute('aria-expanded', 'true')
    }

    const detect = () => {
      updatePlusButton()
      const { $from, empty } = editor.state.selection
      if (!empty || !editor.isFocused) {
        if (!state.openedByPlus) close()
        return
      }
      const textBefore = $from.parent.textBetween(0, $from.parentOffset, undefined, '\ufffc')
      const m = /(?:^|\s)\/(\S*)$/.exec(textBefore)
      if (!m) {
        if (!state.openedByPlus) close()
        return
      }

      const query = m[1] || ''
      state.items = filterItems(query)
      if (state.items.length === 0) return close()

      state.activeIndex = 0
      state.openedByPlus = false
      // Position of the "/" itself = cursor pos - query length - 1.
      state.slashFrom = $from.pos - query.length - 1

      renderMenu(menu, state.items, state.activeIndex)
      positionMenu(editor, menu)
      menu.hidden = false
      plusBtn.setAttribute('aria-expanded', 'false')
    }

    editor.on('update', () => {
      if (state.openedByPlus) close()
      detect()
    })
    editor.on('selectionUpdate', () => {
      if (state.openedByPlus) close()
      detect()
    })
    editor.on('focus', updatePlusButton)
    editor.on('blur', () => {
      setTimeout(() => {
        if (!state.openedByPlus) close()
        updatePlusButton()
      }, 120)
    })

    plusBtn.addEventListener('mousedown', (e) => {
      e.preventDefault()
    })
    plusBtn.addEventListener('click', (e) => {
      e.preventDefault()
      e.stopPropagation()
      openFromPlus()
    })

    const onDocMouseDown = (e) => {
      if (menu.hidden) return
      if (menu.contains(e.target) || plusBtn.contains(e.target)) return
      close()
    }
    const onResize = () => updatePlusButton()
    document.addEventListener('mousedown', onDocMouseDown)
    window.addEventListener('resize', onResize)

    // Capture phase + stopImmediatePropagation so ProseMirror's keymap (which
    // would turn Enter into a hard break / split block) never sees these
    // keys while the slash menu is open.
    editor.view.dom.addEventListener(
      'keydown',
      (e) => {
        if (menu.hidden) return
        if (e.key === 'ArrowDown') {
          e.preventDefault()
          e.stopImmediatePropagation()
          state.activeIndex = (state.activeIndex + 1) % state.items.length
          renderMenu(menu, state.items, state.activeIndex)
        } else if (e.key === 'ArrowUp') {
          e.preventDefault()
          e.stopImmediatePropagation()
          state.activeIndex = (state.activeIndex - 1 + state.items.length) % state.items.length
          renderMenu(menu, state.items, state.activeIndex)
        } else if (e.key === 'Enter') {
          e.preventDefault()
          e.stopImmediatePropagation()
          const item = state.items[state.activeIndex]
          if (item) executeItem(editor, item, state.slashFrom)
          close()
        } else if (e.key === 'Escape') {
          e.preventDefault()
          e.stopImmediatePropagation()
          close()
        }
      },
      true,
    )

    menu.addEventListener('mousedown', (e) => e.preventDefault())
    menu.addEventListener('click', (e) => {
      const btn = e.target.closest('button[data-index]')
      if (!btn) return
      const item = state.items[Number(btn.dataset.index)]
      if (item) executeItem(editor, item, state.slashFrom)
      close()
    })

    editor.on('destroy', () => {
      document.removeEventListener('mousedown', onDocMouseDown)
      window.removeEventListener('resize', onResize)
      menu.remove()
      plusBtn.remove()
    })

    // Show immediately on initial empty editor mount.
    updatePlusButton()
  },
}

export function filterItems(query) {
  const all = []
  for (const group of STATIC_ITEMS) {
    for (const item of group.items) all.push({ ...item, group: group.group })
  }
  const defs = (typeof window !== 'undefined' && window.typedockComponentDefs) || {}
  for (const [type, def] of Object.entries(defs)) {
    if (Array.isArray(def.placeable) && !def.placeable.includes('block')) continue
    all.push({
      label: def.name || type,
      icon: def.icon || '🧩',
      group: 'Components',
      keywords: [type],
      cmd: (editor) =>
        editor.chain().focus().setComponentBlock(type, def.defaultParams || {}).run(),
    })
  }
  if (!query) return all
  const q = query.toLowerCase()
  return all.filter(
    (it) =>
      it.label.toLowerCase().includes(q) ||
      (Array.isArray(it.keywords) && it.keywords.some((k) => k.toLowerCase().includes(q))),
  )
}

function renderMenu(menu, items, activeIndex) {
  let html = ''
  let lastGroup = ''
  items.forEach((item, i) => {
    if (item.group !== lastGroup) {
      html += `<div class="slash-menu-group">${escapeHtml(item.group)}</div>`
      lastGroup = item.group
    }
    const active = i === activeIndex ? ' is-active' : ''
    html += `
      <button type="button" data-index="${i}" class="slash-menu-item${active}">
        <span class="slash-menu-icon">${escapeHtml(item.icon || '')}</span>
        <span class="slash-menu-label">${escapeHtml(item.label)}</span>
      </button>
    `
  })
  menu.innerHTML = html
}

function positionMenu(editor, menu) {
  const { from } = editor.state.selection
  const coords = editor.view.coordsAtPos(from)
  menu.style.left = `${coords.left + window.scrollX}px`
  menu.style.top = `${coords.bottom + window.scrollY + 4}px`
}

function positionMenuAtElement(anchor, menu) {
  const rect = anchor.getBoundingClientRect()
  menu.style.left = `${rect.left + window.scrollX}px`
  menu.style.top = `${rect.bottom + window.scrollY + 6}px`
}

function executeItem(editor, item, slashFrom) {
  const { $from } = editor.state.selection
  if (typeof slashFrom === 'number' && slashFrom >= 0 && slashFrom < $from.pos) {
    editor.chain().deleteRange({ from: slashFrom, to: $from.pos }).run()
  }
  item.cmd(editor)
}

function escapeHtml(str) {
  const d = document.createElement('div')
  d.textContent = String(str ?? '')
  return d.innerHTML
}
