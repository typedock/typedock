import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'

const adminJsPath = path.resolve(process.cwd(), 'public/admin/assets/js/admin.js')
const adminJsSource = fs.readFileSync(adminJsPath, 'utf8')

function mountBanner(attrs = {}) {
  const defaults = {
    'data-endpoint': '/admin/api/update/status',
    'data-update-url': '/admin/settings/update',
    'data-current-version': '0.7.1',
    'data-check-now': '1',
    'data-hide-banner': '0',
    'data-manual-check': '0',
    'data-label-title': 'TypeDock {{version}} is available',
    'data-label-detail': 'Running {{current}}.',
    'data-label-action': 'Review Update',
    'data-label-dismiss': 'Dismiss',
  }
  const merged = { ...defaults, ...attrs }
  const div = document.createElement('div')
  div.id = 'td-update-banner'
  div.hidden = true
  div.style.display = 'none'
  for (const [k, v] of Object.entries(merged)) {
    div.setAttribute(k, v)
  }
  document.body.appendChild(div)
  return div
}

function runAdminJS() {
  // Execute the IIFE script against the current jsdom document/window.
  // eslint-disable-next-line no-new-func
  new Function(adminJsSource)()
}

describe('deferred admin update check', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    document.head.innerHTML = ''
    document.body.innerHTML = ''
    sessionStorage.clear()
    delete window.requestIdleCallback
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  it('defers fetch after load and renders banner only when update_recommended is true', async () => {
    const banner = mountBanner({ 'data-check-now': '1' })
    const fetchMock = vi.fn(async () => ({
      ok: true,
      json: async () => ({
        ok: true,
        checked: true,
        current_version: '0.7.1',
        latest_version: 'v0.7.2',
        update_available: true,
        update_recommended: true,
      }),
    }))
    vi.stubGlobal('fetch', fetchMock)

    runAdminJS()
    // Should not fetch synchronously before deferred timer fires.
    expect(fetchMock).toHaveBeenCalledTimes(0)
    expect(banner.hidden).toBe(true)

    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock.mock.calls[0][0]).toBe('/admin/api/update/status')
    expect(banner.hidden).toBe(false)
    expect(banner.style.display).toBe('flex')
    expect(banner.textContent).toContain('TypeDock v0.7.2 is available')
    expect(banner.textContent).toContain('Running 0.7.1.')
    const link = banner.querySelector('a')
    expect(link).not.toBeNull()
    expect(link.getAttribute('href')).toBe('/admin/settings/update')
  })

  it('does not show banner when release is within the 48-hour recommendation delay', async () => {
    const banner = mountBanner({ 'data-check-now': '1' })
    const futureRecAt = new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString()
    const fetchMock = vi.fn(async () => ({
      ok: true,
      json: async () => ({
        ok: true,
        checked: true,
        current_version: '0.7.1',
        latest_version: 'v0.7.2',
        update_available: true,
        update_recommended: false,
        recommended_at: futureRecAt,
      }),
    }))
    vi.stubGlobal('fetch', fetchMock)

    runAdminJS()
    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(banner.hidden).toBe(true)
    expect(banner.style.display).toBe('none')
  })

  it('reuses sessionStorage cache across page navigations without refetching and supports dismiss', async () => {
    const fetchMock = vi.fn(async () => ({
      ok: true,
      json: async () => ({
        ok: true,
        checked: true,
        current_version: '0.7.1',
        latest_version: 'v0.7.2',
        update_available: true,
        update_recommended: true,
      }),
    }))
    vi.stubGlobal('fetch', fetchMock)

    // First page after login fetches once.
    const banner1 = mountBanner({ 'data-check-now': '1' })
    runAdminJS()
    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(banner1.hidden).toBe(false)

    // Second page navigation uses sessionStorage cache with 0 fetch calls.
    document.body.innerHTML = ''
    const banner2 = mountBanner({ 'data-check-now': '0' })
    runAdminJS()
    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(banner2.hidden).toBe(false)

    // Dismissing hides banner and prevents it from reappearing on next navigation.
    banner2.querySelector('button').click()
    expect(banner2.hidden).toBe(true)

    document.body.innerHTML = ''
    const banner3 = mountBanner({ 'data-check-now': '0' })
    runAdminJS()
    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(banner3.hidden).toBe(true)
  })
})
