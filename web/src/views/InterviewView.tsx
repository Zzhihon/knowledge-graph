import { useState, useEffect, useCallback } from 'react'
import { Loader2, ChevronLeft, ChevronRight, Search, Sparkles, Play } from 'lucide-react'
import { get } from '../api/client'
import { chipVars } from '../components/k/Chip'
import { Section, btn, btnPrimary, field } from '../components/k/HubBits'
import type {
  InterviewQuestion, InterviewListResponse, InterviewStats, InterviewCategoryInfo,
} from '../types'
import type { InterviewGenState, InterviewGenActions } from '../hooks/useInterviewGenerate'
import {
  CATEGORY_ICONS, ConfidenceBadge, DIFFICULTY_TONE, type SkillDomainOption,
} from './interview/interviewConstants'
import { InterviewGenBanner, InterviewGenerateModal } from './interview/InterviewGenerateModal'
import { InterviewPracticeMode } from './interview/InterviewPracticeMode'

interface Props {
  onPreviewEntry?: (entryId: string) => void
  genState: InterviewGenState
  genActions: InterviewGenActions
}

type ViewMode = 'browse' | 'practice'

export default function InterviewView({ onPreviewEntry, genState, genActions }: Props) {
  const [mode, setMode] = useState<ViewMode>('browse')
  const [questions, setQuestions] = useState<InterviewQuestion[]>([])
  const [simulationSets, setSimulationSets] = useState<InterviewQuestion[]>([])
  const [simulationTotal, setSimulationTotal] = useState(0)
  const [stats, setStats] = useState<InterviewStats | null>(null)
  const [categories, setCategories] = useState<InterviewCategoryInfo[]>([])
  const [skillDomains, setSkillDomains] = useState<SkillDomainOption[]>([])
  const [loading, setLoading] = useState(true)

  // Filters
  const [filterCategory, setFilterCategory] = useState('')
  const [filterProject, setFilterProject] = useState('')
  const [filterDifficulty, setFilterDifficulty] = useState('')
  const [filterTag, setFilterTag] = useState('')
  const [searchQuery, setSearchQuery] = useState('')
  const [debouncedSearch, setDebouncedSearch] = useState('')
  const [page, setPage] = useState(1)
  const [totalPages, setTotalPages] = useState(1)
  const [total, setTotal] = useState(0)

  const [showGenerate, setShowGenerate] = useState(false)

  // Debounce search input (250ms) so typing never fires per-keystroke requests.
  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedSearch(searchQuery.trim()), 250)
    return () => window.clearTimeout(timer)
  }, [searchQuery])

  // Static/aggregate metadata only loads on boot and when background generation completes.
  const loadMetadata = useCallback(async () => {
    try {
      const [categoriesRes, statsRes, domainsRes, simulationRes] = await Promise.all([
        get<InterviewCategoryInfo[]>('/interview/categories'),
        get<InterviewStats>('/interview/stats'),
        get<SkillDomainOption[]>('/interview/domains'),
        get<InterviewListResponse>('/interview/questions', {
          page: '1',
          page_size: '50',
          tag: 'mock-simulation',
        }),
      ])
      setCategories(categoriesRes)
      setStats(statsRes)
      setSkillDomains(domainsRes)
      setSimulationSets(simulationRes.items)
      setSimulationTotal(simulationRes.total)
    } catch {
      // backend may not be up
    }
  }, [])

  const loadQuestions = useCallback(async (signal?: AbortSignal) => {
    setLoading(true)
    try {
      const params: Record<string, string> = {
        page: String(page),
        page_size: '15',
      }
      if (filterCategory) params.category = filterCategory
      if (filterProject) params.project = filterProject
      if (filterDifficulty) params.difficulty = filterDifficulty
      if (filterTag) params.tag = filterTag
      if (debouncedSearch) params.search = debouncedSearch

      const questionsRes = await get<InterviewListResponse>('/interview/questions', params, { signal })
      setQuestions(questionsRes.items)
      setTotalPages(questionsRes.total_pages)
      setTotal(questionsRes.total)
    } catch (err) {
      if (err instanceof Error && err.name === 'AbortError') return
    } finally {
      if (!signal?.aborted) setLoading(false)
    }
  }, [page, filterCategory, filterProject, filterDifficulty, filterTag, debouncedSearch])

  useEffect(() => {
    void loadMetadata()
  }, [loadMetadata])

  useEffect(() => {
    const controller = new AbortController()
    void loadQuestions(controller.signal)
    return () => controller.abort()
  }, [loadQuestions])

  // Auto-refresh when background generation completes
  useEffect(() => {
    if (genState.phase === 'complete') {
      void loadMetadata()
      void loadQuestions()
    }
  }, [genState.phase, loadMetadata, loadQuestions])

  const projectOptions = stats ? Object.keys(stats.project_distribution) : []
  const tagOptions = stats
    ? Object.entries(stats.tag_distribution)
        .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
        .map(([tag]) => tag)
    : []

  const headerAndModeBar = (
    <>
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">面试题库</h1>
        <span className="text-[15px] text-k-ink3">基于简历的面试题目管理与翻卡练习</span>
        <div className="ml-auto flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => setShowGenerate(true)}
            disabled={genState.phase === 'generating'}
            className={btn}
          >
            {genState.phase === 'generating'
              ? <Loader2 className="h-4 w-4 animate-spin" />
              : <Sparkles className="h-4 w-4" />}
            {genState.phase === 'generating' ? '生成中…' : '生成题目'}
          </button>
          {mode === 'browse' && (
            <button
              type="button"
              onClick={() => setMode('practice')}
              disabled={!stats || stats.total_questions === 0}
              className={btnPrimary}
            >
              <Play className="h-4 w-4" />
              开始练习
            </button>
          )}
        </div>
      </div>

      <div className="mt-5 flex flex-wrap items-center gap-3">
        <div className="k-seg" role="group" aria-label="面试题库模式">
          <button type="button" aria-pressed={mode === 'browse'} onClick={() => setMode('browse')}>
            浏览题库{stats ? <small>{stats.total_questions}</small> : null}
          </button>
          <button type="button" aria-pressed={mode === 'practice'} onClick={() => setMode('practice')}>
            翻卡练习
          </button>
        </div>
      </div>

      <InterviewGenBanner genState={genState} genActions={genActions} />
    </>
  )

  if (mode === 'practice') {
    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        {headerAndModeBar}
        <InterviewPracticeMode
          categories={categories}
          projectOptions={projectOptions}
          hasQuestions={Boolean(stats && stats.total_questions > 0)}
          onPreviewEntry={onPreviewEntry}
          onExit={() => setMode('browse')}
        />
        {showGenerate && (
          <InterviewGenerateModal
            categories={categories}
            skillDomains={skillDomains}
            onClose={() => setShowGenerate(false)}
            onStart={genActions.start}
          />
        )}
      </div>
    )
  }

  if (loading && !stats) {
    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
          <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">面试题库</h1>
          <span className="text-[15px] text-k-ink3">基于简历的面试题目管理与翻卡练习</span>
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
        [stats.total_questions, '道面试题'],
        [`${Object.keys(stats.category_distribution).length}/${categories.length}`, '分类覆盖'],
        [
          `E${stats.difficulty_distribution.easy || 0} / M${stats.difficulty_distribution.medium || 0} / H${stats.difficulty_distribution.hard || 0}`,
          '难度分布',
        ],
        [stats.needs_review, '道待复习', stats.needs_review > 0 ? 'var(--k-amber-ink)' : undefined],
      ]
    : []

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {headerAndModeBar}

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

      <Section title="题目分类" aside="点击卡片快速按分类筛选">
        <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-5">
          {categories.map((c) => {
            const active = filterCategory === c.key
            return (
              <button
                key={c.key}
                type="button"
                onClick={() => { setFilterCategory(active ? '' : c.key); setFilterTag(''); setPage(1) }}
                className={`min-w-0 rounded-card border px-4 py-3 text-left transition-colors ${
                  active ? 'border-k-accent bg-k-accent-soft' : 'k-card k-card-hover'
                }`}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="truncate text-[14px] font-[600] text-k-ink">
                    {CATEGORY_ICONS[c.key] || '📋'} {c.label}
                  </span>
                  <span
                    className="k-chip plain shrink-0"
                    style={active ? chipVars('--k-accent', '--k-accent-soft') : chipVars('--k-ink-3', '--k-sunk')}
                  >
                    <span className="k-num">{c.question_count}</span> 题
                  </span>
                </div>
                <div className="mt-1 line-clamp-1 text-[12px] text-k-ink4">{c.description}</div>
              </button>
            )
          })}
          {simulationSets.length > 0 && (
            <button
              type="button"
              onClick={() => {
                if (filterTag === 'mock-simulation') {
                  setFilterTag('')
                } else {
                  setFilterTag('mock-simulation')
                  setFilterCategory('')
                }
                setPage(1)
              }}
              className={`min-w-0 rounded-card border px-4 py-3 text-left transition-colors ${
                filterTag === 'mock-simulation' ? 'border-k-accent bg-k-accent-soft' : 'k-card k-card-hover'
              }`}
            >
              <div className="flex items-center justify-between gap-2">
                <span className="truncate text-[14px] font-[600] text-k-ink">🎯 面试模拟</span>
                <span
                  className="k-chip plain shrink-0"
                  style={filterTag === 'mock-simulation' ? chipVars('--k-accent', '--k-accent-soft') : chipVars('--k-violet', '--k-violet-soft')}
                >
                  <span className="k-num">{simulationTotal}</span> 题
                </span>
              </div>
              <div className="mt-1 line-clamp-1 text-[12px] text-k-ink4">高频大厂非算法拷打题</div>
            </button>
          )}
        </div>
      </Section>

      {simulationSets.length > 0 && filterTag === 'mock-simulation' && (
        <Section
          title="专题区 · 面试模拟"
          aside="基于当前简历与关联源码仓库整理的高频大厂非算法拷打题，答案内附源码依据"
        >
          <div className="mb-3 flex justify-end">
            <button type="button" onClick={() => { setFilterTag(''); setPage(1) }} className={btn}>
              取消只看专题
            </button>
          </div>
          <div className="grid gap-3 sm:grid-cols-2">
            {simulationSets.map((q) => (
              <button
                key={q.id}
                type="button"
                onClick={() => onPreviewEntry?.(q.id)}
                className="k-card k-card-hover min-w-0 p-4 text-left"
              >
                <div className="flex items-start justify-between gap-3">
                  <div className="text-[15px] font-[600] leading-[1.5] text-k-ink">{q.title}</div>
                  <span
                    className="k-chip shrink-0"
                    style={DIFFICULTY_TONE[q.difficulty] ?? chipVars('--k-ink-3', '--k-sunk')}
                  >
                    {q.difficulty}
                  </span>
                </div>
                <div className="mt-1.5 text-[12.5px] text-k-ink4">
                  {categories.find((c) => c.key === q.category)?.label || q.category}
                  {q.project ? ` · ${q.project}` : ''}
                </div>
                {q.tags.filter((t) => t !== 'mock-simulation').length > 0 && (
                  <div className="mt-3 flex flex-wrap gap-1.5">
                    {q.tags.filter((t) => t !== 'mock-simulation').slice(0, 4).map((tag) => (
                      <span key={tag} className="k-chip plain" style={chipVars('--k-ink-3', '--k-sunk')}>
                        {tag}
                      </span>
                    ))}
                  </div>
                )}
              </button>
            ))}
          </div>
        </Section>
      )}

      <Section title="题目列表" aside={`共 ${total} 题`}>
        <div className="mb-4 flex flex-wrap items-center gap-2.5">
          <label className="k-search min-w-[220px] flex-1">
            <Search className="h-4 w-4 shrink-0" />
            <input
              type="text"
              placeholder="搜索题目…"
              value={searchQuery}
              onChange={(e) => { setSearchQuery(e.target.value); setPage(1) }}
              aria-label="搜索面试题"
            />
          </label>
          <select
            value={filterCategory}
            onChange={(e) => { setFilterCategory(e.target.value); setPage(1) }}
            aria-label="按分类筛选"
            className={`${field} !w-auto min-w-[124px]`}
          >
            <option value="">所有分类</option>
            {categories.map((c) => <option key={c.key} value={c.key}>{c.label}</option>)}
          </select>
          <select
            value={filterProject}
            onChange={(e) => { setFilterProject(e.target.value); setPage(1) }}
            aria-label="按项目筛选"
            className={`${field} !w-auto min-w-[124px]`}
          >
            <option value="">所有项目</option>
            {projectOptions.map((p) => <option key={p} value={p}>{p}</option>)}
          </select>
          <select
            value={filterDifficulty}
            onChange={(e) => { setFilterDifficulty(e.target.value); setPage(1) }}
            aria-label="按难度筛选"
            className={`${field} !w-auto min-w-[116px]`}
          >
            <option value="">所有难度</option>
            <option value="easy">Easy</option>
            <option value="medium">Medium</option>
            <option value="hard">Hard</option>
          </select>
          <select
            value={filterTag}
            onChange={(e) => { setFilterTag(e.target.value); setPage(1) }}
            aria-label="按标签筛选"
            className={`${field} !w-auto min-w-[124px]`}
          >
            <option value="">所有标签</option>
            {tagOptions.map((tag) => <option key={tag} value={tag}>{tag}</option>)}
          </select>
        </div>

        <div className="k-card overflow-hidden">
          <div className="overflow-x-auto">
            <table className="w-full text-[14px]">
              <thead>
                <tr className="border-b border-k-line bg-k-sunk/60 text-[12.5px] text-k-ink4">
                  <th className="px-4 py-3 text-left font-medium">标题</th>
                  <th className="w-28 px-4 py-3 text-left font-medium">分类</th>
                  <th className="w-36 px-4 py-3 text-left font-medium">项目</th>
                  <th className="w-24 px-4 py-3 text-left font-medium">难度</th>
                  <th className="w-20 px-4 py-3 text-right font-medium">置信度</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-k-line-soft">
                {questions.length === 0 ? (
                  <tr>
                    <td colSpan={5} className="py-12 text-center text-[14px] text-k-ink4">
                      {loading ? '读取中…' : '暂无题目，点击「生成题目」开始'}
                    </td>
                  </tr>
                ) : (
                  questions.map((q) => (
                    <tr
                      key={q.id}
                      className="cursor-pointer transition-colors hover:bg-k-sunk/60"
                      onClick={() => onPreviewEntry?.(q.id)}
                    >
                      <td className="px-4 py-3 font-medium text-k-ink">{q.title}</td>
                      <td className="px-4 py-3">
                        <span className="k-chip plain" style={chipVars('--k-ink-3', '--k-sunk')}>
                          {categories.find((c) => c.key === q.category)?.label || q.category}
                        </span>
                      </td>
                      <td className="max-w-[140px] truncate px-4 py-3 text-[12.5px] text-k-ink4">
                        {q.project || '—'}
                      </td>
                      <td className="px-4 py-3">
                        <span
                          className="k-chip"
                          style={DIFFICULTY_TONE[q.difficulty] ?? chipVars('--k-ink-3', '--k-sunk')}
                        >
                          {q.difficulty}
                        </span>
                      </td>
                      <td className="px-4 py-3 text-right">
                        <ConfidenceBadge value={q.confidence} />
                      </td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
        </div>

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
              <span className="k-num px-2 text-k-ink3">{page} / {totalPages}</span>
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

      {showGenerate && (
        <InterviewGenerateModal
          categories={categories}
          skillDomains={skillDomains}
          onClose={() => setShowGenerate(false)}
          onStart={genActions.start}
        />
      )}
    </div>
  )
}
