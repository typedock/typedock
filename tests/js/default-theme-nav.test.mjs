import { describe, it, expect, beforeEach } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'

const navScriptPath = path.resolve(process.cwd(), 'themes/default/assets/js/main.js')
const themeCSSPath = path.resolve(process.cwd(), 'themes/default/assets/css/style.css')

function mountHeader() {
  document.body.innerHTML = `
    <header class="site-header header--left is-sticky">
      <div class="site-header-inner container">
        <div class="site-branding">
          <a href="/" class="site-title">Acme Journal</a>
        </div>
        <button class="menu-toggle" type="button" aria-expanded="false" aria-controls="primary-navigation" aria-label="Toggle navigation"></button>
        <div id="primary-navigation" class="site-nav-panel">
          <nav class="site-nav" aria-label="Primary">
            <ul class="menu-list">
              <li class="menu-item"><a href="/posts">Posts</a></li>
              <li class="menu-item"><a href="/about">About</a></li>
            </ul>
          </nav>
          <div class="header-tools">
            <a class="header-search-link" href="/search" aria-label="Search">Search</a>
            <nav class="language-switcher" aria-label="Languages">
              <ul>
                <li><a href="/" aria-current="true">EN</a></li>
                <li><a href="/ja/">JA</a></li>
              </ul>
            </nav>
          </div>
        </div>
      </div>
    </header>
  `
}

function runMainJS() {
  const code = fs.readFileSync(navScriptPath, 'utf8')
  new Function(code)()
}

describe('default theme mobile navigation progressive enhancement', () => {
  beforeEach(() => {
    document.body.innerHTML = ''
  })

  it('keeps mobile nav visible and toggle hidden when JS does not initialize', () => {
    mountHeader()
    const header = document.querySelector('.site-header')
    const css = fs.readFileSync(themeCSSPath, 'utf8')

    // Without main.js running, has-js-nav is absent so CSS keeps navigation visible.
    expect(header.classList.contains('has-js-nav')).toBe(false)
    expect(css).toContain('.site-header.has-js-nav .menu-toggle')
    expect(css).toContain('.site-header.has-js-nav .site-nav-panel:not(.is-open)')
    expect(document.querySelectorAll('#primary-navigation a').length).toBeGreaterThanOrEqual(4)
  })

  it('enables toggle interaction and Escape-key close once main.js initializes', () => {
    mountHeader()
    runMainJS()

    const header = document.querySelector('.site-header')
    const toggle = document.querySelector('.menu-toggle')
    const nav = document.querySelector('#primary-navigation')

    expect(header.classList.contains('has-js-nav')).toBe(true)
    expect(toggle.getAttribute('aria-expanded')).toBe('false')
    expect(nav.classList.contains('is-open')).toBe(false)

    // Open via click
    toggle.click()
    expect(toggle.getAttribute('aria-expanded')).toBe('true')
    expect(nav.classList.contains('is-open')).toBe(true)

    // Close via Escape key and return focus to toggle
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
    expect(toggle.getAttribute('aria-expanded')).toBe('false')
    expect(nav.classList.contains('is-open')).toBe(false)
    expect(document.activeElement).toBe(toggle)

    // Re-open and close via click
    toggle.click()
    expect(nav.classList.contains('is-open')).toBe(true)
    toggle.click()
    expect(nav.classList.contains('is-open')).toBe(false)
    expect(toggle.getAttribute('aria-expanded')).toBe('false')
  })
})
