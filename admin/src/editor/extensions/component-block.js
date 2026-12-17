import { Node } from '@tiptap/core'

function escapeHtml(str) {
  return String(str ?? '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

const HIDDEN_SUMMARY_KEYS = new Set(['passcode', 'passcode_hash', 'passcode_ver', 'clear_passcode'])

function cloneParamsObject(params) {
  if (!params || typeof params !== 'object' || Array.isArray(params)) return {}
  return { ...params }
}

function summarizeParams(params) {
  const obj = params || {}
  const parts = []
  for (const [k, v] of Object.entries(obj)) {
    if (HIDDEN_SUMMARY_KEYS.has(k)) continue
    if (v === '' || v === null || v === undefined || v === false) continue
    if (Array.isArray(v)) {
      if (v.length === 0) continue
      const flat = v.map((item) => String(item ?? '')).join(', ')
      const short = flat.length > 60 ? flat.slice(0, 57) + '…' : flat
      parts.push(`${k}: ${short}`)
      continue
    }
    const raw = typeof v === 'object' ? JSON.stringify(v) : String(v)
    const flat = raw.replace(/\s+/g, ' ').trim()
    if (!flat) continue
    const short = flat.length > 60 ? flat.slice(0, 57) + '…' : flat
    parts.push(`${k}: ${short}`)
  }
  if ((obj.passcode || obj.passcode_hash) && !obj.clear_passcode) {
    parts.push('passcode: ••••')
  }
  return parts.slice(0, 4).join(', ')
}

function normalizeOptions(options) {
  if (Array.isArray(options)) return options
  if (options && typeof options === 'object') {
    return Object.entries(options).map(([value, label]) => ({ value, label }))
  }
  return []
}

function normalizeMultiValue(val) {
  if (Array.isArray(val)) {
    return new Set(val.map((v) => String(v ?? '').trim()).filter(Boolean))
  }
  if (typeof val === 'string' && val.trim() !== '') {
    return new Set(
      val
        .split(',')
        .map((v) => v.trim())
        .filter(Boolean)
    )
  }
  return new Set()
}

export const ComponentBlock = Node.create({
  name: 'componentBlock',
  group: 'block',
  atom: true,
  selectable: true,
  draggable: true,

  addAttributes() {
    return {
      component: {
        default: '',
        parseHTML: (el) => el.getAttribute('data-component') || '',
      },
      params: {
        default: {},
        parseHTML: (el) => {
          const raw = el.getAttribute('data-params')
          if (!raw) return {}
          try {
            return cloneParamsObject(JSON.parse(raw))
          } catch (_) {
            return {}
          }
        },
      },
    }
  },

  parseHTML() {
    return [{ tag: 'div[data-component]' }]
  },

  renderHTML({ node }) {
    return [
      'div',
      {
        'data-component': node.attrs.component,
        'data-params': JSON.stringify(node.attrs.params || {}),
      },
    ]
  },

  addCommands() {
    return {
      setComponentBlock:
        (component, params = {}) =>
        ({ chain }) =>
          chain()
            .insertContent({
              type: 'componentBlock',
              attrs: { component, params: cloneParamsObject(params) },
            })
            .run(),
    }
  },

  addNodeView() {
    return ({ node, editor, getPos }) => {
      const dom = document.createElement('div')
      dom.className = 'component-block'
      dom.contentEditable = 'false'

      let currentNode = node

      const render = (attrs) => {
        const d = window.typedockComponentDefs?.[attrs.component]
        dom.innerHTML = `
          <div class="component-placeholder">
            <span class="component-icon">${escapeHtml(d?.icon || '🧩')}</span>
            <span class="component-name">${escapeHtml(d?.name || attrs.component)}</span>
            <span class="component-params">${escapeHtml(summarizeParams(attrs.params))}</span>
            <div class="component-actions">
              <button type="button" class="component-edit" title="Edit parameters">⚙</button>
              <button type="button" class="component-delete" title="Remove">×</button>
            </div>
          </div>
        `
        dom.querySelector('.component-edit').addEventListener('click', (e) => {
          e.preventDefault()
          e.stopPropagation()
          openComponentParamsModal(currentNode.attrs.component, currentNode.attrs.params, (newParams) => {
            if (typeof getPos !== 'function') return
            const pos = getPos()
            if (typeof pos !== 'number') return
            editor
              .chain()
              .focus()
              .command(({ tr, state }) => {
                const target = state.doc.nodeAt(pos)
                if (!target || target.type.name !== 'componentBlock') return false
                tr.setNodeMarkup(pos, undefined, {
                  ...target.attrs,
                  params: cloneParamsObject(newParams),
                })
                return true
              })
              .run()
          })
        })
        dom.querySelector('.component-delete').addEventListener('click', (e) => {
          e.preventDefault()
          e.stopPropagation()
          if (typeof getPos !== 'function') return
          const pos = getPos()
          if (typeof pos !== 'number') return
          const target = editor.state.doc.nodeAt(pos)
          if (!target || target.type.name !== 'componentBlock') return
          editor.chain().focus().deleteRange({ from: pos, to: pos + target.nodeSize }).run()
        })
      }

      render(currentNode.attrs)

      return {
        dom,
        stopEvent: () => true,
        ignoreMutation: () => true,
        update: (updatedNode) => {
          if (updatedNode.type.name !== 'componentBlock') return false
          currentNode = updatedNode
          render(updatedNode.attrs)
          return true
        },
      }
    }
  },
})

export function openComponentParamsModal(componentType, currentParams, onSave) {
  const def = window.typedockComponentDefs?.[componentType]
  const params = def?.params || []

  const overlay = document.createElement('div')
  overlay.className = 'component-modal-overlay'

  const modal = document.createElement('div')
  modal.className = 'component-modal'

  const close = () => overlay.remove()

  let fields = ''
  for (const p of params) {
    const val = currentParams?.[p.name] ?? p.default ?? ''
    const label = escapeHtml(p.label || p.name)
    const hint = p.hint ? `<small>${escapeHtml(p.hint)}</small>` : ''
    if (p.type === 'number' || p.type === 'integer') {
      fields += `<label class="form-group"><span>${label}</span>
        <input type="number" name="${escapeHtml(p.name)}" value="${escapeHtml(val)}">${hint}</label>`
    } else if (p.type === 'boolean') {
      const checked = val === true || val === 'true' ? 'checked' : ''
      fields += `<label class="form-group"><span>${label}</span>
        <input type="checkbox" name="${escapeHtml(p.name)}" ${checked}>${hint}</label>`
    } else if (p.type === 'multiselect') {
      const selected = normalizeMultiValue(val)
      const opts = normalizeOptions(p.options)
      if (opts.length === 0) {
        fields += `<div class="form-group" data-multiselect="${escapeHtml(p.name)}"><span>${label}</span>
          <p class="meta-hint">No options configured yet.</p>${hint}</div>`
      } else {
        const checkboxes = opts
          .map((o) => {
            const v = typeof o === 'object' ? o.value : o
            const lbl = typeof o === 'object' ? o.label : o
            const checked = selected.has(String(v)) ? 'checked' : ''
            return `<label style="display:flex;align-items:center;gap:6px;font-weight:400;margin:4px 0">
              <input type="checkbox" data-multiselect-item="${escapeHtml(p.name)}" value="${escapeHtml(v)}" ${checked}>
              <span>${escapeHtml(lbl)}</span>
            </label>`
          })
          .join('')
        fields += `<div class="form-group" data-multiselect="${escapeHtml(p.name)}"><span>${label}</span>
          <div style="border:1px solid #cbd5e1;border-radius:6px;padding:6px 10px;max-height:160px;overflow-y:auto">${checkboxes}</div>${hint}</div>`
      }
    } else if (p.type === 'password') {
      const hasExistingHash = p.name === 'passcode' && Boolean(currentParams?.passcode_hash)
      const ph = hasExistingHash ? 'Leave blank to keep existing passcode' : ''
      fields += `<label class="form-group"><span>${label}</span>
        <input type="password" name="${escapeHtml(p.name)}" value="" autocomplete="new-password" placeholder="${escapeHtml(ph)}">${hint}</label>`
    } else if (p.type === 'select') {
      const normalizedOpts = normalizeOptions(p.options)
      const valStr = String(val)
      let matched = false
      let opts = normalizedOpts
        .map((o) => {
          const v = typeof o === 'object' ? o.value : o
          const lbl = typeof o === 'object' ? o.label : o
          const isSel = String(v) === valStr
          if (isSel) matched = true
          const sel = isSel ? 'selected' : ''
          return `<option value="${escapeHtml(v)}" ${sel}>${escapeHtml(lbl)}</option>`
        })
        .join('')
      if (!matched && valStr !== '') {
        opts += `<option value="${escapeHtml(valStr)}" selected>${escapeHtml(valStr)}</option>`
      }
      fields += `<label class="form-group"><span>${label}</span>
        <select name="${escapeHtml(p.name)}">${opts}</select>${hint}</label>`
    } else if (p.type === 'textarea') {
      fields += `<label class="form-group"><span>${label}</span>
        <textarea name="${escapeHtml(p.name)}" rows="5">${escapeHtml(val)}</textarea>${hint}</label>`
    } else {
      fields += `<label class="form-group"><span>${label}</span>
        <input type="text" name="${escapeHtml(p.name)}" value="${escapeHtml(val)}">${hint}</label>`
    }
  }

  modal.innerHTML = `
    <div class="component-modal-header">
      <h3>${escapeHtml(def?.name || componentType)}</h3>
      <button type="button" class="component-modal-close">×</button>
    </div>
    <form class="component-modal-body">
      ${fields || '<p class="meta-hint">This component has no configurable parameters.</p>'}
    </form>
    <div class="component-modal-footer">
      <button type="button" class="btn btn-secondary" data-action="cancel">Cancel</button>
      <button type="button" class="btn btn-primary" data-action="save">Save</button>
    </div>
  `
  overlay.appendChild(modal)
  document.body.appendChild(overlay)

  modal.querySelector('.component-modal-close').addEventListener('click', close)
  modal.querySelector('[data-action="cancel"]').addEventListener('click', close)
  modal.querySelector('[data-action="save"]').addEventListener('click', () => {
    const form = modal.querySelector('form')
    const out = cloneParamsObject(currentParams)
    for (const p of params) {
      if (p.type === 'multiselect') {
        const items = form.querySelectorAll(`input[data-multiselect-item="${CSS.escape(p.name)}"]:checked`)
        out[p.name] = Array.from(items).map((el) => el.value)
        continue
      }
      const el = form.elements.namedItem(p.name)
      if (!el) continue
      if (p.type === 'boolean') out[p.name] = el.checked
      else if (p.type === 'number' || p.type === 'integer') {
        const n = el.value === '' ? null : Number(el.value)
        out[p.name] = Number.isFinite(n) ? n : null
      } else out[p.name] = el.value
    }
    if (out.clear_passcode) {
      delete out.passcode_hash
      delete out.passcode_ver
    } else {
      if (currentParams?.passcode_hash) out.passcode_hash = currentParams.passcode_hash
      if (currentParams?.passcode_ver) out.passcode_ver = currentParams.passcode_ver
    }
    onSave(out)
    close()
  })

  // Only close on backdrop click when both press and release happen directly on the overlay,
  // so text selection drags starting inside inputs/textareas and ending outside do not dismiss the modal.
  let startedOnOverlay = false
  const onPointerDown = (e) => {
    startedOnOverlay = e.target === overlay
  }
  const onPointerUp = (e) => {
    if (e.target !== overlay) startedOnOverlay = false
  }
  overlay.addEventListener('pointerdown', onPointerDown)
  overlay.addEventListener('mousedown', onPointerDown)
  overlay.addEventListener('pointerup', onPointerUp)
  overlay.addEventListener('mouseup', onPointerUp)
  overlay.addEventListener('click', (e) => {
    if (startedOnOverlay && e.target === overlay) close()
    startedOnOverlay = false
  })
}
