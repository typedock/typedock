import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { Editor } from '@tiptap/core'
import { StarterKit } from '@tiptap/starter-kit'

import { CustomImage } from '../../admin/src/editor/extensions/custom-image.js'

describe('CustomImage NodeView', () => {
  let host
  let editor

  beforeEach(() => {
    document.body.innerHTML = ''
    host = document.createElement('div')
    document.body.appendChild(host)
    editor = new Editor({
      element: host,
      extensions: [StarterKit, CustomImage],
      content: {
        type: 'doc',
        content: [
          { type: 'paragraph', content: [{ type: 'text', text: 'Intro paragraph' }] },
          {
            type: 'image',
            attrs: {
              src: '/uploads/sample.jpg',
              alt: 'Sample',
              align: 'left',
              width: 320,
              caption: '',
            },
          },
        ],
      },
    })
    // Cursor sits inside the intro paragraph, NOT on the image NodeSelection.
    editor.commands.setTextSelection(2)
  })

  afterEach(() => {
    editor?.destroy()
  })

  function getImageNode() {
    return editor.getJSON().content.find((n) => n.type === 'image')
  }

  it('resizes the image via mouse drag even when the image node is not selected', () => {
    const figure = host.querySelector('figure.editor-image')
    const img = figure.querySelector('img')
    const handle = figure.querySelector('.image-resize-handle')

    img.getBoundingClientRect = () => ({ width: 320, height: 180 })

    handle.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true, clientX: 400, button: 0 }))
    expect(figure.classList.contains('is-resizing')).toBe(true)
    expect(figure.getAttribute('draggable')).toBe('false')

    window.dispatchEvent(new MouseEvent('mousemove', { bubbles: true, cancelable: true, clientX: 520 }))
    expect(img.style.width).toBe('440px')

    window.dispatchEvent(new MouseEvent('mouseup', { bubbles: true, cancelable: true, clientX: 520 }))
    expect(figure.classList.contains('is-resizing')).toBe(false)
    expect(figure.getAttribute('draggable')).toBe('true')
    expect(getImageNode().attrs.width).toBe(440)
  })

  it('doubles drag delta for centered images so the right handle tracks the cursor', () => {
    const figure = host.querySelector('figure.editor-image')
    const centerBtn = figure.querySelector('.image-align-bar button[data-align="center"]')
    centerBtn.click()
    expect(getImageNode().attrs.align).toBe('center')

    const img = figure.querySelector('img')
    const handle = figure.querySelector('.image-resize-handle')
    img.getBoundingClientRect = () => ({ width: 300, height: 180 })

    handle.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true, clientX: 400, button: 0 }))
    window.dispatchEvent(new MouseEvent('mousemove', { bubbles: true, cancelable: true, clientX: 450 }))
    window.dispatchEvent(new MouseEvent('mouseup', { bubbles: true, cancelable: true, clientX: 450 }))

    expect(getImageNode().attrs.width).toBe(400)
  })

  it('updates alignment when align bar buttons are clicked without selecting the image first', () => {
    const rightBtn = host.querySelector('.image-align-bar button[data-align="right"]')
    rightBtn.click()
    expect(getImageNode().attrs.align).toBe('right')
    expect(host.querySelector('figure.editor-image').className).toContain('editor-image--right')
  })

  it('allows focusing and editing the caption input and inserts a trailing paragraph on Enter', () => {
    const figure = host.querySelector('figure.editor-image')
    const input = figure.querySelector('.image-caption-input')
    expect(input).not.toBeNull()
    expect(input.placeholder).toBe('Add caption…')

    input.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }))
    input.focus()
    expect(document.activeElement).toBe(input)
    expect(figure.getAttribute('draggable')).toBe('false')

    input.value = '  Sunset over Tokyo  '
    input.dispatchEvent(new Event('input', { bubbles: true }))
    expect(getImageNode().attrs.caption).toBe('  Sunset over Tokyo  ')
    expect(document.activeElement).toBe(input)

    // IME composing Enter should NOT blur the caption input.
    const composingEnter = new KeyboardEvent('keydown', {
      key: 'Enter',
      bubbles: true,
      cancelable: true,
      isComposing: true,
    })
    input.dispatchEvent(composingEnter)
    expect(composingEnter.defaultPrevented).toBe(false)
    expect(document.activeElement).toBe(input)

    // Non-composing Enter commits, trims, inserts a new paragraph after the image,
    // and places the cursor inside that new paragraph.
    const enter = new KeyboardEvent('keydown', {
      key: 'Enter',
      bubbles: true,
      cancelable: true,
      isComposing: false,
    })
    input.dispatchEvent(enter)
    expect(enter.defaultPrevented).toBe(true)
    expect(getImageNode().attrs.caption).toBe('Sunset over Tokyo')
    expect(figure.getAttribute('draggable')).toBe('true')

    const content = editor.getJSON().content
    expect(content).toHaveLength(3)
    expect(content[2].type).toBe('paragraph')
    // Intro paragraph (17) + image (1) = 18; inside new paragraph = 19
    expect(editor.state.selection.from).toBe(19)
  })

  it('moves cursor to an existing paragraph after the image on caption Enter without duplicating', () => {
    editor.commands.setContent({
      type: 'doc',
      content: [
        { type: 'paragraph', content: [{ type: 'text', text: 'Before' }] },
        {
          type: 'image',
          attrs: { src: '/uploads/sample.jpg', alt: 'Sample', align: 'center', caption: '' },
        },
        { type: 'paragraph', content: [{ type: 'text', text: 'After' }] },
      ],
    })
    // Cursor starts BEFORE the image.
    editor.commands.setTextSelection(2)

    const input = host.querySelector('.image-caption-input')
    input.focus()
    input.value = 'Cap'
    input.dispatchEvent(new Event('input', { bubbles: true }))
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))

    const content = editor.getJSON().content
    expect(content).toHaveLength(3)
    // "Before" paragraph (8) + image (1) = 9; start of "After" paragraph = 10
    expect(editor.state.selection.from).toBe(10)
    expect(editor.state.selection.$from.parent.textContent).toBe('After')
  })
})
