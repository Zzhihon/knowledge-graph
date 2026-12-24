import { useState, useEffect, useMemo, useCallback, type CSSProperties } from 'react'
import { ArrowLeft, Search, ArrowUpDown, ArrowDown, ArrowUp } from 'lucide-react'
import { get } from '../api/client'
import { useReader } from '../lib/library'
import { Problem, Section, btn } from '../components/k/HubBits'
import type { DomainOverview, DomainsOverviewResponse, EntryDetail } from '../types'

type SortKey = 'date' | 'confidence' | 'title'
type SortDir = 'asc' | 'desc'

interface DomainDetailViewProps {
  domainKey: string
  initialDomain?: DomainOverview | null
  onBack: () => void
  onPreviewEntry?: (id: string) => void
}

const chipTone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

const getMetricColor = (value: number): string => {
  if (value >= 0.7) return 'bg-k-ok'
  if (value >= 0.4) return 'bg-k-amber'
  return 'bg-k-hot'
}

const getMetricTextColor = (value: number): string => {
  if (value >= 0.7) return 'text-k-ok'
  if (value >= 0.4) return 'text-k-amber-ink'
  return 'text-k-hot'
}

export default function DomainDetailView({ domainKey, initialDomain, onBack, onPreviewEntry }: DomainDetailViewProps) {
  const { index, open } = useReader()
  const hasInitial = initialDomain?.key === domainKey
  const [domain, setDomain] = useState<DomainOverview | null>(hasInitial ? initialDomain : null)
  const [loading, setLoading] = useState(!hasInitial)
  const [error, setError] = useState('')
  const [searchQuery, setSearchQuery] = useState('')
  const [sortKey, setSortKey] = useState<SortKey>('date')
  const [sortDir, setSortDir] = useState<SortDir>('desc')

  const openEntry = useCallback((entryId: string) => {
    if (onPreviewEntry) {
      onPreviewEntry(entryId)
      return
    }
    const knownPath = index[entryId]?.[1]
    if (knownPath) {
      open(knownPath)
      return
    }
    get<EntryDetail>(`/entries/${encodeURIComponent(entryId)}`)
      .then((entry) => {
        if (entry?.relative_path) open(entry.relative_path)
      })
      .catch((err) => {
        setError(err instanceof Error ? `无法打开条目：${err.message}` : '无法打开条目')
      })
  }, [index, open, onPreviewEntry])

  useEffect(() => {
    if (initialDomain?.key === domainKey) {
      setDomain(initialDomain)
      setError('')
      setLoading(false)
      return
    }
    let cancelled = false
    const fetchDomainDetail = async () => {
      try {
        setLoading(true)
        setError('')
        const result = await get<DomainsOverviewResponse>('/domains/overview')
        if (cancelled) return
        const foundDomain = result.domains.find((d) => d.key === domainKey)
        setDomain(foundDomain || null)
      } catch (err) {
        if (!cancelled) {
          setError(err instanceof Error ? err.message : '加载主题详情失败')
        }
      } finally {
        if (!cancelled) setLoading(false)
      }
    }
    fetchDomainDetail()
    return () => { cancelled = true }
  }, [domainKey, initialDomain])

  const sortedEntries = useMemo(() => {
    const filtered = domain?.entries.filter((entry) =>
      entry.title.toLowerCase().includes(searchQuery.toLowerCase()),
    ) || []

    return [...filtered].sort((a, b) => {
      let cmp = 0
      switch (sortKey) {
        case 'date':
          cmp = (a.created || '').localeCompare(b.created || '')
          break
        case 'confidence':
          cmp = (a.confidence ?? 0) - (b.confidence ?? 0)
          break
        case 'title':
          cmp = a.title.localeCompare(b.title)
          break
      }
      return sortDir === 'desc' ? -cmp : cmp
    })
  }, [domain?.entries, searchQuery, sortKey, sortDir])

  const toggleSort = (key: SortKey) => {
    if (sortKey === key) {
      setSortDir((d) => (d === 'desc' ? 'asc' : 'desc'))
    } else {
      setSortKey(key)
      setSortDir(key === 'title' ? 'asc' : 'desc')
    }
  }

  const SortIcon = ({ k }: { k: SortKey }) => {
    if (sortKey !== k) return <ArrowUpDown className="h-3 w-3 text-k-ink4" />
    return sortDir === 'desc'
      ? <ArrowDown className="h-3 w-3 text-k-accent" />
      : <ArrowUp className="h-3 w-3 text-k-accent" />
  }

  if (loading) {
    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        <button type="button" onClick={onBack} className={btn}>
          <ArrowLeft className="h-4 w-4" />
          返回主题总览
        </button>
        <p className="py-16 text-center text-[14.5px] text-k-ink4">读取中…</p>
      </div>
    )
  }

  if (!domain) {
    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        <button type="button" onClick={onBack} className={btn}>
          <ArrowLeft className="h-4 w-4" />
          返回主题总览
        </button>
        <div className="mt-6">
          <Problem message={error ? `无法加载主题详情：${error}` : '域不存在'} />
        </div>
      </div>
    )
  }

  const metrics = [
    { key: 'coverage', label: '覆盖率', value: domain.metrics.coverage },
    { key: 'depth_score', label: '深度', value: domain.metrics.depth_score },
    { key: 'freshness', label: '新鲜度', value: domain.metrics.freshness },
    { key: 'avg_confidence', label: '置信度', value: domain.metrics.avg_confidence },
  ]

  const coveredSubDomains = new Set<string>()
  domain.entries.forEach((entry) => {
    entry.domain.forEach((d) => {
      if (domain.sub_domains.includes(d)) {
        coveredSubDomains.add(d)
      }
    })
  })

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Back navigation */}
      <div>
        <button type="button" onClick={onBack} className={btn}>
          <ArrowLeft className="h-4 w-4" />
          返回主题总览
        </button>
      </div>

      {/* Header */}
      <div className="mt-5 flex flex-wrap items-center gap-4">
        <div className="flex h-12 w-12 shrink-0 items-center justify-center rounded-tile border border-k-line bg-k-surface text-2xl">
          <span>{domain.icon}</span>
        </div>
        <div className="min-w-0">
          <div className="flex flex-wrap items-baseline gap-x-4 gap-y-1">
            <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">{domain.label}</h1>
            <span className="text-[14.5px] text-k-ink4">
              <span className="k-num font-medium text-k-ink2">{domain.metrics.total_entries}</span> 条目
              {' · '}
              <span className="k-num font-medium text-k-ink2">{domain.sub_domains.length}</span> 个子域
            </span>
          </div>
        </div>
      </div>

      {/* Metrics overview */}
      <div className="mt-6 grid grid-cols-2 gap-3 sm:grid-cols-4">
        {metrics.map(({ key, label, value }) => (
          <div key={key} className="k-card px-5 py-4">
            <div className="text-[12.5px] text-k-ink4">{label}</div>
            <div className={`k-num mt-1.5 text-[28px] font-bold leading-none ${getMetricTextColor(value)}`}>
              {(value * 100).toFixed(0)}
              <span className="ml-0.5 text-[14px] font-medium text-k-ink4">%</span>
            </div>
            <div className="mt-3 h-1.5 w-full overflow-hidden rounded-full bg-k-sunk">
              <div
                className={`h-full rounded-full transition-all duration-300 ${getMetricColor(value)}`}
                style={{ width: `${Math.min(100, Math.max(0, value * 100))}%` }}
              />
            </div>
          </div>
        ))}
      </div>

      {/* Sub-domains */}
      {domain.sub_domains.length > 0 && (
        <Section
          title="子域覆盖"
          aside={
            <span className="k-num">
              {coveredSubDomains.size} / {domain.sub_domains.length} 已覆盖
            </span>
          }
          className="mt-8"
        >
          <div className="k-card px-5 py-4">
            <div className="flex flex-wrap gap-2">
              {domain.sub_domains.map((subDomain) => {
                const isCovered = coveredSubDomains.has(subDomain)
                return (
                  <span
                    key={subDomain}
                    className={`k-chip ${isCovered ? '' : 'plain'}`}
                    style={
                      isCovered
                        ? chipTone('--k-accent', '--k-accent-soft')
                        : chipTone('--k-ink-4', '--k-sunk')
                    }
                  >
                    {subDomain}
                  </span>
                )
              })}
            </div>
          </div>
        </Section>
      )}

      {/* Entries section */}
      <Section
        title="条目列表"
        aside={<span className="k-num">{sortedEntries.length} 条</span>}
        className="mt-8"
      >
        {/* Search & sort controls */}
        <div className="mb-4 flex flex-wrap items-center gap-3">
          <label className="k-search min-w-0 flex-1 basis-[240px] sm:max-w-[360px]">
            <Search className="h-4 w-4 shrink-0" />
            <input
              type="text"
              placeholder="搜索条目..."
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              aria-label="搜索条目"
            />
          </label>

          <div className="k-seg ml-auto" role="group" aria-label="排序方式">
            <button
              type="button"
              aria-pressed={sortKey === 'date'}
              onClick={() => toggleSort('date')}
              className="inline-flex items-center gap-1 !px-3 !py-1.5 !text-[13px]"
            >
              日期 <SortIcon k="date" />
            </button>
            <button
              type="button"
              aria-pressed={sortKey === 'confidence'}
              onClick={() => toggleSort('confidence')}
              className="inline-flex items-center gap-1 !px-3 !py-1.5 !text-[13px]"
            >
              置信度 <SortIcon k="confidence" />
            </button>
            <button
              type="button"
              aria-pressed={sortKey === 'title'}
              onClick={() => toggleSort('title')}
              className="inline-flex items-center gap-1 !px-3 !py-1.5 !text-[13px]"
            >
              名称 <SortIcon k="title" />
            </button>
          </div>
        </div>

        {/* Entries list */}
        <div className="k-card divide-y divide-k-line-soft overflow-hidden">
          {sortedEntries.length === 0 ? (
            <div className="px-6 py-12 text-center text-[14.5px] text-k-ink4">
              {searchQuery ? '未找到匹配的条目' : '暂无条目'}
            </div>
          ) : (
            sortedEntries.map((entry) => (
              <button
                key={entry.id}
                type="button"
                onClick={() => openEntry(entry.id)}
                className="group flex w-full flex-wrap items-center justify-between gap-x-4 gap-y-2 px-5 py-3.5 text-left transition-colors hover:bg-k-sunk"
              >
                <span className="min-w-0 flex-1 basis-[220px] truncate text-[14.5px] font-medium text-k-ink transition-colors group-hover:text-k-accent">
                  {entry.title}
                </span>
                <div className="flex shrink-0 flex-wrap items-center gap-2.5">
                  {entry.created && (
                    <span className="k-mono text-[12px] text-k-ink4">{entry.created}</span>
                  )}
                  <span className="k-chip plain" style={chipTone('--k-ink-3', '--k-sunk')}>
                    {entry.type}
                  </span>
                  <span className="k-chip plain" style={chipTone('--k-ink-4', '--k-line-soft')}>
                    {entry.depth}
                  </span>
                  {entry.confidence !== null && (
                    <span
                      className={`k-num w-11 text-right text-[13.5px] font-semibold ${getMetricTextColor(entry.confidence)}`}
                    >
                      {(entry.confidence * 100).toFixed(0)}%
                    </span>
                  )}
                </div>
              </button>
            ))
          )}
        </div>
      </Section>
    </div>
  )
}
