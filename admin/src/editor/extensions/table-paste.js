/**
 * Paste helpers for tables:
 *  - Cleans WordPress (<figure class="wp-block-table">), Google Sheets, and Excel HTML wrappers
 *  - Parses pasted raw HTML <table> snippets (e.g. copied from WordPress Code/HTML view)
 *  - Parses pasted GitHub-Flavored Markdown pipe tables (e.g. from ChatGPT, Notion, GitHub)
 */

const WP_BLOCK_COMMENT_RE = /<!--\s*\/?wp:[^>]*-->/g

/**
 * Clean pasted HTML before ProseMirror parses it.
 * Unwraps WordPress `.wp-block-table` figures and strips spreadsheet wrapper clutter
 * while keeping semantic table structure, colspan/rowspan, and inline formatting intact.
 */
export function normalizePastedTableHTML(rawHtml) {
  if (!rawHtml || !/<table\b/i.test(rawHtml)) return rawHtml

  const cleaned = rawHtml.replace(WP_BLOCK_COMMENT_RE, '')
  if (typeof DOMParser === 'undefined') return cleaned

  const doc = new DOMParser().parseFromString(cleaned, 'text/html')

  // Unwrap Google Sheets origin wrapper if present.
  doc.querySelectorAll('google-sheets-html-origin').forEach((el) => {
    el.replaceWith(...el.childNodes)
  })

  // Unwrap WordPress Gutenberg <figure class="wp-block-table"> wrappers so ProseMirror
  // sees the <table> directly and preserves any <figcaption> as a following paragraph.
  doc.querySelectorAll('figure').forEach((fig) => {
    const table = fig.querySelector('table')
    if (!table) return
    const caption = fig.querySelector('figcaption')
    const nodes = [table]
    if (caption && caption.textContent.trim()) {
      const p = doc.createElement('p')
      p.textContent = caption.textContent.trim()
      nodes.push(p)
    }
    fig.replaceWith(...nodes)
  })

  // Strip <colgroup>, <col>, and inline width/height/class styles from spreadsheet/WP pastes
  // so pasted tables size cleanly inside the editor rather than collapsing or overflowing.
  doc.querySelectorAll('table colgroup, table col').forEach((el) => el.remove())
  doc.querySelectorAll('table, thead, tbody, tfoot, tr, th, td').forEach((el) => {
    el.removeAttribute('class')
    el.removeAttribute('style')
    el.removeAttribute('width')
    el.removeAttribute('height')
    el.removeAttribute('bgcolor')
    el.removeAttribute('border')
    el.removeAttribute('cellpadding')
    el.removeAttribute('cellspacing')
  })

  // Remove whitespace-only text nodes between table structural elements
  // (<table>, <thead>, <tbody>, <tfoot>, <tr>) so ProseMirror doesn't turn
  // indentation/newlines from formatted HTML (e.g. WordPress) into extra empty rows.
  doc.querySelectorAll('table, thead, tbody, tfoot, tr').forEach((el) => {
    for (const child of Array.from(el.childNodes)) {
      if (child.nodeType === 3 && !child.nodeValue.trim()) {
        child.remove()
      }
    }
  })

  // Strip empty <style>/<script>/<meta> elements copied from Excel/Word.
  doc.querySelectorAll('script, style, meta, link').forEach((el) => el.remove())

  return doc.body.innerHTML.trim()
}

/**
 * Detect whether a plain-text string is a raw HTML table snippet (e.g. copied from
 * WordPress HTML editor) and return cleaned HTML if so, or null otherwise.
 */
export function extractRawHTMLTableFromText(text) {
  if (!text) return null
  const trimmed = text.trim()
  if (!trimmed.startsWith('<')) return null
  const withoutComments = trimmed.replace(WP_BLOCK_COMMENT_RE, '').trim()
  const isTable = /^<table\b[\s\S]*<\/table>$/i.test(withoutComments)
  const isWpTableFigure =
    /^<figure\b[\s\S]*<table\b[\s\S]*<\/table>[\s\S]*<\/figure>$/i.test(withoutComments)
  if (!isTable && !isWpTableFigure) return null
  return normalizePastedTableHTML(withoutComments)
}

/**
 * Split a Markdown pipe-table row into cell strings, respecting escaped `\|` and
 * backtick inline code spans.
 */
function splitMarkdownRow(line) {
  let s = line.trim()
  if (s.startsWith('|')) s = s.slice(1)
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1)

  const cells = []
  let cur = ''
  let inCode = false
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]
    if (ch === '\\' && i + 1 < s.length && s[i + 1] === '|') {
      cur += '|'
      i++
      continue
    }
    if (ch === '`') {
      inCode = !inCode
      cur += ch
      continue
    }
    if (ch === '|' && !inCode) {
      cells.push(cur.trim())
      cur = ''
      continue
    }
    cur += ch
  }
  cells.push(cur.trim())
  return cells
}

function isSeparatorCell(cell, singleColumn = false) {
  const trimmed = cell.trim()
  const pattern = singleColumn ? /^:?-{3,}:?$/ : /^:?-{1,}:?$/
  return pattern.test(trimmed)
}

/**
 * Parse simple inline Markdown inside a table cell into Tiptap JSON inline nodes.
 */
function parseCellInline(text) {
  if (!text) return []
  const nodes = []
  // Match links, inline code, bold, italic, strike, or <br>
  const tokenRe =
    /(\[([^\]]+)\]\((https?:\/\/[^\s)]+|mailto:[^\s)]+|\/[^\s)]*)\)|`([^`]+)`|\*\*([^*]+)\*\*|~~([^~]+)~~|\*([^*]+)\*|<br\s*\/?>)/gi

  let lastIdx = 0
  let m
  while ((m = tokenRe.exec(text)) !== null) {
    if (m.index > lastIdx) {
      nodes.push({ type: 'text', text: text.slice(lastIdx, m.index) })
    }
    if (m[2] !== undefined && m[3] !== undefined) {
      nodes.push({
        type: 'text',
        text: m[2],
        marks: [{ type: 'link', attrs: { href: m[3] } }],
      })
    } else if (m[4] !== undefined) {
      nodes.push({ type: 'text', text: m[4], marks: [{ type: 'code' }] })
    } else if (m[5] !== undefined) {
      nodes.push({ type: 'text', text: m[5], marks: [{ type: 'bold' }] })
    } else if (m[6] !== undefined) {
      nodes.push({ type: 'text', text: m[6], marks: [{ type: 'strike' }] })
    } else if (m[7] !== undefined) {
      nodes.push({ type: 'text', text: m[7], marks: [{ type: 'italic' }] })
    } else {
      nodes.push({ type: 'hardBreak' })
    }
    lastIdx = tokenRe.lastIndex
  }
  if (lastIdx < text.length) {
    nodes.push({ type: 'text', text: text.slice(lastIdx) })
  }
  return nodes
}

function makeCellNode(cellType, text) {
  const inline = parseCellInline(text)
  const paragraph = inline.length > 0 ? { type: 'paragraph', content: inline } : { type: 'paragraph' }
  return {
    type: cellType,
    content: [paragraph],
  }
}

/**
 * Parse a GitHub-Flavored Markdown pipe table into a Tiptap `table` JSON node.
 * Returns null if the input is not a complete Markdown table.
 */
export function parseMarkdownTable(text) {
  if (!text) return null
  const lines = text
    .replace(/\r\n?/g, '\n')
    .trim()
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l.length > 0)

  if (lines.length < 2) return null
  if (!lines[0].includes('|') || !lines[1].includes('|')) return null

  const headerCells = splitMarkdownRow(lines[0])
  const sepCells = splitMarkdownRow(lines[1])
  if (headerCells.length < 1 || sepCells.length < 1) return null
  const singleCol = sepCells.length === 1
  if (!sepCells.every((c) => isSeparatorCell(c, singleCol))) return null

  // Every remaining line must also look like a table row with pipes.
  const bodyLines = lines.slice(2)
  for (const line of bodyLines) {
    if (!line.includes('|')) return null
  }

  const colCount = Math.max(headerCells.length, sepCells.length)
  const padCells = (cells) => {
    const out = cells.slice(0, colCount)
    while (out.length < colCount) out.push('')
    return out
  }

  const rows = [
    {
      type: 'tableRow',
      content: padCells(headerCells).map((c) => makeCellNode('tableHeader', c)),
    },
  ]

  for (const line of bodyLines) {
    const cells = padCells(splitMarkdownRow(line))
    rows.push({
      type: 'tableRow',
      content: cells.map((c) => makeCellNode('tableCell', c)),
    })
  }

  return {
    type: 'table',
    content: rows,
  }
}
