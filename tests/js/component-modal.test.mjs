import { beforeEach, describe, expect, it, vi } from 'vitest'

import { openComponentParamsModal } from '../../admin/src/editor/extensions/component-block.js'
import { filterItems } from '../../admin/src/editor/ui/slash-menu.js'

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
})
