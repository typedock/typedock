import './styles/editor.css'

import { Editor } from '@tiptap/core'
import { StarterKit } from '@tiptap/starter-kit'
import { Link } from '@tiptap/extension-link'
import { Placeholder } from '@tiptap/extension-placeholder'
import { CharacterCount } from '@tiptap/extension-character-count'
import { Typography } from '@tiptap/extension-typography'
import { TableKit } from '@tiptap/extension-table'

import { Highlight } from './extensions/highlight.js'
import { Subscript, Superscript } from './extensions/sub-sup.js'
import { CustomImage } from './extensions/custom-image.js'
import { Bookmark } from './extensions/bookmark.js'
import { Embed } from './extensions/embed.js'
import { ComponentBlock } from './extensions/component-block.js'
import {
  normalizePastedTableHTML,
  extractRawHTMLTableFromText,
  parseMarkdownTable,
} from './extensions/table-paste.js'

import { FloatingToolbar } from './ui/floating-toolbar.js'
import { TableToolbar } from './ui/table-toolbar.js'
import { SlashMenu } from './ui/slash-menu.js'
import { uploadImage } from './ui/image-upload.js'
import { EditorPublicApi } from './ui/public-api.js'

const EMPTY_DOC = { type: 'doc', content: [{ type: 'paragraph' }] }

export function parseInitialContentWithStatus(raw) {
  if (!raw || !String(raw).trim()) return { doc: EMPTY_DOC, isEmpty: true, error: null }
  try {
    const doc = JSON.parse(raw)
    if (doc && typeof doc === 'object' && doc.type === 'doc') {
      return { doc, isEmpty: false, error: null }
    }
  } catch (_) {
    // fall through
  }
  return { doc: null, isEmpty: false, error: 'The stored post body is not valid Tiptap JSON.' }
}

export function validateDocumentSchema(doc, schema) {
  if (!doc || typeof doc !== 'object' || !schema) {
    return 'Invalid editor document.'
  }
  const visit = (node) => {
    if (!node || typeof node !== 'object') return 'Malformed node in document.'
    if (typeof node.type !== 'string' || !schema.nodes[node.type]) {
      return `Unsupported node type: ${String(node.type || '(unknown)')}`
    }
    if (Array.isArray(node.marks)) {
      for (const mark of node.marks) {
        if (!mark || typeof mark.type !== 'string' || !schema.marks[mark.type]) {
          return `Unsupported mark type: ${String(mark?.type || '(unknown)')}`
        }
      }
    }
    if (Array.isArray(node.content)) {
      for (const child of node.content) {
        const err = visit(child)
        if (err) return err
      }
    }
    return null
  }
  const treeErr = visit(doc)
  if (treeErr) return treeErr
  try {
    schema.nodeFromJSON(doc)
  } catch (err) {
    return err?.message || 'Document does not match editor schema.'
  }
  return null
}

export function createEditor(element, { content, onUpdate, placeholder, addBlockLabel } = {}) {
  const effectivePlaceholder =
    placeholder ||
    element?.dataset?.placeholder ||
    'Write something… (+ or / for blocks)'
  const effectiveAddBlockLabel =
    addBlockLabel ||
    element?.dataset?.addBlockLabel ||
    'Add block'

  const editor = new Editor({
    element,
    extensions: [
      StarterKit.configure({
        heading: { levels: [2, 3, 4] },
        codeBlock: { HTMLAttributes: { class: 'editor-code-block' } },
        // StarterKit 3 ships Link by default; we want our own configured
        // copy below (openOnClick: false, restricted protocols).
        link: false,
      }),
      Link.configure({
        openOnClick: false,
        HTMLAttributes: { rel: 'noopener noreferrer' },
        protocols: ['http', 'https', 'mailto'],
      }),
      Placeholder.configure({
        placeholder: effectivePlaceholder,
      }),
      CharacterCount,
      Typography,
      TableKit.configure({
        table: {
          resizable: true,
          HTMLAttributes: { class: 'editor-table' },
        },
      }),
      Highlight,
      Subscript,
      Superscript,
      CustomImage,
      Bookmark,
      Embed,
      ComponentBlock,
    ],
    content: content || EMPTY_DOC,
    onUpdate: ({ editor }) => {
      if (onUpdate) onUpdate(editor.getJSON())
    },
    editorProps: {
      attributes: { class: 'typedock-editor' },
      transformPastedHTML: (html) => normalizePastedTableHTML(html),
      handleDrop: (view, event, _slice, moved) => {
        if (moved) return false
        const files = event.dataTransfer?.files
        if (!files?.length) return false
        const imageFile = Array.from(files).find((f) => f.type.startsWith('image/'))
        if (!imageFile) return false
        event.preventDefault()
        uploadImage(imageFile)
          .then((attrs) => editor.chain().focus().setImage(attrs).run())
          .catch((err) => console.error('Image upload failed', err))
        return true
      },
      handlePaste: (view, event) => {
        const files = event.clipboardData?.files
        if (files?.length) {
          const imageFile = Array.from(files).find((f) => f.type.startsWith('image/'))
          if (imageFile) {
            event.preventDefault()
            uploadImage(imageFile)
              .then((attrs) => editor.chain().focus().setImage(attrs).run())
              .catch((err) => console.error('Image upload failed', err))
            return true
          }
        }

        const html = event.clipboardData?.getData('text/html') || ''
        const text = event.clipboardData?.getData('text/plain') || ''
        if (!/<table\b/i.test(html) && text.trim()) {
          const rawTableHtml = extractRawHTMLTableFromText(text)
          if (rawTableHtml) {
            event.preventDefault()
            editor.chain().focus().insertContent(rawTableHtml).run()
            return true
          }
          const mdTable = parseMarkdownTable(text)
          if (mdTable) {
            event.preventDefault()
            editor.chain().focus().insertContent(mdTable).run()
            return true
          }
        }
        return false
      },
    },
  })

  FloatingToolbar.init(editor)
  TableToolbar.init(editor)
  SlashMenu.init(editor, { addBlockLabel: effectiveAddBlockLabel })
  return editor
}

function blockEditorForLoadError(el, form, reason) {
  el.dataset.editorBlocked = '1'
  el.innerHTML = ''
  const box = document.createElement('div')
  box.className = 'editor-load-error'
  box.setAttribute('role', 'alert')
  box.style.cssText =
    'padding:1rem;border:1px solid #dc2626;border-radius:8px;background:#fef2f2;color:#991b1b;font-size:.9rem;line-height:1.5;'
  const title = document.createElement('strong')
  title.textContent = 'Unable to open this post in the visual editor.'
  const detail = document.createElement('p')
  detail.style.cssText = 'margin:.4rem 0 0;'
  detail.textContent =
    'Saving and autosave have been disabled to prevent losing existing content. (' + reason + ')'
  box.appendChild(title)
  box.appendChild(detail)
  el.appendChild(box)

  if (form) {
    const saveBtn = form.querySelector('#save-btn')
    if (saveBtn) saveBtn.disabled = true
    form.addEventListener('submit', (e) => {
      e.preventDefault()
    })
  }
}

export function mountEditor(el = document.getElementById('editor'), bodyInput = document.getElementById('body-field')) {
  if (!el) return null
  const form = el.closest('form')
  const parsed = parseInitialContentWithStatus(bodyInput?.value)
  if (parsed.error) {
    blockEditorForLoadError(el, form, parsed.error)
    return null
  }

  let dirty = false
  const editor = createEditor(el, {
    content: EMPTY_DOC,
    onUpdate: (json) => {
      dirty = true
      if (bodyInput) bodyInput.value = JSON.stringify(json)
    },
  })

  if (!parsed.isEmpty) {
    const schemaErr = validateDocumentSchema(parsed.doc, editor.schema)
    if (schemaErr) {
      editor.destroy()
      blockEditorForLoadError(el, form, schemaErr)
      return null
    }
    editor.commands.setContent(parsed.doc, { emitUpdate: false })
  }

  EditorPublicApi.attach(editor, bodyInput)

  // Only sync initial empty doc so a brand-new post has valid JSON without
  // overwriting existing content on mount.
  if (bodyInput && parsed.isEmpty) {
    bodyInput.value = JSON.stringify(editor.getJSON())
  }

  // Final sync on submit only if the user edited the doc or it started empty.
  if (form) {
    form.addEventListener('submit', () => {
      if (bodyInput && (dirty || parsed.isEmpty)) {
        bodyInput.value = JSON.stringify(editor.getJSON())
      }
    })
  }

  // Expose for debugging / extensions.
  window.typedockEditor = editor
  return editor
}

function mount() {
  mountEditor()
}

if (document.readyState === 'loading') {
  document.addEventListener('DOMContentLoaded', mount)
} else {
  mount()
}
