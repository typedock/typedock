import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { Editor } from '@tiptap/core'
import { StarterKit } from '@tiptap/starter-kit'
import { Link } from '@tiptap/extension-link'
import { TableKit } from '@tiptap/extension-table'

import {
  normalizePastedTableHTML,
  extractRawHTMLTableFromText,
  parseMarkdownTable,
} from '../../admin/src/editor/extensions/table-paste.js'
import { TableToolbar } from '../../admin/src/editor/ui/table-toolbar.js'
import { filterItems } from '../../admin/src/editor/ui/slash-menu.js'

describe('table-paste helpers', () => {
  describe('normalizePastedTableHTML', () => {
    it('unwraps WordPress wp-block-table figure and preserves figcaption as paragraph', () => {
      const wpHtml = `
        <!-- wp:table -->
        <figure class="wp-block-table">
          <table class="has-fixed-layout" style="width:100%">
            <thead><tr><th>Plan</th><th>Price</th></tr></thead>
            <tbody><tr><td>Pro</td><td>$10</td></tr></tbody>
          </table>
          <figcaption class="wp-element-caption">Monthly pricing</figcaption>
        </figure>
        <!-- /wp:table -->
      `
      const out = normalizePastedTableHTML(wpHtml)
      expect(out).not.toContain('wp:table')
      expect(out).not.toContain('<figure')
      expect(out).not.toContain('style=')
      expect(out).toContain('<table>')
      expect(out).toContain('<th>Plan</th>')
      expect(out).toContain('<p>Monthly pricing</p>')
    })

    it('unwraps Google Sheets origin wrapper and strips colgroup & spreadsheet attributes', () => {
      const sheetsHtml = `
        <google-sheets-html-origin>
          <style type="text/css">td { border: 1px solid #ccc; }</style>
          <table border="1" cellpadding="0" cellspacing="0" style="table-layout:fixed">
            <colgroup><col width="120"><col width="200"></colgroup>
            <tbody>
              <tr><td width="120" height="24" bgcolor="#fff" style="color:red" colspan="2">Merged</td></tr>
              <tr><td>A</td><td rowspan="2">B</td></tr>
            </tbody>
          </table>
        </google-sheets-html-origin>
      `
      const out = normalizePastedTableHTML(sheetsHtml)
      expect(out).not.toContain('google-sheets-html-origin')
      expect(out).not.toContain('<style')
      expect(out).not.toContain('<colgroup')
      expect(out).not.toContain('bgcolor=')
      expect(out).not.toContain('width=')
      expect(out).toContain('colspan="2"')
      expect(out).toContain('rowspan="2"')
      expect(out).toContain('Merged')
    })

    it('returns non-table HTML untouched', () => {
      const html = '<p style="color:red">Hello</p>'
      expect(normalizePastedTableHTML(html)).toBe(html)
    })
  })

  describe('extractRawHTMLTableFromText', () => {
    it('detects raw HTML <table> snippet', () => {
      const out = extractRawHTMLTableFromText('<table><tr><th>A</th></tr><tr><td>1</td></tr></table>')
      expect(out).toContain('<table>')
      expect(out).toContain('<th>A</th>')
    })

    it('detects WordPress Gutenberg HTML snippet with block comments', () => {
      const raw = `<!-- wp:table -->\n<figure class="wp-block-table"><table><tbody><tr><td>Cell</td></tr></tbody></table></figure>\n<!-- /wp:table -->`
      const out = extractRawHTMLTableFromText(raw)
      expect(out).toContain('<table>')
      expect(out).not.toContain('<figure')
      expect(out).toContain('<td>Cell</td>')
    })

    it('ignores plain text or mixed non-table text', () => {
      expect(extractRawHTMLTableFromText('Hello <table><tr><td>x</td></tr></table>')).toBeNull()
      expect(extractRawHTMLTableFromText('plain text')).toBeNull()
    })
  })

  describe('parseMarkdownTable', () => {
    it('parses a standard GFM Markdown pipe table with inline formatting', () => {
      const md = [
        '| Feature | Status | Notes |',
        '| :--- | :---: | ---: |',
        '| **Tables** | `ready` | See [docs](https://example.com/docs) |',
        '| *Escaped* | ~~old~~ | a \\| b<br>line2 |',
      ].join('\n')

      const node = parseMarkdownTable(md)
      expect(node).not.toBeNull()
      expect(node.type).toBe('table')
      expect(node.content).toHaveLength(3)

      // Header row uses tableHeader
      expect(node.content[0].content.map((c) => c.type)).toEqual([
        'tableHeader',
        'tableHeader',
        'tableHeader',
      ])
      expect(node.content[0].content[0].content[0].content[0].text).toBe('Feature')

      // Row 1 inline marks
      const row1 = node.content[1].content
      expect(row1[0].type).toBe('tableCell')
      expect(row1[0].content[0].content[0]).toEqual({
        type: 'text',
        text: 'Tables',
        marks: [{ type: 'bold' }],
      })
      expect(row1[1].content[0].content[0]).toEqual({
        type: 'text',
        text: 'ready',
        marks: [{ type: 'code' }],
      })
      expect(row1[2].content[0].content[1]).toEqual({
        type: 'text',
        text: 'docs',
        marks: [{ type: 'link', attrs: { href: 'https://example.com/docs' } }],
      })

      // Row 2 escaped pipe & hardBreak
      const row2 = node.content[2].content
      expect(row2[2].content[0].content).toEqual([
        { type: 'text', text: 'a | b' },
        { type: 'hardBreak' },
        { type: 'text', text: 'line2' },
      ])
    })

    it('accepts short GFM delimiter cells for multi-column tables', () => {
      const md = '| A | B |\n| - | - |\n| 1 | 2 |'
      const node = parseMarkdownTable(md)
      expect(node).not.toBeNull()
      expect(node.content).toHaveLength(2)
    })

    it('rejects non-table text', () => {
      expect(parseMarkdownTable('just a sentence')).toBeNull()
      expect(parseMarkdownTable('| A | B |\n| not a separator |')).toBeNull()
      expect(parseMarkdownTable('| A | B |\n| --- | --- |\nnot a row')).toBeNull()
    })
  })
})

describe('SlashMenu table item', () => {
  it('matches Table by English and Japanese keywords', () => {
    expect(filterItems('table').some((it) => it.label === 'Table')).toBe(true)
    expect(filterItems('テーブル').some((it) => it.label === 'Table')).toBe(true)
    expect(filterItems('表').some((it) => it.label === 'Table')).toBe(true)
  })
})

describe('TableToolbar', () => {
  beforeEach(() => {
    document.body.innerHTML = ''
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  function createTableEditorStub({ inTable = true, canMerge = false, canSplit = false } = {}) {
    const handlers = {}
    const runSpy = vi.fn()
    const commands = {}
    ;[
      'addRowBefore',
      'addRowAfter',
      'deleteRow',
      'addColumnBefore',
      'addColumnAfter',
      'deleteColumn',
      'toggleHeaderRow',
      'toggleHeaderColumn',
      'mergeCells',
      'splitCell',
      'deleteTable',
    ].forEach((cmd) => {
      commands[cmd] = vi.fn(() => ({ run: runSpy }))
    })

    const tableEl = document.createElement('table')
    tableEl.getBoundingClientRect = () => ({ left: 40, top: 200, width: 400, height: 120 })
    document.body.appendChild(tableEl)

    return {
      isFocused: true,
      state: {
        selection: {
          $from: {
            depth: 1,
            pos: 2,
            node: () => ({ type: { name: 'table' } }),
            before: () => 0,
          },
        },
      },
      view: {
        nodeDOM: () => tableEl,
        domAtPos: () => ({ node: tableEl }),
      },
      on: vi.fn((event, handler) => {
        handlers[event] = handler
      }),
      isActive: vi.fn((name) => name === 'table' && inTable),
      can: vi.fn(() => ({
        mergeCells: () => canMerge,
        splitCell: () => canSplit,
      })),
      chain: vi.fn(() => ({
        focus: () => commands,
      })),
      __handlers: handlers,
      __commands: commands,
      __runSpy: runSpy,
    }
  }

  it('shows toolbar when cursor is inside a table and disables unavailable merge/split actions', () => {
    const editor = createTableEditorStub({ inTable: true, canMerge: false, canSplit: true })
    TableToolbar.init(editor)

    const toolbar = document.querySelector('.table-toolbar')
    expect(toolbar.hidden).toBe(true)

    editor.__handlers.selectionUpdate()
    expect(toolbar.hidden).toBe(false)
    expect(toolbar.querySelector('[data-table-cmd="mergeCells"]').disabled).toBe(true)
    expect(toolbar.querySelector('[data-table-cmd="splitCell"]').disabled).toBe(false)
  })

  it('prevents mousedown focus theft and dispatches table commands on click', () => {
    const editor = createTableEditorStub({ inTable: true })
    TableToolbar.init(editor)
    editor.__handlers.selectionUpdate()

    const btn = document.querySelector('.table-toolbar button[data-table-cmd="addRowAfter"]')
    const down = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
    btn.dispatchEvent(down)
    expect(down.defaultPrevented).toBe(true)

    btn.click()
    expect(editor.__commands.addRowAfter).toHaveBeenCalledTimes(1)
    expect(editor.__runSpy).toHaveBeenCalledTimes(1)
  })

  it('removes toolbar on editor destroy', () => {
    const editor = createTableEditorStub({ inTable: true })
    TableToolbar.init(editor)
    expect(document.querySelector('.table-toolbar')).not.toBeNull()

    editor.__handlers.destroy()
    expect(document.querySelector('.table-toolbar')).toBeNull()
  })
})

describe('Tiptap TableKit integration', () => {
  let host
  let editor

  beforeEach(() => {
    document.body.innerHTML = ''
    host = document.createElement('div')
    document.body.appendChild(host)
    editor = new Editor({
      element: host,
      extensions: [
        StarterKit.configure({ link: false }),
        Link.configure({ openOnClick: false }),
        TableKit.configure({
          table: {
            resizable: true,
            HTMLAttributes: { class: 'editor-table' },
          },
        }),
      ],
      content: { type: 'doc', content: [{ type: 'paragraph' }] },
    })
  })

  afterEach(() => {
    editor?.destroy()
  })

  it('inserts a 3x3 table with header row and supports row/column commands', () => {
    editor.chain().insertTable({ rows: 3, cols: 3, withHeaderRow: true }).run()
    let json = editor.getJSON()
    const table = json.content.find((n) => n.type === 'table')
    expect(table).toBeDefined()
    expect(table.content).toHaveLength(3)
    expect(table.content[0].content.map((c) => c.type)).toEqual([
      'tableHeader',
      'tableHeader',
      'tableHeader',
    ])

    editor.chain().addRowAfter().run()
    json = editor.getJSON()
    expect(json.content.find((n) => n.type === 'table').content).toHaveLength(4)

    editor.chain().addColumnAfter().run()
    json = editor.getJSON()
    expect(json.content.find((n) => n.type === 'table').content[0].content).toHaveLength(4)

    editor.chain().deleteTable().run()
    json = editor.getJSON()
    expect(json.content.find((n) => n.type === 'table')).toBeUndefined()
  })

  it('inserts parsed Markdown table JSON cleanly into the Tiptap schema', () => {
    const mdNode = parseMarkdownTable('| Name | Role |\n| --- | --- |\n| Alice | **Admin** |')
    editor.chain().insertContent(mdNode).run()

    const table = editor.getJSON().content.find((n) => n.type === 'table')
    expect(table).toBeDefined()
    expect(table.content).toHaveLength(2)
    expect(table.content[1].content[1].content[0].content[0]).toEqual({
      type: 'text',
      text: 'Admin',
      marks: [{ type: 'bold' }],
    })
  })

  it('inserts normalized WordPress HTML table cleanly into the Tiptap schema', () => {
    const cleaned = normalizePastedTableHTML(`
      <!-- wp:table -->
      <figure class="wp-block-table">
        <table>
          <thead><tr><th>Item</th><th>Qty</th></tr></thead>
          <tbody><tr><td>Book</td><td>2</td></tr></tbody>
        </table>
        <figcaption>Order summary</figcaption>
      </figure>
      <!-- /wp:table -->
    `)
    editor.chain().insertContent(cleaned).run()

    const nodes = editor.getJSON().content
    const table = nodes.find((n) => n.type === 'table')
    expect(table).toBeDefined()
    expect(table.content).toHaveLength(2)
    expect(table.content[0].content[0].type).toBe('tableHeader')
    expect(table.content[1].content[0].type).toBe('tableCell')
    const captionP = nodes.find(
      (n) => n.type === 'paragraph' && n.content?.[0]?.text === 'Order summary',
    )
    expect(captionP).toBeDefined()
  })
})
