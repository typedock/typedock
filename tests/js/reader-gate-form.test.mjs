import { describe, it, expect, beforeEach, vi } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'

const formPluginSrc = fs.readFileSync(path.resolve('plugins/form/plugin.js'), 'utf8')
const readerSvcSrc = fs.readFileSync(path.resolve('internal/reader/service.go'), 'utf8')

function extractFormInlineScript() {
  const match = formPluginSrc.match(/html \+= '<script>([\s\S]*?)<\/script>';/)
  if (!match) throw new Error('Could not locate inline AJAX script in plugins/form/plugin.js')
  // Unescape single-quoted JS string escapes from plugin.js source
  return match[1].replace(/\\'/g, "'")
}

function extractReaderGateReloadScript() {
  const match = readerSvcSrc.match(/b\.WriteString\(`<script>([\s\S]*?)<\/script>`\)/)
  if (!match) throw new Error('Could not locate inline reload script in internal/reader/service.go')
  return match[1]
}

async function flushPromises() {
  await new Promise((resolve) => setTimeout(resolve, 0))
  await new Promise((resolve) => setTimeout(resolve, 0))
}

describe('Reader Gate embedded Form Block auto-reload UX', () => {
  const formScript = extractFormInlineScript()
  const gateScript = extractReaderGateReloadScript()
  let reloadMock
  let assignedHref

  beforeEach(() => {
    document.body.innerHTML = ''
    vi.restoreAllMocks()

    // Reset guards and re-run both inline scripts only once per clean document/listener setup.
    // Because jsdom shares document listeners across tests in the same file, bind once cleanly
    // and swap mocks on window.location each test.
    reloadMock = vi.fn()
    assignedHref = ''
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: {
        reload: reloadMock,
        get href() {
          return assignedHref
        },
        set href(val) {
          assignedHref = val
        },
      },
    })

    if (!window.__tdFormBound) {
      new Function(formScript)()
    }
    if (!window.__tdReaderGateReloadBound) {
      new Function(gateScript)()
    }
  })

  it('reloads the page after embedded gate form succeeds without redirect_url', async () => {
    document.body.innerHTML = `
      <section class="td-reader-gate">
        <div class="td-reader-gate-embedded-form">
          <div class="td-form-wrap">
            <form method="post" action="/plugins/form/submit" class="td-form" data-td-ajax="1">
              <input type="hidden" name="form_name" value="contact">
              <input type="email" name="email" value="reader@example.com">
              <div class="td-form-status"></div>
              <button type="submit">Send</button>
            </form>
          </div>
        </div>
      </section>
    `

    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: true,
        status: 201,
        json: async () => ({ ok: true, message: 'Thank you!' }),
      }))
    )

    const form = document.querySelector('form.td-form')
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await flushPromises()

    expect(document.querySelector('.td-form-success')?.textContent).toBe('Thank you!')
    expect(reloadMock).toHaveBeenCalledTimes(1)
    expect(assignedHref).toBe('')
  })

  it('preserves explicit redirect_url without calling reload', async () => {
    document.body.innerHTML = `
      <section class="td-reader-gate">
        <div class="td-reader-gate-embedded-form">
          <div class="td-form-wrap">
            <form method="post" action="/plugins/form/submit" class="td-form" data-td-ajax="1">
              <input type="hidden" name="form_name" value="contact">
              <div class="td-form-status"></div>
              <button type="submit">Send</button>
            </form>
          </div>
        </div>
      </section>
    `

    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: true,
        status: 201,
        json: async () => ({ ok: true, redirect_url: '/thanks' }),
      }))
    )

    const form = document.querySelector('form.td-form')
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await flushPromises()

    expect(assignedHref).toBe('/thanks')
    expect(reloadMock).not.toHaveBeenCalled()
  })

  it('does not reload for standalone Form Block outside a reader gate', async () => {
    document.body.innerHTML = `
      <div class="td-form-wrap">
        <form method="post" action="/plugins/form/submit" class="td-form" data-td-ajax="1">
          <input type="hidden" name="form_name" value="contact">
          <div class="td-form-status"></div>
          <button type="submit">Send</button>
        </form>
      </div>
    `

    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: true,
        status: 201,
        json: async () => ({ ok: true, message: 'Message received.' }),
      }))
    )

    const form = document.querySelector('form.td-form')
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await flushPromises()

    expect(document.querySelector('.td-form-success')?.textContent).toBe('Message received.')
    expect(reloadMock).not.toHaveBeenCalled()
  })
})
