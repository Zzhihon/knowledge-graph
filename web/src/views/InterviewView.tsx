import { useState, useEffect, useCallback, type CSSProperties } from 'react'
import {
  Loader2, ChevronLeft, ChevronRight, Search,
  Sparkles, Play, ArrowUpRight, Eye, Check, X as XIcon, StopCircle,
} from 'lucide-react'
import { get, post } from '../api/client'
import { Problem, Section, btn, btnPrimary, field } from '../components/k/HubBits'
import type {
  InterviewQuestion, InterviewListResponse, InterviewStats,
  InterviewCategoryInfo,
} from '../types'
import type { InterviewGenState, InterviewGenActions } from '../hooks/useInterviewGenerate'

interface Props {
  onPreviewEntry?: (entryId: string) => void
  genState: InterviewGenState
  genActions: InterviewGenActions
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

const CATEGORY_ICONS: Record<string, string> = {
  fundamentals: '🔬',
  'tech-choices': '⚖️',
  'real-scenarios': '🛠️',
  'project-deep-dive': '🔍',
}

type ViewMode = 'browse' | 'practice'

interface PracticeCard {
  question: InterviewQuestion
  content: string
}

export default function InterviewView({ onPreviewEntry, genState, genActions }: Props) {
  const [mode, setMode] = useState<ViewMode>('browse')
  const [questions, setQuestions] = useState<InterviewQuestion[]>([])
  const [simulationSets, setSimulationSets] = useState<InterviewQuestion[]>([])
  const [simulationTotal, setSimulationTotal] = useState(0)
  const [stats, setStats] = useState<InterviewStats | null>(null)
  const [categories, setCategories] = useState<InterviewCategoryInfo[]>([])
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

  // Skill domains from config
  const [skillDomains, setSkillDomains] = useState<Array<{ key: string; label: string; icon: string; sub_domains: string[] }>>([])

  // Generate modal state (local — only controls the config dialog)
  const [showGenerate, setShowGenerate] = useState(false)
  const [genCategory, setGenCategory] = useState('')
  const [genProject, setGenProject] = useState('')
  const [genSkillDomain, setGenSkillDomain] = useState('')
  const [genFocusTopic, setGenFocusTopic] = useState('')
  const [genCount, setGenCount] = useState(5)

  // Practice state
  const [practiceCards, setPracticeCards] = useState<PracticeCard[]>([])
  const [practiceIndex, setPracticeIndex] = useState(0)
  const [showAnswer, setShowAnswer] = useState(false)
  const [practiceResults, setPracticeResults] = useState<Array<{ id: string; score: number }>>([])
  const [practiceSetup, setPracticeSetup] = useState(true)
  const [practiceCategory, setPracticeCategory] = useState('')
  const [practiceProject, setPracticeProject] = useState('')
  const [practiceCount, setPracticeCount] = useState(10)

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
        get<Array<{ key: string; label: string; icon: string; sub_domains: string[] }>>('/interview/domains'),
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

  // Close generate modal on Escape
  useEffect(() => {
    if (!showGenerate) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setShowGenerate(false)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [showGenerate])

  // --- Trigger background generation ---
  const handleGenerate = () => {
    genActions.start({
      category: genCategory || null,
      project: genProject || null,
      skill_domain: genSkillDomain || null,
      focus_topic: genFocusTopic.trim() || null,
      count: genCount,
    })
    setShowGenerate(false) // close modal immediately — runs in background
  }

  // --- Practice mode ---
  const startPractice = async () => {
    const params: Record<string, string> = { page_size: String(practiceCount) }
    if (practiceCategory) params.category = practiceCategory
    if (practiceProject) params.project = practiceProject

    try {
      const res = await get<InterviewListResponse>('/interview/questions', params)
      if (res.items.length === 0) return

      const shuffled = [...res.items].sort(() => Math.random() - 0.5)
      const cards: PracticeCard[] = shuffled.map((q) => ({ question: q, content: '' }))
      setPracticeCards(cards)
      setPracticeIndex(0)
      setShowAnswer(false)
      setPracticeResults([])
      setPracticeSetup(false)
    } catch { /* ignore */ }
  }

  const handleScore = async (score: number) => {
    const card = practiceCards[practiceIndex]
    if (!card) return

    const confidenceMap: Record<number, number> = { 1: 0.2, 2: 0.5, 3: 0.9 }
    const confidence = confidenceMap[score] || 0.5

    try {
      await post('/quiz/score', {
        file_path: card.question.file_path,
        score: confidence,
      })
    } catch { /* ignore */ }

    setPracticeResults((prev) => [...prev, { id: card.question.id, score }])

    if (practiceIndex < practiceCards.length - 1) {
      setPracticeIndex((i) => i + 1)
      setShowAnswer(false)
    }
  }

  const switchMode = (nextMode: ViewMode) => {
    setMode(nextMode)
    setPracticeSetup(true)
    setPracticeResults([])
    setShowAnswer(false)
  }

  const practiceFinished = practiceResults.length === practiceCards.length && practiceCards.length > 0
  const projectOptions = stats ? Object.keys(stats.project_distribution) : []
  const tagOptions = stats
    ? Object.entries(stats.tag_distribution)
        .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
        .map(([tag]) => tag)
    : []

  // ==================== Generation progress banner ====================
  const genBanner = genState.phase !== 'idle' && (
    <div className="k-card relative mt-5 overflow-hidden px-5 py-4">
      <span
        aria-hidden
        className="absolute inset-y-0 left-0 w-[3px]"
        style={{
          background: genState.phase === 'generating'
            ? 'var(--k-accent)'
            : genState.summary && genState.summary.total_failed > 0
            ? 'var(--k-amber)'
            : 'var(--k-ok)',
        }}
      />
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-2 text-[14px]">
          {genState.phase === 'generating' ? (
            <>
              <Loader2 className="h-4 w-4 animate-spin text-k-accent" />
              <span className="font-semibold text-k-accent">
                生成中 <span className="k-num">{genState.results.length}/{genState.totalExpected}</span>
              </span>
              {genState.model && (
                <span className="k-mono text-[12px] text-k-ink4">({genState.model})</span>
              )}
            </>
          ) : (
            <>
              <Check className="h-4 w-4 text-k-ok" />
              <span className="font-semibold text-k-ok">
                生成完成：<span className="k-num">{genState.summary?.total_created ?? genState.results.length}</span> 题
                {(genState.summary?.total_failed ?? 0) > 0 && (
                  <span className="ml-1.5 text-k-hot">
                    （<span className="k-num">{genState.summary?.total_failed}</span> 失败）
                  </span>
                )}
              </span>
            </>
          )}
        </div>
        <div className="flex items-center gap-2">
          {genState.phase === 'generating' && (
            <button type="button" onClick={genActions.stop} className={btn}>
              <StopCircle className="h-3.5 w-3.5" />
              停止
            </button>
          )}
          {genState.phase === 'complete' && (
            <button
              type="button"
              onClick={genActions.dismiss}
              className="text-[12.5px] text-k-ink4 transition-colors hover:text-k-ink"
            >
              关闭
            </button>
          )}
        </div>
      </div>

      {/* Progress bar */}
      {genState.totalExpected > 0 && (
        <div className="mt-3 h-1.5 w-full overflow-hidden rounded-full bg-k-sunk">
          <div
            className={`h-full rounded-full transition-all duration-300 ${
              genState.phase === 'generating' ? 'bg-k-accent' : 'bg-k-ok'
            }`}
            style={{ width: `${Math.round((genState.results.length / genState.totalExpected) * 100)}%` }}
          />
        </div>
      )}

      {/* Recent results (last 5) */}
      {(genState.results.length > 0 || genState.errors.length > 0) && (
        <div className="mt-3 max-h-28 space-y-1 overflow-y-auto">
          {genState.results.slice(-5).map((r, i) => (
            <div key={i} className="flex items-center gap-2 text-[12.5px] text-k-ink3">
              <span className="text-k-ok">✓</span>
              <span className="min-w-0 truncate text-k-ink2">{r.title}</span>
              <span
                className="k-chip ml-auto shrink-0"
                style={DIFFICULTY_TONE[r.difficulty] ?? chipVars('--k-ink-3', '--k-sunk')}
              >
                {r.difficulty}
              </span>
            </div>
          ))}
          {genState.errors.length > 0 && (
            <div className="mt-2">
              <Problem message="部分题目生成异常" issues={genState.errors.slice(-3)} />
            </div>
          )}
        </div>
      )}
    </div>
  )

  const headerAndModeBar = (
    <>
      {/* Header */}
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
              onClick={() => switchMode('practice')}
              disabled={!stats || stats.total_questions === 0}
              className={btnPrimary}
            >
              <Play className="h-4 w-4" />
              开始练习
            </button>
          )}
        </div>
      </div>

      {/* Mode tabs (k-seg) */}
      <div className="mt-5 flex flex-wrap items-center gap-3">
        <div className="k-seg" role="group" aria-label="面试题库模式">
          <button
            type="button"
            aria-pressed={mode === 'browse'}
            onClick={() => switchMode('browse')}
          >
            浏览题库{stats ? <small>{stats.total_questions}</small> : null}
          </button>
          <button
            type="button"
            aria-pressed={mode === 'practice'}
            onClick={() => switchMode('practice')}
          >
            翻卡练习
          </button>
        </div>
      </div>

      {/* Generation progress banner — persistent across tab switches */}
      {genBanner}
    </>
  )

  // === GENERATE CONFIG MODAL (available across modes) ===
  const generateModal = showGenerate && (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center p-4"
      role="dialog"
      aria-modal="true"
      aria-label="生成面试题"
    >
      <div
        className="absolute inset-0 bg-[color-mix(in_srgb,var(--k-ink)_22%,transparent)]"
        onClick={() => setShowGenerate(false)}
      />
      <div
        className="k-card relative w-full max-w-md rounded-sheet p-6"
        style={{ boxShadow: 'var(--k-shadow-pop)' }}
      >
        <div className="mb-4 flex items-center justify-between">
          <h3 className="text-[18px] font-[650] text-k-ink">生成面试题</h3>
          <button
            type="button"
            onClick={() => setShowGenerate(false)}
            className="rounded-full p-1.5 text-k-ink3 transition-colors hover:bg-k-sunk hover:text-k-ink"
            aria-label="关闭"
          >
            <XIcon className="h-4 w-4" />
          </button>
        </div>

        <div className="space-y-4">
          <div>
            <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">分类（留空=全部分类）</label>
            <select
              value={genCategory}
              onChange={(e) => setGenCategory(e.target.value)}
              className={field}
            >
              <option value="">所有分类（每类各生成）</option>
              {categories.map((c) => <option key={c.key} value={c.key}>{c.label}</option>)}
            </select>
          </div>
          <div>
            <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">聚焦项目（可选）</label>
            <select
              value={genProject}
              onChange={(e) => setGenProject(e.target.value)}
              className={field}
            >
              <option value="">不限项目</option>
              <option value="yongtu-intern">用途科技实习</option>
              <option value="smart-portal">智慧服务门户系统</option>
              <option value="cloud-native-infra">云原生基础设施平台演进</option>
              <option value="1qfm">个人音乐电台 1QFM</option>
              <option value="knowledge-graph">AI Agent 知识图谱系统</option>
            </select>
          </div>
          <div>
            <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">聚焦技能域（可选）</label>
            <select
              value={genSkillDomain}
              onChange={(e) => setGenSkillDomain(e.target.value)}
              className={field}
            >
              <option value="">不限技能域</option>
              {skillDomains.map((d) => (
                <option key={d.key} value={d.key}>{d.icon} {d.label}</option>
              ))}
            </select>
            {genSkillDomain && (
              <div className="mt-2 flex flex-wrap gap-1.5">
                {skillDomains.find((d) => d.key === genSkillDomain)?.sub_domains.map((s) => (
                  <span key={s} className="k-chip plain" style={chipVars('--k-ink-3', '--k-sunk')}>
                    {s}
                  </span>
                ))}
              </div>
            )}
          </div>
          <div>
            <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">聚焦关键词/主题（可选）</label>
            <input
              type="text"
              value={genFocusTopic}
              onChange={(e) => setGenFocusTopic(e.target.value)}
              placeholder="例如：Redis 缓存一致性、Kubernetes 调度、限流降级"
              className={field}
            />
            <p className="mt-1.5 text-[12px] text-k-ink4">
              支持短主题或多个关键词（逗号分隔），当前版本按单个字符串透传。
            </p>
          </div>
          <div>
            <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">每类生成题数</label>
            <input
              type="number"
              min={1}
              max={10}
              value={genCount}
              onChange={(e) => setGenCount(Number(e.target.value))}
              className={`${field} k-num`}
            />
          </div>
        </div>

        <p className="mt-4 text-[12.5px] text-k-ink4">
          点击「开始生成」后弹窗将关闭，生成在后台进行，你可以继续浏览其他页面。
        </p>

        <div className="mt-5 flex justify-end gap-2">
          <button type="button" onClick={() => setShowGenerate(false)} className={btn}>
            取消
          </button>
          <button type="button" onClick={handleGenerate} className={btnPrimary}>
            <Sparkles className="h-4 w-4" />
            开始生成
          </button>
        </div>
      </div>
    </div>
  )

  // === PRACTICE MODE ===
  if (mode === 'practice') {
    if (practiceSetup) {
      return (
        <div className="mx-auto w-full max-w-[1180px] pb-16">
          {headerAndModeBar}

          <div className="k-card mx-auto mt-8 max-w-md p-6">
            <h2 className="text-[18px] font-[650] text-k-ink">配置翻卡练习</h2>
            <p className="mt-1 text-[13.5px] text-k-ink4">选择练习范围，翻卡后按掌握程度更新置信度</p>

            <div className="mt-5 space-y-4">
              <div>
                <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">分类</label>
                <select
                  value={practiceCategory}
                  onChange={(e) => setPracticeCategory(e.target.value)}
                  className={field}
                >
                  <option value="">所有分类</option>
                  {categories.map((c) => (
                    <option key={c.key} value={c.key}>{c.label} ({c.question_count})</option>
                  ))}
                </select>
              </div>
              <div>
                <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">项目</label>
                <select
                  value={practiceProject}
                  onChange={(e) => setPracticeProject(e.target.value)}
                  className={field}
                >
                  <option value="">所有项目</option>
                  {projectOptions.map((p) => <option key={p} value={p}>{p}</option>)}
                </select>
              </div>
              <div>
                <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">题数</label>
                <input
                  type="number"
                  min={1}
                  max={50}
                  value={practiceCount}
                  onChange={(e) => setPracticeCount(Number(e.target.value))}
                  className={`${field} k-num`}
                />
              </div>
              <button
                type="button"
                onClick={startPractice}
                disabled={!stats || stats.total_questions === 0}
                className={`${btnPrimary} mt-2 w-full py-2.5`}
              >
                <Play className="h-4 w-4" />
                开始练习
              </button>
            </div>
          </div>

          {generateModal}
        </div>
      )
    }

    if (practiceFinished) {
      const remembered = practiceResults.filter((r) => r.score === 3).length
      const fuzzy = practiceResults.filter((r) => r.score === 2).length
      const forgot = practiceResults.filter((r) => r.score === 1).length

      return (
        <div className="mx-auto w-full max-w-[1180px] pb-16">
          {headerAndModeBar}

          <div className="k-card mx-auto mt-8 max-w-lg p-6">
            <div className="flex items-center gap-3">
              <div className="grid h-11 w-11 shrink-0 place-items-center rounded-panel bg-k-ok-soft text-k-ok">
                <Check className="h-5 w-5" />
              </div>
              <div>
                <h2 className="text-[19px] font-[650] text-k-ink">本轮练习完成</h2>
                <p className="text-[13.5px] text-k-ink4">共练习 {practiceCards.length} 道题目</p>
              </div>
            </div>

            <div className="mt-6 grid grid-cols-3 gap-3">
              <div
                className="rounded-card border px-4 py-4 text-center"
                style={{
                  background: 'var(--k-ok-soft)',
                  borderColor: 'color-mix(in srgb, var(--k-ok) 25%, transparent)',
                }}
              >
                <div className="k-num text-[28px] font-bold leading-none text-k-ok">{remembered}</div>
                <div className="mt-1.5 text-[12.5px] text-k-ink3">记得</div>
              </div>
              <div
                className="rounded-card border px-4 py-4 text-center"
                style={{
                  background: 'var(--k-amber-soft)',
                  borderColor: 'color-mix(in srgb, var(--k-amber) 25%, transparent)',
                }}
              >
                <div className="k-num text-[28px] font-bold leading-none text-k-amber-ink">{fuzzy}</div>
                <div className="mt-1.5 text-[12.5px] text-k-ink3">模糊</div>
              </div>
              <div
                className="rounded-card border px-4 py-4 text-center"
                style={{
                  background: 'var(--k-hot-soft)',
                  borderColor: 'color-mix(in srgb, var(--k-hot) 25%, transparent)',
                }}
              >
                <div className="k-num text-[28px] font-bold leading-none text-k-hot">{forgot}</div>
                <div className="mt-1.5 text-[12.5px] text-k-ink3">忘了</div>
              </div>
            </div>

            <div className="mt-6 flex justify-center gap-3">
              <button
                type="button"
                onClick={() => { setPracticeSetup(true); setPracticeResults([]) }}
                className={btn}
              >
                再来一轮
              </button>
              <button
                type="button"
                onClick={() => switchMode('browse')}
                className={btnPrimary}
              >
                返回题库
              </button>
            </div>
          </div>

          {generateModal}
        </div>
      )
    }

    // Playing phase — flip card
    const card = practiceCards[practiceIndex]
    if (!card) return null
    const categoryLabel = categories.find((c) => c.key === card.question.category)?.label || card.question.category

    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        {headerAndModeBar}

        {/* Progress strip */}
        <div className="mt-5 flex flex-wrap items-center justify-between gap-3 border-y border-k-line-strong py-3">
          <div className="flex items-center gap-3">
            <span className="k-num text-[18px] font-bold text-k-ink">
              {practiceIndex + 1} / {practiceCards.length}
            </span>
            <span className="text-[12.5px] text-k-ink4">练习进度</span>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <span
              className="k-chip"
              style={DIFFICULTY_TONE[card.question.difficulty] ?? chipVars('--k-ink-3', '--k-sunk')}
            >
              {card.question.difficulty}
            </span>
            <span className="k-chip plain" style={chipVars('--k-ink-3', '--k-sunk')}>
              {categoryLabel}
            </span>
          </div>
        </div>

        <div className="mt-3 h-1.5 w-full overflow-hidden rounded-full bg-k-sunk">
          <div
            className="h-full rounded-full bg-k-accent transition-all duration-300"
            style={{ width: `${((practiceIndex + 1) / practiceCards.length) * 100}%` }}
          />
        </div>

        {/* Flip card */}
        <article className="k-card mt-6 overflow-hidden">
          <div className="p-6">
            <h2 className="text-[20px] font-[650] leading-[1.5] text-k-ink">{card.question.title}</h2>
            <div className="mt-4 flex flex-wrap gap-1.5">
              {(Array.isArray(card.question.domain) ? card.question.domain : [card.question.domain])
                .filter(Boolean)
                .map((d) => (
                  <span key={d as string} className="k-chip plain" style={chipVars('--k-accent', '--k-accent-soft')}>
                    {d as string}
                  </span>
                ))}
              {card.question.tags.map((t) => (
                <span key={t} className="k-chip plain" style={chipVars('--k-ink-3', '--k-sunk')}>
                  #{t}
                </span>
              ))}
            </div>
            {card.question.project && (
              <div className="mt-3 text-[13px] text-k-ink4">
                关联项目：<span className="text-k-ink2">{card.question.project}</span>
              </div>
            )}
          </div>

          {!showAnswer ? (
            <button
              type="button"
              onClick={() => setShowAnswer(true)}
              className="flex w-full items-center justify-center gap-2 border-t border-k-line-soft bg-k-sunk/40 py-4 text-[14px] font-medium text-k-ink2 transition-colors hover:bg-k-sunk hover:text-k-ink"
            >
              <Eye className="h-4 w-4" />
              查看答案
            </button>
          ) : (
            <div className="border-t border-k-line-soft bg-k-sunk/30 p-6">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2 text-[13px] text-k-ink3">
                  <span className="text-k-ink4">作答框架</span>
                  <span className="k-chip plain" style={chipVars('--k-violet', '--k-violet-soft')}>
                    {card.question.answer_framework || '结构化作答'}
                  </span>
                </div>
                <button
                  type="button"
                  onClick={() => onPreviewEntry?.(card.question.id)}
                  className="inline-flex items-center gap-1 text-[13px] font-medium text-k-accent transition-opacity hover:opacity-80"
                >
                  查看完整条目详情
                  <ArrowUpRight className="h-3.5 w-3.5" />
                </button>
              </div>

              <div className="mt-5 grid grid-cols-3 gap-3">
                <button
                  type="button"
                  onClick={() => handleScore(1)}
                  style={{
                    background: 'var(--k-hot-soft)',
                    borderColor: 'color-mix(in srgb, var(--k-hot) 30%, transparent)',
                  }}
                  className="rounded-card border py-3 text-[14px] font-semibold text-k-hot transition-opacity hover:opacity-85"
                >
                  忘了
                </button>
                <button
                  type="button"
                  onClick={() => handleScore(2)}
                  style={{
                    background: 'var(--k-amber-soft)',
                    borderColor: 'color-mix(in srgb, var(--k-amber) 30%, transparent)',
                  }}
                  className="rounded-card border py-3 text-[14px] font-semibold text-k-amber-ink transition-opacity hover:opacity-85"
                >
                  模糊
                </button>
                <button
                  type="button"
                  onClick={() => handleScore(3)}
                  style={{
                    background: 'var(--k-ok-soft)',
                    borderColor: 'color-mix(in srgb, var(--k-ok) 30%, transparent)',
                  }}
                  className="rounded-card border py-3 text-[14px] font-semibold text-k-ok transition-opacity hover:opacity-85"
                >
                  记得
                </button>
              </div>
            </div>
          )}
        </article>

        {generateModal}
      </div>
    )
  }

  // === BROWSE MODE ===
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

      {/* Category Cards */}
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
                  active
                    ? 'border-k-accent bg-k-accent-soft'
                    : 'k-card k-card-hover'
                }`}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="truncate text-[14px] font-[600] text-k-ink">
                    {CATEGORY_ICONS[c.key] || '📋'} {c.label}
                  </span>
                  <span className="k-chip plain shrink-0" style={active ? chipVars('--k-accent', '--k-accent-soft') : chipVars('--k-ink-3', '--k-sunk')}>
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
                filterTag === 'mock-simulation'
                  ? 'border-k-accent bg-k-accent-soft'
                  : 'k-card k-card-hover'
              }`}
            >
              <div className="flex items-center justify-between gap-2">
                <span className="truncate text-[14px] font-[600] text-k-ink">
                  🎯 面试模拟
                </span>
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

      {/* Special topic section — only shown when mock-simulation filter is active */}
      {simulationSets.length > 0 && filterTag === 'mock-simulation' && (
        <Section
          title="专题区 · 面试模拟"
          aside="基于当前简历与关联源码仓库整理的高频大厂非算法拷打题，答案内附源码依据"
        >
          <div className="mb-3 flex justify-end">
            <button
              type="button"
              onClick={() => {
                setFilterTag(filterTag === 'mock-simulation' ? '' : 'mock-simulation')
                setPage(1)
              }}
              className={btn}
            >
              {filterTag === 'mock-simulation' ? '取消只看专题' : '只看专题'}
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

      {/* Question List */}
      <Section title="题目列表" aside={`共 ${total} 题`}>
        {/* Filters */}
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

        {/* Question Table */}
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

      {generateModal}
    </div>
  )
}

function ConfidenceBadge({ value }: { value: number | null }) {
  if (value === null || value === undefined) return <span className="text-k-ink4">—</span>
  const pct = Math.round(value * 100)
  const color = pct >= 80 ? 'text-k-ok' : pct >= 50 ? 'text-k-amber-ink' : 'text-k-hot'
  return <span className={`k-mono text-[12.5px] font-medium ${color}`}>{pct}%</span>
}
