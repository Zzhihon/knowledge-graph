import { useEffect, useState, type CSSProperties } from 'react'
import {
  Rss,
  Play,
  Pause,
  CheckCircle,
  XCircle,
  Loader2,
  Clock,
  FileText,
  Zap,
  ChevronDown,
  ChevronRight,
  Plus,
  GitMerge,
  SkipForward,
} from 'lucide-react'
import { Problem, Section, btnPrimary, field } from '../components/k/HubBits'
import type { RSSPullState, RSSPullActions } from '../hooks/useRSSPull'

interface Props {
  pullState: RSSPullState
  pullActions: RSSPullActions
}

const tone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

export default function RSSView({ pullState, pullActions }: Props) {
  const { feeds, feedsLoaded, phase, feedResults, articleResults, summary, totalArticles, error } = pullState
  const { loadFeeds, startPull, stopPull } = pullActions

  const [sinceDays, setSinceDays] = useState(7)
  const [workers, setWorkers] = useState(8)
  const [dryRun, setDryRun] = useState(false)
  const [expandedArticles, setExpandedArticles] = useState<Set<number>>(new Set())

  useEffect(() => {
    if (!feedsLoaded) loadFeeds()
  }, [feedsLoaded, loadFeeds])

  const toggleArticle = (index: number) => {
    setExpandedArticles((prev) => {
      const next = new Set(prev)
      if (next.has(index)) next.delete(index)
      else next.add(index)
      return next
    })
  }

  const isRunning = phase !== 'idle' && phase !== 'complete'
  const processedCount = articleResults.length
  const progressPct = totalArticles > 0 ? Math.round((processedCount / totalArticles) * 100) : 0

  const phaseMeta =
    phase === 'fetch'
      ? { label: '正在拉取', style: tone('--k-amber-ink', '--k-amber-soft') }
      : phase === 'extract'
        ? { label: '提取知识中', style: tone('--k-accent', '--k-accent-soft') }
        : phase === 'complete'
          ? { label: summary?.dry_run ? '预览完成' : '拉取完成', style: tone('--k-ok', '--k-ok-soft') }
          : { label: '待命', style: tone('--k-ink-4', '--k-line-soft') }

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Header */}
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">RSS 摄取</h1>
        <span className="text-[15px] text-k-ink3">从技术博客自动拉取文章并提取知识条目</span>
        <span className="ml-auto flex items-center gap-2">
          <span className="k-chip" style={phaseMeta.style}>
            {phaseMeta.label}
          </span>
        </span>
      </div>

      {/* Pull action bar */}
      <div className="k-card mt-5 px-5 py-4 sm:px-6">
        <div className="flex flex-wrap items-end gap-4">
          <div className="w-[150px]">
            <label htmlFor="rss-since-days" className="mb-1.5 block text-[12.5px] font-medium text-k-ink3">
              时间范围
            </label>
            <select
              id="rss-since-days"
              value={sinceDays}
              onChange={(e) => setSinceDays(Number(e.target.value))}
              disabled={isRunning}
              className={field}
            >
              <option value={1}>最近 1 天</option>
              <option value={3}>最近 3 天</option>
              <option value={7}>最近 7 天</option>
              <option value={14}>最近 14 天</option>
              <option value={30}>最近 30 天</option>
            </select>
          </div>

          <div className="w-[136px]">
            <label htmlFor="rss-workers" className="mb-1.5 block text-[12.5px] font-medium text-k-ink3">
              并发数
            </label>
            <select
              id="rss-workers"
              value={workers}
              onChange={(e) => setWorkers(Number(e.target.value))}
              disabled={isRunning}
              className={field}
            >
              <option value={2}>2 线程</option>
              <option value={4}>4 线程</option>
              <option value={8}>8 线程</option>
            </select>
          </div>

          <label className="inline-flex h-[38px] cursor-pointer items-center gap-2 rounded-control border border-k-line bg-k-sunk px-3.5 text-[13.5px] text-k-ink2 transition-colors hover:border-k-line-strong">
            <input
              type="checkbox"
              checked={dryRun}
              onChange={(e) => setDryRun(e.target.checked)}
              disabled={isRunning}
              className="h-3.5 w-3.5 accent-[var(--k-accent)]"
            />
            <span>预览模式</span>
          </label>

          <div className="ml-auto flex items-center gap-2.5">
            {!isRunning ? (
              <button
                onClick={() => startPull(sinceDays, workers, dryRun)}
                className={btnPrimary}
              >
                <Play className="h-3.5 w-3.5" />
                {dryRun ? '预览拉取' : '开始拉取'}
              </button>
            ) : (
              <button
                onClick={stopPull}
                className="inline-flex shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-full border px-4 py-1.5 text-[13.5px] font-semibold text-k-hot transition-opacity hover:opacity-85"
                style={{
                  background: 'var(--k-hot-soft)',
                  borderColor: 'color-mix(in srgb, var(--k-hot) 32%, transparent)',
                }}
              >
                <Pause className="h-3.5 w-3.5" />
                停止
              </button>
            )}
          </div>
        </div>
      </div>

      {/* Error */}
      {error && (
        <div className="mt-4">
          <Problem message={error} />
        </div>
      )}

      {/* Fetch phase indicator (before extract starts) */}
      {phase === 'fetch' && (
        <div className="k-card mt-4 flex items-center justify-between gap-4 px-5 py-4">
          <div className="flex items-center gap-2.5 text-[14px] text-k-ink2">
            <Loader2 className="h-4 w-4 animate-spin text-k-accent" />
            <span>正在拉取订阅源…</span>
          </div>
          {feeds.length > 0 && (
            <span className="k-num text-[13px] text-k-ink4">
              已完成 {feedResults.length} / {feeds.length}
            </span>
          )}
        </div>
      )}

      {/* Live extraction progress */}
      {(phase === 'extract' || phase === 'complete') && totalArticles > 0 && (
        <div className="k-card mt-4 px-5 py-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="flex items-center gap-2 text-[14px] font-medium text-k-ink">
              {phase === 'extract' && <Loader2 className="h-4 w-4 animate-spin text-k-accent" />}
              {phase === 'complete' && <CheckCircle className="h-4 w-4 text-k-ok" />}
              知识提取进度
            </span>
            <span className="k-num text-[13.5px] text-k-ink3">
              {processedCount} / {totalArticles} 篇文章（{progressPct}%）
            </span>
          </div>
          <div className="mt-3 h-2 w-full overflow-hidden rounded-full bg-k-sunk">
            <div
              className="h-full rounded-full transition-all duration-300"
              style={{
                width: `${progressPct}%`,
                background: phase === 'complete' ? 'var(--k-ok)' : 'var(--k-accent)',
              }}
            />
          </div>
        </div>
      )}

      {/* Summary numeric strip */}
      {summary && (
        <div className="mt-5 grid grid-cols-2 gap-x-8 gap-y-3 border-y border-k-line-strong py-3 sm:flex sm:flex-wrap sm:items-baseline">
          {([
            [summary.created, '创建', 'var(--k-ok)'],
            [summary.merged, '合并', 'var(--k-amber-ink)'],
            [summary.skipped, '跳过', undefined],
            [summary.failed, '失败', summary.failed > 0 ? 'var(--k-hot)' : undefined],
          ] as [number, string, string?][]).map(([n, label, color]) => (
            <span key={label} className="inline-flex items-baseline gap-1.5">
              <span
                className="k-num text-[23px] font-bold leading-none tracking-[-0.02em] text-k-ink"
                style={color ? { color } : undefined}
              >
                {n}
              </span>
              <span className="text-[12.5px] text-k-ink4">{label}</span>
            </span>
          ))}
          {summary.dry_run && (
            <span className="k-chip plain ml-auto" style={tone('--k-amber-ink', '--k-amber-soft')}>
              预览模式 · 未写入知识库
            </span>
          )}
        </div>
      )}

      {/* Two columns: Sources + Articles */}
      <Section
        title="摄取实况"
        aside={`${feeds.length} 个订阅源${totalArticles > 0 ? ` · ${processedCount}/${totalArticles} 篇文章` : ''}`}
      >
        <div className="grid gap-5 lg:grid-cols-2">
          {/* Feed Results */}
          <div className="k-card flex min-w-0 flex-col overflow-hidden">
            <header className="flex items-center gap-2 border-b border-k-line-soft px-5 py-3.5">
              <Rss className="h-4 w-4 shrink-0 text-k-amber-ink" />
              <h3 className="text-[15px] font-[650] text-k-ink">订阅源</h3>
              <span className="k-num ml-auto text-[12.5px] text-k-ink4">
                {phase === 'idle' && !feedResults.length
                  ? `${feeds.length} 个`
                  : `${feedResults.length} / ${feeds.length || feedResults.length}`}
              </span>
            </header>

            <div className="max-h-[460px] divide-y divide-k-line-soft overflow-y-auto">
              {phase === 'idle' && !feedResults.length ? (
                feeds.length > 0 ? (
                  feeds.map((f) => (
                    <div key={f.url} className="flex items-center justify-between gap-3 px-5 py-2.5 text-[13.5px]">
                      <div className="flex min-w-0 items-center gap-2">
                        <Clock className="h-3.5 w-3.5 shrink-0 text-k-ink4" />
                        <span className="truncate text-k-ink2" title={f.url}>
                          {f.name}
                        </span>
                      </div>
                      {f.domain && (
                        <span className="k-chip plain shrink-0" style={tone('--k-ink-3', '--k-sunk')}>
                          {f.domain}
                        </span>
                      )}
                    </div>
                  ))
                ) : (
                  <p className="px-5 py-10 text-center text-[13.5px] text-k-ink4">
                    {feedsLoaded ? '暂无已配置的订阅源' : '正在加载订阅源…'}
                  </p>
                )
              ) : (
                feedResults.map((fr, i) => (
                  <div key={i} className="flex items-center justify-between gap-3 px-5 py-2.5 text-[13.5px]">
                    <div className="min-w-0 flex-1">
                      <div className="flex items-center gap-2">
                        {fr.status === 'ok' && <CheckCircle className="h-3.5 w-3.5 shrink-0 text-k-ok" />}
                        {fr.status === 'empty' && <Clock className="h-3.5 w-3.5 shrink-0 text-k-ink4" />}
                        {fr.status === 'error' && <XCircle className="h-3.5 w-3.5 shrink-0 text-k-hot" />}
                        <span className={`truncate ${fr.status === 'ok' ? 'font-medium text-k-ink' : 'text-k-ink3'}`}>
                          {fr.name}
                        </span>
                      </div>
                      {fr.error && (
                        <p className="mt-0.5 truncate pl-5 text-[12px] text-k-hot" title={fr.error}>
                          {fr.error}
                        </p>
                      )}
                    </div>
                    <span
                      className={`k-num shrink-0 text-[12.5px] ${
                        fr.status === 'error'
                          ? 'text-k-hot'
                          : fr.count > 0
                            ? 'font-medium text-k-ok'
                            : 'text-k-ink4'
                      }`}
                    >
                      {fr.status === 'error' ? '失败' : fr.count > 0 ? `${fr.count} 篇` : '无新文章'}
                    </span>
                  </div>
                ))
              )}
            </div>
          </div>

          {/* Article Results */}
          <div className="k-card flex min-w-0 flex-col overflow-hidden">
            <header className="flex items-center gap-2 border-b border-k-line-soft px-5 py-3.5">
              <FileText className="h-4 w-4 shrink-0 text-k-accent" />
              <h3 className="text-[15px] font-[650] text-k-ink">文章处理</h3>
              {totalArticles > 0 && (
                <span className="k-num ml-auto text-[12.5px] text-k-ink4">
                  {processedCount} / {totalArticles}
                </span>
              )}
            </header>

            <div className="max-h-[460px] divide-y divide-k-line-soft overflow-y-auto">
              {articleResults.length === 0 && phase !== 'extract' && phase !== 'fetch' && (
                <p className="px-5 py-10 text-center text-[13.5px] text-k-ink4">
                  点击上方「开始拉取」启动自动摄取
                </p>
              )}
              {phase === 'fetch' && articleResults.length === 0 && (
                <div className="flex items-center justify-center gap-2 px-5 py-10 text-[13.5px] text-k-ink4">
                  <Loader2 className="h-4 w-4 animate-spin text-k-accent" />
                  <span>正在拉取订阅源…</span>
                </div>
              )}
              {phase === 'extract' && articleResults.length === 0 && (
                <div className="flex items-center justify-center gap-2 px-5 py-10 text-[13.5px] text-k-ink4">
                  <Loader2 className="h-4 w-4 animate-spin text-k-accent" />
                  <span>正在提取知识条目…</span>
                </div>
              )}

              {articleResults.map((ar, i) => {
                const hasEntries = !!(ar.entries && ar.entries.length > 0)
                const isExpanded = expandedArticles.has(ar.index)
                return (
                  <div key={i}>
                    <button
                      type="button"
                      disabled={!hasEntries}
                      onClick={() => hasEntries && toggleArticle(ar.index)}
                      className={`flex w-full items-center justify-between gap-3 px-5 py-3 text-left text-[13.5px] transition-colors ${
                        hasEntries ? 'cursor-pointer hover:bg-k-sunk' : 'cursor-default'
                      }`}
                    >
                      <div className="min-w-0 flex-1">
                        <div className="flex items-center gap-2">
                          {hasEntries ? (
                            isExpanded ? (
                              <ChevronDown className="h-3.5 w-3.5 shrink-0 text-k-ink4" />
                            ) : (
                              <ChevronRight className="h-3.5 w-3.5 shrink-0 text-k-ink4" />
                            )
                          ) : ar.error ? (
                            <XCircle className="h-3.5 w-3.5 shrink-0 text-k-hot" />
                          ) : (
                            <Zap className="h-3.5 w-3.5 shrink-0 text-k-accent" />
                          )}
                          <span className={`truncate ${ar.error ? 'text-k-hot' : 'font-medium text-k-ink2'}`}>
                            {ar.title}
                          </span>
                        </div>
                        {ar.error && (
                          <p className="mt-0.5 truncate pl-5 text-[12px] text-k-hot" title={ar.error}>
                            {ar.error}
                          </p>
                        )}
                      </div>

                      <div className="k-num flex shrink-0 items-center gap-1.5 text-[12.5px]">
                        {ar.error ? (
                          <span className="k-chip plain" style={tone('--k-hot', '--k-hot-soft')}>
                            失败
                          </span>
                        ) : (
                          <>
                            {(ar.created ?? 0) > 0 && (
                              <span className="k-chip plain" style={tone('--k-ok', '--k-ok-soft')}>
                                +{ar.created}
                              </span>
                            )}
                            {(ar.merged ?? 0) > 0 && (
                              <span className="k-chip plain" style={tone('--k-amber-ink', '--k-amber-soft')}>
                                ~{ar.merged}
                              </span>
                            )}
                            {(ar.skipped ?? 0) > 0 && (
                              <span className="k-chip plain" style={tone('--k-ink-4', '--k-line-soft')}>
                                -{ar.skipped}
                              </span>
                            )}
                          </>
                        )}
                      </div>
                    </button>

                    {isExpanded && ar.entries && (
                      <div className="space-y-2 border-t border-k-line-soft bg-k-sunk px-5 py-3">
                        {ar.entries.map((entry, j) => (
                          <div
                            key={j}
                            className="rounded-tile border border-k-line bg-k-surface px-3.5 py-2.5 text-[13px]"
                          >
                            <div className="flex items-start gap-2">
                              {entry.action === 'create' && <Plus className="mt-0.5 h-3.5 w-3.5 shrink-0 text-k-ok" />}
                              {entry.action === 'merge' && (
                                <GitMerge className="mt-0.5 h-3.5 w-3.5 shrink-0 text-k-amber-ink" />
                              )}
                              {entry.action === 'skip' && (
                                <SkipForward className="mt-0.5 h-3.5 w-3.5 shrink-0 text-k-ink4" />
                              )}
                              <div className="min-w-0 flex-1">
                                <div
                                  className={`font-medium leading-snug ${
                                    entry.action === 'create'
                                      ? 'text-k-ink'
                                      : entry.action === 'merge'
                                        ? 'text-k-amber-ink'
                                        : 'text-k-ink4'
                                  }`}
                                >
                                  {entry.title}
                                </div>
                                <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                                  <span
                                    className="k-chip"
                                    style={
                                      entry.action === 'create'
                                        ? tone('--k-ok', '--k-ok-soft')
                                        : entry.action === 'merge'
                                          ? tone('--k-amber-ink', '--k-amber-soft')
                                          : tone('--k-ink-4', '--k-line-soft')
                                    }
                                  >
                                    {entry.action === 'create' ? '新增' : entry.action === 'merge' ? '合并' : '跳过'}
                                  </span>
                                  {entry.domain && (
                                    <span className="k-chip plain" style={tone('--k-ink-3', '--k-sunk')}>
                                      {entry.domain}
                                    </span>
                                  )}
                                  {entry.type && (
                                    <span className="k-mono rounded-mark bg-k-sunk px-1.5 py-0.5 text-[11px] text-k-ink4">
                                      {entry.type}
                                    </span>
                                  )}
                                  {entry.merge_target && (
                                    <span className="k-mono truncate text-[11.5px] text-k-amber-ink">
                                      → {entry.merge_target}
                                    </span>
                                  )}
                                </div>
                              </div>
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
      </Section>
    </div>
  )
}
