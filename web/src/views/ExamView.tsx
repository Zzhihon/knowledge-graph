import { useState, useEffect, useRef, type CSSProperties } from 'react'
import { ArrowLeft, ArrowUpRight, Timer, ChevronLeft, ChevronRight, CheckCircle2, Play } from 'lucide-react'
import { post } from '../api/client'
import Markdown from '../components/k/Markdown'
import { Problem, Section, btn, btnPrimary } from '../components/k/HubBits'
import { formatClock } from '../lib/time'
import type { ExamPaper, ScoreResult } from '../types'

type ExamState = 'setup' | 'playing' | 'review' | 'finished'

const chipVars = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

const DIFFICULTY_TONE: Record<string, CSSProperties> = {
  easy: chipVars('--k-ok', '--k-ok-soft'),
  medium: chipVars('--k-amber-ink', '--k-amber-soft'),
  hard: chipVars('--k-hot', '--k-hot-soft'),
}

interface Props {
  examData: ExamPaper | null
  onPreviewEntry?: (entryId: string) => void
  setActiveTab?: (tab: string) => void
}

export default function ExamView({ examData, onPreviewEntry, setActiveTab }: Props) {
  const [examState, setExamState] = useState<ExamState>(examData ? 'playing' : 'setup')
  const [exam, setExam] = useState<ExamPaper | null>(examData)
  const [currentIndex, setCurrentIndex] = useState(0)
  const [showSolution, setShowSolution] = useState(false)
  const [remainingSeconds, setRemainingSeconds] = useState(0)
  const [scores, setScores] = useState<Record<number, string>>({})
  const [scoreError, setScoreError] = useState('')
  const timerRef = useRef<ReturnType<typeof setInterval> | null>(null)

  // Initialize from examData prop
  useEffect(() => {
    if (examData && examData.problems.length > 0) {
      setExam(examData)
      setRemainingSeconds(examData.total_time * 60)
      setCurrentIndex(0)
      setShowSolution(false)
      setScores({})
      setExamState('playing')
    }
  }, [examData])

  // Timer
  useEffect(() => {
    if (examState === 'playing' && remainingSeconds > 0) {
      timerRef.current = setInterval(() => {
        setRemainingSeconds((prev) => {
          if (prev <= 1) {
            if (timerRef.current) clearInterval(timerRef.current)
            return 0
          }
          return prev - 1
        })
      }, 1000)
    }
    return () => {
      if (timerRef.current) clearInterval(timerRef.current)
    }
  }, [examState, remainingSeconds])

  const handleScore = async (response: 'confident' | 'partial' | 'forgot') => {
    if (!exam) return
    const problem = exam.problems[currentIndex]
    setScores((prev) => ({ ...prev, [currentIndex]: response }))
    setScoreError('')

    // Update SM-2 in background; surface failure without blocking exam flow
    post<ScoreResult>('/quiz/score', { file_path: problem.file_path, response }).catch((err) => {
      setScoreError(err instanceof Error ? `评分保存失败：${err.message}` : '评分保存失败')
    })
  }

  const handleFinish = () => {
    if (timerRef.current) clearInterval(timerRef.current)
    setExamState('finished')
  }

  const handleNext = () => {
    if (!exam) return
    setShowSolution(false)
    if (currentIndex < exam.problems.length - 1) {
      setCurrentIndex((prev) => prev + 1)
    }
  }

  const handlePrev = () => {
    setShowSolution(false)
    if (currentIndex > 0) {
      setCurrentIndex((prev) => prev - 1)
    }
  }

  const pageHeader = (
    <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
      <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">模拟面试</h1>
      <span className="text-[15px] text-k-ink3">限时算法套卷与 SM-2 复习自评</span>
      <button
        type="button"
        onClick={() => setActiveTab?.('problems')}
        className={`${btn} ml-auto`}
      >
        <ArrowLeft className="h-4 w-4" />
        返回算法题库
      </button>
    </div>
  )

  // Setup: no exam data yet
  if (examState === 'setup') {
    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        {pageHeader}

        <div className="k-card mx-auto mt-10 max-w-md px-6 py-10 text-center">
          <div className="mx-auto mb-5 grid h-14 w-14 place-items-center rounded-panel bg-k-accent-soft text-k-accent">
            <Play className="h-6 w-6" />
          </div>
          <h2 className="text-[18px] font-[650] text-k-ink">还没有进行中的套卷</h2>
          <p className="mt-2 text-[14px] text-k-ink3">
            从算法题库页面点击「模拟面试」按钮，系统会自动避开近期复习题目并生成限时套卷。
          </p>
          <div className="mt-6 flex justify-center">
            <button
              type="button"
              onClick={() => setActiveTab?.('problems')}
              className={btnPrimary}
            >
              前往算法题库
            </button>
          </div>
        </div>
      </div>
    )
  }

  // Finished state (Scorecard)
  if (examState === 'finished') {
    const confident = Object.values(scores).filter((s) => s === 'confident').length
    const partial = Object.values(scores).filter((s) => s === 'partial').length
    const forgot = Object.values(scores).filter((s) => s === 'forgot').length
    const totalCount = exam?.problems.length ?? 0

    return (
      <div className="mx-auto w-full max-w-[1180px] pb-16">
        {pageHeader}

        {/* Scorecard summary */}
        <div className="k-card mt-6 px-6 py-6">
          <div className="flex flex-wrap items-center gap-4">
            <div className="grid h-12 w-12 shrink-0 place-items-center rounded-panel bg-k-ok-soft text-k-ok">
              <CheckCircle2 className="h-6 w-6" />
            </div>
            <div>
              <h2 className="text-[19px] font-[650] text-k-ink">模拟作答完成</h2>
              <p className="mt-0.5 text-[13.5px] text-k-ink3">
                共 <span className="k-num font-medium text-k-ink">{totalCount}</span> 题，SM-2 复习间隔已自动更新
              </p>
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
              <div className="k-num text-[28px] font-bold leading-none text-k-ok">{confident}</div>
              <div className="mt-1.5 text-[12.5px] text-k-ink3">掌握</div>
            </div>
            <div
              className="rounded-card border px-4 py-4 text-center"
              style={{
                background: 'var(--k-amber-soft)',
                borderColor: 'color-mix(in srgb, var(--k-amber) 25%, transparent)',
              }}
            >
              <div className="k-num text-[28px] font-bold leading-none text-k-amber-ink">{partial}</div>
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
              <div className="mt-1.5 text-[12.5px] text-k-ink3">忘记</div>
            </div>
          </div>
        </div>

        {/* Problem review list */}
        <Section title="题目复盘" aside="点击任意题目查看完整题解">
          <div className="k-card divide-y divide-k-line-soft overflow-hidden">
            {exam?.problems.map((p, i) => (
              <button
                key={p.id}
                type="button"
                className="flex w-full items-center justify-between gap-3 px-5 py-3.5 text-left transition-colors hover:bg-k-sunk/60"
                onClick={() => onPreviewEntry?.(p.id)}
              >
                <div className="flex min-w-0 items-center gap-3">
                  <span className="k-mono w-6 shrink-0 text-[12.5px] text-k-ink4">
                    {String(i + 1).padStart(2, '0')}
                  </span>
                  <span className="truncate text-[14.5px] font-medium text-k-ink">{p.title}</span>
                  <span
                    className="k-chip shrink-0"
                    style={DIFFICULTY_TONE[p.difficulty] ?? chipVars('--k-ink-3', '--k-sunk')}
                  >
                    {p.difficulty}
                  </span>
                </div>
                <ScoreBadge score={scores[i]} />
              </button>
            ))}
          </div>
        </Section>

        <div className="mt-8 flex justify-center">
          <button
            type="button"
            onClick={() => setActiveTab?.('problems')}
            className={btnPrimary}
          >
            返回算法题库
          </button>
        </div>
      </div>
    )
  }

  // Playing state
  if (!exam || exam.problems.length === 0) return null
  const currentProblem = exam.problems[currentIndex]
  const lowTime = remainingSeconds <= 300
  const scoredCount = Object.keys(scores).length

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {pageHeader}

      {scoreError && <div className="mt-4"><Problem message={scoreError} onClose={() => setScoreError('')} /></div>}

      {/* Timer + Progress Strip */}
      <div className="mt-5 flex flex-wrap items-center justify-between gap-4 border-y border-k-line-strong py-3">
        <div className="flex flex-wrap items-center gap-6">
          <span className="inline-flex items-baseline gap-2">
            <Timer className={`h-4 w-4 self-center ${lowTime ? 'text-k-hot' : 'text-k-ink3'}`} />
            <span className={`k-mono text-[22px] font-bold leading-none ${lowTime ? 'text-k-hot' : 'text-k-ink'}`}>
              {formatClock(remainingSeconds)}
            </span>
            <span className="text-[12.5px] text-k-ink4">剩余时间</span>
          </span>
          <span className="inline-flex items-baseline gap-1.5">
            <span className="k-num text-[20px] font-bold leading-none text-k-ink">
              {currentIndex + 1}/{exam.problems.length}
            </span>
            <span className="text-[12.5px] text-k-ink4">当前题目</span>
          </span>
          <span className="inline-flex items-baseline gap-1.5">
            <span className="k-num text-[20px] font-bold leading-none text-k-ink">
              {scoredCount}/{exam.problems.length}
            </span>
            <span className="text-[12.5px] text-k-ink4">已自评</span>
          </span>
        </div>

        {/* Question quick-jump pills */}
        <div className="flex flex-wrap items-center gap-1.5" role="navigation" aria-label="题目跳转">
          {exam.problems.map((p, i) => {
            const isCurrent = i === currentIndex
            const s = scores[i]
            const toneStyle = s === 'confident'
              ? { background: 'var(--k-ok-soft)', color: 'var(--k-ok)', borderColor: 'color-mix(in srgb, var(--k-ok) 35%, transparent)' }
              : s === 'partial'
              ? { background: 'var(--k-amber-soft)', color: 'var(--k-amber-ink)', borderColor: 'color-mix(in srgb, var(--k-amber) 35%, transparent)' }
              : s === 'forgot'
              ? { background: 'var(--k-hot-soft)', color: 'var(--k-hot)', borderColor: 'color-mix(in srgb, var(--k-hot) 35%, transparent)' }
              : undefined
            return (
              <button
                key={p.id}
                type="button"
                title={`第 ${i + 1} 题：${p.title}`}
                onClick={() => { setCurrentIndex(i); setShowSolution(false) }}
                style={isCurrent ? undefined : toneStyle}
                className={`k-num grid h-8 min-w-[32px] place-items-center rounded-full border px-2 text-[12.5px] font-semibold transition-colors ${
                  isCurrent
                    ? 'border-k-accent bg-k-accent text-k-accent-contrast'
                    : s
                    ? ''
                    : 'border-k-line bg-k-surface text-k-ink3 hover:border-k-accent hover:text-k-accent'
                }`}
              >
                {i + 1}
              </button>
            )
          })}
        </div>
      </div>

      {/* Question Card */}
      <article className="k-card mt-6 overflow-hidden">
        <header className="flex flex-wrap items-center gap-2.5 border-b border-k-line-soft px-6 py-4">
          <span className="k-mono text-[13px] text-k-ink4">
            #{String(currentIndex + 1).padStart(2, '0')}
          </span>
          <h2 className="text-[19px] font-[650] text-k-ink">{currentProblem.title}</h2>
          <span
            className="k-chip"
            style={DIFFICULTY_TONE[currentProblem.difficulty] ?? chipVars('--k-ink-3', '--k-sunk')}
          >
            {currentProblem.difficulty}
          </span>
          {currentProblem.pattern.map((pat) => (
            <span
              key={pat}
              className="k-chip plain"
              style={chipVars('--k-violet', '--k-violet-soft')}
            >
              {pat}
            </span>
          ))}
          <div className="ml-auto flex items-center gap-3">
            <span className="k-mono text-[12.5px] text-k-ink4">
              ~{currentProblem.time_estimate} min
            </span>
            {onPreviewEntry && (
              <button
                type="button"
                onClick={() => onPreviewEntry(currentProblem.id)}
                className="inline-flex items-center gap-0.5 text-[13px] text-k-ink4 transition-colors hover:text-k-accent"
              >
                打开条目
                <ArrowUpRight className="h-3.5 w-3.5" />
              </button>
            )}
          </div>
        </header>

        <div className="px-6 py-5">
          <Markdown source={currentProblem.content} />
        </div>

        {/* Solution / Self-assessment panel */}
        <div className="border-t border-k-line-soft bg-k-sunk/40 px-6 py-5">
          {!showSolution ? (
            <div className="flex justify-center">
              <button
                type="button"
                onClick={() => setShowSolution(true)}
                className={`${btn} w-full max-w-sm py-2.5 font-medium`}
              >
                显示解答与自评
              </button>
            </div>
          ) : (
            <div>
              <div className="mb-3 flex items-baseline justify-between">
                <h3 className="text-[15px] font-[650] text-k-ink">自我评估</h3>
                <span className="text-[12.5px] text-k-ink4">评分将同步更新 SM-2 复习计划</span>
              </div>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                <button
                  type="button"
                  onClick={() => handleScore('forgot')}
                  style={{
                    background: 'var(--k-hot-soft)',
                    borderColor: scores[currentIndex] === 'forgot'
                      ? 'var(--k-hot)'
                      : 'color-mix(in srgb, var(--k-hot) 25%, transparent)',
                  }}
                  className="flex flex-col items-center gap-1 rounded-card border py-3.5 text-k-hot transition-all hover:opacity-90"
                >
                  <span className="text-[14.5px] font-semibold">忘了</span>
                  <span className="text-[12px] opacity-80">明天再复习</span>
                </button>
                <button
                  type="button"
                  onClick={() => handleScore('partial')}
                  style={{
                    background: 'var(--k-amber-soft)',
                    borderColor: scores[currentIndex] === 'partial'
                      ? 'var(--k-amber)'
                      : 'color-mix(in srgb, var(--k-amber) 25%, transparent)',
                  }}
                  className="flex flex-col items-center gap-1 rounded-card border py-3.5 text-k-amber-ink transition-all hover:opacity-90"
                >
                  <span className="text-[14.5px] font-semibold">模糊</span>
                  <span className="text-[12px] opacity-80">7 天后复习</span>
                </button>
                <button
                  type="button"
                  onClick={() => handleScore('confident')}
                  style={{
                    background: 'var(--k-ok-soft)',
                    borderColor: scores[currentIndex] === 'confident'
                      ? 'var(--k-ok)'
                      : 'color-mix(in srgb, var(--k-ok) 25%, transparent)',
                  }}
                  className="flex flex-col items-center gap-1 rounded-card border py-3.5 text-k-ok transition-all hover:opacity-90"
                >
                  <span className="text-[14.5px] font-semibold">记得</span>
                  <span className="text-[12px] opacity-80">30 天后复习</span>
                </button>
              </div>
            </div>
          )}
        </div>
      </article>

      {/* Navigation Bar */}
      <div className="mt-5 flex flex-wrap items-center justify-between gap-3">
        <button
          type="button"
          onClick={handlePrev}
          disabled={currentIndex === 0}
          className={btn}
        >
          <ChevronLeft className="h-4 w-4" />
          上一题
        </button>

        <button
          type="button"
          onClick={handleFinish}
          className={btnPrimary}
        >
          完成作答
        </button>

        <button
          type="button"
          onClick={handleNext}
          disabled={currentIndex >= exam.problems.length - 1}
          className={btn}
        >
          下一题
          <ChevronRight className="h-4 w-4" />
        </button>
      </div>
    </div>
  )
}

function ScoreBadge({ score }: { score?: string }) {
  if (!score) {
    return (
      <span className="k-chip plain" style={chipVars('--k-ink-4', '--k-sunk')}>
        未评
      </span>
    )
  }
  const map: Record<string, { label: string; style: CSSProperties }> = {
    confident: { label: '掌握', style: chipVars('--k-ok', '--k-ok-soft') },
    partial: { label: '模糊', style: chipVars('--k-amber-ink', '--k-amber-soft') },
    forgot: { label: '忘记', style: chipVars('--k-hot', '--k-hot-soft') },
  }
  const info = map[score]
  if (!info) return null
  return <span className="k-chip" style={info.style}>{info.label}</span>
}
