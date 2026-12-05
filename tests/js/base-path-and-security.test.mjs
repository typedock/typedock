import { describe, it, expect, beforeEach, vi } from 'vitest'
import { getAppBasePath, adminUrl, isSafeHttpUrl } from '../../admin/src/editor/ui/base-path.js'
import { uploadImage } from '../../admin/src/editor/ui/image-upload.js'

describe('base-path helpers', () => {
  beforeEach(() => {
    document.head.innerHTML = ''
    document.body.innerHTML = ''
  })

  it('returns empty base path when meta tag is absent or root', () => {
    expect(getAppBasePath()).toBe('')
    expect(adminUrl('/admin/api/ogp?url=https://example.com')).toBe('/admin/api/ogp?url=https://example.com')

    document.head.innerHTML = '<meta name="app-base-path" content="/">'
    expect(getAppBasePath()).toBe('')
    expect(adminUrl('/admin/api/media')).toBe('/admin/api/media')
  })

  it('prefixes admin URLs when app-base-path is set without double-prefixing', () => {
    document.head.innerHTML = '<meta name="app-base-path" content="/blog/">'
    expect(getAppBasePath()).toBe('/blog')
    expect(adminUrl('/admin/api/ogp?url=x')).toBe('/blog/admin/api/ogp?url=x')
    expect(adminUrl('/blog/admin/api/ogp?url=x')).toBe('/blog/admin/api/ogp?url=x')
    expect(adminUrl('https://cdn.example.com/img.png')).toBe('https://cdn.example.com/img.png')
  })

  it('validates http/https URLs strictly and rejects javascript/data schemes', () => {
    expect(isSafeHttpUrl('https://example.com/post')).toBe(true)
    expect(isSafeHttpUrl('http://example.com')).toBe(true)
    expect(isSafeHttpUrl('javascript:alert(1)')).toBe(false)
    expect(isSafeHttpUrl('data:text/html,<script>alert(1)</script>')).toBe(false)
    expect(isSafeHttpUrl('//evil.com/phish')).toBe(false)
    expect(isSafeHttpUrl('')).toBe(false)
  })
})

describe('uploadImage with APP_BASE_PATH and meta CSRF fallback', () => {
  beforeEach(() => {
    document.head.innerHTML = ''
    document.body.innerHTML = ''
    vi.restoreAllMocks()
  })

  it('posts to prefixed upload endpoint using meta csrf-token when hidden input is absent', async () => {
    document.head.innerHTML = `
      <meta name="app-base-path" content="/sub">
      <meta name="csrf-token" content="meta-csrf-123">
    `
    const fetchMock = vi.fn(async () => ({
      ok: true,
      json: async () => ({
        ok: true,
        media: { id: 'm1', url: '/sub/uploads/2026/a.png', alt_text: 'A' },
      }),
    }))
    vi.stubGlobal('fetch', fetchMock)

    const file = new File(['abc'], 'a.png', { type: 'image/png' })
    const res = await uploadImage(file)

    expect(fetchMock).toHaveBeenCalledTimes(1)
    const [url, opts] = fetchMock.mock.calls[0]
    expect(url).toBe('/sub/admin/api/media/upload')
    expect(opts.method).toBe('POST')
    expect(opts.body.get('_csrf_token')).toBe('meta-csrf-123')
    expect(res).toEqual({ src: '/sub/uploads/2026/a.png', alt: 'A', mediaId: 'm1' })
  })
})
