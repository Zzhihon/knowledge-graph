// Single canonical hash router for kg-web (#tab&param=...).
// Pure parse/format helpers have zero DOM dependency so they can be unit-tested in Node.

export interface RouteState {
  tab: string
  read: string | null
  doc: string | null
  open: string | null
  domain: string | null
}

function safeDecode(raw: string): string | null {
  if (!raw) return null
  try {
    return decodeURIComponent(raw) || null
  } catch {
    return raw || null
  }
}

/**
 * Parse a location hash or navigate target (with or without leading `#`) into a structured RouteState.
 * Examples:
 *   "#overview"
 *   "#artifacts&open=orca%3A123"
 *   "#topics&domain=golang"
 *   "#series&doc=09-Interview%2Fa.md"
 *   "#read=07-Projects%2Fx.md"
 */
export function parseHash(
  rawHash: string,
  resolveTab: (raw: string) => string = (x) => x || 'overview',
): RouteState {
  const cleaned = rawHash.startsWith('#') ? rawHash.slice(1) : rawHash
  const parts = cleaned ? cleaned.split('&') : []

  let rawTab = ''
  let read: string | null = null
  let doc: string | null = null
  let open: string | null = null
  let domain: string | null = null

  for (let i = 0; i < parts.length; i++) {
    const seg = parts[i]
    if (!seg) continue
    const eq = seg.indexOf('=')
    if (eq === -1) {
      if (i === 0) rawTab = seg
      continue
    }
    const key = seg.slice(0, eq)
    const val = safeDecode(seg.slice(eq + 1))
    switch (key) {
      case 'read': read = val; break
      case 'doc': doc = val; break
      case 'open': open = val; break
      case 'domain': domain = val; break
    }
  }

  const tab = resolveTab(rawTab)
  return {
    tab,
    read,
    doc: tab === 'series' ? doc : null,
    open: tab === 'artifacts' ? open : null,
    domain: tab === 'topics' ? domain : null,
  }
}

/** Serialize a RouteState back into a canonical `#...` hash preserving route-scoped params. */
export function formatHash(route: RouteState): string {
  const parts: string[] = [route.tab]
  if (route.tab === 'series' && route.doc) {
    parts.push(`doc=${encodeURIComponent(route.doc)}`)
  }
  if (route.tab === 'artifacts' && route.open) {
    parts.push(`open=${encodeURIComponent(route.open)}`)
  }
  if (route.tab === 'topics' && route.domain) {
    parts.push(`domain=${encodeURIComponent(route.domain)}`)
  }
  if (route.read) {
    parts.push(`read=${encodeURIComponent(route.read)}`)
  }
  return `#${parts.join('&')}`
}

/**
 * Resolve a navigation target string (e.g. "artifacts", "artifacts&open=id", "topics&domain=go")
 * against the current route state, preserving `read` unless explicitly specified in the target.
 */
export function resolveNavigationTarget(
  current: RouteState,
  target: string,
  resolveTab: (raw: string) => string,
): RouteState {
  const parsed = parseHash(target, resolveTab)
  const hasExplicitRead = /(?:^|[#&])read=/.test(target)
  return {
    tab: parsed.tab,
    read: hasExplicitRead ? parsed.read : current.read,
    doc: parsed.tab === 'series' ? (parsed.doc ?? (current.tab === 'series' ? current.doc : null)) : null,
    open: parsed.tab === 'artifacts' ? parsed.open : null,
    domain: parsed.tab === 'topics' ? parsed.domain : null,
  }
}

export const artifactTarget = (artifactId: string) =>
  `artifacts&open=${encodeURIComponent(artifactId)}`

export const domainTarget = (domainKey: string) =>
  `topics&domain=${encodeURIComponent(domainKey)}`
