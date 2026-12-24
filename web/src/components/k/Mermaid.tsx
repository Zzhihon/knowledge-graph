import { memo, useEffect, useState } from 'react'

let seq = 0
const svgCache = new Map<string, string>()

function getThemeKey(): string {
  return typeof document !== 'undefined' && document.documentElement.dataset.theme === 'dark' ? 'dark' : 'light'
}

/** A mermaid code block drawn as SVG; falls back to the source when the syntax is wrong. */
const Mermaid = memo(function Mermaid({ code }: { code: string }) {
  const [themeKey, setThemeKey] = useState(getThemeKey)
  const cacheKey = `${themeKey}\0${code}`
  const [svg, setSvg] = useState<string>(() => svgCache.get(cacheKey) ?? '')
  const [failed, setFailed] = useState(false)

  // Re-render only if user explicitly switches light/dark theme.
  useEffect(() => {
    const root = document.documentElement
    const obs = new MutationObserver(() => {
      const next = getThemeKey()
      setThemeKey((prev) => (prev === next ? prev : next))
    })
    obs.observe(root, { attributes: true, attributeFilter: ['data-theme'] })
    return () => obs.disconnect()
  }, [])

  useEffect(() => {
    const cached = svgCache.get(cacheKey)
    if (cached) {
      setSvg(cached)
      setFailed(false)
      return
    }
    let cancelled = false
    ;(async () => {
      const { default: mermaid } = await import('mermaid')
      const dark = themeKey === 'dark'
      const css = getComputedStyle(document.documentElement)
      const v = (n: string) => css.getPropertyValue(`--k-${n}`).trim()
      mermaid.initialize({
        startOnLoad: false,
        securityLevel: 'strict',
        theme: 'base',
        fontFamily: css.getPropertyValue('--k-sans'),
        themeVariables: {
          darkMode: dark,
          fontSize: '15px',
          background: v('surface'),
          primaryColor: v('sunk'),
          primaryBorderColor: v('line-strong'),
          primaryTextColor: v('ink'),
          secondaryColor: v('accent-soft'),
          tertiaryColor: v('surface'),
          lineColor: v('ink-4'),
          textColor: v('ink-2'),
          clusterBkg: v('sunk'),
          edgeLabelBackground: v('surface'),
        },
        flowchart: { curve: 'basis', padding: 14, useMaxWidth: false },
        sequence: { useMaxWidth: false },
      })
      try {
        const rendered = await mermaid.render(`kg-mmd-${++seq}`, code)
        if (!cancelled) {
          svgCache.set(cacheKey, rendered.svg)
          setSvg(rendered.svg)
          setFailed(false)
        }
      } catch {
        if (!cancelled) setFailed(true)
      }
    })()
    return () => {
      cancelled = true
    }
  }, [code, themeKey, cacheKey])

  if (failed) {
    return (
      <figure className="k-figure" style={{ textAlign: 'left' }}>
        <pre className="k-mono text-[12.5px] whitespace-pre-wrap">{code}</pre>
        <figcaption>图解语法有误，显示原文</figcaption>
      </figure>
    )
  }
  return (
    <figure className="k-figure">
      <div aria-label="图解" dangerouslySetInnerHTML={{ __html: svg }} />
    </figure>
  )
})

export default Mermaid
