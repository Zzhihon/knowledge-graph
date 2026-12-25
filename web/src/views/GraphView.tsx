import { useEffect, useState } from 'react'
import {
  ArrowLeft, ChevronDown, ChevronUp, ExternalLink, GitBranch, GitCommit, Search,
} from 'lucide-react'
import { get } from '../api/client'
import { chipVars } from '../components/k/Chip'
import { Problem, Section, btn, btnPrimary, field } from '../components/k/HubBits'
import type {
  Backlink, DiffRecord, SupersedesNode, TypeaheadResponse, TypeaheadResult,
} from '../types'

interface Props {
  onPreviewEntry?: (entryId: string) => void
}

type GraphTab = 'all' | 'backlinks' | 'evolution'

const chipTone = chipVars

export default function GraphView({ onPreviewEntry }: Props) {
  const [activeTab, setActiveTab] = useState<GraphTab>('all')
  const [queryInput, setQueryInput] = useState('')
  const [inspectedId, setInspectedId] = useState('')
  const [inspectedTitle, setInspectedTitle] = useState('')

  // Typeahead entry picker
  const [suggestions, setSuggestions] = useState<TypeaheadResult[]>([])
  const [showSuggestions, setShowSuggestions] = useState(false)

  // Live Go query states
  const [backlinks, setBacklinks] = useState<Backlink[]>([])
  const [diffs, setDiffs] = useState<DiffRecord[]>([])
  const [historyChain, setHistoryChain] = useState<SupersedesNode[]>([])
  const [expandedDiffs, setExpandedDiffs] = useState<Record<number, boolean>>({})
  const [loading, setLoading] = useState(false)
  const [searched, setSearched] = useState(false)
  const [error, setError] = useState('')

  // Debounced typeahead search to help pick an entry by title or ID
  useEffect(() => {
    const q = queryInput.trim()
    if (!q || !showSuggestions) {
      setSuggestions([])
      return
    }
    let cancelled = false
    const timer = setTimeout(() => {
      get<TypeaheadResponse>('/typeahead', { q, limit: 8 })
        .then((res) => {
          if (!cancelled && res.query === q) {
            setSuggestions(res.results ?? [])
          }
        })
        .catch(() => {
          if (!cancelled) setSuggestions([])
        })
    }, 220)
    return () => {
      cancelled = true
      clearTimeout(timer)
    }
  }, [queryInput, showSuggestions])

  const inspectEntry = async (entryId: string, titleHint?: string) => {
    const id = entryId.trim()
    if (!id) return
    setQueryInput(id)
    setShowSuggestions(false)
    setSuggestions([])
    setInspectedId(id)
    setInspectedTitle(titleHint ?? '')
    setLoading(true)
    setSearched(false)
    setError('')
    setExpandedDiffs({})

    const encoded = encodeURIComponent(id)
    const [blRes, diffRes, histRes] = await Promise.allSettled([
      get<Backlink[]>(`/graph/backlinks/${encoded}`),
      get<DiffRecord[]>(`/graph/diff/${encoded}`, { limit: 10 }),
      get<SupersedesNode[]>(`/graph/history/${encoded}`),
    ])

    const errs: string[] = []
    if (blRes.status === 'fulfilled') {
      setBacklinks(blRes.value ?? [])
    } else {
      setBacklinks([])
      errs.push(`反链查询失败：${blRes.reason instanceof Error ? blRes.reason.message : String(blRes.reason)}`)
    }
    if (diffRes.status === 'fulfilled') {
      setDiffs(diffRes.value ?? [])
    } else {
      setDiffs([])
      errs.push(`演进记录失败：${diffRes.reason instanceof Error ? diffRes.reason.message : String(diffRes.reason)}`)
    }
    if (histRes.status === 'fulfilled') {
      setHistoryChain(histRes.value ?? [])
    } else {
      setHistoryChain([])
      errs.push(`替代链查询失败：${histRes.reason instanceof Error ? histRes.reason.message : String(histRes.reason)}`)
    }

    if (errs.length > 0) setError(errs.join('；'))
    setSearched(true)
    setLoading(false)
  }

  const toggleDiffText = (idx: number) => {
    setExpandedDiffs((prev) => ({ ...prev, [idx]: !prev[idx] }))
  }

  const show = (tab: Exclude<GraphTab, 'all'>) => activeTab === 'all' || activeTab === tab

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Header */}
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">图谱演进</h1>
        <span className="text-[15px] text-k-ink3">查询条目反向链接、Git 变更演进记录与替代演化链</span>
      </div>

      {error && <div className="mt-4"><Problem message={error} onClose={() => setError('')} /></div>}

      {/* Unified entry lookup bar */}
      <div className="k-card mt-5 p-5">
        <div className="relative flex flex-col gap-2.5 sm:flex-row">
          <div className="relative flex-1">
            <input
              type="text"
              value={queryInput}
              onChange={(e) => {
                setQueryInput(e.target.value)
                setShowSuggestions(true)
              }}
              onFocus={() => setShowSuggestions(true)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  void inspectEntry(queryInput)
                } else if (e.key === 'Escape') {
                  setShowSuggestions(false)
                }
              }}
              placeholder="输入条目 ID 或关键词搜索（如 ke-20260315-xxx）"
              aria-label="查询条目的反向链接与演进历史"
              className={`${field} w-full`}
            />
            {showSuggestions && suggestions.length > 0 && (
              <div
                className="absolute left-0 right-0 top-[calc(100%+6px)] z-20 max-h-72 overflow-y-auto rounded-panel border border-k-line bg-k-surface p-1.5"
                style={{ boxShadow: 'var(--k-shadow-pop)' }}
              >
                {suggestions.map((item) => {
                  const dom = Array.isArray(item.domain) ? item.domain.join(', ') : item.domain
                  return (
                    <button
                      key={item.id}
                      type="button"
                      onClick={() => void inspectEntry(item.id, item.title)}
                      className="flex w-full items-center justify-between gap-2 rounded-tile px-3 py-2 text-left transition-colors hover:bg-k-sunk"
                    >
                      <div className="min-w-0 flex-1">
                        <div className="truncate text-[13.5px] font-medium text-k-ink">{item.title}</div>
                        <div className="k-mono truncate text-[11.5px] text-k-ink4">
                          {item.id}{dom ? ` · ${dom}` : ''}
                        </div>
                      </div>
                      <span className="k-chip plain shrink-0" style={chipTone('--k-ink-3', '--k-sunk')}>
                        {item.type}
                      </span>
                    </button>
                  )
                })}
              </div>
            )}
          </div>
          <button
            type="button"
            onClick={() => void inspectEntry(queryInput)}
            disabled={loading || !queryInput.trim()}
            className={btnPrimary}
          >
            <Search className="h-3.5 w-3.5" />
            {loading ? '查询中...' : '查询演进'}
          </button>
        </div>

        {inspectedId && (
          <div className="mt-3 flex flex-wrap items-center gap-2 border-t border-k-line-soft pt-3 text-[13px] text-k-ink3">
            <span>当前条目：</span>
            <span className="font-medium text-k-ink">{inspectedTitle || inspectedId}</span>
            {inspectedTitle && <span className="k-mono text-[12px] text-k-ink4">{inspectedId}</span>}
            {onPreviewEntry && (
              <button
                type="button"
                onClick={() => onPreviewEntry(inspectedId)}
                className={`${btn} ml-auto !py-1 !text-[12.5px]`}
              >
                打开原文
                <ExternalLink className="h-3 w-3" />
              </button>
            )}
          </div>
        )}
      </div>

      {/* Segmented filter tabs */}
      <div className="mt-5 flex flex-wrap items-center gap-3">
        <div className="k-seg" role="group" aria-label="图谱演进模块">
          <button type="button" aria-pressed={activeTab === 'all'} onClick={() => setActiveTab('all')}>
            全部
          </button>
          <button type="button" aria-pressed={activeTab === 'backlinks'} onClick={() => setActiveTab('backlinks')}>
            反向链接{backlinks.length > 0 && <small>{backlinks.length}</small>}
          </button>
          <button type="button" aria-pressed={activeTab === 'evolution'} onClick={() => setActiveTab('evolution')}>
            演进历史{diffs.length > 0 && <small>{diffs.length}</small>}
          </button>
        </div>
      </div>

      {/* Backlinks section */}
      {show('backlinks') && (
        <Section
          title={
            <span className="inline-flex items-center gap-2">
              <ArrowLeft className="h-4 w-4 text-k-accent" />
              反向链接
            </span>
          }
          aside={<span className="k-mono text-[12px]">/api/graph/backlinks</span>}
          className="mt-7"
        >
          <div className="k-card p-5">
            {loading ? (
              <div className="py-6 text-center text-[13.5px] text-k-ink4">正在查询反向链接...</div>
            ) : !searched ? (
              <p className="py-4 text-center text-[13.5px] text-k-ink4">
                在上方输入或选择知识条目，查看所有图谱关系与 [[wikilink]] 反向引用。
              </p>
            ) : backlinks.length === 0 ? (
              <p className="text-[13.5px] text-k-ink4">该条目没有被其他条目引用。</p>
            ) : (
              <div>
                <p className="mb-2.5 text-[12.5px] text-k-ink4">
                  共 <span className="k-num font-medium text-k-ink2">{backlinks.length}</span> 个条目引用了该条目
                </p>
                <div className="divide-y divide-k-line-soft overflow-hidden rounded-tile border border-k-line bg-k-bg">
                  {backlinks.map((bl, i) => (
                    <div key={`${bl.source_id}-${i}`} className="flex flex-wrap items-center gap-2.5 px-4 py-3">
                      <button
                        type="button"
                        onClick={() => onPreviewEntry?.(bl.source_id)}
                        className="inline-flex min-w-0 items-center gap-1.5 text-left text-[14px] font-medium text-k-ink transition-colors hover:text-k-accent"
                      >
                        <span className="truncate">{bl.source_title}</span>
                        <ExternalLink className="h-3.5 w-3.5 shrink-0 text-k-ink4" />
                      </button>
                      {bl.source_domain && (
                        <span className="k-chip plain shrink-0" style={chipTone('--k-ink-3', '--k-sunk')}>
                          {bl.source_domain}
                        </span>
                      )}
                      <span
                        className="k-chip plain shrink-0"
                        style={
                          bl.link_type === 'graph_relation'
                            ? chipTone('--k-accent', '--k-accent-soft')
                            : chipTone('--k-amber-ink', '--k-amber-soft')
                        }
                      >
                        {bl.link_type === 'graph_relation' ? `图:${bl.rel_type}` : 'wiki link'}
                      </span>
                      <button
                        type="button"
                        onClick={() => void inspectEntry(bl.source_id, bl.source_title)}
                        className="ml-auto text-[12px] text-k-ink4 transition-colors hover:text-k-accent"
                      >
                        追踪演进 →
                      </button>
                    </div>
                  ))}
                </div>
              </div>
            )}
          </div>
        </Section>
      )}

      {/* Evolution section: Supersedes chain + Git diff history */}
      {show('evolution') && (
        <div className="mt-8 space-y-6">
          {historyChain.length > 0 && (
            <Section
              title={
                <span className="inline-flex items-center gap-2">
                  <GitBranch className="h-4 w-4 text-k-violet" />
                  替代演化链 (Supersedes)
                </span>
              }
              aside={<span className="k-mono text-[12px]">{historyChain.length} 个版本</span>}
              className="!mt-0"
            >
              <div className="k-card divide-y divide-k-line-soft overflow-hidden">
                {historyChain.map((node, idx) => (
                  <div key={node.id} className="flex flex-wrap items-center gap-2.5 px-5 py-3">
                    <span className="k-num w-6 text-[12.5px] text-k-ink4">#{idx + 1}</span>
                    <button
                      type="button"
                      onClick={() => onPreviewEntry?.(node.id)}
                      className="inline-flex min-w-0 items-center gap-1.5 text-left text-[14px] font-medium text-k-ink transition-colors hover:text-k-accent"
                    >
                      <span className="truncate">{node.title || node.id}</span>
                      <ExternalLink className="h-3.5 w-3.5 shrink-0 text-k-ink4" />
                    </button>
                    {node.is_current && (
                      <span className="k-chip" style={chipTone('--k-accent', '--k-accent-soft')}>
                        当前
                      </span>
                    )}
                    {node.status && (
                      <span className="k-chip plain" style={chipTone('--k-ink-3', '--k-sunk')}>
                        {node.status}
                      </span>
                    )}
                    <span className="k-mono ml-auto text-[12px] text-k-ink4">{node.created || node.id}</span>
                  </div>
                ))}
              </div>
            </Section>
          )}

          <Section
            title={
              <span className="inline-flex items-center gap-2">
                <GitCommit className="h-4 w-4 text-k-amber-ink" />
                知识节点演进 (Git Diff)
              </span>
            }
            aside={<span className="k-mono text-[12px]">/api/graph/diff</span>}
            className="!mt-0"
          >
            <div className="k-card p-5">
              {loading ? (
                <div className="py-6 text-center text-[13.5px] text-k-ink4">正在加载 Git 演进记录...</div>
              ) : !searched ? (
                <p className="py-4 text-center text-[13.5px] text-k-ink4">
                  选择一个知识条目后，将按时间轴展示其 Git 历史提交与增删 Diff。
                </p>
              ) : diffs.length === 0 ? (
                <p className="py-4 text-center text-[13.5px] text-k-ink4">
                  暂无该条目的 Git 演进记录。
                </p>
              ) : (
                <div className="relative ml-2.5 mt-1 space-y-5 border-l border-k-line-strong pl-5">
                  {diffs.map((record, i) => {
                    const isCreate = record.change_type === 'created'
                    const isModified = record.change_type === 'modified'
                    const expanded = Boolean(expandedDiffs[i])
                    return (
                      <div key={`${record.commit ?? i}-${record.timestamp}`} className="relative">
                        <span
                          className={`absolute -left-[25px] top-1.5 h-2.5 w-2.5 rounded-full ring-4 ring-k-surface ${
                            isCreate ? 'bg-k-ok' : isModified ? 'bg-k-amber' : 'bg-k-hot'
                          }`}
                        />
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="k-mono text-[12px] text-k-ink4">{record.timestamp}</span>
                          {record.commit && (
                            <span className="k-mono rounded bg-k-sunk px-1.5 py-0.5 text-[11.5px] text-k-ink3">
                              {record.commit}
                            </span>
                          )}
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
                        {record.message && (
                          <p className="mt-1 text-[13.5px] text-k-ink2">{record.message}</p>
                        )}
                        <div className="mt-1.5 flex flex-wrap items-center gap-3">
                          {record.diff_text && (
                            <button
                              type="button"
                              onClick={() => toggleDiffText(i)}
                              className="inline-flex items-center gap-1 text-[12.5px] text-k-ink3 transition-colors hover:text-k-accent"
                            >
                              {expanded ? <ChevronUp className="h-3.5 w-3.5" /> : <ChevronDown className="h-3.5 w-3.5" />}
                              {expanded ? '收起 Diff' : '展开 Diff'}
                            </button>
                          )}
                          {record.entry_id && onPreviewEntry && (
                            <button
                              type="button"
                              onClick={() => {
                                if (record.entry_id) onPreviewEntry(record.entry_id)
                              }}
                              className="inline-flex items-center gap-1 text-[12.5px] text-k-ink3 transition-colors hover:text-k-accent"
                            >
                              打开条目
                              <ExternalLink className="h-3 w-3" />
                            </button>
                          )}
                        </div>
                        {expanded && record.diff_text && (
                          <pre className="k-mono mt-2.5 max-h-72 overflow-auto whitespace-pre-wrap rounded-tile border border-k-line bg-k-code-bg p-3 text-[12px] leading-[1.55] text-k-ink2">
                            {record.diff_text}
                          </pre>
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
    </div>
  )
}
