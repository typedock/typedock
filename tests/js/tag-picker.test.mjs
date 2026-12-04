import { beforeEach, describe, expect, it } from 'vitest'

import tagPicker from '../../public/admin/assets/js/tag-picker.js'

const { initTagPicker, normalizeTagName } = tagPicker

function mountTagPickerDOM({ canCreate = true } = {}) {
  document.body.innerHTML = `
    <form id="post-form">
      <span id="td-tags-count"></span>
      <div id="td-tag-picker"
        data-can-create="${canCreate ? '1' : '0'}"
        data-popular-label="Popular tags"
        data-show-all-label="Show all tags"
        data-create-fmt='Create "%s" as a new tag'
        data-new-badge="NEW"
        data-empty-match="No matching tags.">
        <div class="td-tag-inputs"></div>
        <div class="td-tag-chips"></div>
        <div class="td-tag-combobox">
          <input type="text" class="td-tag-input" autocomplete="off">
          <div class="td-tag-dropdown" hidden></div>
        </div>
        <div class="td-tag-popular" hidden></div>
        <details class="td-tag-all" hidden>
          <summary class="td-tag-all-summary"></summary>
          <div class="td-tag-all-list"></div>
        </details>
      </div>
    </form>
  `
  return {
    form: document.getElementById('post-form'),
    root: document.getElementById('td-tag-picker'),
    input: document.querySelector('.td-tag-input'),
    dropdown: document.querySelector('.td-tag-dropdown'),
    chips: document.querySelector('.td-tag-chips'),
    inputs: document.querySelector('.td-tag-inputs'),
    popular: document.querySelector('.td-tag-popular'),
    allDetails: document.querySelector('.td-tag-all'),
    allSummary: document.querySelector('.td-tag-all-summary'),
    allList: document.querySelector('.td-tag-all-list'),
    count: document.getElementById('td-tags-count'),
  }
}

describe('TypeDockTagPicker', () => {
  beforeEach(() => {
    document.body.innerHTML = ''
  })

  it('normalizes tag names by trimming whitespace and leading #/＃', () => {
    expect(normalizeTagName('  #GoLang  ')).toBe('GoLang')
    expect(normalizeTagName('＃＃日本語タグ')).toBe('日本語タグ')
    expect(normalizeTagName('   ###  ')).toBe('')
  })

  it('renders initial selected chips, hidden tag_ids[] inputs, and count badge', () => {
    const dom = mountTagPickerDOM()
    const api = initTagPicker(dom.root, [
      { id: 't1', name: 'Go', slug: 'go', postCount: 10, selected: true },
      { id: 't2', name: 'SQLite', slug: 'sqlite', postCount: 5, selected: false },
    ])

    expect(api.getSelectedIds()).toEqual(['t1'])
    expect(dom.count.textContent).toBe('(1)')
    expect(dom.chips.querySelectorAll('.td-tag-chip')).toHaveLength(1)
    expect(dom.chips.textContent).toContain('#Go')
    const hidden = [...dom.inputs.querySelectorAll('input[name="tag_ids[]"]')].map((el) => el.value)
    expect(hidden).toEqual(['t1'])
  })

  it('filters dropdown by name and slug and creates pending new_tags[] on Enter', () => {
    const dom = mountTagPickerDOM()
    const api = initTagPicker(dom.root, [
      { id: 't1', name: '日本語', slug: 'japanese', postCount: 3, selected: false },
      { id: 't2', name: 'GoLang', slug: 'golang', postCount: 8, selected: false },
    ])

    // Filter by slug
    dom.input.value = 'japan'
    dom.input.dispatchEvent(new Event('input', { bubbles: true }))
    expect(dom.dropdown.hidden).toBe(false)
    expect(dom.dropdown.textContent).toContain('#日本語')

    // Select matching option with Enter
    dom.input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
    expect(api.getSelectedIds()).toEqual(['t1'])
    expect(dom.input.value).toBe('')

    // Type a brand-new tag with leading '#' and press Enter
    dom.input.value = '#TypeScript'
    dom.input.dispatchEvent(new Event('input', { bubbles: true }))
    expect(dom.dropdown.textContent).toContain('Create "TypeScript" as a new tag')
    dom.input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))

    expect(api.getPendingNew()).toEqual(['TypeScript'])
    const newHidden = [...dom.inputs.querySelectorAll('input[name="new_tags[]"]')].map((el) => el.value)
    expect(newHidden).toEqual(['TypeScript'])
    expect(dom.chips.querySelector('.td-tag-chip--new .td-tag-chip-badge')?.textContent).toBe('NEW')
    expect(dom.count.textContent).toBe('(2)')

    // Case-insensitive match to existing tag selects existing instead of creating duplicate
    dom.input.value = 'golang'
    dom.input.dispatchEvent(new Event('input', { bubbles: true }))
    expect(dom.dropdown.querySelector('.td-tag-option--create')).toBeNull()
    dom.input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
    expect(api.getSelectedIds()).toEqual(['t1', 't2'])
    expect(api.getPendingNew()).toEqual(['TypeScript'])
  })

  it('ignores Enter during IME composition (isComposing: true)', () => {
    const dom = mountTagPickerDOM()
    const api = initTagPicker(dom.root, [])

    dom.input.value = 'にほんご'
    dom.input.dispatchEvent(new Event('input', { bubbles: true }))
    const ev = new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true })
    dom.input.dispatchEvent(ev)

    expect(api.getPendingNew()).toEqual([])
    expect(dom.input.value).toBe('にほんご')
  })

  it('splits comma-separated paste and Japanese comma Enter, and auto-commits on form submit', () => {
    const dom = mountTagPickerDOM()
    const api = initTagPicker(dom.root, [
      { id: 't1', name: 'Go', slug: 'go', postCount: 4, selected: false },
    ])

    // Paste comma-separated values
    const pasteEvent = new Event('paste', { bubbles: true, cancelable: true })
    pasteEvent.clipboardData = {
      getData: () => 'go, Rust, #Docker',
    }
    dom.input.dispatchEvent(pasteEvent)
    expect(api.getSelectedIds()).toEqual(['t1'])
    expect(api.getPendingNew()).toEqual(['Rust', 'Docker'])

    // Japanese '、' followed by Enter
    dom.input.value = '設計、テスト'
    dom.input.dispatchEvent(new Event('input', { bubbles: true }))
    dom.input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
    expect(api.getPendingNew()).toEqual(['Rust', 'Docker', '設計', 'テスト'])

    // Uncommitted text left in input is auto-committed when the form submits
    dom.input.value = 'FinalTag'
    dom.form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    expect(api.getPendingNew()).toEqual(['Rust', 'Docker', '設計', 'テスト', 'FinalTag'])
    const newHidden = [...dom.inputs.querySelectorAll('input[name="new_tags[]"]')].map((el) => el.value)
    expect(newHidden).toContain('FinalTag')
  })

  it('shows popular tags (top 12) and collapsible Show all tags when catalog exceeds 12', () => {
    const dom = mountTagPickerDOM()
    const manyTags = Array.from({ length: 20 }, (_, i) => ({
      id: `t${i + 1}`,
      name: `Tag${String(i + 1).padStart(2, '0')}`,
      slug: `tag-${i + 1}`,
      postCount: i + 1,
      selected: false,
    }))
    const api = initTagPicker(dom.root, manyTags)

    expect(dom.popular.hidden).toBe(false)
    const quickBtns = [...dom.popular.querySelectorAll('.td-tag-quick-btn')]
    expect(quickBtns).toHaveLength(12)
    // Most popular (Tag20 with postCount 20) should be first
    expect(quickBtns[0].textContent).toContain('#Tag20')

    // Click quick-add button
    quickBtns[0].click()
    expect(api.getSelectedIds()).toEqual(['t20'])

    // Collapsible all-tags drawer should be visible with total count
    expect(dom.allDetails.hidden).toBe(false)
    expect(dom.allSummary.textContent).toBe('Show all tags (20)')
    expect(dom.allList.querySelectorAll('.td-tag-all-item')).toHaveLength(20)

    // Backspace on empty input removes last selected tag
    dom.input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Backspace', bubbles: true }))
    expect(api.getSelectedIds()).toEqual([])
  })

  it('blocks creating new tags when canCreate is false while allowing existing tag selection', () => {
    const dom = mountTagPickerDOM({ canCreate: false })
    const api = initTagPicker(dom.root, [
      { id: 't1', name: 'News', slug: 'news', postCount: 2, selected: false },
    ])

    dom.input.value = 'BrandNew'
    dom.input.dispatchEvent(new Event('input', { bubbles: true }))
    expect(dom.dropdown.querySelector('.td-tag-option--create')).toBeNull()
    expect(dom.dropdown.textContent).toContain('No matching tags.')

    dom.input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
    expect(api.getPendingNew()).toEqual([])

    dom.input.value = 'news'
    dom.input.dispatchEvent(new Event('input', { bubbles: true }))
    dom.input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
    expect(api.getSelectedIds()).toEqual(['t1'])
  })
})
