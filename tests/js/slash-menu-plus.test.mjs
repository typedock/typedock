import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { Editor } from '@tiptap/core'
import { StarterKit } from '@tiptap/starter-kit'

import { SlashMenu } from '../../admin/src/editor/ui/slash-menu.js'

describe('SlashMenu + block inserter', () => {
  let host
  let editor

  beforeEach(() => {
    document.body.innerHTML = ''
    host = document.createElement('div')
    host.className = 'editor-surface'
    document.body.appendChild(host)
  })

  afterEach(() => {
    if (editor) {
      editor.destroy()
      editor = null
    }
    document.body.innerHTML = ''
  })

  it('shows + button immediately on an empty document and opens block menu on click', () => {
    editor = new Editor({
      element: host,
      extensions: [StarterKit],
      content: { type: 'doc', content: [{ type: 'paragraph' }] },
    })
    SlashMenu.init(editor, { addBlockLabel: 'ブロックを追加' })

    const plusBtn = host.querySelector('.editor-plus-btn')
    const menu = document.querySelector('.slash-menu')
    expect(plusBtn).not.toBeNull()
    expect(plusBtn.hidden).toBe(false)
    expect(plusBtn.getAttribute('aria-label')).toBe('ブロックを追加')
    expect(menu.hidden).toBe(true)

    plusBtn.click()
    expect(menu.hidden).toBe(false)
    expect(plusBtn.getAttribute('aria-expanded')).toBe('true')

    const h2Btn = Array.from(menu.querySelectorAll('button.slash-menu-item')).find((b) =>
      b.textContent.includes('Heading 2'),
    )
    expect(h2Btn).toBeTruthy()
    h2Btn.click()

    expect(menu.hidden).toBe(true)
    expect(editor.isActive('heading', { level: 2 })).toBe(true)
    expect(plusBtn.hidden).toBe(true)
  })

  it('hides + button once text is typed into the paragraph', () => {
    editor = new Editor({
      element: host,
      extensions: [StarterKit],
      content: { type: 'doc', content: [{ type: 'paragraph' }] },
    })
    SlashMenu.init(editor)

    const plusBtn = host.querySelector('.editor-plus-btn')
    expect(plusBtn.hidden).toBe(false)

    editor.commands.insertContent('Hello world')
    expect(plusBtn.hidden).toBe(true)
  })
})
