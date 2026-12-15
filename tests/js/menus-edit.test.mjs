import { describe, it, expect, beforeEach } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'

function extractMenuEditorScript() {
  const tplPath = path.resolve(process.cwd(), 'internal/admin/templates/menus_edit.html')
  const html = fs.readFileSync(tplPath, 'utf8')
  const match = html.match(/<script>\s*\(\s*function\(\)\s*\{[\s\S]*?\}\)\(\);\s*<\/script>/)
  if (!match) throw new Error('menu editor inline script not found in menus_edit.html')
  // Replace pongo2 {{ t(...) }} placeholders with static labels for jsdom execution.
  return match[0]
    .replace(/^<script>/, '')
    .replace(/<\/script>$/, '')
    .replace(/\{\{\s*t\('([^']+)'\)\s*\}\}/g, '$1')
}

function mountMenuEditor({ items, targets }) {
  document.body.innerHTML = `
    <div id="menu-items-list"></div>
    <button type="button" id="add-menu-item-btn">Add</button>
    <script id="td-menu-items-data" type="application/json">${JSON.stringify(items)}</script>
    <script id="td-menu-targets-data" type="application/json">${JSON.stringify(targets)}</script>
  `
  const scriptCode = extractMenuEditorScript()
  // Execute the IIFE against the jsdom document.
  new Function(scriptCode)()
}

function readRows() {
  return Array.from(document.querySelectorAll('#menu-items-list .menu-row')).map((row) => ({
    label: row.querySelector('input[name="item_label[]"]').value,
    depth: row.querySelector('input[name="item_depth[]"]').value,
    targetType: row.querySelector('select[name="item_target_type[]"]').value,
    targetID: row.querySelector('select[name="item_target_id[]"]').value,
    upDisabled: row.querySelector('.js-up').disabled,
    downDisabled: row.querySelector('.js-down').disabled,
  }))
}

describe('menus_edit.html reordering and target preservation', () => {
  beforeEach(() => {
    document.body.innerHTML = ''
  })

  it('moves parent items together with their children when moving down and up', () => {
    mountMenuEditor({
      items: [
        { Label: 'A', Depth: 0, TargetType: 'url', URL: '/a', TargetID: '' },
        { Label: 'A-child', Depth: 1, TargetType: 'url', URL: '/a/1', TargetID: '' },
        { Label: 'B', Depth: 0, TargetType: 'url', URL: '/b', TargetID: '' },
      ],
      targets: { page: [], post: [], category: [] },
    })

    // Click down on parent A
    const rowsBefore = document.querySelectorAll('#menu-items-list .menu-row')
    rowsBefore[0].querySelector('.js-down').click()

    expect(readRows().map((r) => [r.label, r.depth])).toEqual([
      ['B', '0'],
      ['A', '0'],
      ['A-child', '1'],
    ])

    // Click up on parent A (now at index 1) -> restores [A, A-child, B]
    const rowsMid = document.querySelectorAll('#menu-items-list .menu-row')
    rowsMid[1].querySelector('.js-up').click()

    expect(readRows().map((r) => [r.label, r.depth])).toEqual([
      ['A', '0'],
      ['A-child', '1'],
      ['B', '0'],
    ])
  })

  it('keeps child reordering constrained within the same parent group', () => {
    mountMenuEditor({
      items: [
        { Label: 'A', Depth: 0, TargetType: 'url', URL: '/a', TargetID: '' },
        { Label: 'A-1', Depth: 1, TargetType: 'url', URL: '/a/1', TargetID: '' },
        { Label: 'A-2', Depth: 1, TargetType: 'url', URL: '/a/2', TargetID: '' },
        { Label: 'B', Depth: 0, TargetType: 'url', URL: '/b', TargetID: '' },
      ],
      targets: { page: [], post: [], category: [] },
    })

    const initial = readRows()
    expect(initial[1].upDisabled).toBe(true)
    expect(initial[1].downDisabled).toBe(false)
    expect(initial[2].upDisabled).toBe(false)
    expect(initial[2].downDisabled).toBe(true)

    // Move A-1 down -> swaps with A-2 only
    document.querySelectorAll('#menu-items-list .menu-row')[1].querySelector('.js-down').click()
    expect(readRows().map((r) => [r.label, r.depth])).toEqual([
      ['A', '0'],
      ['A-2', '1'],
      ['A-1', '1'],
      ['B', '0'],
    ])
  })

  it('preserves an existing entity target ID even if missing from the targets dropdown list', () => {
    mountMenuEditor({
      items: [
        { Label: 'Old Post Link', Depth: 0, TargetType: 'post', URL: '', TargetID: 'post-older-than-200' },
      ],
      targets: {
        page: [],
        post: [{ id: 'post-recent-1', title: 'Recent Post', label: 'Recent Post' }],
        category: [],
      },
    })

    const rows = readRows()
    expect(rows).toHaveLength(1)
    expect(rows[0].targetType).toBe('post')
    expect(rows[0].targetID).toBe('post-older-than-200')
  })
})
