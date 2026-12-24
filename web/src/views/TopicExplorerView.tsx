import { useState, useEffect, type CSSProperties } from 'react'
import { Search } from 'lucide-react'
import DomainDetailView from './DomainDetailView'
import { Problem } from '../components/k/HubBits'
import type { DomainsOverviewResponse, DomainOverview } from '../types'

type SortBy = 'entries' | 'score'

interface Props {
  onPreviewEntry?: (id: string) => void
}

const chipTone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

const scoreToneVar = (value: number): string => {
  if (value >= 0.7) return 'var(--k-ok)'
  if (value >= 0.4) return 'var(--k-amber-ink)'
  return 'var(--k-hot)'
}

const scoreBarClass = (value: number): string => {
  if (value >= 0.7) return 'bg-k-ok'
  if (value >= 0.4) return 'bg-k-amber'
  return 'bg-k-hot'
}

function DomainTile({ domain, onClick }: { domain: DomainOverview; onClick: () => void }) {
  const metrics = [
    { key: 'coverage', label: '覆盖率', value: domain.metrics.coverage },
    { key: 'depth_score', label: '深度', value: domain.metrics.depth_score },
    { key: 'freshness', label: '新鲜度', value: domain.metrics.freshness },
    { key: 'avg_confidence', label: '置信度', value: domain.metrics.avg_confidence },
  ]

  const overallScore = metrics.reduce((sum, m) => sum + m.value, 0) / metrics.length
  const radius = 21
  const circumference = 2 * Math.PI * radius
  const strokeDashoffset = circumference - overallScore * circumference
  const scoreColor = scoreToneVar(overallScore)

  const visibleSubDomains = domain.sub_domains.slice(0, 4)
  const remainingCount = domain.sub_domains.length - visibleSubDomains.length

  return (
    <button
      type="button"
      onClick={onClick}
      className="k-card k-card-hover group flex w-full flex-col p-5 text-left"
    >
      <div className="flex items-start justify-between gap-4">
        {/* Left: icon, label, sub-domains */}
        <div className="flex min-w-0 gap-3.5">
          <div className="flex h-11 w-11 shrink-0 items-center justify-center rounded-tile border border-k-line bg-k-sunk text-2xl">
            <span>{domain.icon}</span>
          </div>
          <div className="min-w-0">
            <h2 className="truncate text-[16.5px] font-[650] text-k-ink transition-colors group-hover:text-k-accent">
              {domain.label}
            </h2>
            <p className="mt-0.5 text-[12.5px] text-k-ink4">
              <span className="k-num font-medium text-k-ink2">{domain.metrics.total_entries}</span> 条目
              {' · '}
              <span className="k-num font-medium text-k-ink2">{domain.sub_domains.length}</span> 个子域
            </p>

            {domain.sub_domains.length > 0 && (
              <div className="mt-3 flex flex-wrap items-center gap-1.5">
                {visibleSubDomains.map((subDomain) => (
                  <span
                    key={subDomain}
                    className="k-chip plain"
                    style={chipTone('--k-ink-3', '--k-sunk')}
                  >
                    {subDomain}
                  </span>
                ))}
                {remainingCount > 0 && (
                  <span className="k-num text-[11.5px] text-k-ink4">+{remainingCount}</span>
                )}
              </div>
            )}
          </div>
        </div>

        {/* Right: circular score ring */}
        <div className="relative flex h-[54px] w-[54px] shrink-0 items-center justify-center">
          <svg className="h-[54px] w-[54px] -rotate-90" viewBox="0 0 54 54" aria-hidden="true">
            <circle
              cx="27"
              cy="27"
              r={radius}
              stroke="var(--k-line-soft)"
              strokeWidth="4"
              fill="transparent"
            />
            <circle
              cx="27"
              cy="27"
              r={radius}
              stroke={scoreColor}
              strokeWidth="4"
              fill="transparent"
              strokeDasharray={circumference}
              strokeDashoffset={strokeDashoffset}
              strokeLinecap="round"
            />
          </svg>
          <span
            className="k-num absolute text-[13.5px] font-bold leading-none"
            style={{ color: scoreColor }}
          >
            {(overallScore * 100).toFixed(0)}
          </span>
        </div>
      </div>

      {/* Bottom: 4-metric mini bars */}
      <div className="mt-5 grid grid-cols-2 gap-x-4 gap-y-2.5 border-t border-k-line-soft pt-4 sm:grid-cols-4">
        {metrics.map(({ key, label, value }) => (
          <div key={key} className="flex flex-col gap-1">
            <div className="flex items-baseline justify-between gap-1">
              <span className="text-[11.5px] text-k-ink4">{label}</span>
              <span className="k-num text-[12px] font-medium" style={{ color: scoreToneVar(value) }}>
                {(value * 100).toFixed(0)}
              </span>
            </div>
            <div className="h-1.5 w-full overflow-hidden rounded-full bg-k-sunk">
              <div
                className={`h-full rounded-full ${scoreBarClass(value)}`}
                style={{ width: `${Math.min(100, Math.max(0, value * 100))}%` }}
              />
            </div>
          </div>
        ))}
      </div>
    </button>
  )
}

export default function TopicExplorerView({ onPreviewEntry }: Props) {
  const [data, setData] = useState<DomainsOverviewResponse | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [searchQuery, setSearchQuery] = useState('')
  const [sortBy, setSortBy] = useState<SortBy>('score')
  const [selectedDomain, setSelectedDomain] = useState<string | null>(null)

  useEffect(() => {
    fetchDomainsOverview()
  }, [])

  const fetchDomainsOverview = async () => {
    try {
      setLoading(true)
      const response = await fetch('/api/domains/overview')
      if (!response.ok) throw new Error('Failed to fetch domains overview')
      const result = await response.json()
      setData(result)
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Unknown error')
    } finally {
      setLoading(false)
    }
  }

  const calculateOverallScore = (domain: DomainOverview): number => {
    const { coverage, depth_score, freshness, avg_confidence } = domain.metrics
    return (coverage + depth_score + freshness + avg_confidence) / 4
  }

  const filteredAndSortedDomains = data?.domains
    .filter((domain) =>
      domain.label.toLowerCase().includes(searchQuery.toLowerCase()) ||
      domain.key.toLowerCase().includes(searchQuery.toLowerCase()),
    )
    .sort((a, b) => {
      if (sortBy === 'entries') {
        return b.metrics.total_entries - a.metrics.total_entries
      }
      return calculateOverallScore(b) - calculateOverallScore(a)
    }) || []

  const totalDomains = data?.domains.length || 0
  const totalEntries = data?.domains.reduce((sum, d) => sum + d.metrics.total_entries, 0) || 0
  const avgScore = totalDomains > 0
    ? (data?.domains.reduce((sum, d) => sum + calculateOverallScore(d), 0) || 0) / totalDomains
    : 0

  // Show detail view if a domain is selected
  if (selectedDomain) {
    return (
      <DomainDetailView
        domainKey={selectedDomain}
        onBack={() => setSelectedDomain(null)}
        onPreviewEntry={onPreviewEntry}
      />
    )
  }

  if (loading) {
    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
          <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">主题总览</h1>
          <span className="text-[15px] text-k-ink3">按技术域浏览核心知识与结构健康度</span>
        </div>
        <p className="py-16 text-center text-[14.5px] text-k-ink4">读取中…</p>
      </div>
    )
  }

  if (error) {
    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">主题总览</h1>
        <div className="mt-6">
          <Problem message={`读取主题总览失败：${error}`} />
        </div>
      </div>
    )
  }

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Header */}
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">主题总览</h1>
        <span className="text-[15px] text-k-ink3">按技术域查看知识覆盖、深度、新鲜度与置信度</span>
      </div>

      {/* Summary stat strip */}
      <div className="mt-5 flex flex-wrap items-baseline gap-x-8 gap-y-3 border-y border-k-line-strong py-3">
        <span className="inline-flex items-baseline gap-1.5">
          <span className="k-num text-[23px] font-bold leading-none tracking-[-0.02em] text-k-ink">
            {totalDomains}
          </span>
          <span className="text-[12.5px] text-k-ink4">个知识域</span>
        </span>
        <span className="inline-flex items-baseline gap-1.5">
          <span className="k-num text-[23px] font-bold leading-none tracking-[-0.02em] text-k-ink">
            {totalEntries}
          </span>
          <span className="text-[12.5px] text-k-ink4">条知识条目</span>
        </span>
        <span className="inline-flex items-baseline gap-1.5">
          <span
            className="k-num text-[23px] font-bold leading-none tracking-[-0.02em]"
            style={{ color: scoreToneVar(avgScore) }}
          >
            {(avgScore * 100).toFixed(0)}%
          </span>
          <span className="text-[12.5px] text-k-ink4">平均综合得分</span>
        </span>
      </div>

      {/* Control bar */}
      <div className="mt-5 flex flex-wrap items-center gap-3">
        <label className="k-search min-w-0 flex-1 basis-[240px] sm:max-w-[340px]">
          <Search className="h-4 w-4 shrink-0" />
          <input
            type="text"
            placeholder="检索知识域..."
            value={searchQuery}
            onChange={(e) => setSearchQuery(e.target.value)}
            aria-label="检索知识域"
          />
        </label>

        <div className="k-seg ml-auto" role="group" aria-label="排序方式">
          <button type="button" aria-pressed={sortBy === 'score'} onClick={() => setSortBy('score')}>
            按综合得分
          </button>
          <button type="button" aria-pressed={sortBy === 'entries'} onClick={() => setSortBy('entries')}>
            按条目数量
          </button>
        </div>
      </div>

      {/* Domain cards grid */}
      {filteredAndSortedDomains.length > 0 ? (
        <div className="mt-6 grid grid-cols-1 gap-4 lg:grid-cols-2">
          {filteredAndSortedDomains.map((domain) => (
            <DomainTile
              key={domain.key}
              domain={domain}
              onClick={() => setSelectedDomain(domain.key)}
            />
          ))}
        </div>
      ) : (
        <p className="k-card mt-6 px-6 py-12 text-center text-[14.5px] text-k-ink4">
          未找到匹配的领域
        </p>
      )}
    </div>
  )
}
