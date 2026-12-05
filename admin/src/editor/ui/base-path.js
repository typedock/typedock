export function getAppBasePath() {
  if (typeof document === 'undefined') return ''
  const raw = document.querySelector('meta[name="app-base-path"]')?.getAttribute('content') || ''
  const trimmed = raw.trim().replace(/\/+$/, '')
  return trimmed === '/' ? '' : trimmed
}

export function adminUrl(path) {
  if (!path || /^https?:\/\//i.test(path) || path.startsWith('//')) return path
  const base = getAppBasePath()
  const rel = path.startsWith('/') ? path : `/${path}`
  if (!base) return rel
  if (rel === base || rel.startsWith(`${base}/`)) return rel
  return `${base}${rel}`
}

export function isSafeHttpUrl(raw) {
  if (!raw || typeof raw !== 'string') return false
  try {
    const parsed = new URL(raw.trim())
    return parsed.protocol === 'http:' || parsed.protocol === 'https:'
  } catch (_) {
    return false
  }
}
