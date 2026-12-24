import { useEffect, useState, type CSSProperties } from 'react'
import { BookOpen, Brain, Code2, Search, Play } from 'lucide-react'
import RecentFeedCarousel from '../components/RecentFeedCarousel'
import { Problem, Section, btn, btnPrimary } from '../components/k/HubBits'
import { get } from '../api/client'
import type { Stats } from '../types'

interface Props {
  setActiveTab: (tab: string) => void
  onPreviewEntry: (id: string) => void
}

const tone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

export default function DashboardView({ setActiveTab, onPreviewEntry }: Props) {
  const [stats, setStats] = useState<Stats | null>(null)
  const [error, setError] = useState('')

  useEffect(() => {
    get<Stats>('/stats')
      .then((data) => {
        setStats(data)
        setError('')
      })
      .catch((err) => {
        setError(err instanceof Error ? err.message : '无法加载统计数据')
      })
  }, [])

  const s = stats
  const totalItems = s?.total_items ?? 0
  const needsReview = s?.needs_review ?? 0
  const stableItems = Math.max(0, totalItems - needsReview)
  const confidencePct =
    s && typeof s.avg_confidence === 'number' && !Number.isNaN(s.avg_confidence)
      ? Math.round(s.avg_confidence * 100)
      : null

  const layers = [
    {
      key: 'principles',
      badge: '01 原理层',
      en: 'Principles',
      desc: '回答「为什么」。核心概念、底层机制与推导过程。',
      count: s?.layer_counts.principles ?? 0,
      icon: BookOpen,
      c: '--k-accent',
      cs: '--k-accent-soft',
      bar: 'var(--k-accent)',
    },
    {
      key: 'patterns',
      badge: '02 模式层',
      en: 'Patterns',
      desc: '回答「怎么做」。最佳实践、代码模板与通用范式。',
      count: s?.layer_counts.patterns ?? 0,
      icon: Brain,
      c: '--k-ok',
      cs: '--k-ok-soft',
      bar: 'var(--k-ok)',
    },
    {
      key: 'problems',
      badge: '08 实战层',
      en: 'Problems',
      desc: '回答「用起来」。LeetCode 题解、Bug 复盘与真实案例。',
      count: s?.layer_counts.problems ?? 0,
      icon: Code2,
      c: '--k-amber-ink',
      cs: '--k-amber-soft',
      bar: 'var(--k-amber)',
    },
  ]

  const layerTotal = layers.reduce((sum, l) => sum + l.count, 0)
  const typeEntries = Object.entries(s?.type_counts ?? {})
    .filter(([, n]) => n > 0)
    .sort((a, b) => b[1] - a[1])

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Header */}
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">学习概览</h1>
        <span className="text-[15px] text-k-ink3">知识库统计、SM-2 复习进度与置信度分布</span>
        <div className="ml-auto flex flex-wrap items-center gap-2">
          <button onClick={() => setActiveTab('ask')} className={btn}>
            <Search className="h-3.5 w-3.5" />
            探索与问答
          </button>
          <button onClick={() => setActiveTab('quiz')} className={btnPrimary}>
            <Play className="h-3.5 w-3.5" />
            开始间隔测验
          </button>
        </div>
      </div>

      {/* Top numeric stat strip */}
      {error && <div className="mt-4"><Problem message={`无法加载统计数据：${error}`} /></div>}
      <div className="mt-5 grid grid-cols-2 gap-x-8 gap-y-3 border-y border-k-line-strong py-3 sm:flex sm:flex-wrap sm:items-baseline">
        {([
          [s ? s.total_items : '—', '活跃知识节点', undefined],
          [s ? s.needs_review : '—', '今日待复习', s && s.needs_review > 0 ? 'var(--k-amber-ink)' : undefined],
          [
            confidencePct !== null ? `${confidencePct}%` : '—',
            'SM-2 全局置信度',
            confidencePct !== null ? (confidencePct >= 70 ? 'var(--k-ok)' : 'var(--k-amber-ink)') : undefined,
          ],
          [s ? s.domains.length : '—', '覆盖知识域', undefined],
        ] as [string | number, string, string?][]).map(([val, label, color]) => (
          <span key={label} className="inline-flex items-baseline gap-1.5">
            <span
              className="k-num text-[23px] font-bold leading-none tracking-[-0.02em] text-k-ink"
              style={color ? { color } : undefined}
            >
              {val}
            </span>
            <span className="text-[12.5px] text-k-ink4">{label}</span>
          </span>
        ))}
        {s && s.domains.length > 0 && (
          <span className="col-span-2 truncate text-[12.5px] text-k-ink4 sm:ml-auto">
            {s.domains.slice(0, 4).join(' · ')}
            {s.domains.length > 4 ? ` 等 ${s.domains.length} 个域` : ''}
          </span>
        )}
      </div>

      {/* Three-layer knowledge architecture */}
      <Section title="三层知识架构" aside="按原理 · 模式 · 实战分布">
        <div className="grid grid-cols-1 gap-4 md:grid-cols-3">
          {layers.map((layer) => {
            const Icon = layer.icon
            const pct = layerTotal > 0 ? Math.round((layer.count / layerTotal) * 100) : 0
            return (
              <div key={layer.key} className="k-card flex flex-col px-5 py-4">
                <div className="flex items-center justify-between gap-2">
                  <span className="k-chip" style={tone(layer.c, layer.cs)}>
                    {layer.badge}
                  </span>
                  <span className="k-mono inline-flex items-center gap-1.5 text-[12px] text-k-ink4">
                    <Icon className="h-3.5 w-3.5" style={{ color: `var(${layer.c})` }} />
                    {layer.en}
                  </span>
                </div>

                <p className="mt-3 flex-1 text-[13.5px] leading-[1.65] text-k-ink3">{layer.desc}</p>

                <div className="mt-4 border-t border-k-line-soft pt-3">
                  <div className="flex items-baseline justify-between">
                    <span className="inline-flex items-baseline gap-1.5">
                      <span className="k-num text-[22px] font-bold leading-none tracking-[-0.02em] text-k-ink">
                        {s ? layer.count : '—'}
                      </span>
                      <span className="text-[12px] text-k-ink4">收录节点</span>
                    </span>
                    <span className="k-num text-[12.5px] text-k-ink4">{s ? `${pct}%` : '—'}</span>
                  </div>
                  <div className="mt-2 h-1.5 w-full overflow-hidden rounded-full bg-k-sunk">
                    <div
                      className="h-full rounded-full transition-all duration-300"
                      style={{ width: `${pct}%`, background: layer.bar }}
                    />
                  </div>
                </div>
              </div>
            )
          })}
        </div>
      </Section>

      {/* SM-2 review progress & quick-start panels */}
      <Section title="复习节奏与快速入口" aside="Markdown 为源 · SM-2 间隔重复">
        <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
          {/* SM-2 Confidence & Quiz card */}
          <div className="k-card flex flex-col px-5 py-5 sm:px-6">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-[16px] font-[650] text-k-ink">SM-2 复习进度</h3>
              <span
                className="k-chip"
                style={
                  needsReview > 0
                    ? tone('--k-amber-ink', '--k-amber-soft')
                    : tone('--k-ok', '--k-ok-soft')
                }
              >
                {s ? (needsReview > 0 ? `今日待复习 ${needsReview} 条` : '今日队列已清空') : '读取中'}
              </span>
            </div>

            <p className="mt-1.5 text-[13.5px] text-k-ink3">
              按遗忘曲线安排主动回忆，保持核心概念与实战模式的高置信度。
            </p>

            <div className="mt-4 space-y-3 rounded-tile border border-k-line-soft bg-k-sunk px-4 py-3.5">
              <div>
                <div className="flex items-baseline justify-between text-[12.5px]">
                  <span className="text-k-ink3">全局平均置信度</span>
                  <span className="k-num font-semibold text-k-ink">
                    {confidencePct !== null ? `${confidencePct}%` : '—'}
                  </span>
                </div>
                <div className="mt-1.5 h-2 w-full overflow-hidden rounded-full bg-k-surface">
                  <div
                    className="h-full rounded-full transition-all duration-300"
                    style={{
                      width: `${confidencePct ?? 0}%`,
                      background:
                        confidencePct !== null && confidencePct >= 70 ? 'var(--k-ok)' : 'var(--k-accent)',
                    }}
                  />
                </div>
              </div>

              <div className="flex flex-wrap items-center gap-x-6 gap-y-1 text-[12.5px] text-k-ink4">
                <span>
                  已稳定 <strong className="k-num font-semibold text-k-ink2">{s ? stableItems : '—'}</strong> 条
                </span>
                <span>
                  待复习 <strong className="k-num font-semibold text-k-amber-ink">{s ? needsReview : '—'}</strong> 条
                </span>
              </div>
            </div>

            <div className="mt-5 flex flex-wrap items-center justify-between gap-3 border-t border-k-line-soft pt-4">
              <span className="k-mono rounded-mark bg-k-sunk px-2 py-0.5 text-[12px] text-k-ink4">
                kg quiz -i
              </span>
              <button onClick={() => setActiveTab('quiz')} className={btnPrimary}>
                <Play className="h-3.5 w-3.5" />
                开始间隔测验
              </button>
            </div>
          </div>

          {/* Domains & Ask card */}
          <div className="k-card flex flex-col px-5 py-5 sm:px-6">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-[16px] font-[650] text-k-ink">知识域与 RAG 问答</h3>
              <span className="k-num text-[12.5px] text-k-ink4">
                {s ? `${s.domains.length} 个领域` : '读取中'}
              </span>
            </div>

            <p className="mt-1.5 text-[13.5px] text-k-ink3">
              基于本地混合检索与知识图谱的多轮查阅与溯源问答。
            </p>

            <div className="mt-4 flex-1">
              {s && s.domains.length > 0 ? (
                <div className="flex flex-wrap gap-1.5">
                  {s.domains.map((d) => (
                    <span key={d} className="k-chip plain" style={tone('--k-ink-2', '--k-sunk')}>
                      {d}
                    </span>
                  ))}
                </div>
              ) : (
                <p className="text-[13px] text-k-ink4">{s ? '暂无已归类知识域' : '读取知识域列表…'}</p>
              )}

              {typeEntries.length > 0 && (
                <div className="mt-3.5 flex flex-wrap items-center gap-x-4 gap-y-1 text-[12.5px] text-k-ink4">
                  {typeEntries.slice(0, 6).map(([type, count]) => (
                    <span key={type}>
                      {type} <strong className="k-num font-semibold text-k-ink2">{count}</strong>
                    </span>
                  ))}
                </div>
              )}
            </div>

            <div className="mt-5 flex flex-wrap items-center justify-between gap-3 border-t border-k-line-soft pt-4">
              <span className="k-mono rounded-mark bg-k-sunk px-2 py-0.5 text-[12px] text-k-ink4">
                kg ask / query
              </span>
              <button onClick={() => setActiveTab('ask')} className={btn}>
                <Search className="h-3.5 w-3.5" />
                探索与问答
              </button>
            </div>
          </div>
        </div>
      </Section>

      {/* Recent feed carousel (preserved component) */}
      <div className="mt-9">
        <RecentFeedCarousel onPreviewEntry={onPreviewEntry} setActiveTab={setActiveTab} />
      </div>
    </div>
  )
}
