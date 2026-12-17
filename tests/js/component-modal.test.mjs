import { beforeEach, describe, expect, it, vi } from 'vitest'
import { Editor } from '@tiptap/core'
import { StarterKit } from '@tiptap/starter-kit'

import { ComponentBlock, openComponentParamsModal } from '../../admin/src/editor/extensions/component-block.js'
import { filterItems } from '../../admin/src/editor/ui/slash-menu.js'

const EXTERNAL_SOURCE_DEF = {
  name: 'External Source',
  icon: '📡',
  placeable: ['block', 'slot'],
  params: [
    { name: 'slug', label: 'Source slug', type: 'text', default: '' },
    { name: 'title', label: 'Heading', type: 'text', default: '' },
    { name: 'group', label: 'Group / Section filter', type: 'text', default: '' },
    { name: 'limit', label: 'Number of items', type: 'number', default: 6 },
    {
      name: 'layout',
      label: 'Layout',
      type: 'select',
      default: 'cards',
      options: [
        { value: 'cards', label: 'Cards' },
        { value: 'list', label: 'List' },
      ],
    },
    {
      name: 'link_mode',
      label: 'Link destination',
      type: 'select',
      default: '',
      options: [
        { value: '', label: 'Source default' },
        { value: 'external', label: 'External URL' },
        { value: 'internal', label: 'Internal page' },
      ],
    },
    { name: 'show_image', label: 'Show thumbnail images', type: 'boolean', default: true },
    { name: 'show_excerpt', label: 'Show excerpts', type: 'boolean', default: true },
    { name: 'show_date', label: 'Show dates', type: 'boolean', default: true },
  ],
}

describe('ComponentParamsModal', () => {
  beforeEach(() => {
    document.body.innerHTML = ''
    window.typedockComponentDefs = {
      faq_item: {
        name: 'FAQ Accordion',
        icon: '❓',
        placeable: ['block', 'slot'],
        params: [
          { name: 'question', label: 'Question', type: 'text', default: 'Q?' },
          { name: 'answer', label: 'Answer', type: 'textarea', default: 'Some answer text' },
          { name: 'schema', label: 'Output FAQPage JSON-LD', type: 'boolean', default: true },
        ],
      },
      external_source: EXTERNAL_SOURCE_DEF,
    }
  })

  it('does not close when dragging text selection from textarea to outside the modal', () => {
    openComponentParamsModal('faq_item', { answer: 'Select me across modal edge' }, vi.fn())

    const overlay = document.querySelector('.component-modal-overlay')
    const textarea = document.querySelector('textarea[name="answer"]')
    expect(overlay).not.toBeNull()
    expect(textarea).not.toBeNull()

    textarea.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
    overlay.dispatchEvent(new MouseEvent('mouseup', { bubbles: true }))
    overlay.dispatchEvent(new MouseEvent('click', { bubbles: true }))

    expect(document.querySelector('.component-modal-overlay')).not.toBeNull()
  })

  it('does not close when mousedown starts on overlay and mouseup ends inside modal', () => {
    openComponentParamsModal('faq_item', {}, vi.fn())

    const overlay = document.querySelector('.component-modal-overlay')
    const modal = document.querySelector('.component-modal')

    overlay.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
    modal.dispatchEvent(new MouseEvent('mouseup', { bubbles: true }))
    overlay.dispatchEvent(new MouseEvent('click', { bubbles: true }))

    expect(document.querySelector('.component-modal-overlay')).not.toBeNull()
  })

  it('closes when both mousedown and click occur directly on the overlay backdrop', () => {
    openComponentParamsModal('faq_item', {}, vi.fn())

    const overlay = document.querySelector('.component-modal-overlay')
    overlay.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
    overlay.dispatchEvent(new MouseEvent('mouseup', { bubbles: true }))
    overlay.dispatchEvent(new MouseEvent('click', { bubbles: true }))

    expect(document.querySelector('.component-modal-overlay')).toBeNull()
  })

  it('matches component blocks in slash menu by both display label and component type slug', () => {
    expect(filterItems('faq').some((item) => item.label === 'FAQ Accordion')).toBe(true)
    expect(filterItems('faq_item').some((item) => item.label === 'FAQ Accordion')).toBe(true)
  })

  it('updates only the clicked external_source block even when another block or paragraph is selected', () => {
    const mount = document.createElement('div')
    document.body.appendChild(mount)

    const initialDoc = {
      type: 'doc',
      content: [
        { type: 'paragraph', content: [{ type: 'text', text: 'Intro' }] },
        {
          type: 'componentBlock',
          attrs: {
            component: 'external_source',
            params: {
              slug: 'news',
              title: 'Latest News',
              group: 'tech',
              limit: 4,
              layout: 'list',
              link_mode: 'external',
              show_image: false,
              show_excerpt: true,
              show_date: true,
              custom_extra: 'keep-me',
            },
          },
        },
        {
          type: 'componentBlock',
          attrs: {
            component: 'external_source',
            params: {
              slug: 'videos',
              title: 'Videos',
              group: '',
              limit: 3,
              layout: 'cards',
              link_mode: 'internal',
              show_image: true,
              show_excerpt: false,
              show_date: false,
            },
          },
        },
      ],
    }

    const editor = new Editor({
      element: mount,
      extensions: [StarterKit, ComponentBlock],
      content: initialDoc,
    })

    try {
      // 1. Selection is inside the intro paragraph (common right after opening a saved page).
      editor.commands.setTextSelection(2)
      const editButtons = mount.querySelectorAll('.component-edit')
      expect(editButtons.length).toBe(2)

      // Click edit on the FIRST external_source block and change only its limit.
      editButtons[0].click()
      const limitInput = document.querySelector('.component-modal input[name="limit"]')
      expect(limitInput.value).toBe('4')
      limitInput.value = '8'
      document.querySelector('.component-modal [data-action="save"]').click()

      let blocks = editor.getJSON().content.filter((n) => n.type === 'componentBlock')
      expect(blocks[0].attrs.params).toEqual({
        slug: 'news',
        title: 'Latest News',
        group: 'tech',
        limit: 8,
        layout: 'list',
        link_mode: 'external',
        show_image: false,
        show_excerpt: true,
        show_date: true,
        custom_extra: 'keep-me',
      })
      expect(blocks[1].attrs.params.slug).toBe('videos')

      // 2. Select the FIRST componentBlock, then click edit on the SECOND componentBlock.
      // Previously updateAttributes('componentBlock', ...) overwrote the first block with the second's params.
      let firstPos = null
      editor.state.doc.descendants((node, pos) => {
        if (node.type.name === 'componentBlock' && firstPos === null) {
          firstPos = pos
        }
      })
      editor.commands.setNodeSelection(firstPos)

      const refreshedEditButtons = mount.querySelectorAll('.component-edit')
      refreshedEditButtons[1].click()
      const slugInput = document.querySelector('.component-modal input[name="slug"]')
      expect(slugInput.value).toBe('videos')
      const titleInput = document.querySelector('.component-modal input[name="title"]')
      titleInput.value = 'Updated Videos'
      document.querySelector('.component-modal [data-action="save"]').click()

      blocks = editor.getJSON().content.filter((n) => n.type === 'componentBlock')
      expect(blocks[0].attrs.params.slug).toBe('news')
      expect(blocks[0].attrs.params.title).toBe('Latest News')
      expect(blocks[0].attrs.params.limit).toBe(8)
      expect(blocks[1].attrs.params).toEqual({
        slug: 'videos',
        title: 'Updated Videos',
        group: '',
        limit: 3,
        layout: 'cards',
        link_mode: 'internal',
        show_image: true,
        show_excerpt: false,
        show_date: false,
      })

      // 3. HTML round-trip (copy/paste & drag-drop) preserves component and all params.
      const serializedHTML = editor.getHTML()
      const editor2 = new Editor({
        element: document.createElement('div'),
        extensions: [StarterKit, ComponentBlock],
        content: serializedHTML,
      })
      const parsedBlocks = editor2.getJSON().content.filter((n) => n.type === 'componentBlock')
      expect(parsedBlocks).toHaveLength(2)
      expect(parsedBlocks[0].attrs.component).toBe('external_source')
      expect(parsedBlocks[0].attrs.params.slug).toBe('news')
      expect(parsedBlocks[0].attrs.params.limit).toBe(8)
      expect(parsedBlocks[1].attrs.component).toBe('external_source')
      expect(parsedBlocks[1].attrs.params.slug).toBe('videos')
      expect(parsedBlocks[1].attrs.params.title).toBe('Updated Videos')
      editor2.destroy()
    } finally {
      editor.destroy()
    }
  })
})
