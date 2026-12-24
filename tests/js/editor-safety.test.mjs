import { describe, it, expect, beforeEach } from 'vitest'
import { mountEditor } from '../../admin/src/editor/index.js'

function setupDOM(initialBodyValue) {
  document.body.innerHTML = `
    <form id="post-form">
      <input type="hidden" id="body-field" name="body" />
      <div id="editor"></div>
      <button type="submit" id="save-btn">Save</button>
    </form>
  `
  const input = document.getElementById('body-field')
  input.value = initialBodyValue
  return {
    form: document.getElementById('post-form'),
    input,
    el: document.getElementById('editor'),
    saveBtn: document.getElementById('save-btn'),
  }
}

describe('editor safe loading (W01)', () => {
  beforeEach(() => {
    document.body.innerHTML = ''
    delete window.typedockEditor
  })

  it('loads subscript and superscript marks without clearing content', () => {
    const raw = JSON.stringify({
      type: 'doc',
      content: [
        {
          type: 'paragraph',
          content: [
            { type: 'text', text: 'H' },
            { type: 'text', text: '2', marks: [{ type: 'subscript' }] },
            { type: 'text', text: 'O and x' },
            { type: 'text', text: '2', marks: [{ type: 'superscript' }] },
          ],
        },
      ],
    })
    const { el, input, saveBtn } = setupDOM(raw)
    const editor = mountEditor(el, input)
    expect(editor).not.toBeNull()
    expect(el.dataset.editorBlocked).toBeUndefined()
    expect(saveBtn.disabled).toBe(false)
    expect(editor.getHTML()).toContain('<sub>2</sub>')
    expect(editor.getHTML()).toContain('<sup>2</sup>')
    editor.destroy()
  })

  it('blocks editing and preserves body-field when document contains an unknown node', () => {
    const raw = JSON.stringify({
      type: 'doc',
      content: [{ type: 'unknownCustomWidget', attrs: { id: 'abc' } }],
    })
    const { el, input, saveBtn } = setupDOM(raw)
    const editor = mountEditor(el, input)
    expect(editor).toBeNull()
    expect(el.dataset.editorBlocked).toBe('1')
    expect(saveBtn.disabled).toBe(true)
    expect(input.value).toBe(raw)
    expect(el.textContent).toContain('Unsupported node type: unknownCustomWidget')
  })

  it('blocks editing and preserves body-field when body is invalid JSON', () => {
    const raw = '<p>legacy raw html</p>'
    const { el, input, saveBtn } = setupDOM(raw)
    const editor = mountEditor(el, input)
    expect(editor).toBeNull()
    expect(el.dataset.editorBlocked).toBe('1')
    expect(saveBtn.disabled).toBe(true)
    expect(input.value).toBe(raw)
  })
})
