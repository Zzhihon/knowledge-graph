// Shared heading extraction and deterministic ID generation for Markdown & On-This-Page TOC.

export interface HeadingItem {
  id: string
  level: 2 | 3
  text: string
}

/** Strip inline markdown syntax so TOC labels and slug inputs match rendered heading text. */
export function cleanHeadingText(raw: string): string {
  return raw
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1')
    .replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
    .replace(/\[\[([^\]|]+)\|([^\]]+)\]\]/g, '$2')
    .replace(/\[\[([^\]]+)\]\]/g, '$1')
    .replace(/[`*_~]/g, '')
    .replace(/\s+/g, ' ')
    .trim()
}

export function createSlugger() {
  const seen = new Map<string, number>()
  return (text: string): string => {
    const base =
      cleanHeadingText(text)
        .toLowerCase()
        .replace(/[^\p{L}\p{N}\u4e00-\u9fff]+/gu, '-')
        .replace(/^-+|-+$/g, '') || 'section'
    const count = seen.get(base) ?? 0
    seen.set(base, count + 1)
    return count === 0 ? `h-${base}` : `h-${base}-${count + 1}`
  }
}

/** Extract h2/h3 headings from raw markdown body (skipping fenced code blocks). */
export function extractHeadings(markdown: string): HeadingItem[] {
  const slug = createSlugger()
  const out: HeadingItem[] = []
  let inFence = false
  for (const line of markdown.split('\n')) {
    const trimmed = line.trim()
    if (/^(`{3,}|~{3,})/.test(trimmed)) {
      inFence = !inFence
      continue
    }
    if (inFence) continue
    const m = trimmed.match(/^(#{2,3})\s+(.+?)\s*#*$/)
    if (!m) continue
    const level = m[1].length as 2 | 3
    const text = cleanHeadingText(m[2])
    if (!text) continue
    out.push({ id: slug(text), level, text })
  }
  return out
}
