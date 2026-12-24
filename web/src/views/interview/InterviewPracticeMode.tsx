import { useState } from 'react'
import { ArrowUpRight, Check, Eye, Play } from 'lucide-react'
import { get, post } from '../../api/client'
import { chipVars } from '../../components/k/Chip'
import { Problem, btn, btnPrimary, field } from '../../components/k/HubBits'
import type { InterviewCategoryInfo, InterviewListResponse, InterviewQuestion } from '../../types'
import { DIFFICULTY_TONE } from './interviewConstants'

interface PracticeModeProps {
  categories: InterviewCategoryInfo[]
  projectOptions: string[]
  hasQuestions: boolean
  onPreviewEntry?: (entryId: string) => void
  onExit: () => void
}

export function InterviewPracticeMode({
  categories,
  projectOptions,
  hasQuestions,
  onPreviewEntry,
  onExit,
}: PracticeModeProps) {
  const [practiceCards, setPracticeCards] = useState<InterviewQuestion[]>([])
  const [practiceIndex, setPracticeIndex] = useState(0)
  const [showAnswer, setShowAnswer] = useState(false)
  const [practiceResults, setPracticeResults] = useState<Array<{ id: string; score: number }>>([])
  const [practiceSetup, setPracticeSetup] = useState(true)
  const [practiceCategory, setPracticeCategory] = useState('')
  const [practiceProject, setPracticeProject] = useState('')
  const [practiceCount, setPracticeCount] = useState(10)
  const [error, setError] = useState('')

  const startPractice = async () => {
    const params: Record<string, string> = { page_size: String(practiceCount) }
    if (practiceCategory) params.category = practiceCategory
    if (practiceProject) params.project = practiceProject
    setError('')

    try {
      const res = await get<InterviewListResponse>('/interview/questions', params)
      if (res.items.length === 0) {
        setError('当前筛选条件下没有可练习的题目')
        return
      }
      const shuffled = [...res.items].sort(() => Math.random() - 0.5)
      setPracticeCards(shuffled)
      setPracticeIndex(0)
      setShowAnswer(false)
      setPracticeResults([])
      setPracticeSetup(false)
    } catch (err) {
      setError(err instanceof Error ? `加载练习题失败：${err.message}` : '加载练习题失败')
    }
  }

  const handleScore = async (score: number) => {
    const question = practiceCards[practiceIndex]
    if (!question) return
    const confidenceMap: Record<number, number> = { 1: 0.2, 2: 0.5, 3: 0.9 }
    const confidence = confidenceMap[score] || 0.5
    setError('')

    post('/quiz/score', { file_path: question.file_path, score: confidence }).catch((err) => {
      setError(err instanceof Error ? `评分保存失败：${err.message}` : '评分保存失败')
    })

    setPracticeResults((prev) => [...prev, { id: question.id, score }])
    if (practiceIndex < practiceCards.length - 1) {
      setPracticeIndex((i) => i + 1)
      setShowAnswer(false)
    }
  }

  const practiceFinished = practiceResults.length === practiceCards.length && practiceCards.length > 0

  if (practiceSetup) {
    return (
      <>
        {error && <div className="mt-4"><Problem message={error} onClose={() => setError('')} /></div>}
        <div className="k-card mx-auto mt-8 max-w-md p-6">
          <h2 className="text-[18px] font-[650] text-k-ink">配置翻卡练习</h2>
          <p className="mt-1 text-[13.5px] text-k-ink4">选择练习范围，翻卡后按掌握程度更新置信度</p>

          <div className="mt-5 space-y-4">
            <div>
              <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">分类</label>
              <select value={practiceCategory} onChange={(e) => setPracticeCategory(e.target.value)} className={field}>
                <option value="">所有分类</option>
                {categories.map((c) => (
                  <option key={c.key} value={c.key}>{c.label} ({c.question_count})</option>
                ))}
              </select>
            </div>
            <div>
              <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">项目</label>
              <select value={practiceProject} onChange={(e) => setPracticeProject(e.target.value)} className={field}>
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
              disabled={!hasQuestions}
              className={`${btnPrimary} mt-2 w-full py-2.5`}
            >
              <Play className="h-4 w-4" />
              开始练习
            </button>
          </div>
        </div>
      </>
    )
  }

  if (practiceFinished) {
    const remembered = practiceResults.filter((r) => r.score === 3).length
    const fuzzy = practiceResults.filter((r) => r.score === 2).length
    const forgot = practiceResults.filter((r) => r.score === 1).length

    return (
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
            style={{ background: 'var(--k-ok-soft)', borderColor: 'color-mix(in srgb, var(--k-ok) 25%, transparent)' }}
          >
            <div className="k-num text-[28px] font-bold leading-none text-k-ok">{remembered}</div>
            <div className="mt-1.5 text-[12.5px] text-k-ink3">记得</div>
          </div>
          <div
            className="rounded-card border px-4 py-4 text-center"
            style={{ background: 'var(--k-amber-soft)', borderColor: 'color-mix(in srgb, var(--k-amber) 25%, transparent)' }}
          >
            <div className="k-num text-[28px] font-bold leading-none text-k-amber-ink">{fuzzy}</div>
            <div className="mt-1.5 text-[12.5px] text-k-ink3">模糊</div>
          </div>
          <div
            className="rounded-card border px-4 py-4 text-center"
            style={{ background: 'var(--k-hot-soft)', borderColor: 'color-mix(in srgb, var(--k-hot) 25%, transparent)' }}
          >
            <div className="k-num text-[28px] font-bold leading-none text-k-hot">{forgot}</div>
            <div className="mt-1.5 text-[12.5px] text-k-ink3">忘了</div>
          </div>
        </div>

        <div className="mt-6 flex justify-center gap-3">
          <button type="button" onClick={() => { setPracticeSetup(true); setPracticeResults([]) }} className={btn}>
            再来一轮
          </button>
          <button type="button" onClick={onExit} className={btnPrimary}>
            返回题库
          </button>
        </div>
      </div>
    )
  }

  const question = practiceCards[practiceIndex]
  if (!question) return null
  const categoryLabel = categories.find((c) => c.key === question.category)?.label || question.category

  return (
    <>
      {error && <div className="mt-4"><Problem message={error} onClose={() => setError('')} /></div>}
      <div className="mt-5 flex flex-wrap items-center justify-between gap-3 border-y border-k-line-strong py-3">
        <div className="flex items-center gap-3">
          <span className="k-num text-[18px] font-bold text-k-ink">
            {practiceIndex + 1} / {practiceCards.length}
          </span>
          <span className="text-[12.5px] text-k-ink4">练习进度</span>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <span className="k-chip" style={DIFFICULTY_TONE[question.difficulty] ?? chipVars('--k-ink-3', '--k-sunk')}>
            {question.difficulty}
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

      <article className="k-card mt-6 overflow-hidden">
        <div className="p-6">
          <h2 className="text-[20px] font-[650] leading-[1.5] text-k-ink">{question.title}</h2>
          <div className="mt-4 flex flex-wrap gap-1.5">
            {(Array.isArray(question.domain) ? question.domain : [question.domain])
              .filter(Boolean)
              .map((d) => (
                <span key={d as string} className="k-chip plain" style={chipVars('--k-accent', '--k-accent-soft')}>
                  {d as string}
                </span>
              ))}
            {question.tags.map((t) => (
              <span key={t} className="k-chip plain" style={chipVars('--k-ink-3', '--k-sunk')}>
                #{t}
              </span>
            ))}
          </div>
          {question.project && (
            <div className="mt-3 text-[13px] text-k-ink4">
              关联项目：<span className="text-k-ink2">{question.project}</span>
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
                  {question.answer_framework || '结构化作答'}
                </span>
              </div>
              <button
                type="button"
                onClick={() => onPreviewEntry?.(question.id)}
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
                style={{ background: 'var(--k-hot-soft)', borderColor: 'color-mix(in srgb, var(--k-hot) 30%, transparent)' }}
                className="rounded-card border py-3 text-[14px] font-semibold text-k-hot transition-opacity hover:opacity-85"
              >
                忘了
              </button>
              <button
                type="button"
                onClick={() => handleScore(2)}
                style={{ background: 'var(--k-amber-soft)', borderColor: 'color-mix(in srgb, var(--k-amber) 30%, transparent)' }}
                className="rounded-card border py-3 text-[14px] font-semibold text-k-amber-ink transition-opacity hover:opacity-85"
              >
                模糊
              </button>
              <button
                type="button"
                onClick={() => handleScore(3)}
                style={{ background: 'var(--k-ok-soft)', borderColor: 'color-mix(in srgb, var(--k-ok) 30%, transparent)' }}
                className="rounded-card border py-3 text-[14px] font-semibold text-k-ok transition-opacity hover:opacity-85"
              >
                记得
              </button>
            </div>
          </div>
        )}
      </article>
    </>
  )
}
