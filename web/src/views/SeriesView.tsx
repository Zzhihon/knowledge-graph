import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import {
  ArrowLeft, ArrowRight, ArrowUpRight, BookOpen, CheckCircle2, ChevronDown, ChevronRight,
  Clock, ListTree, Maximize2, Minimize2, PanelLeftClose, PanelLeftOpen, Search, Sparkles, X,
} from 'lucide-react'
import Markdown from '../components/k/Markdown'
import { ReaderContext, fetchFile, type LibraryOverview, type VaultFile } from '../lib/library'
import { extractHeadings } from '../lib/headings'
import { buildSeriesBooks, seriesOfPath, type SeriesItem } from '../lib/series'

type FontScale = 'sm' | 'md' | 'lg'

const TIER_LABEL: Record<1 | 2 | 3, { text: string; cls: string }> = {
  1: { text: '必看', cls: 'bg-k-hot-soft text-k-hot' },
  2: { text: '进阶', cls: 'bg-k-amber-soft text-k-amber-ink' },
  3: { text: '压轴', cls: 'bg-k-accent-soft text-k-accent' },
}

interface Props {
  index: LibraryOverview['index']
  selectedPath: string | null
  onSelectPath: (path: string | null) => void
  onOpenExternal: (path: string) => void
  mainSidebarCollapsed: boolean
  onSetMainSidebarCollapsed: (v: boolean) => void
  badge?: ReactNode
}

export default function SeriesView({
  index,
  selectedPath,
  onSelectPath,
  onOpenExternal,
  mainSidebarCollapsed,
  onSetMainSidebarCollapsed,
  badge,
}: Props) {
  const books = useMemo(() => buildSeriesBooks(index), [index])
  const [activeSlug, setActiveSlug] = useState<string>(() => (selectedPath && seriesOfPath(selectedPath)) || 'ai-gateway')
  const [tocOpen, setTocOpen] = useState(true)
  const [mobileTocOpen, setMobileTocOpen] = useState(false)
  const [onlyPublished, setOnlyPublished] = useState(false)
  const [filterText, setFilterText] = useState('')
  const [collapsedParts, setCollapsedParts] = useState<Record<string, boolean>>({})
  const [fontScale, setFontScale] = useState<FontScale>(() => {
    try {
      const saved = localStorage.getItem('kg-series-font') as FontScale | null
      return saved === 'sm' || saved === 'lg' ? saved : 'md'
    } catch {
      return 'md'
    }
  })

  const [file, setFile] = useState<VaultFile | null>(null)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const [activeHeading, setActiveHeading] = useState('')
  const activeHeadingRef = useRef('')
  const scrollerRef = useRef<HTMLDivElement>(null)
  const progressBarRef = useRef<HTMLDivElement>(null)

  // Keep active series synced when URL deep link selects a document.
  useEffect(() => {
    if (!selectedPath) return
    const slug = seriesOfPath(selectedPath)
    if (slug) setActiveSlug(slug)
  }, [selectedPath])

  const book = useMemo(
    () => books.find((b) => b.slug === activeSlug) ?? books[0],
    [books, activeSlug],
  )

  // Resolve active document path: prefer URL selection if it belongs to this book, else Q1 (first chapter) or intro.
  const currentPath = useMemo(() => {
    if (!book) return null
    if (selectedPath && (book.published.some((item) => item.path === selectedPath) || seriesOfPath(selectedPath) === book.slug)) {
      return selectedPath
    }
    const firstChapter = book.published.find((item) => item.num && item.num > 0)
    return firstChapter?.path ?? book.published[0]?.path ?? null
  }, [book, selectedPath])

  const currentItem = useMemo(
    () => book?.published.find((item) => item.path === currentPath) ?? null,
    [book, currentPath],
  )

  const currentIdx = useMemo(
    () => (book && currentPath ? book.published.findIndex((item) => item.path === currentPath) : -1),
    [book, currentPath],
  )
  const prevItem = currentIdx > 0 ? book?.published[currentIdx - 1] ?? null : null
  const nextItem = book && currentIdx >= 0 && currentIdx + 1 < book.published.length ? book.published[currentIdx + 1] : null

  // Fetch markdown file when active chapter changes.
  useEffect(() => {
    if (!currentPath) {
      setFile(null)
      return
    }
    let alive = true
    setLoading(true)
    setError('')
    fetchFile(currentPath)
      .then((res) => {
        if (!alive) return
        setFile(res)
        if (progressBarRef.current) progressBarRef.current.style.width = '0%'
        scrollerRef.current?.scrollTo({ top: 0 })
      })
      .catch((e) => {
        if (!alive) return
        setError(String(e?.message ?? e))
      })
      .finally(() => {
        if (alive) setLoading(false)
      })
    return () => { alive = false }
  }, [currentPath])

  const body = useMemo(() => (file?.content ?? '').replace(/^\s*#\s+.+\n/, ''), [file])
  const headings = useMemo(() => extractHeadings(body), [body])

  // Track reading progress (direct DOM ref, zero re-render) & active heading (rAF-throttled, update only on change).
  useEffect(() => {
    const el = scrollerRef.current
    if (!el) return
    let rafId = 0
    const update = () => {
      rafId = 0
      const max = el.scrollHeight - el.clientHeight
      const pct = max > 0 ? Math.min(100, Math.max(0, (el.scrollTop / max) * 100)) : 0
      if (progressBarRef.current) {
        progressBarRef.current.style.width = `${pct}%`
      }
      if (!headings.length) return
      const topOffset = el.getBoundingClientRect().top + 96
      let current = headings[0].id
      for (const h of headings) {
        const node = document.getElementById(h.id)
        if (node && node.getBoundingClientRect().top <= topOffset) {
          current = h.id
        }
      }
      if (current !== activeHeadingRef.current) {
        activeHeadingRef.current = current
        setActiveHeading(current)
      }
    }
    const onScroll = () => {
      if (!rafId) rafId = requestAnimationFrame(update)
    }
    update()
    el.addEventListener('scroll', onScroll, { passive: true })
    return () => {
      el.removeEventListener('scroll', onScroll)
      if (rafId) cancelAnimationFrame(rafId)
    }
  }, [headings, currentPath])

  const selectChapter = useCallback((path: string) => {
    setMobileTocOpen(false)
    onSelectPath(path)
  }, [onSelectPath])

  const switchBook = useCallback((targetSlug: string) => {
    setActiveSlug(targetSlug)
    setFilterText('')
    setMobileTocOpen(false)
    const target = books.find((b) => b.slug === targetSlug)
    const targetPath = target?.intro?.path ?? target?.published.find((i) => i.num && i.num > 0)?.path ?? target?.published[0]?.path ?? null
    onSelectPath(targetPath)
  }, [books, onSelectPath])

  // Override wiki-link open inside series articles: navigate in-place if the target is in any series.
  const seriesReaderCtx = useMemo(
    () => ({
      index,
      open: (targetPath: string) => {
        if (seriesOfPath(targetPath)) {
          selectChapter(targetPath)
        } else {
          onOpenExternal(targetPath)
        }
      },
    }),
    [index, selectChapter, onOpenExternal],
  )

  const changeFont = (scale: FontScale) => {
    setFontScale(scale)
    try { localStorage.setItem('kg-series-font', scale) } catch { /* ignore */ }
  }

  const isFocusMode = mainSidebarCollapsed && !tocOpen
  const toggleFocusMode = () => {
    if (isFocusMode) {
      onSetMainSidebarCollapsed(false)
      setTocOpen(true)
    } else {
      onSetMainSidebarCollapsed(true)
      setTocOpen(false)
    }
  }

  const scrollToHeading = (id: string) => {
    const node = document.getElementById(id)
    if (node) {
      node.scrollIntoView({ behavior: 'smooth', block: 'start' })
      activeHeadingRef.current = id
      setActiveHeading(id)
    }
  }

  const q = filterText.trim().toLowerCase()
  const matchesFilter = (item: SeriesItem) => {
    if (onlyPublished && !item.path) return false
    if (!q) return true
    return item.title.toLowerCase().includes(q) || String(item.num ?? '').includes(q)
  }

  const publishedQuestionCount = book ? book.published.filter((i) => i.num && i.num > 0).length : 0
  const totalQuestionCount = book ? book.totalCount - (book.intro ? 1 : 0) : 0

  const renderCatalogTree = () => {
    if (!book) return null
    return (
      <div className="flex h-full flex-col">
        {/* Series Header & Progress */}
        <div className="border-b border-k-line-soft px-4 pb-3.5 pt-4">
          {books.length > 1 && (
            <div className="mb-3 flex flex-wrap gap-1.5">
              {books.map((b) => (
                <button
                  key={b.slug}
                  type="button"
                  onClick={() => switchBook(b.slug)}
                  className={`rounded-full px-2.5 py-1 text-[12px] font-semibold transition-colors ${
                    b.slug === book.slug
                      ? 'bg-k-accent text-white'
                      : 'bg-k-sunk text-k-ink3 hover:text-k-ink'
                  }`}
                >
                  {b.title}
                </button>
              ))}
            </div>
          )}

          <div className="flex items-start justify-between gap-2">
            <div>
              <div className="flex items-center gap-1.5 text-[15.5px] font-bold text-k-ink">
                <BookOpen className="h-4 w-4 text-k-accent" />
                <span>{book.title}</span>
              </div>
              <p className="mt-1 text-[12px] leading-[1.45] text-k-ink4">{book.subtitle}</p>
            </div>
            {mobileTocOpen && (
              <button
                type="button"
                onClick={() => setMobileTocOpen(false)}
                className="rounded-full p-1 text-k-ink3 hover:bg-k-sunk lg:hidden"
                aria-label="关闭目录"
              >
                <X className="h-4 w-4" />
              </button>
            )}
          </div>

          <div className="mt-3 flex items-center justify-between text-[11.5px] text-k-ink4">
            <span>正文进度 <b className="k-num text-k-ink2">{publishedQuestionCount} / {totalQuestionCount}</b> {book.countUnit ?? '题'}</span>
            <button
              type="button"
              onClick={() => setOnlyPublished((v) => !v)}
              className={`rounded-full px-2 py-0.5 text-[11px] font-medium transition-colors ${
                onlyPublished ? 'bg-k-accent-soft text-k-accent' : 'bg-k-sunk text-k-ink3 hover:text-k-ink'
              }`}
            >
              {onlyPublished ? '仅看已发布' : '显示全部'}
            </button>
          </div>
          <div className="mt-1.5 h-1.5 overflow-hidden rounded-full bg-k-sunk">
            <div
              className="h-full rounded-full bg-k-accent transition-all duration-300"
              style={{ width: `${totalQuestionCount && publishedQuestionCount > 0 ? Math.max(6, (publishedQuestionCount / totalQuestionCount) * 100) : 0}%` }}
            />
          </div>

          <label className="mt-3 flex h-8 items-center gap-2 rounded-control border border-k-line bg-k-surface px-2.5 text-[12.5px] text-k-ink4 focus-within:border-k-accent">
            <Search className="h-3.5 w-3.5 shrink-0" />
            <input
              value={filterText}
              onChange={(e) => setFilterText(e.target.value)}
              placeholder="筛选题号或关键词…"
              className="min-w-0 flex-1 bg-transparent text-k-ink outline-none placeholder:text-k-ink4"
            />
            {filterText && (
              <button type="button" onClick={() => setFilterText('')} className="text-k-ink4 hover:text-k-ink">
                <X className="h-3 w-3" />
              </button>
            )}
          </label>
        </div>

        {/* Scrollable Chapter Tree */}
        <div className="flex-1 overflow-y-auto px-3 py-3">
          {book.intro && (!q || book.intro.title.toLowerCase().includes(q)) && (
            <button
              type="button"
              onClick={() => book.intro?.path && selectChapter(book.intro.path)}
              className={`mb-3 flex w-full items-center gap-2 rounded-tile px-3 py-2 text-left text-[13px] font-semibold transition-colors ${
                currentPath === book.intro.path
                  ? 'bg-k-accent-soft text-k-accent'
                  : 'bg-k-sunk/70 text-k-ink2 hover:bg-k-sunk hover:text-k-ink'
              }`}
            >
              <Sparkles className="h-3.5 w-3.5 shrink-0" />
              <span className="truncate">{book.intro.title}</span>
            </button>
          )}

          <div className="space-y-3">
            {book.parts.map((part) => {
              const filteredUnits = part.units
                .map((u) => ({ ...u, items: u.items.filter(matchesFilter) }))
                .filter((u) => u.items.length > 0)
              if (filteredUnits.length === 0) return null
              const isCollapsed = Boolean(collapsedParts[part.id]) && !q
              return (
                <div key={part.id}>
                  <button
                    type="button"
                    onClick={() => setCollapsedParts((p) => ({ ...p, [part.id]: !p[part.id] }))}
                    className="flex w-full items-center gap-1.5 rounded-control px-1.5 py-1 text-left text-[12px] font-bold text-k-ink3 transition-colors hover:text-k-ink"
                  >
                    {isCollapsed ? <ChevronRight className="h-3.5 w-3.5 shrink-0" /> : <ChevronDown className="h-3.5 w-3.5 shrink-0" />}
                    <span className="truncate">{part.label}</span>
                  </button>

                  {!isCollapsed && (
                    <div className="mt-1 space-y-2.5 pl-2">
                      {filteredUnits.map((unit) => (
                        <div key={unit.id}>
                          <div className="px-2 pb-1 text-[11px] font-semibold tracking-wide text-k-ink4">
                            {unit.label}
                          </div>
                          <div className="space-y-0.5">
                            {unit.items.map((item) => {
                              const isPublished = Boolean(item.path)
                              const isActive = isPublished && item.path === currentPath
                              const tierInfo = item.tier ? TIER_LABEL[item.tier] : null
                              return (
                                <button
                                  key={item.key}
                                  type="button"
                                  disabled={!isPublished}
                                  onClick={() => item.path && selectChapter(item.path)}
                                  title={isPublished ? item.title : `${item.title}（规划中，待撰写）`}
                                  className={`group flex w-full items-start gap-2 rounded-control px-2 py-1.5 text-left text-[12.5px] leading-[1.45] transition-colors ${
                                    isActive
                                      ? 'bg-k-accent-soft font-semibold text-k-accent'
                                      : isPublished
                                        ? 'text-k-ink2 hover:bg-k-sunk hover:text-k-ink'
                                        : 'cursor-default text-k-ink4/65'
                                  }`}
                                >
                                  <span className="mt-[2px] shrink-0">
                                    {isPublished ? (
                                      <CheckCircle2 className={`h-3.5 w-3.5 ${isActive ? 'text-k-accent' : 'text-k-ok/80'}`} />
                                    ) : (
                                      <Clock className="h-3.5 w-3.5 opacity-55" />
                                    )}
                                  </span>
                                  <span className="min-w-0 flex-1">
                                    {item.num ? <span className="k-mono mr-1 text-[11.5px] opacity-75">{String(item.num).padStart(2, '0')}.</span> : null}
                                    <span>{item.title}</span>
                                  </span>
                                  {tierInfo && (
                                    <span className={`mt-[1px] shrink-0 rounded px-1 py-[0.5px] text-[10px] font-semibold ${isPublished ? tierInfo.cls : 'bg-k-sunk text-k-ink4 opacity-70'}`}>
                                      {tierInfo.text}
                                    </span>
                                  )}
                                </button>
                              )
                            })}
                          </div>
                        </div>
                      ))}
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        </div>
      </div>
    )
  }

  const meta = file?.meta ?? {}
  const tags = Array.isArray(meta.tags) ? meta.tags.map(String) : []
  const displayTitle = String(meta.title ?? currentItem?.title ?? book?.title ?? '专题阅读')
  const proseSizeClass = fontScale === 'sm' ? 'k-prose-sm' : fontScale === 'lg' ? 'k-prose-lg' : ''

  return (
    <ReaderContext.Provider value={seriesReaderCtx}>
      <div className="flex h-full min-h-0 w-full overflow-hidden bg-k-bg">
        {/* Left Chapter Catalog Sidebar (desktop) */}
        {tocOpen && (
          <aside className="hidden w-[276px] shrink-0 border-r border-k-line bg-k-sidebar/70 lg:block">
            {renderCatalogTree()}
          </aside>
        )}

        {/* Mobile Chapter Catalog Drawer */}
        {mobileTocOpen && (
          <div className="fixed inset-0 z-50 flex lg:hidden" role="dialog" aria-modal="true" aria-label="专题目录">
            <div className="h-full w-[308px] max-w-[86vw] border-r border-k-line bg-k-sidebar shadow-xl">
              {renderCatalogTree()}
            </div>
            <div className="flex-1 bg-black/30 backdrop-blur-[1px]" onClick={() => setMobileTocOpen(false)} />
          </div>
        )}

        {/* Center Immersive Reading Pane + Right On-This-Page TOC */}
        <div className="flex min-h-0 min-w-0 flex-1 flex-col">
          {/* Reading Toolbar + Progress Rail */}
          <header className="relative z-10 flex shrink-0 items-center gap-2 border-b border-k-line-soft bg-k-bg/95 px-4 py-2.5 backdrop-blur sm:px-6">
            {/* Toggle series catalog */}
            <button
              type="button"
              onClick={() => setTocOpen((v) => !v)}
              title={tocOpen ? '收起专题目录' : '展开专题目录'}
              className="hidden items-center gap-1.5 rounded-control px-2.5 py-1.5 text-[12.5px] font-medium text-k-ink3 transition-colors hover:bg-k-sunk hover:text-k-ink lg:inline-flex"
            >
              {tocOpen ? <PanelLeftClose className="h-4 w-4" /> : <PanelLeftOpen className="h-4 w-4" />}
              <span>{tocOpen ? '收起目录' : '展开目录'}</span>
            </button>
            <button
              type="button"
              onClick={() => setMobileTocOpen(true)}
              className="inline-flex items-center gap-1.5 rounded-control px-2.5 py-1.5 text-[12.5px] font-medium text-k-ink3 hover:bg-k-sunk hover:text-k-ink lg:hidden"
            >
              <ListTree className="h-4 w-4" />
              <span>目录</span>
            </button>

            <span className="hidden h-4 w-px bg-k-line lg:inline-block" />

            {/* Breadcrumb */}
            <div className="flex min-w-0 flex-1 items-center gap-1.5 truncate text-[12.5px] text-k-ink4">
              <span className="hidden shrink-0 font-medium text-k-ink3 sm:inline">{book?.title}</span>
              {currentItem?.unitLabel && (
                <>
                  <span className="hidden sm:inline">/</span>
                  <span className="truncate">{currentItem.unitLabel}</span>
                </>
              )}
            </div>

            {/* Font size selector */}
            <div className="hidden items-center rounded-full bg-k-sunk p-0.5 text-[11.5px] sm:inline-flex" role="group" aria-label="正文字号">
              {([['sm', '小'], ['md', '中'], ['lg', '大']] as const).map(([key, label]) => (
                <button
                  key={key}
                  type="button"
                  onClick={() => changeFont(key)}
                  className={`rounded-full px-2.5 py-0.5 font-medium transition-colors ${
                    fontScale === key ? 'bg-k-surface text-k-ink shadow-sm' : 'text-k-ink4 hover:text-k-ink'
                  }`}
                >
                  {label}
                </button>
              ))}
            </div>

            {/* Focus Reading Mode (collapses both sidebars) */}
            <button
              type="button"
              onClick={toggleFocusMode}
              title={isFocusMode ? '退出专注阅读，恢复侧栏' : '专注阅读（收起左右侧栏）'}
              className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-[12px] font-medium transition-colors ${
                isFocusMode
                  ? 'border-k-accent bg-k-accent-soft text-k-accent'
                  : 'border-k-line text-k-ink3 hover:border-k-line-strong hover:text-k-ink'
              }`}
            >
              {isFocusMode ? <Minimize2 className="h-3.5 w-3.5" /> : <Maximize2 className="h-3.5 w-3.5" />}
              <span className="hidden sm:inline">{isFocusMode ? '恢复侧栏' : '专注模式'}</span>
            </button>

            {file && (
              <a
                href={`obsidian://open?vault=${encodeURIComponent(file.vault)}&file=${encodeURIComponent(file.path)}`}
                title="在 Obsidian 中打开源文件"
                className="hidden items-center gap-1 rounded-full border border-k-line px-2.5 py-1 text-[12px] text-k-ink3 transition-colors hover:border-k-accent hover:text-k-accent md:inline-flex"
              >
                Obsidian<ArrowUpRight className="h-3 w-3" />
              </a>
            )}
            {badge && <div className="hidden shrink-0 items-center md:flex">{badge}</div>}

            {/* Slim reading progress indicator */}
            <div
              ref={progressBarRef}
              className="pointer-events-none absolute bottom-0 left-0 h-[2px] bg-k-accent"
              style={{ width: '0%' }}
            />
          </header>

          {/* Content + Right TOC */}
          <div className="flex min-h-0 flex-1 overflow-hidden">
            <div ref={scrollerRef} className="min-w-0 flex-1 overflow-y-auto">
              <article className={`mx-auto px-5 pb-24 pt-8 sm:px-10 ${isFocusMode ? 'max-w-[920px]' : 'max-w-[840px]'}`}>
                {error && (
                  <div className="rounded-card border border-k-hot/30 bg-k-hot-soft p-4 text-[14px] text-k-hot">
                    读取文章失败：{error}
                  </div>
                )}

                {loading && !file && (
                  <div className="py-16 text-center text-[14px] text-k-ink4">正在加载专题正文…</div>
                )}

                {!loading && !file && !error && (
                  <div className="py-16 text-center text-[14px] text-k-ink4">当前专题还没有已发布文章。</div>
                )}

                {file && (
                  <>
                    {/* Article Title & Meta */}
                    <div className="pb-6">
                      {currentItem?.unitLabel && (
                        <div className="mb-2.5 inline-flex items-center gap-2">
                          <span className="rounded-full bg-k-accent-soft px-2.5 py-0.5 text-[12px] font-semibold text-k-accent">
                            {currentItem.unitLabel}
                          </span>
                          {currentItem.tier && (
                            <span className={`rounded-full px-2.5 py-0.5 text-[12px] font-semibold ${TIER_LABEL[currentItem.tier].cls}`}>
                              {TIER_LABEL[currentItem.tier].text}档
                            </span>
                          )}
                        </div>
                      )}
                      <h1 className="text-[28px] font-bold leading-[1.35] tracking-[-0.01em] text-k-ink sm:text-[31px]" style={{ textWrap: 'balance' }}>
                        {displayTitle}
                      </h1>
                      <div className="mt-3.5 flex flex-wrap items-center gap-x-3.5 gap-y-1.5 text-[13px] text-k-ink4">
                        {meta.updated ? <span>更新于 {String(meta.updated)}</span> : null}
                        <span className="k-mono text-[12px] opacity-80">{file.path}</span>
                        {tags.slice(0, 6).map((t) => (
                          <span key={t} className="rounded-full bg-k-sunk px-2 py-0.5 text-[12px] text-k-ink3">#{t}</span>
                        ))}
                      </div>
                    </div>

                    <div className="border-t border-k-line-soft pt-7">
                      <Markdown source={body} className={proseSizeClass} />
                    </div>

                    {/* Prev / Next Chapter Cards */}
                    {(prevItem || nextItem) && (
                      <nav className="mt-14 grid gap-3 border-t border-k-line pt-7 sm:grid-cols-2" aria-label="章节翻页">
                        {prevItem && prevItem.path ? (
                          <button
                            type="button"
                            onClick={() => selectChapter(prevItem.path!)}
                            className="k-card k-card-hover flex flex-col items-start gap-1 p-4 text-left"
                          >
                            <span className="inline-flex items-center gap-1 text-[12px] font-medium text-k-ink4">
                              <ArrowLeft className="h-3.5 w-3.5" />上一篇
                            </span>
                            <span className="text-[14.5px] font-semibold leading-[1.45] text-k-ink">
                              {prevItem.num ? `${prevItem.num}. ` : ''}{prevItem.title}
                            </span>
                          </button>
                        ) : <div />}

                        {nextItem && nextItem.path ? (
                          <button
                            type="button"
                            onClick={() => selectChapter(nextItem.path!)}
                            className="k-card k-card-hover flex flex-col items-end gap-1 p-4 text-right"
                          >
                            <span className="inline-flex items-center gap-1 text-[12px] font-medium text-k-ink4">
                              下一篇<ArrowRight className="h-3.5 w-3.5" />
                            </span>
                            <span className="text-[14.5px] font-semibold leading-[1.45] text-k-ink">
                              {nextItem.num ? `${nextItem.num}. ` : ''}{nextItem.title}
                            </span>
                          </button>
                        ) : <div />}
                      </nav>
                    )}
                  </>
                )}
              </article>
            </div>

            {/* Right On-This-Page TOC (wide screens, hidden in focus mode) */}
            {!isFocusMode && headings.length > 0 && (
              <aside className="hidden w-[208px] shrink-0 overflow-y-auto border-l border-k-line-soft px-4 py-7 xl:block">
                <div className="mb-3 text-[11.5px] font-bold uppercase tracking-wider text-k-ink4">本页大纲</div>
                <nav className="space-y-1 border-l border-k-line-soft pl-3">
                  {headings.map((h) => {
                    const active = activeHeading === h.id
                    return (
                      <button
                        key={h.id}
                        type="button"
                        onClick={() => scrollToHeading(h.id)}
                        className={`block w-full truncate py-1 text-left text-[12.5px] leading-[1.45] transition-colors ${
                          h.level === 3 ? 'pl-3' : ''
                        } ${
                          active
                            ? 'font-semibold text-k-accent'
                            : 'text-k-ink4 hover:text-k-ink'
                        }`}
                        title={h.text}
                      >
                        {h.text}
                      </button>
                    )
                  })}
                </nav>
              </aside>
            )}
          </div>
        </div>
      </div>
    </ReaderContext.Provider>
  )
}
