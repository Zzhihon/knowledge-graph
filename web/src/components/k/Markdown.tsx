import { isValidElement, memo, useEffect, useMemo, useState, type ReactNode } from 'react'
import ReactMarkdown, { type Components } from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { X, ZoomIn } from 'lucide-react'
import Mermaid from './Mermaid'
import { useReader } from '../../lib/library'
import { createSlugger } from '../../lib/headings'

const CALLOUT: Record<string, [string, string, string]> = {
  note: ['--k-accent', '--k-accent-soft', '笔记'],
  info: ['--k-accent', '--k-accent-soft', '说明'],
  abstract: ['--k-accent', '--k-accent-soft', '概述'],
  summary: ['--k-accent', '--k-accent-soft', '概述'],
  tldr: ['--k-accent', '--k-accent-soft', '要点'],
  tip: ['--k-ok', '--k-ok-soft', '提示'],
  success: ['--k-ok', '--k-ok-soft', '成功'],
  check: ['--k-ok', '--k-ok-soft', '已确认'],
  question: ['--k-violet', '--k-violet-soft', '问题'],
  example: ['--k-violet', '--k-violet-soft', '例子'],
  warning: ['--k-amber-ink', '--k-amber-soft', '注意'],
  caution: ['--k-amber-ink', '--k-amber-soft', '注意'],
  important: ['--k-amber-ink', '--k-amber-soft', '重要'],
  danger: ['--k-hot', '--k-hot-soft', '危险'],
  failure: ['--k-hot', '--k-hot-soft', '失败'],
  bug: ['--k-hot', '--k-hot-soft', '缺陷'],
  quote: ['--k-ink-3', '--k-sunk', '引用'],
}

type MdNode = { type: string; depth?: number; value?: string; children?: MdNode[]; data?: Record<string, unknown> }

function plainText(node: MdNode): string {
  if (typeof node.value === 'string') return node.value
  if (!Array.isArray(node.children)) return ''
  return node.children.map(plainText).join('')
}

/** Obsidian callouts: `> [!type] 标题` becomes an <aside> carrying the type and title. */
function remarkCallouts() {
  const walk = (node: MdNode) => {
    if (node.type === 'blockquote') {
      const para = node.children?.[0]
      const text = para?.type === 'paragraph' ? para.children?.[0] : undefined
      const m = text?.type === 'text' ? text.value!.match(/^\[!(\w+)\][+-]?[ \t]*([^\n]*)\n?/) : null
      if (m && text && para) {
        text.value = text.value!.slice(m[0].length)
        if (!text.value && para.children!.length === 1) node.children!.shift()
        const kind = m[1].toLowerCase()
        node.data = { hName: 'aside', hProperties: { 'data-callout': kind, 'data-title': m[2].trim() } }
      }
    }
    node.children?.forEach(walk)
  }
  return (tree: MdNode) => walk(tree)
}

/** Attach deterministic anchor IDs to h2/h3 headings matching `extractHeadings()`. */
function remarkHeadingIds() {
  return (tree: MdNode) => {
    const slug = createSlugger()
    const walk = (node: MdNode) => {
      if (node.type === 'heading' && (node.depth === 2 || node.depth === 3)) {
        const text = plainText(node).trim()
        if (text) {
          const prev = (node.data?.hProperties as Record<string, unknown> | undefined) ?? {}
          node.data = { ...(node.data ?? {}), hProperties: { ...prev, id: slug(text) } }
        }
      }
      node.children?.forEach(walk)
    }
    walk(tree)
  }
}

/** [[id]] and [[id|label]] become links the reader can open; `#kg:` keeps them apart from web links. */
const withWikiLinks = (md: string) =>
  md.replace(/\[\[([^\]|#]+)(?:#[^\]|]*)?(?:\|([^\]]+))?\]\]/g, (_, id: string, label?: string) =>
    `[${(label ?? '').replace(/[[\]]/g, '') || '​' + id.trim()}](#kg:${encodeURIComponent(id.trim())})`)

function WikiLink({ id, children }: { id: string; children: ReactNode }) {
  const { index, open } = useReader()
  const hit = index[id]
  // A link written without a label shows the entry's title.
  const label = typeof children === 'string' && children.startsWith('​') ? hit?.[0] ?? children.slice(1) : children
  if (!hit) return <span className="k-wiki miss" title={`知识库里没有 ${id}`}>{label}</span>
  return <a className="k-wiki" title={id} onClick={(e) => { e.preventDefault(); open(hit[1]) }} href={`#${id}`}>{label}</a>
}

function ImageLightbox({ src, alt, onClose }: { src: string; alt?: string; onClose: () => void }) {
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.stopPropagation()
        onClose()
      }
    }
    window.addEventListener('keydown', onKey, true)
    return () => window.removeEventListener('keydown', onKey, true)
  }, [onClose])

  return (
    <div
      className="fixed inset-0 z-[80] flex flex-col items-center justify-center bg-black/82 p-4 backdrop-blur-sm sm:p-8"
      role="dialog"
      aria-modal="true"
      aria-label={alt || '图片预览'}
      onClick={onClose}
    >
      <button
        type="button"
        onClick={onClose}
        aria-label="关闭大图"
        className="fixed right-5 top-5 rounded-full bg-white/15 p-2 text-white transition-colors hover:bg-white/25"
      >
        <X className="h-5 w-5" />
      </button>
      <img
        src={src}
        alt={alt ?? ''}
        onClick={(e) => e.stopPropagation()}
        className="max-h-[86vh] max-w-[94vw] rounded-xl bg-white object-contain shadow-2xl"
      />
      {alt && (
        <div className="mt-3 max-w-2xl text-center text-[13.5px] text-white/85" onClick={(e) => e.stopPropagation()}>
          {alt}
        </div>
      )}
    </div>
  )
}

function createComponents(onZoom: (img: { src: string; alt?: string }) => void): Components {
  return {
    a({ href, children }) {
      if (href?.startsWith('#kg:')) {
        const flat = Array.isArray(children) ? children.join('') : children
        return <WikiLink id={decodeURIComponent(href.slice(4))}>{flat}</WikiLink>
      }
      return <a href={href} target="_blank" rel="noopener noreferrer">{children}</a>
    },
    aside({ node, children }) {
      const kind = String(node?.properties?.dataCallout ?? '')
      if (!kind) return <aside>{children}</aside>
      const [c, cs, fallback] = CALLOUT[kind] ?? CALLOUT.note
      const title = String(node?.properties?.dataTitle ?? '') || fallback
      return (
        <div className="k-callout" style={{ ['--c' as string]: `var(${c})`, ['--cs' as string]: `var(${cs})` }}>
          <div className="k-callout-title">{title}</div>
          {children}
        </div>
      )
    },
    img({ src, alt }) {
      if (!src) return null
      return (
        <span className="k-img-wrap group my-5 block">
          <button
            type="button"
            onClick={() => onZoom({ src, alt })}
            className="relative block w-full cursor-zoom-in overflow-hidden rounded-xl border border-k-line bg-k-surface p-1.5 text-left shadow-sm transition-all hover:border-k-line-strong hover:shadow-md"
            title="点击放大查看高清大图"
          >
            <img src={src} alt={alt ?? ''} loading="lazy" className="mx-auto block max-h-[540px] w-full rounded-lg object-contain" />
            <span className="pointer-events-none absolute bottom-3 right-3 inline-flex items-center gap-1 rounded-full bg-black/60 px-2.5 py-1 text-[11.5px] font-medium text-white opacity-0 transition-opacity group-hover:opacity-100">
              <ZoomIn className="h-3.5 w-3.5" />放大查看
            </span>
          </button>
          {alt && <span className="mt-2 block text-center text-[12.5px] text-k-ink4">{alt}</span>}
        </span>
      )
    },
    pre({ children }) {
      const code = isValidElement<{ className?: string; children?: ReactNode }>(children) ? children : null
      if (code?.props.className?.includes('language-mermaid')) return <Mermaid code={String(code.props.children ?? '').trim()} />
      return <pre>{children}</pre>
    },
  }
}

const REMARK_PLUGINS = [remarkGfm, remarkCallouts, remarkHeadingIds]
const SAFE_URL_TRANSFORM = (url: string) =>
  url.startsWith('#kg:') || /^(https?:|mailto:|#|\/)/.test(url) ? url : ''

const MarkdownBody = memo(function MarkdownBody({
  source,
  inline,
  className,
  onZoom,
}: {
  source: string
  inline: boolean
  className: string
  onZoom: (img: { src: string; alt?: string }) => void
}) {
  const Box = inline ? 'span' : 'div'
  const components = useMemo(() => createComponents(onZoom), [onZoom])
  const processed = useMemo(() => withWikiLinks(source), [source])
  return (
    <Box className={`${inline ? 'k-inline' : 'k-prose'} ${className}`}>
      <ReactMarkdown
        remarkPlugins={REMARK_PLUGINS}
        components={components}
        urlTransform={SAFE_URL_TRANSFORM}
      >
        {processed}
      </ReactMarkdown>
    </Box>
  )
})

/** Markdown from the vault, rendered as reading prose. `inline` drops the paragraph box for one-line items. */
const Markdown = memo(function Markdown({
  source,
  inline = false,
  className = '',
}: {
  source: string
  inline?: boolean
  className?: string
}) {
  const [zoomed, setZoomed] = useState<{ src: string; alt?: string } | null>(null)
  return (
    <>
      <MarkdownBody source={source} inline={inline} className={className} onZoom={setZoomed} />
      {zoomed && <ImageLightbox src={zoomed.src} alt={zoomed.alt} onClose={() => setZoomed(null)} />}
    </>
  )
})

export default Markdown
