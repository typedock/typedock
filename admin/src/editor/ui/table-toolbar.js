/**
 * Contextual floating toolbar shown above the active table whenever the cursor
 * is inside a table cell. Provides WordPress-familiar controls for rows, columns,
 * headers, cell merge/split, and table deletion.
 */
export const TableToolbar = {
  init(editor) {
    const toolbar = document.createElement('div')
    toolbar.className = 'table-toolbar'
    toolbar.setAttribute('role', 'toolbar')
    toolbar.setAttribute('aria-label', 'Table controls')
    toolbar.hidden = true

    toolbar.innerHTML = `
      <button type="button" data-table-cmd="addRowBefore" title="Insert row above">+Row ↑</button>
      <button type="button" data-table-cmd="addRowAfter" title="Insert row below">+Row ↓</button>
      <button type="button" data-table-cmd="deleteRow" title="Delete row">−Row</button>
      <span class="toolbar-sep"></span>
      <button type="button" data-table-cmd="addColumnBefore" title="Insert column left">+Col ←</button>
      <button type="button" data-table-cmd="addColumnAfter" title="Insert column right">+Col →</button>
      <button type="button" data-table-cmd="deleteColumn" title="Delete column">−Col</button>
      <span class="toolbar-sep"></span>
      <button type="button" data-table-cmd="toggleHeaderRow" title="Toggle header row">H-Row</button>
      <button type="button" data-table-cmd="toggleHeaderColumn" title="Toggle header column">H-Col</button>
      <span class="toolbar-sep"></span>
      <button type="button" data-table-cmd="mergeCells" title="Merge selected cells">Merge</button>
      <button type="button" data-table-cmd="splitCell" title="Split merged cell">Split</button>
      <span class="toolbar-sep"></span>
      <button type="button" data-table-cmd="deleteTable" class="table-toolbar-danger" title="Delete table">Delete</button>
    `
    document.body.appendChild(toolbar)

    toolbar.addEventListener('mousedown', (e) => {
      e.preventDefault()
    })

    toolbar.addEventListener('click', (e) => {
      const btn = e.target.closest('button[data-table-cmd]')
      if (!btn || btn.disabled) return
      const cmd = btn.dataset.tableCmd
      const chain = editor.chain().focus()
      if (typeof chain[cmd] === 'function') {
        chain[cmd]().run()
      }
      updateTableToolbar(editor, toolbar)
    })

    const sync = () => updateTableToolbar(editor, toolbar)
    editor.on('selectionUpdate', sync)
    editor.on('transaction', sync)
    editor.on('focus', sync)
    editor.on('blur', () => {
      setTimeout(() => {
        if (!editor.isFocused && !toolbar.contains(document.activeElement)) {
          toolbar.hidden = true
        }
      }, 120)
    })

    const onViewportChange = () => {
      if (!toolbar.hidden) positionTableToolbar(editor, toolbar)
    }
    window.addEventListener('scroll', onViewportChange, true)
    window.addEventListener('resize', onViewportChange)

    editor.on('destroy', () => {
      window.removeEventListener('scroll', onViewportChange, true)
      window.removeEventListener('resize', onViewportChange)
      toolbar.remove()
    })

    return toolbar
  },
}

function findActiveTableDOM(editor) {
  const { $from } = editor.state.selection
  for (let d = $from.depth; d > 0; d--) {
    if ($from.node(d).type.name === 'table') {
      const dom = editor.view.nodeDOM($from.before(d))
      if (dom instanceof HTMLElement) {
        return dom.tagName === 'TABLE' ? dom : dom.querySelector('table') || dom
      }
    }
  }
  const domAtPos = editor.view.domAtPos($from.pos)
  const el = domAtPos?.node instanceof HTMLElement ? domAtPos.node : domAtPos?.node?.parentElement
  return el?.closest?.('table') || null
}

function updateTableToolbar(editor, toolbar) {
  if (!editor.isFocused || !editor.isActive('table')) {
    toolbar.hidden = true
    return
  }

  toolbar.hidden = false

  const mergeBtn = toolbar.querySelector('[data-table-cmd="mergeCells"]')
  const splitBtn = toolbar.querySelector('[data-table-cmd="splitCell"]')
  if (mergeBtn) mergeBtn.disabled = !editor.can().mergeCells()
  if (splitBtn) splitBtn.disabled = !editor.can().splitCell()

  positionTableToolbar(editor, toolbar)
}

function positionTableToolbar(editor, toolbar) {
  const tableEl = findActiveTableDOM(editor)
  if (!tableEl || typeof tableEl.getBoundingClientRect !== 'function') {
    toolbar.hidden = true
    return
  }
  const rect = tableEl.getBoundingClientRect()
  const maxLeft = Math.max(8, window.innerWidth - toolbar.offsetWidth - 8)
  const left = Math.min(maxLeft, Math.max(8, rect.left))
  const top = rect.top - toolbar.offsetHeight - 8

  toolbar.style.left = `${left + window.scrollX}px`
  toolbar.style.top = `${Math.max(8, top + window.scrollY)}px`
}
