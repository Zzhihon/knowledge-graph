import { useCallback, useEffect, useMemo, useState, type CSSProperties } from 'react'
import { RefreshCw, Search } from 'lucide-react'
import { get } from '../api/client'
import { Problem, Section, btn } from '../components/k/HubBits'
import type { HealthReview, HealthItem } from '../types'

type IssueType = '过时' | '薄弱' | '草稿'
type FilterType = '全部' | IssueType

function classifyItem(_item: HealthItem, category: string): IssueType {
  if (category === 'outdated') return '过时'
  if (category === 'low_confidence') return '薄弱'
  return '草稿'
}

const chipTone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

const ISSUE_TONE: Record<IssueType, CSSProperties> = {
  过时: chipTone('--k-amber-ink', '--k-amber-soft'),
  薄弱: chipTone('--k-hot', '--k-hot-soft'),
  草稿: chipTone('--k-ink-3', '--k-line-soft'),
}

interface Props {
  onPreviewEntry?: (entryId: string) => void
}

export default function HealthView({ onPreviewEntry }: Props) {
  const [items, setItems] = useState<{ type: IssueType; item: HealthItem }[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [filter, setFilter] = useState<FilterType>('全部')
  const [query, setQuery] = useState('')

  const loadHealth = useCallback(() => {
    setLoading(true)
    setError('')
    get<HealthReview>('/health/review')
      .then((data) => {
        const all: { type: IssueType; item: HealthItem }[] = []
        for (const [category, entries] of Object.entries(data)) {
          for (const item of entries as HealthItem[]) {
            all.push({ type: classifyItem(item, category), item })
          }
        }
        setItems(all)
      })
      .catch((err) => {
        setError(err instanceof Error ? err.message : '读取知识体检数据失败')
      })
      .finally(() => setLoading(false))
  }, [])

  useEffect(() => {
    loadHealth()
  }, [loadHealth])

  const counts = useMemo(() => {
    let outdated = 0
    let weak = 0
    let draft = 0
    for (const { type } of items) {
      if (type === '过时') outdated += 1
      else if (type === '薄弱') weak += 1
      else draft += 1
    }
    return { total: items.length, outdated, weak, draft }
  }, [items])

  const filteredItems = useMemo(() => {
    const q = query.trim().toLowerCase()
    return items.filter(({ type, item }) => {
      if (filter !== '全部' && type !== filter) return false
      if (!q) return true
      return (
        item.title.toLowerCase().includes(q) ||
        item.id.toLowerCase().includes(q) ||
        (item.domain && item.domain.toLowerCase().includes(q))
      )
    })
  }, [items, filter, query])

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Header */}
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">知识体检</h1>
        <span className="text-[15px] text-k-ink3">
          扫描过时、薄弱与未验证草稿条目，定位需要更新和补强的知识点
        </span>
        <button type="button" onClick={loadHealth} disabled={loading} className={`${btn} ml-auto`}>
          <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`} />
          重新扫描
        </button>
      </div>

      {/* Top summary stat strip */}
      <div className="mt-5 flex flex-wrap items-baseline gap-x-8 gap-y-3 border-y border-k-line-strong py-3">
        <span className="inline-flex items-baseline gap-1.5">
          <span
            className="k-num text-[23px] font-bold leading-none tracking-[-0.02em]"
            style={{ color: counts.total > 0 ? 'var(--k-hot)' : 'var(--k-ok)' }}
          >
            {counts.total}
          </span>
          <span className="text-[12.5px] text-k-ink4">条待处理</span>
        </span>
        <span className="inline-flex items-baseline gap-1.5">
          <span
            className="k-num text-[23px] font-bold leading-none tracking-[-0.02em] text-k-ink"
            style={counts.outdated > 0 ? { color: 'var(--k-amber-ink)' } : undefined}
          >
            {counts.outdated}
          </span>
          <span className="text-[12.5px] text-k-ink4">条过时</span>
        </span>
        <span className="inline-flex items-baseline gap-1.5">
          <span
            className="k-num text-[23px] font-bold leading-none tracking-[-0.02em] text-k-ink"
            style={counts.weak > 0 ? { color: 'var(--k-hot)' } : undefined}
          >
            {counts.weak}
          </span>
          <span className="text-[12.5px] text-k-ink4">条薄弱</span>
        </span>
        <span className="inline-flex items-baseline gap-1.5">
          <span className="k-num text-[23px] font-bold leading-none tracking-[-0.02em] text-k-ink">
            {counts.draft}
          </span>
          <span className="text-[12.5px] text-k-ink4">条草稿</span>
        </span>
      </div>

      {error && (
        <div className="mt-5">
          <Problem message={`体检接口异常：${error}`} />
        </div>
      )}

      {/* Filter & search controls */}
      <div className="mt-5 flex flex-wrap items-center gap-3">
        <div className="k-seg" role="group" aria-label="按问题类型筛选">
          <button type="button" aria-pressed={filter === '全部'} onClick={() => setFilter('全部')}>
            全部<small>{counts.total}</small>
          </button>
          <button type="button" aria-pressed={filter === '过时'} onClick={() => setFilter('过时')}>
            过时<small>{counts.outdated}</small>
          </button>
          <button type="button" aria-pressed={filter === '薄弱'} onClick={() => setFilter('薄弱')}>
            薄弱<small>{counts.weak}</small>
          </button>
          <button type="button" aria-pressed={filter === '草稿'} onClick={() => setFilter('草稿')}>
            草稿<small>{counts.draft}</small>
          </button>
        </div>

        <label className="k-search ml-auto w-full sm:w-[300px]">
          <Search className="h-4 w-4 shrink-0" />
          <input
            type="text"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="搜标题、领域或条目 ID…"
            aria-label="筛选体检条目"
          />
        </label>
      </div>

      {/* Results list */}
      <Section
        title="待处理条目"
        aside={
          <>
            <span className="k-num">{filteredItems.length}</span> 条 ·{' '}
            <span className="k-mono text-[12px]">kg review</span>
          </>
        }
        className="mt-7"
      >
        {loading ? (
          <p className="py-12 text-center text-[14.5px] text-k-ink4">扫描中…</p>
        ) : items.length === 0 ? (
          <div className="k-card px-6 py-12 text-center text-[14.5px] text-k-ok">
            所有节点健康，暂无异常。
          </div>
        ) : filteredItems.length === 0 ? (
          <div className="k-card px-6 py-12 text-center text-[14.5px] text-k-ink4">
            当前筛选条件下没有匹配条目。
          </div>
        ) : (
          <div className="space-y-2.5">
            {filteredItems.map(({ type, item }, i) => {
              const conf = item.confidence
              const confColor =
                conf == null ? 'bg-k-ink4' : conf > 0.6 ? 'bg-k-ok' : conf >= 0.4 ? 'bg-k-amber' : 'bg-k-hot'
              const confText =
                conf == null ? 'text-k-ink4' : conf > 0.6 ? 'text-k-ok' : conf >= 0.4 ? 'text-k-amber-ink' : 'text-k-hot'

              return (
                <button
                  key={`${item.id}-${type}-${i}`}
                  type="button"
                  onClick={() => onPreviewEntry?.(item.id)}
                  className="k-card k-card-hover group flex w-full flex-wrap items-center gap-x-4 gap-y-2.5 px-5 py-3.5 text-left"
                >
                  <span className="k-chip shrink-0" style={ISSUE_TONE[type]}>
                    {type}
                  </span>

                  <div className="min-w-0 flex-1 basis-[240px]">
                    <div className="truncate text-[15px] font-[600] text-k-ink transition-colors group-hover:text-k-accent">
                      {item.title}
                    </div>
                    <div className="mt-0.5 flex flex-wrap items-center gap-2 text-[12px] text-k-ink4">
                      <span className="k-mono">{item.id}</span>
                      {item.domain && (
                        <span className="k-chip plain" style={chipTone('--k-ink-3', '--k-sunk')}>
                          {item.domain}
                        </span>
                      )}
                      {item.status && <span>状态 {item.status}</span>}
                    </div>
                  </div>

                  {/* Confidence meter */}
                  <div className="flex w-32 shrink-0 items-center gap-2">
                    {conf != null ? (
                      <>
                        <div className="h-1.5 flex-1 overflow-hidden rounded-full bg-k-sunk">
                          <div
                            className={`h-full rounded-full ${confColor}`}
                            style={{ width: `${Math.min(100, Math.max(0, conf * 100))}%` }}
                          />
                        </div>
                        <span className={`k-num w-10 text-right text-[12.5px] font-semibold ${confText}`}>
                          {conf.toFixed(2)}
                        </span>
                      </>
                    ) : (
                      <span className="ml-auto text-[12.5px] text-k-ink4">无置信度</span>
                    )}
                  </div>

                  {/* Timestamp */}
                  <span className="k-mono w-24 shrink-0 text-right text-[12px] text-k-ink4">
                    {item.last_updated || '无记录'}
                  </span>
                </button>
              )
            })}
          </div>
        )}
      </Section>
    </div>
  )
}
