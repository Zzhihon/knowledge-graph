import { useState, useEffect, useMemo, type CSSProperties } from 'react'
import { Loader2, Filter, Eye, EyeOff, Maximize2, Minimize2, Search, X, BookOpen } from 'lucide-react'
import NetworkGraph, { DOMAIN_COLORS, EDGE_COLORS, getDomainColor } from '../components/NetworkGraph'
import { get } from '../api/client'
import { Problem, btn, btnPrimary } from '../components/k/HubBits'
import type { NetworkData, NetworkNode } from '../types'

interface Props {
  onPreviewEntry: (id: string) => void
}

const chipTone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

const EDGE_LABELS: Record<string, string> = {
  references: '引用',
  prerequisites: '前置依赖',
  supersedes: '替代演进',
}

export default function NetworkGraphView({ onPreviewEntry }: Props) {
  const [data, setData] = useState<NetworkData | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)

  // Filter state
  const [enabledDomains, setEnabledDomains] = useState<Set<string>>(new Set())
  const [enabledEdgeTypes, setEnabledEdgeTypes] = useState<Set<string>>(new Set(['references', 'prerequisites', 'supersedes']))
  const [showFilters, setShowFilters] = useState(false)
  const [isFullscreen, setIsFullscreen] = useState(false)

  // Node search & quick inspector
  const [searchQuery, setSearchQuery] = useState('')
  const [inspectedNode, setInspectedNode] = useState<NetworkNode | null>(null)

  useEffect(() => {
    let cancelled = false
    setLoading(true)
    get<NetworkData>('/graph/network')
      .then((d) => {
        if (cancelled) return
        setData(d)
        setEnabledDomains(new Set(d.meta.domains))
        setEnabledEdgeTypes(new Set(d.meta.edge_types))
      })
      .catch((err) => {
        if (!cancelled) setError(err.message || '加载失败')
      })
      .finally(() => {
        if (!cancelled) setLoading(false)
      })
    return () => { cancelled = true }
  }, [])

  useEffect(() => {
    const onFsChange = () => setIsFullscreen(!!document.fullscreenElement)
    document.addEventListener('fullscreenchange', onFsChange)
    return () => document.removeEventListener('fullscreenchange', onFsChange)
  }, [])

  const toggleDomain = (domain: string) => {
    setEnabledDomains((prev) => {
      const next = new Set(prev)
      if (next.has(domain)) next.delete(domain)
      else next.add(domain)
      return next
    })
  }

  const toggleEdgeType = (et: string) => {
    setEnabledEdgeTypes((prev) => {
      const next = new Set(prev)
      if (next.has(et)) next.delete(et)
      else next.add(et)
      return next
    })
  }

  const toggleAllDomains = () => {
    if (!data) return
    if (enabledDomains.size === data.meta.domains.length) {
      setEnabledDomains(new Set())
    } else {
      setEnabledDomains(new Set(data.meta.domains))
    }
  }

  // Domain counts & color chips
  const domainChips = useMemo(() => {
    if (!data) return []
    const counts = new Map<string, number>()
    data.nodes.forEach((n) => {
      n.domain.forEach((d) => counts.set(d, (counts.get(d) || 0) + 1))
    })
    return data.meta.domains.map((d) => ({
      name: d,
      color: getDomainColor([d]),
      known: !!DOMAIN_COLORS[d.toLowerCase()],
      count: counts.get(d) || 0,
    }))
  }, [data])

  // Neighbor counts for inspected node metadata
  const degreeMap = useMemo(() => {
    const m = new Map<string, number>()
    if (!data) return m
    data.edges.forEach((e) => {
      m.set(e.source, (m.get(e.source) || 0) + 1)
      m.set(e.target, (m.get(e.target) || 0) + 1)
    })
    return m
  }, [data])

  // Visible counts reflecting current filters
  const visibleStats = useMemo(() => {
    if (!data) return { nodes: 0, edges: 0 }
    const visNodes = new Set<string>()
    data.nodes.forEach((n) => {
      if (n.domain.length === 0 || n.domain.some((d) => enabledDomains.has(d))) {
        visNodes.add(n.id)
      }
    })
    let visEdges = 0
    data.edges.forEach((e) => {
      if (enabledEdgeTypes.has(e.type) && visNodes.has(e.source) && visNodes.has(e.target)) {
        visEdges += 1
      }
    })
    return { nodes: visNodes.size, edges: visEdges }
  }, [data, enabledDomains, enabledEdgeTypes])

  // Matching nodes for search popover
  const searchMatches = useMemo(() => {
    const q = searchQuery.trim().toLowerCase()
    if (!q || !data) return []
    return data.nodes
      .filter((n) =>
        n.title.toLowerCase().includes(q) ||
        n.id.toLowerCase().includes(q) ||
        n.domain.some((d) => d.toLowerCase().includes(q)) ||
        n.tags.some((t) => t.toLowerCase().includes(q)),
      )
      .slice(0, 8)
  }, [data, searchQuery])

  const isFiltered = data
    ? enabledDomains.size < data.meta.domains.length || enabledEdgeTypes.size < data.meta.edge_types.length
    : false

  const toggleFullscreen = () => {
    if (!document.fullscreenElement) {
      document.documentElement.requestFullscreen().then(() => setIsFullscreen(true)).catch(() => {})
    } else {
      document.exitFullscreen().then(() => setIsFullscreen(false)).catch(() => {})
    }
  }

  if (loading) {
    return (
      <div className="flex h-full w-full items-center justify-center bg-k-bg">
        <div className="flex flex-col items-center gap-3 text-k-ink4">
          <Loader2 className="h-6 w-6 animate-spin text-k-accent" />
          <span className="text-[14px]">正在加载知识网络…</span>
        </div>
      </div>
    )
  }

  if (error || !data) {
    return (
      <div className="flex h-full w-full items-center justify-center bg-k-bg p-6">
        <div className="w-full max-w-md">
          <Problem message={error || '数据为空'} />
        </div>
      </div>
    )
  }

  return (
    <div className="relative h-full w-full overflow-hidden bg-k-bg">
      {/* Full-viewport D3 force graph */}
      <NetworkGraph
        nodes={data.nodes}
        edges={data.edges}
        filteredDomains={enabledDomains}
        filteredEdgeTypes={enabledEdgeTypes}
        onNodeClick={onPreviewEntry}
      />

      {/* Top-left floating bar: stats + node search */}
      <div className="absolute left-4 top-4 z-20 flex flex-col gap-2 sm:flex-row sm:items-center">
        <div className="k-card flex items-center gap-2.5 px-3.5 py-2 text-[12.5px] text-k-ink3">
          <span>
            <b className="k-num font-semibold text-k-ink">{visibleStats.nodes}</b>
            {isFiltered && <span className="k-num text-k-ink4">/{data.meta.node_count}</span>} 节点
          </span>
          <span className="text-k-ink4">·</span>
          <span>
            <b className="k-num font-semibold text-k-ink">{visibleStats.edges}</b>
            {isFiltered && <span className="k-num text-k-ink4">/{data.meta.edge_count}</span>} 边
          </span>
        </div>

        <div className="relative">
          <label
            className="k-search !h-9 w-64 border border-k-line !bg-k-surface"
            style={{ boxShadow: 'var(--k-shadow-card)' }}
          >
            <Search className="h-3.5 w-3.5 shrink-0" />
            <input
              type="text"
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              placeholder="定位节点、领域或标签…"
              aria-label="搜索图谱节点"
              className="!text-[13px]"
            />
            {searchQuery && (
              <button
                type="button"
                onClick={() => setSearchQuery('')}
                className="rounded-full p-0.5 text-k-ink4 hover:bg-k-sunk hover:text-k-ink"
                aria-label="清空搜索"
              >
                <X className="h-3.5 w-3.5" />
              </button>
            )}
          </label>

          {searchQuery.trim() && (
            <div
              className="k-card absolute left-0 top-11 z-30 w-80 overflow-hidden"
              style={{ boxShadow: 'var(--k-shadow-pop)' }}
            >
              {searchMatches.length === 0 ? (
                <div className="px-4 py-3 text-[13px] text-k-ink4">没有匹配的节点</div>
              ) : (
                <div className="max-h-72 divide-y divide-k-line-soft overflow-y-auto">
                  {searchMatches.map((node) => (
                    <button
                      key={node.id}
                      type="button"
                      onClick={() => {
                        setInspectedNode(node)
                        setSearchQuery('')
                      }}
                      className="flex w-full items-center gap-2.5 px-3.5 py-2.5 text-left transition-colors hover:bg-k-sunk"
                    >
                      <span
                        className="h-2.5 w-2.5 shrink-0 rounded-full"
                        style={{ backgroundColor: getDomainColor(node.domain) }}
                      />
                      <div className="min-w-0 flex-1">
                        <div className="truncate text-[13.5px] font-medium text-k-ink">{node.title}</div>
                        <div className="truncate text-[11.5px] text-k-ink4">
                          {node.domain.join(', ') || '未分类'} · {degreeMap.get(node.id) ?? 0} 条连接
                        </div>
                      </div>
                    </button>
                  ))}
                </div>
              )}
            </div>
          )}
        </div>
      </div>

      {/* Top-right floating controls */}
      <div className="absolute right-4 top-4 z-20 flex items-center gap-2">
        <button
          type="button"
          onClick={() => setShowFilters(!showFilters)}
          aria-pressed={showFilters}
          className={`${btn} ${showFilters ? '!border-k-accent !bg-k-accent-soft !text-k-accent' : ''}`}
        >
          <Filter className="h-3.5 w-3.5" />
          过滤器
          {isFiltered && (
            <span className="k-num rounded-full bg-k-accent-soft px-1.5 text-[11px] font-semibold text-k-accent">
              {enabledDomains.size}/{data.meta.domains.length}
            </span>
          )}
        </button>
        <button
          type="button"
          onClick={toggleFullscreen}
          className={`${btn} !px-2.5`}
          aria-label={isFullscreen ? '退出全屏' : '全屏查看'}
          title={isFullscreen ? '退出全屏' : '全屏查看'}
        >
          {isFullscreen ? <Minimize2 className="h-4 w-4" /> : <Maximize2 className="h-4 w-4" />}
        </button>
      </div>

      {/* Filter panel */}
      {showFilters && (
        <div
          className="k-card absolute right-4 top-16 z-20 w-72 overflow-hidden"
          style={{ boxShadow: 'var(--k-shadow-pop)' }}
        >
          {/* Domain filters */}
          <div className="border-b border-k-line-soft p-3.5">
            <div className="mb-2.5 flex items-center justify-between">
              <span className="text-[12.5px] font-semibold text-k-ink2">
                领域过滤
                <span className="k-num ml-1.5 font-normal text-k-ink4">
                  {enabledDomains.size}/{data.meta.domains.length}
                </span>
              </span>
              <button
                type="button"
                onClick={toggleAllDomains}
                className="text-[12px] font-medium text-k-accent hover:underline"
              >
                {enabledDomains.size === data.meta.domains.length ? '取消全选' : '全选'}
              </button>
            </div>
            <div className="max-h-52 space-y-0.5 overflow-y-auto pr-0.5">
              {domainChips.map((d) => {
                const active = enabledDomains.has(d.name)
                return (
                  <button
                    key={d.name}
                    type="button"
                    onClick={() => toggleDomain(d.name)}
                    className={`flex w-full items-center gap-2 rounded-control px-2 py-1.5 text-[12.5px] transition-colors hover:bg-k-sunk ${
                      active ? 'text-k-ink' : 'text-k-ink4'
                    }`}
                  >
                    {active ? (
                      <Eye className="h-3.5 w-3.5 shrink-0 text-k-ink3" />
                    ) : (
                      <EyeOff className="h-3.5 w-3.5 shrink-0 text-k-ink4 opacity-60" />
                    )}
                    <span
                      className="h-2.5 w-2.5 shrink-0 rounded-full"
                      style={{ backgroundColor: d.color, opacity: active ? 1 : 0.3 }}
                    />
                    <span className="min-w-0 flex-1 truncate text-left">{d.name}</span>
                    <span className="k-num text-[11.5px] text-k-ink4">{d.count}</span>
                  </button>
                )
              })}
            </div>
          </div>

          {/* Edge type filters */}
          <div className="p-3.5">
            <span className="mb-2 block text-[12.5px] font-semibold text-k-ink2">边类型</span>
            <div className="space-y-0.5">
              {data.meta.edge_types.map((et) => {
                const active = enabledEdgeTypes.has(et)
                return (
                  <button
                    key={et}
                    type="button"
                    onClick={() => toggleEdgeType(et)}
                    className={`flex w-full items-center gap-2 rounded-control px-2 py-1.5 text-[12.5px] transition-colors hover:bg-k-sunk ${
                      active ? 'text-k-ink' : 'text-k-ink4'
                    }`}
                  >
                    {active ? (
                      <Eye className="h-3.5 w-3.5 shrink-0 text-k-ink3" />
                    ) : (
                      <EyeOff className="h-3.5 w-3.5 shrink-0 text-k-ink4 opacity-60" />
                    )}
                    <span
                      className="h-0.5 w-5 shrink-0 rounded-full"
                      style={{
                        backgroundColor: EDGE_COLORS[et] || 'var(--k-ink-4)',
                        opacity: active ? 1 : 0.3,
                      }}
                    />
                    <span>{EDGE_LABELS[et] || et}</span>
                  </button>
                )
              })}
            </div>
          </div>
        </div>
      )}

      {/* Node inspector card (shown when a node is selected from search) */}
      {inspectedNode && (
        <div
          className="k-card absolute left-4 top-16 z-20 w-80 p-4"
          style={{ boxShadow: 'var(--k-shadow-pop)' }}
        >
          <div className="flex items-start gap-2">
            <span
              className="mt-1.5 h-2.5 w-2.5 shrink-0 rounded-full"
              style={{ backgroundColor: getDomainColor(inspectedNode.domain) }}
            />
            <div className="min-w-0 flex-1">
              <h3 className="text-[15px] font-[650] leading-snug text-k-ink">{inspectedNode.title}</h3>
              <div className="k-mono mt-0.5 truncate text-[11.5px] text-k-ink4">{inspectedNode.id}</div>
            </div>
            <button
              type="button"
              onClick={() => setInspectedNode(null)}
              className="rounded-full p-1 text-k-ink4 hover:bg-k-sunk hover:text-k-ink"
              aria-label="关闭节点详情"
            >
              <X className="h-4 w-4" />
            </button>
          </div>

          <div className="mt-3 flex flex-wrap gap-1.5">
            {inspectedNode.domain.map((d) => (
              <span key={d} className="k-chip plain" style={chipTone('--k-accent', '--k-accent-soft')}>
                {d}
              </span>
            ))}
            {inspectedNode.type && (
              <span className="k-chip plain" style={chipTone('--k-ink-3', '--k-sunk')}>
                {inspectedNode.type}
              </span>
            )}
            {inspectedNode.depth && (
              <span className="k-chip plain" style={chipTone('--k-ink-3', '--k-sunk')}>
                {inspectedNode.depth}
              </span>
            )}
          </div>

          <div className="mt-3 flex flex-wrap gap-x-4 gap-y-1 text-[12.5px] text-k-ink3">
            <span>
              连接 <b className="k-num text-k-ink">{degreeMap.get(inspectedNode.id) ?? 0}</b>
            </span>
            {inspectedNode.confidence !== null && (
              <span>
                置信度 <b className="k-num text-k-ink">{(inspectedNode.confidence * 100).toFixed(0)}%</b>
              </span>
            )}
            {inspectedNode.status && <span>状态 {inspectedNode.status}</span>}
          </div>

          {inspectedNode.tags.length > 0 && (
            <div className="mt-2.5 flex flex-wrap gap-x-2 gap-y-1 text-[12px] text-k-ink4">
              {inspectedNode.tags.slice(0, 5).map((t) => (
                <span key={t}>#{t}</span>
              ))}
            </div>
          )}

          <div className="mt-4 flex justify-end border-t border-k-line-soft pt-3">
            <button
              type="button"
              onClick={() => onPreviewEntry(inspectedNode.id)}
              className={btnPrimary}
            >
              <BookOpen className="h-3.5 w-3.5" />
              打开阅读
            </button>
          </div>
        </div>
      )}

      {/* Legend (bottom-left) */}
      <div className="k-card absolute bottom-4 left-4 z-10 flex max-w-md flex-wrap items-center gap-1.5 px-3 py-2">
        {domainChips.slice(0, 8).map((d) => {
          const active = enabledDomains.has(d.name)
          return (
            <button
              key={d.name}
              type="button"
              onClick={() => toggleDomain(d.name)}
              className={`inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11.5px] transition-colors hover:bg-k-sunk ${
                active ? 'text-k-ink2' : 'text-k-ink4 opacity-50'
              }`}
              title={`点击切换「${d.name}」显示`}
            >
              <span className="h-2 w-2 shrink-0 rounded-full" style={{ backgroundColor: d.color }} />
              <span>{d.name}</span>
            </button>
          )
        })}
        {domainChips.length > 8 && (
          <span className="k-num px-1 text-[11.5px] text-k-ink4">+{domainChips.length - 8}</span>
        )}
      </div>

      {/* Usage hint (bottom-right) */}
      <div className="k-card absolute bottom-4 right-4 z-10 hidden px-3 py-1.5 text-[11.5px] text-k-ink4 sm:block">
        滚轮缩放 · 拖拽平移 · 点击查看详情 · 悬停高亮邻居
      </div>
    </div>
  )
}
