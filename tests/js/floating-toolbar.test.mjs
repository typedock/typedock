import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { Editor } from '@tiptap/core'
import { StarterKit } from '@tiptap/starter-kit'

import { FloatingToolbar, convertSelectionToCodeBlock } from '../../admin/src/editor/ui/floating-toolbar.js'

function createEditorStub() {
  const handlers = {}
  return {
    isFocused: true,
    state: { selection: { from: 1, to: 5, empty: false } },
    view: {
      coordsAtPos: () => ({ left: 100, top: 100 }),
    },
    on: vi.fn((event, handler) => {
      handlers[event] = handler
    }),
    isActive: vi.fn(() => false),
    chain: vi.fn(() => ({
      focus: () => ({
        toggleBold: () => ({ run: vi.fn() }),
        toggleItalic: () => ({ run: vi.fn() }),
        toggleStrike: () => ({ run: vi.fn() }),
        toggleCode: () => ({ run: vi.fn() }),
        toggleCodeBlock: () => ({ run: vi.fn() }),
        toggleHighlight: () => ({ run: vi.fn() }),
        setParagraph: () => ({ run: vi.fn() }),
        toggleHeading: () => ({ run: vi.fn() }),
      }),
    })),
    getAttributes: vi.fn(() => ({})),
    __handlers: handlers,
  }
}

describe('FloatingToolbar', () => {
  beforeEach(() => {
    document.body.innerHTML = ''
    delete window.TypeDockEditorApi
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('keeps toolbar buttons from stealing the editor selection', () => {
    FloatingToolbar.init(createEditorStub())

    const button = document.querySelector('.floating-toolbar button[data-cmd="bold"]')
    const event = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
    button.dispatchEvent(event)

    expect(event.defaultPrevented).toBe(true)
  })

  it('allows the block type select to open normally', () => {
    FloatingToolbar.init(createEditorStub())

    const select = document.querySelector('.floating-toolbar select[data-cmd="heading"]')
    const event = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
    select.dispatchEvent(event)

    expect(event.defaultPrevented).toBe(false)
  })

  it('keeps the toolbar open while the block type select is being used', () => {
    vi.useFakeTimers()
    const editor = createEditorStub()
    FloatingToolbar.init(editor)

    const toolbar = document.querySelector('.floating-toolbar')
    const select = toolbar.querySelector('select[data-cmd="heading"]')
    editor.__handlers.selectionUpdate()
    expect(toolbar.hidden).toBe(false)

    select.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }))
    editor.isFocused = false
    editor.__handlers.transaction()
    editor.__handlers.blur()
    vi.advanceTimersByTime(100)

    expect(toolbar.hidden).toBe(false)
  })

  it('hides the inline toolbar on multi-cell table CellSelection', () => {
    const editor = createEditorStub()
    editor.state.selection = { from: 2, to: 10, empty: false, $anchorCell: {} }
    FloatingToolbar.init(editor)

    const toolbar = document.querySelector('.floating-toolbar')
    editor.__handlers.selectionUpdate()
    expect(toolbar.hidden).toBe(true)
  })

  it('converts selected multiple paragraphs and hard breaks into a single code block', () => {
    const host = document.createElement('div')
    document.body.appendChild(host)
    const editor = new Editor({
      element: host,
      extensions: [StarterKit],
      content: '<p>keep me</p><p>line 1<br>line 2</p><p>line 3</p>',
    })

    // Select across the 2nd and 3rd paragraphs (preserving the 1st paragraph)
    editor.commands.setTextSelection({ from: 11, to: 30 })
    convertSelectionToCodeBlock(editor)

    const json = editor.getJSON()
    expect(json.content[0]).toEqual({
      type: 'paragraph',
      content: [{ type: 'text', text: 'keep me' }],
    })
    expect(json.content[1]).toEqual({
      type: 'codeBlock',
      attrs: { language: null },
      content: [{ type: 'text', text: 'line 1\nline 2\nline 3' }],
    })
    expect(editor.isActive('codeBlock')).toBe(true)

    editor.destroy()
  })

  it('shows codeBlock option in block type select and syncs active codeBlock state', () => {
    const editor = createEditorStub()
    editor.isActive = vi.fn((type) => type === 'codeBlock')
    FloatingToolbar.init(editor)

    const select = document.querySelector('.floating-toolbar select[data-cmd="heading"]')
    const optionValues = Array.from(select.options).map((o) => o.value)
    expect(optionValues).toContain('codeBlock')

    editor.__handlers.selectionUpdate()
    expect(select.value).toBe('codeBlock')
  })
})
