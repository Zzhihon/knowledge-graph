import { useState, useEffect, useCallback, useRef, type CSSProperties } from 'react'
import { Loader2, ChevronLeft, ChevronRight, Search, Play, Sparkles, Check } from 'lucide-react'
import { get, post } from '../api/client'
import { Problem, Section, btn, btnPrimary, field } from '../components/k/HubBits'
import type { ProblemListItem, ProblemListResponse, PatternInfo, ProblemStats, ExamPaper } from '../types'

interface Props {
  onPreviewEntry?: (entryId: string) => void
  onStartExam?: (exam: ExamPaper) => void
  setActiveTab?: (tab: string) => void
}

const chipVars = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

const DIFFICULTY_TONE: Record<string, CSSProperties> = {
  easy: chipVars('--k-ok', '--k-ok-soft'),
  medium: chipVars('--k-amber-ink', '--k-amber-soft'),
  hard: chipVars('--k-hot', '--k-hot-soft'),
}

const DIFFICULTY_OPTIONS = [
  ['', '全部'],
  ['easy', 'Easy'],
  ['medium', 'Medium'],
  ['hard', 'Hard'],
] as const

export default function ProblemBankView({ onPreviewEntry, onStartExam, setActiveTab }: Props) {
  const [problems, setProblems] = useState<ProblemListItem[]>([])
  const [patterns, setPatterns] = useState<PatternInfo[]>([])
  const [stats, setStats] = useState<ProblemStats | null>(null)
  const [loading, setLoading] = useState(true)
  const [generating, setGenerating] = useState<string | null>(null)
  const [examLoading, setExamLoading] = useState(false)
  const [notice, setNotice] = useState<{ kind: 'ok' | 'error'; message: string } | null>(null)
  const noticeTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)

  // Filters
  const [filterPattern, setFilterPattern] = useState('')
  const [filterDifficulty, setFilterDifficulty] = useState('')
  const [searchQuery, setSearchQuery] = useState('')
  const [page, setPage] = useState(1)
  const [totalPages, setTotalPages] = useState(1)
  const [total, setTotal] = useState(0)

  const showNotice = useCallback((kind: 'ok' | 'error', message: string, duration = 3500) => {
    if (noticeTimerRef.current) clearTimeout(noticeTimerRef.current)
    setNotice({ kind, message })
    noticeTimerRef.current = setTimeout(() => setNotice(null), duration)
  }, [])

  useEffect(() => {
    return () => {
      if (noticeTimerRef.current) clearTimeout(noticeTimerRef.current)
    }
  }, [])

  const fetchData = useCallback(async () => {
    setLoading(true)
    try {
      const params: Record<string, string> = {
        page: String(page),
        page_size: '15',
      }
      if (filterPattern) params.pattern = filterPattern
      if (filterDifficulty) params.difficulty = filterDifficulty
      if (searchQuery) params.search = searchQuery

      const [problemsRes, patternsRes, statsRes] = await Promise.all([
        get<ProblemListResponse>('/problems', params),
        get<PatternInfo[]>('/problems/patterns'),
        get<ProblemStats>('/problems/stats'),
      ])
      setProblems(problemsRes.items)
      setTotalPages(problemsRes.total_pages)
      setTotal(problemsRes.total)
      setPatterns(patternsRes)
      setStats(statsRes)
    } catch {
      // backend may not be up yet
    } finally {
      setLoading(false)
    }
  }, [page, filterPattern, filterDifficulty, searchQuery])

  useEffect(() => { fetchData() }, [fetchData])

  const handleGeneratePattern = async (patternName: string, chineseName: string) => {
    setGenerating(patternName)
    try {
      const result = await post<{
        pattern_name: string
        pattern_file: string
        problems: Array<{ entry_id: string; title: string; leetcode_id: number | null; difficulty: string; file_path: string }>
        errors: string[]
      }>('/problems/generate-pattern', {
        pattern_name: patternName,
        chinese_name: chineseName,
        problem_count: 5,
      })

      const problemCount = result.problems.length
      const errorCount = result.errors.length
      const message = errorCount > 0
        ? `生成完成：${problemCount} 题成功，${errorCount} 题失败`
        : `成功生成 ${problemCount} 道题目`
      showNotice('ok', message, 3500)

      await fetchData()
    } catch (error) {
      showNotice('error', `生成失败：${error instanceof Error ? error.message : '未知错误'}`, 4500)
    } finally {
      setGenerating(null)
    }
  }

  const handleGenerateExam = async () => {
    setExamLoading(true)
    try {
      const exam = await post<ExamPaper>('/problems/generate-exam', {
        problem_count: 4,
        exclude_recently_reviewed: true,
      })
      if (onStartExam) {
        onStartExam(exam)
      }
      if (setActiveTab) {
        setActiveTab('exam')
      }
    } catch (error) {
      showNotice('error', `模拟组卷失败：${error instanceof Error ? error.message : '未知错误'}`, 4000)
    } finally {
      setExamLoading(false)
    }
  }

  if (loading && !stats) {
    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
          <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">算法题库</h1>
          <span className="text-[15px] text-k-ink3">算法题解、难度筛选与模拟组卷</span>
        </div>
        <div className="mt-16 flex items-center justify-center gap-2 text-[14px] text-k-ink4">
          <Loader2 className="h-4 w-4 animate-spin" />
          读取中…
        </div>
      </div>
    )
  }

  const statItems: [string | number, string, string?][] = stats
    ? [
        [stats.total_problems, '道题目'],
        [stats.pattern_coverage, '模式覆盖'],
        [
          `E${stats.difficulty_distribution.easy || 0} / M${stats.difficulty_distribution.medium || 0} / H${stats.difficulty_distribution.hard || 0}`,
          '难度分布',
        ],
        [stats.needs_review, '道待复习', stats.needs_review > 0 ? 'var(--k-amber-ink)' : undefined],
      ]
    : []

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Header */}
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">算法题库</h1>
        <span className="text-[15px] text-k-ink3">算法题解、难度筛选与模拟组卷</span>
        <button
          onClick={handleGenerateExam}
          disabled={examLoading || !stats || stats.total_problems === 0}
          className={`${btnPrimary} ml-auto`}
        >
          {examLoading ? <Loader2 className="h-4 w-4 animate-spin" /> : <Play className="h-4 w-4" />}
          模拟面试
        </button>
      </div>

      {/* Inline Feedback Notice */}
      {notice && (
        <div className="mt-4">
          {notice.kind === 'error' ? (
            <Problem message={notice.message} onClose={() => setNotice(null)} />
          ) : (
            <div
              role="status"
              className="flex items-center gap-2 rounded-tile border px-4 py-3 text-[14px] text-k-ok"
              style={{
                background: 'var(--k-ok-soft)',
                borderColor: 'color-mix(in srgb, var(--k-ok) 30%, transparent)',
              }}
            >
              <Check className="h-4 w-4 shrink-0" />
              <span className="font-medium">{notice.message}</span>
              <button
                onClick={() => setNotice(null)}
                className="ml-auto shrink-0 text-[12.5px] text-k-ink4 hover:text-k-ink"
              >
                关闭
              </button>
            </div>
          )}
        </div>
      )}

      {/* Metrics Strip */}
      {statItems.length > 0 && (
        <div className="mt-5 grid grid-cols-2 gap-x-8 gap-y-3 border-y border-k-line-strong py-3 sm:flex sm:flex-wrap sm:items-baseline">
          {statItems.map(([n, unit, color]) => (
            <span key={unit} className="inline-flex items-baseline gap-1.5">
              <span
                className="k-num text-[23px] font-bold leading-none tracking-[-0.02em] text-k-ink"
                style={color ? { color } : undefined}
              >
                {n}
              </span>
              <span className="text-[12.5px] text-k-ink4">{unit}</span>
            </span>
          ))}
        </div>
      )}

      {/* Pattern Coverage Grid */}
      <Section
        title="模式覆盖"
        aside={patterns.some((p) => p.status === 'pending') ? '点击已覆盖模式可筛选，点击待生成模式可由 AI 生成题目' : `${patterns.length} 个算法模式`}
      >
        <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-4">
          {patterns.map((p) => {
            const isActive = p.status === 'active'
            const isGenerating = generating === p.name
            const isSelected = isActive && filterPattern === p.name
            return (
              <button
                key={p.name}
                type="button"
                disabled={Boolean(generating && !isActive)}
                onClick={() => {
                  if (isActive) {
                    setFilterPattern(filterPattern === p.name ? '' : p.name)
                    setPage(1)
                  } else if (p.status === 'pending' && !generating) {
                    handleGeneratePattern(p.name, p.chinese_name)
                  }
                }}
                className={`min-w-0 rounded-card border px-4 py-3 text-left transition-colors ${
                  isSelected
                    ? 'border-k-accent bg-k-accent-soft'
                    : isActive
                    ? 'k-card k-card-hover'
                    : isGenerating
                    ? 'border-k-violet bg-k-violet-soft'
                    : 'border-dashed border-k-line-strong bg-k-sunk/50 hover:border-k-accent hover:bg-k-surface disabled:cursor-not-allowed disabled:opacity-60'
                }`}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="truncate text-[14.5px] font-[600] text-k-ink">{p.chinese_name}</span>
                  {isActive ? (
                    <span className="k-chip shrink-0" style={chipVars('--k-ok', '--k-ok-soft')}>
                      <span className="k-num">{p.problem_count}</span> 题
                    </span>
                  ) : isGenerating ? (
                    <span className="k-chip plain shrink-0" style={chipVars('--k-violet', '--k-violet-soft')}>
                      <Loader2 className="h-3 w-3 animate-spin" />
                      生成中
                    </span>
                  ) : (
                    <span className="k-chip plain shrink-0" style={chipVars('--k-ink-4', '--k-sunk')}>
                      <Sparkles className="h-3 w-3" />
                      待生成
                    </span>
                  )}
                </div>
                <div className="mt-1 flex items-center justify-between gap-2">
                  <span className="k-mono truncate text-[12px] text-k-ink4">{p.name}</span>
                  {isSelected && <span className="text-[11.5px] font-medium text-k-accent">已筛选</span>}
                </div>
                {isGenerating && (
                  <div className="mt-2 text-[12px] leading-snug text-k-violet">
                    正在调用 Claude API 生成题目，预计 30-60 秒…
                  </div>
                )}
              </button>
            )
          })}
        </div>
      </Section>

      {/* Problem List */}
      <Section title="题目列表" aside={`共 ${total} 题`}>
        {/* Filter Bar */}
        <div className="mb-4 flex flex-wrap items-center gap-3">
          <label className="k-search min-w-[220px] flex-1">
            <Search className="h-4 w-4 shrink-0" />
            <input
              type="text"
              placeholder="搜索题目…"
              value={searchQuery}
              onChange={(e) => { setSearchQuery(e.target.value); setPage(1) }}
              aria-label="搜索题目"
            />
          </label>
          <div className="k-seg" role="group" aria-label="按难度筛选">
            {DIFFICULTY_OPTIONS.map(([val, label]) => (
              <button
                key={val || 'all'}
                type="button"
                aria-pressed={filterDifficulty === val}
                onClick={() => { setFilterDifficulty(val); setPage(1) }}
              >
                {label}
              </button>
            ))}
          </div>
          <select
            value={filterPattern}
            onChange={(e) => { setFilterPattern(e.target.value); setPage(1) }}
            aria-label="按模式筛选"
            className={`${field} !w-auto min-w-[140px]`}
          >
            <option value="">所有模式</option>
            {patterns.filter((p) => p.status === 'active').map((p) => (
              <option key={p.name} value={p.name}>{p.chinese_name}</option>
            ))}
          </select>
        </div>

        {/* Table */}
        <div className="k-card overflow-hidden">
          <div className="overflow-x-auto">
            <table className="w-full text-[14px]">
              <thead>
                <tr className="border-b border-k-line bg-k-sunk/60 text-[12.5px] text-k-ink4">
                  <th className="w-20 px-4 py-3 text-left font-medium">LC-ID</th>
                  <th className="px-4 py-3 text-left font-medium">标题</th>
                  <th className="w-24 px-4 py-3 text-left font-medium">难度</th>
                  <th className="w-44 px-4 py-3 text-left font-medium">模式</th>
                  <th className="w-36 px-4 py-3 text-left font-medium">公司</th>
                  <th className="w-20 px-4 py-3 text-right font-medium">置信度</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-k-line-soft">
                {problems.length === 0 ? (
                  <tr>
                    <td colSpan={6} className="py-12 text-center text-[14px] text-k-ink4">
                      {loading ? '读取中…' : '暂无符合条件的题目'}
                    </td>
                  </tr>
                ) : (
                  problems.map((p) => (
                    <tr
                      key={p.id}
                      className="cursor-pointer transition-colors hover:bg-k-sunk/60"
                      onClick={() => onPreviewEntry?.(p.id)}
                    >
                      <td className="k-mono px-4 py-3 text-[13px] text-k-ink3">
                        {p.leetcode_id ?? '—'}
                      </td>
                      <td className="px-4 py-3 font-medium text-k-ink">{p.title}</td>
                      <td className="px-4 py-3">
                        <span
                          className="k-chip"
                          style={DIFFICULTY_TONE[p.difficulty] ?? chipVars('--k-ink-3', '--k-sunk')}
                        >
                          {p.difficulty}
                        </span>
                      </td>
                      <td className="px-4 py-3">
                        <div className="flex flex-wrap gap-1.5">
                          {(p.pattern || []).map((pat) => (
                            <span
                              key={pat}
                              className="k-chip plain"
                              style={chipVars('--k-ink-3', '--k-sunk')}
                            >
                              {pat}
                            </span>
                          ))}
                        </div>
                      </td>
                      <td className="max-w-[140px] truncate px-4 py-3 text-[12.5px] text-k-ink4">
                        {(p.companies || []).slice(0, 2).join(', ') || '—'}
                        {(p.companies || []).length > 2 && '…'}
                      </td>
                      <td className="px-4 py-3 text-right">
                        <ConfidenceBadge value={p.confidence} />
                      </td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
        </div>

        {/* Pagination */}
        {totalPages > 1 && (
          <div className="mt-4 flex items-center justify-between text-[13.5px]">
            <span className="k-num text-k-ink4">共 {total} 题</span>
            <div className="flex items-center gap-2">
              <button
                type="button"
                disabled={page <= 1}
                onClick={() => setPage((p) => p - 1)}
                className={btn}
                aria-label="上一页"
              >
                <ChevronLeft className="h-4 w-4" />
                上一页
              </button>
              <span className="k-num px-2 text-k-ink3">
                {page} / {totalPages}
              </span>
              <button
                type="button"
                disabled={page >= totalPages}
                onClick={() => setPage((p) => p + 1)}
                className={btn}
                aria-label="下一页"
              >
                下一页
                <ChevronRight className="h-4 w-4" />
              </button>
            </div>
          </div>
        )}
      </Section>
    </div>
  )
}

function ConfidenceBadge({ value }: { value: number | null }) {
  if (value === null || value === undefined) return <span className="text-k-ink4">—</span>
  const pct = Math.round(value * 100)
  const color = pct >= 80 ? 'text-k-ok' : pct >= 50 ? 'text-k-amber-ink' : 'text-k-hot'
  return <span className={`k-mono text-[12.5px] font-medium ${color}`}>{pct}%</span>
}
