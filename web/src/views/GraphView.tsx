import { useEffect, useState, type CSSProperties } from 'react'
import { Network, GitCommit, Activity, Sparkles, ExternalLink, Search, ArrowLeft, Merge } from 'lucide-react'
import { get, post } from '../api/client'
import { Problem, Section, btn, btnPrimary, field } from '../components/k/HubBits'
import type { LinkSuggestion, DiffRecord, CrossDomainInsight, Backlink, DistillGroup, DistillResult } from '../types'

interface Props {
  onPreviewEntry?: (entryId: string) => void
}

type GraphTab = 'all' | 'links' | 'backlinks' | 'distill' | 'cross'

const chipTone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

export default function GraphView({ onPreviewEntry }: Props) {
  const [activeTab, setActiveTab] = useState<GraphTab>('all')
  const [links, setLinks] = useState<LinkSuggestion[]>([])
  const [diffs, setDiffs] = useState<DiffRecord[]>([])
  const [loadingLinks, setLoadingLinks] = useState(true)
  const [error, setError] = useState('')

  // Cross-domain state
  const [crossInsights, setCrossInsights] = useState<CrossDomainInsight[]>([])
  const [loadingCross, setLoadingCross] = useState(false)
  const [crossLoaded, setCrossLoaded] = useState(false)

  // Distill state
  const [distillGroups, setDistillGroups] = useState<DistillGroup[]>([])
  const [loadingDistill, setLoadingDistill] = useState(false)
  const [distillLoaded, setDistillLoaded] = useState(false)
  const [distillResults, setDistillResults] = useState<Record<number, DistillResult>>({})
  const [executingDistill, setExecutingDistill] = useState<number | null>(null)

  // Backlink state
  const [backlinkQuery, setBacklinkQuery] = useState('')
  const [backlinks, setBacklinks] = useState<Backlink[]>([])
  const [loadingBacklinks, setLoadingBacklinks] = useState(false)
  const [backlinkSearched, setBacklinkSearched] = useState(false)

  const searchBacklinks = () => {
    const q = backlinkQuery.trim()
    if (!q) return
    setLoadingBacklinks(true)
    setBacklinkSearched(false)
    setError('')
    get<Backlink[]>(`/graph/backlinks/${encodeURIComponent(q)}`)
      .then((data) => {
        setBacklinks(data)
        setBacklinkSearched(true)
      })
      .catch((err) => {
        setBacklinks([])
        setBacklinkSearched(true)
        setError(err instanceof Error ? `反链查询失败：${err.message}` : '反链查询失败')
      })
      .finally(() => setLoadingBacklinks(false))
  }

  useEffect(() => {
    get<LinkSuggestion[]>('/graph/links', { top_n: '10', threshold: '0.75' })
      .then(setLinks)
      .catch((err) => {
        setError(err instanceof Error ? `关联推荐加载失败：${err.message}` : '关联推荐加载失败')
      })
      .finally(() => setLoadingLinks(false))
  }, [])

  const loadDiff = (entryId: string) => {
    setError('')
    get<DiffRecord[]>(`/graph/diff/${entryId}`, { limit: '5' })
      .then(setDiffs)
      .catch((err) => {
        setError(err instanceof Error ? `演进记录加载失败：${err.message}` : '演进记录加载失败')
      })
  }

  const loadDistillCandidates = () => {
    setLoadingDistill(true)
    setError('')
    get<DistillGroup[]>('/distill/candidates', { threshold: '0.80' })
      .then((data) => {
        setDistillGroups(data)
        setDistillLoaded(true)
      })
      .catch((err) => {
        setDistillLoaded(true)
        setError(err instanceof Error ? `蒸馏候选扫描失败：${err.message}` : '蒸馏候选扫描失败')
      })
      .finally(() => setLoadingDistill(false))
  }

  const executeDistill = (group: DistillGroup, dryRun = false) => {
    setExecutingDistill(group.group_id)
    setError('')
    post<DistillResult>('/distill/execute', {
      entry_ids: group.entry_ids,
      dry_run: dryRun,
    })
      .then((result) => {
        setDistillResults((prev) => ({ ...prev, [group.group_id]: result }))
        if (!dryRun) {
          // Remove the group from the list since it's been merged
          setDistillGroups((prev) => prev.filter((g) => g.group_id !== group.group_id))
        }
      })
      .catch((err) => {
        setError(err instanceof Error ? `知识蒸馏失败：${err.message}` : '知识蒸馏失败')
      })
      .finally(() => setExecutingDistill(null))
  }

  const loadCrossDomain = () => {
    setLoadingCross(true)
    setError('')
    get<CrossDomainInsight[]>('/graph/cross-domain', {
      min_similarity: '0.6',
      max_insights: '20',
    })
      .then((data) => {
        setCrossInsights(data)
        setCrossLoaded(true)
      })
      .catch((err) => {
        setCrossLoaded(true)
        setError(err instanceof Error ? `跨域发现扫描失败：${err.message}` : '跨域发现扫描失败')
      })
      .finally(() => setLoadingCross(false))
  }

  const show = (tab: Exclude<GraphTab, 'all'>) => activeTab === 'all' || activeTab === tab

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Header */}
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">图谱演进</h1>
        <span className="text-[15px] text-k-ink3">洞察知识点间的潜在关联，追踪思维演进链路与跨域模式</span>
      </div>

      {error && <div className="mt-4"><Problem message={error} onClose={() => setError('')} /></div>}

      {/* Segmented filter tabs */}
      <div className="mt-5 flex flex-wrap items-center gap-3">
        <div className="k-seg" role="group" aria-label="图谱演进模块">
          <button type="button" aria-pressed={activeTab === 'all'} onClick={() => setActiveTab('all')}>
            全部
          </button>
          <button type="button" aria-pressed={activeTab === 'links'} onClick={() => setActiveTab('links')}>
            关联与演进{links.length > 0 && <small>{links.length}</small>}
          </button>
          <button type="button" aria-pressed={activeTab === 'backlinks'} onClick={() => setActiveTab('backlinks')}>
            反向链接{backlinks.length > 0 && <small>{backlinks.length}</small>}
          </button>
          <button type="button" aria-pressed={activeTab === 'distill'} onClick={() => setActiveTab('distill')}>
            知识蒸馏{distillGroups.length > 0 && <small>{distillGroups.length}</small>}
          </button>
          <button type="button" aria-pressed={activeTab === 'cross'} onClick={() => setActiveTab('cross')}>
            跨域发现{crossInsights.length > 0 && <small>{crossInsights.length}</small>}
          </button>
        </div>
      </div>

      {/* Backlink search panel */}
      {show('backlinks') && (
        <Section
          title={
            <span className="inline-flex items-center gap-2">
              <ArrowLeft className="h-4 w-4 text-k-accent" />
              反向链接查询
            </span>
          }
          aside={<span className="k-mono text-[12px]">kg backlinks</span>}
          className="mt-7"
        >
          <div className="k-card p-5">
            <div className="flex flex-col gap-2.5 sm:flex-row">
              <input
                type="text"
                value={backlinkQuery}
                onChange={(e) => setBacklinkQuery(e.target.value)}
                onKeyDown={(e) => e.key === 'Enter' && searchBacklinks()}
                placeholder="输入条目 ID（如 ke-20260315-xxx）"
                className={`${field} flex-1`}
              />
              <button
                type="button"
                onClick={searchBacklinks}
                disabled={loadingBacklinks || !backlinkQuery.trim()}
                className={btnPrimary}
              >
                <Search className="h-3.5 w-3.5" />
                {loadingBacklinks ? '查询中...' : '查询'}
              </button>
            </div>

            {loadingBacklinks && (
              <div className="py-6 text-center text-[13.5px] text-k-ink4">正在查询反向链接...</div>
            )}

            {backlinkSearched && !loadingBacklinks && backlinks.length === 0 && (
              <p className="mt-4 text-[13.5px] text-k-ink4">该条目没有被其他条目引用。</p>
            )}

            {backlinks.length > 0 && (
              <div className="mt-4">
                <p className="mb-2.5 text-[12.5px] text-k-ink4">
                  共 <span className="k-num font-medium text-k-ink2">{backlinks.length}</span> 个条目引用了该条目
                </p>
                <div className="divide-y divide-k-line-soft rounded-tile border border-k-line bg-k-bg overflow-hidden">
                  {backlinks.map((bl, i) => (
                    <div key={i} className="flex flex-wrap items-center gap-2.5 px-4 py-3">
                      <button
                        type="button"
                        onClick={() => onPreviewEntry?.(bl.source_id)}
                        className="inline-flex min-w-0 items-center gap-1.5 text-left text-[14px] font-medium text-k-ink transition-colors hover:text-k-accent"
                      >
                        <span className="truncate">{bl.source_title}</span>
                        <ExternalLink className="h-3.5 w-3.5 shrink-0 text-k-ink4" />
                      </button>
                      <span className="k-chip plain shrink-0" style={chipTone('--k-ink-3', '--k-sunk')}>
                        {bl.source_domain}
                      </span>
                      <span
                        className="k-chip plain ml-auto shrink-0"
                        style={
                          bl.link_type === 'graph_relation'
                            ? chipTone('--k-accent', '--k-accent-soft')
                            : chipTone('--k-amber-ink', '--k-amber-soft')
                        }
                      >
                        {bl.link_type === 'graph_relation' ? `图:${bl.rel_type}` : 'wiki link'}
                      </span>
                    </div>
                  ))}
                </div>
              </div>
            )}
          </div>
        </Section>
      )}

      {/* Link suggestions & Diff history */}
      {show('links') && (
        <div className="mt-8 grid grid-cols-1 gap-6 lg:grid-cols-2">
          {/* Link suggestions */}
          <Section
            title={
              <span className="inline-flex items-center gap-2">
                <Network className="h-4 w-4 text-k-accent" />
                潜在关联发现
              </span>
            }
            aside={<span className="k-mono text-[12px]">kg link</span>}
            className="!mt-0"
          >
            <div className="k-card p-4">
              {loadingLinks ? (
                <div className="py-8 text-center text-[13.5px] text-k-ink4">加载中...</div>
              ) : links.length === 0 ? (
                <div className="py-8 text-center text-[13.5px] text-k-ink4">
                  暂无关联建议。请先运行同步索引。
                </div>
              ) : (
                <div className="space-y-2">
                  {links.map((link, i) => (
                    <div
                      key={i}
                      className="k-card-hover flex items-center gap-2.5 rounded-tile border border-k-line-soft bg-k-bg px-3.5 py-2.5"
                    >
                      <button
                        type="button"
                        onClick={() => onPreviewEntry?.(link.source_id)}
                        className="min-w-0 flex-1 truncate text-left text-[13.5px] font-medium text-k-ink2 transition-colors hover:text-k-accent"
                      >
                        {link.source_title}
                      </button>
                      <Activity className="h-3.5 w-3.5 shrink-0 text-k-ink4" />
                      <button
                        type="button"
                        onClick={() => onPreviewEntry?.(link.target_id)}
                        className="min-w-0 flex-1 truncate text-left text-[13.5px] font-medium text-k-ink2 transition-colors hover:text-k-accent"
                      >
                        {link.target_title}
                      </button>
                      <span
                        className="k-chip plain k-mono shrink-0"
                        style={chipTone('--k-ok', '--k-ok-soft')}
                      >
                        {link.similarity.toFixed(2)}
                      </span>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </Section>

          {/* Diff history */}
          <Section
            title={
              <span className="inline-flex items-center gap-2">
                <GitCommit className="h-4 w-4 text-k-amber-ink" />
                知识节点演进 (Diff)
              </span>
            }
            aside={<span className="k-mono text-[12px]">kg diff</span>}
            className="!mt-0"
          >
            <div className="k-card p-5">
              {diffs.length === 0 ? (
                <div className="text-[13.5px] text-k-ink4">
                  {links.length > 0 ? (
                    <p>点击下方条目查看演进历史：</p>
                  ) : (
                    <p className="py-4 text-center">暂无演进记录。</p>
                  )}
                  {links.length > 0 && (
                    <div className="mt-3 space-y-2">
                      {links.slice(0, 3).map((link, i) => (
                        <button
                          key={i}
                          type="button"
                          onClick={() => {
                            loadDiff(link.source_id)
                            onPreviewEntry?.(link.source_id)
                          }}
                          className="flex w-full items-center justify-between gap-2 rounded-tile border border-k-line-soft bg-k-bg px-3.5 py-2 text-left text-[13px] text-k-accent transition-colors hover:border-k-accent hover:bg-k-sunk"
                        >
                          <span className="truncate">查看 {link.source_title} 的演进</span>
                          <span className="shrink-0">→</span>
                        </button>
                      ))}
                    </div>
                  )}
                </div>
              ) : (
                <div className="relative ml-2.5 mt-1 space-y-5 border-l border-k-line-strong pl-5">
                  {diffs.map((record, i) => {
                    const isCreate = record.change_type === 'created'
                    const isModified = record.change_type === 'modified'
                    return (
                      <div key={i} className="relative">
                        <span
                          className={`absolute -left-[25px] top-1.5 h-2.5 w-2.5 rounded-full ring-4 ring-k-surface ${
                            isCreate ? 'bg-k-ok' : isModified ? 'bg-k-amber' : 'bg-k-hot'
                          }`}
                        />
                        <p className="k-mono text-[12px] text-k-ink4">{record.timestamp}</p>
                        <div className="mt-1 flex flex-wrap items-center gap-2">
                          <span
                            className="k-chip"
                            style={
                              isCreate
                                ? chipTone('--k-ok', '--k-ok-soft')
                                : isModified
                                  ? chipTone('--k-amber-ink', '--k-amber-soft')
                                  : chipTone('--k-hot', '--k-hot-soft')
                            }
                          >
                            {record.change_type}
                          </span>
                          {record.stats && (
                            <span className="k-mono text-[12px] text-k-ink4">
                              <span className="text-k-ok">+{record.stats.additions}</span>{' '}
                              <span className="text-k-hot">-{record.stats.deletions}</span>
                            </span>
                          )}
                        </div>
                        {record.entry_id && (
                          <button
                            type="button"
                            onClick={() => {
                              if (record.entry_id) {
                                onPreviewEntry?.(record.entry_id)
                              }
                            }}
                            className="mt-1.5 inline-flex items-center gap-1 text-[12.5px] text-k-ink3 transition-colors hover:text-k-accent"
                          >
                            查看此版本
                            <ExternalLink className="h-3 w-3" />
                          </button>
                        )}
                      </div>
                    )
                  })}
                </div>
              )}
            </div>
          </Section>
        </div>
      )}

      {/* Distillation panel */}
      {show('distill') && (
        <Section
          title={
            <span className="inline-flex items-center gap-2">
              <Merge className="h-4 w-4 text-k-hot" />
              知识蒸馏
            </span>
          }
          aside={<span className="k-mono text-[12px]">kg distill</span>}
          className="mt-8"
        >
          <div className="k-card p-5">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <p className="text-[13.5px] text-k-ink3">
                自动扫描高度相似的条目组，经由大模型蒸馏合并为一个权威规范条目。
              </p>
              <div className="flex items-center gap-2">
                {!distillLoaded ? (
                  <button
                    type="button"
                    onClick={loadDistillCandidates}
                    disabled={loadingDistill}
                    className={btnPrimary}
                  >
                    {loadingDistill ? '分析中...' : '发现候选'}
                  </button>
                ) : (
                  <button
                    type="button"
                    onClick={() => {
                      setDistillLoaded(false)
                      setDistillGroups([])
                      setDistillResults({})
                    }}
                    className={btn}
                  >
                    重置
                  </button>
                )}
              </div>
            </div>

            {loadingDistill && (
              <div className="mt-5 py-6 text-center text-[13.5px] text-k-ink4">
                正在扫描相似条目... 请稍候。
              </div>
            )}

            {distillLoaded && distillGroups.length === 0 && (
              <p className="mt-4 rounded-tile border border-k-line-soft bg-k-sunk px-4 py-4 text-[13.5px] text-k-ink4">
                未发现可合并的候选组。可尝试降低相似度阈值（默认 0.80）。
              </p>
            )}

            {distillGroups.length > 0 && (
              <div className="mt-5 space-y-3.5">
                <p className="text-[12.5px] text-k-ink4">
                  共发现 <span className="k-num font-medium text-k-ink2">{distillGroups.length}</span> 个候选组，按相似度排序
                </p>
                {distillGroups.map((group) => {
                  const result = distillResults[group.group_id]
                  const isExecuting = executingDistill === group.group_id
                  return (
                    <div
                      key={group.group_id}
                      className="k-card-hover space-y-3 rounded-tile border border-k-line bg-k-bg p-4"
                    >
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="k-chip" style={chipTone('--k-hot', '--k-hot-soft')}>
                          相似度 <span className="k-num">{group.avg_similarity.toFixed(3)}</span>
                        </span>
                        {group.domains.map((d) => (
                          <span key={d} className="k-chip plain" style={chipTone('--k-ink-3', '--k-sunk')}>
                            {d}
                          </span>
                        ))}
                        <span className="k-num ml-auto text-[12.5px] text-k-ink4">
                          {group.entry_ids.length} 个条目
                        </span>
                      </div>

                      <div className="space-y-1.5">
                        {group.titles.map((title, i) => (
                          <div key={i} className="flex items-center gap-2">
                            <button
                              type="button"
                              onClick={() => onPreviewEntry?.(group.entry_ids[i])}
                              className="inline-flex min-w-0 items-center gap-1 text-left text-[14px] font-medium text-k-ink2 transition-colors hover:text-k-accent"
                            >
                              <span className="truncate">{title}</span>
                              <ExternalLink className="h-3 w-3 shrink-0 text-k-ink4" />
                            </button>
                            <span className="k-mono shrink-0 text-[11.5px] text-k-ink4">
                              {group.entry_ids[i]}
                            </span>
                          </div>
                        ))}
                      </div>

                      {result && (
                        <div
                          className="rounded-tile border px-3.5 py-2.5"
                          style={{
                            background: 'var(--k-ok-soft)',
                            borderColor: 'color-mix(in srgb, var(--k-ok) 30%, transparent)',
                          }}
                        >
                          <p className="mb-1 text-[12px] font-semibold text-k-ok">蒸馏完成</p>
                          <div className="flex flex-wrap items-center gap-2">
                            <button
                              type="button"
                              onClick={() => onPreviewEntry?.(result.new_entry_id)}
                              className="inline-flex min-w-0 items-center gap-1 text-left text-[14px] font-medium text-k-ok hover:underline"
                            >
                              <span className="truncate">{result.new_entry_title}</span>
                              <ExternalLink className="h-3.5 w-3.5 shrink-0" />
                            </button>
                            <span className="ml-auto shrink-0 text-[12px] text-k-ink4">
                              已删除 <span className="k-num">{result.deleted_count}</span> 个旧条目
                            </span>
                          </div>
                        </div>
                      )}

                      {!result && (
                        <div className="flex flex-wrap gap-2 pt-1">
                          <button
                            type="button"
                            onClick={() => executeDistill(group, true)}
                            disabled={isExecuting}
                            className={btn}
                          >
                            {isExecuting ? '处理中...' : '预览'}
                          </button>
                          <button
                            type="button"
                            onClick={() => executeDistill(group, false)}
                            disabled={isExecuting}
                            className={btnPrimary}
                          >
                            {isExecuting ? '蒸馏中...' : '执行蒸馏'}
                          </button>
                        </div>
                      )}
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        </Section>
      )}

      {/* Cross-domain discovery */}
      {show('cross') && (
        <Section
          title={
            <span className="inline-flex items-center gap-2">
              <Sparkles className="h-4 w-4 text-k-violet" />
              跨域知识发现
            </span>
          }
          aside={<span className="k-mono text-[12px]">kg cross-domain</span>}
          className="mt-8"
        >
          <div className="k-card p-5">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <p className="text-[13.5px] text-k-ink3">
                发现不同知识域之间的共通模式和可迁移思想。
              </p>
              {!crossLoaded && (
                <button
                  type="button"
                  onClick={loadCrossDomain}
                  disabled={loadingCross}
                  className={btnPrimary}
                >
                  {loadingCross ? '分析中...' : '生成洞察'}
                </button>
              )}
            </div>

            {loadingCross && (
              <div className="mt-5 py-6 text-center text-[13.5px] text-k-ink4">
                正在分析跨域连接... 这可能需要一些时间。
              </div>
            )}

            {crossLoaded && crossInsights.length === 0 && (
              <p className="mt-4 rounded-tile border border-k-line-soft bg-k-sunk px-4 py-4 text-[13.5px] text-k-ink4">
                未发现跨域知识连接。可尝试降低相似度阈值或增加知识条目。
              </p>
            )}

            {crossInsights.length > 0 && (
              <div className="mt-5 grid grid-cols-1 gap-3.5 lg:grid-cols-2">
                {crossInsights.map((insight, i) => (
                  <div
                    key={i}
                    className="k-card-hover space-y-2.5 rounded-tile border border-k-line bg-k-bg p-4"
                  >
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="k-chip plain" style={chipTone('--k-accent', '--k-accent-soft')}>
                        {insight.domain_a}
                      </span>
                      <span className="text-[12px] text-k-ink4">↔</span>
                      <span className="k-chip plain" style={chipTone('--k-violet', '--k-violet-soft')}>
                        {insight.domain_b}
                      </span>
                      <span
                        className="k-chip plain k-mono ml-auto"
                        style={chipTone('--k-ok', '--k-ok-soft')}
                      >
                        {insight.similarity.toFixed(2)}
                      </span>
                    </div>

                    <div className="flex items-start gap-2">
                      <div className="min-w-0 flex-1">
                        <button
                          type="button"
                          onClick={() => onPreviewEntry?.(insight.entry_a_id)}
                          className="inline-flex max-w-full items-center gap-1 text-left text-[14px] font-medium text-k-ink transition-colors hover:text-k-accent"
                        >
                          <span className="truncate">{insight.entry_a_title}</span>
                          <ExternalLink className="h-3 w-3 shrink-0 text-k-ink4" />
                        </button>
                      </div>
                      <span className="mt-0.5 shrink-0 text-k-ink4">↔</span>
                      <div className="min-w-0 flex-1">
                        <button
                          type="button"
                          onClick={() => onPreviewEntry?.(insight.entry_b_id)}
                          className="inline-flex max-w-full items-center gap-1 text-left text-[14px] font-medium text-k-ink transition-colors hover:text-k-accent"
                        >
                          <span className="truncate">{insight.entry_b_title}</span>
                          <ExternalLink className="h-3 w-3 shrink-0 text-k-ink4" />
                        </button>
                      </div>
                    </div>

                    {insight.description && (
                      <p className="text-[13px] leading-[1.65] text-k-ink3">{insight.description}</p>
                    )}
                  </div>
                ))}
              </div>
            )}
          </div>
        </Section>
      )}
    </div>
  )
}
