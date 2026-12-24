import { useState, type CSSProperties } from 'react'
import { Play, CheckCircle2, BookOpen, Eye, RotateCcw, Loader2 } from 'lucide-react'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { Problem, btn, btnPrimary, field } from '../components/k/HubBits'
import { get, post } from '../api/client'
import type { QuizEntry, ScoreResult } from '../types'

type QuizState = 'setup' | 'loading' | 'playing' | 'finished'

interface Props {
  onPreviewEntry?: (entryId: string) => void
}

const tone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

const DOMAIN_LABELS: Record<string, string> = {
  all: '全量域',
  algorithm: '算法',
  golang: 'Golang',
}

export default function QuizView({ onPreviewEntry }: Props) {
  const [quizState, setQuizState] = useState<QuizState>('setup')
  const [cards, setCards] = useState<QuizEntry[]>([])
  const [currentIndex, setCurrentIndex] = useState(0)
  const [isFlipped, setIsFlipped] = useState(false)
  const [domain, setDomain] = useState('algorithm')
  const [count, setCount] = useState(5)
  const [scored, setScored] = useState({ confident: 0, partial: 0, forgot: 0 })
  const [error, setError] = useState<string | null>(null)

  const startQuiz = async () => {
    setQuizState('loading')
    setError(null)
    try {
      const params: Record<string, string> = { count: String(count) }
      if (domain !== 'all') params.domain = domain
      const entries = await get<QuizEntry[]>('/quiz/entries', params)
      if (entries.length === 0) {
        setCards([])
        setScored({ confident: 0, partial: 0, forgot: 0 })
        setQuizState('finished')
        return
      }
      setCards(entries)
      setCurrentIndex(0)
      setIsFlipped(false)
      setScored({ confident: 0, partial: 0, forgot: 0 })
      setQuizState('playing')
    } catch (err) {
      setError(err instanceof Error ? err.message : '无法加载测验题目，请检查后端服务')
      setQuizState('setup')
    }
  }

  const handleScore = async (response: 'confident' | 'partial' | 'forgot') => {
    const card = cards[currentIndex]
    setError(null)
    // Non-blocking SM-2 score update; surface failure without blocking quiz progression
    post<ScoreResult>('/quiz/score', { file_path: card.file_path, response }).catch((err) => {
      setError(err instanceof Error ? `评分保存失败：${err.message}` : '评分保存失败')
    })

    setScored((prev) => ({ ...prev, [response]: prev[response] + 1 }))
    setIsFlipped(false)
    if (currentIndex < cards.length - 1) {
      setCurrentIndex((prev) => prev + 1)
    } else {
      setQuizState('finished')
    }
  }

  const currentCard = cards[currentIndex]
  const progressPct = cards.length > 0 ? Math.round(((currentIndex + 1) / cards.length) * 100) : 0

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Unified Header */}
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">间隔测验</h1>
        <span className="text-[15px] text-k-ink3">基于 SM-2 间隔重复算法的主动回忆自测</span>
        {quizState === 'playing' && (
          <div className="ml-auto flex items-center gap-3">
            <span className="k-num text-[13.5px] text-k-ink3">
              第 <strong className="font-semibold text-k-ink">{currentIndex + 1}</strong> / {cards.length} 题
            </span>
            <button
              onClick={() => {
                setQuizState('setup')
                setIsFlipped(false)
              }}
              className={btn}
            >
              返回配置
            </button>
          </div>
        )}
      </div>

      {error && quizState !== 'setup' && quizState !== 'loading' && (
        <div className="mt-4"><Problem message={error} onClose={() => setError(null)} /></div>
      )}

      {/* Setup / Filter Bar */}
      {(quizState === 'setup' || quizState === 'loading') && (
        <div className="mt-5 space-y-4">
          {error && <Problem message={error} onClose={() => setError(null)} />}

          <div className="k-card px-5 py-5 sm:px-6 sm:py-6">
            <div className="flex flex-wrap items-baseline justify-between gap-2">
              <h2 className="text-[17px] font-[650] text-k-ink">配置测验任务</h2>
              <span className="k-mono rounded-mark bg-k-sunk px-2 py-0.5 text-[12px] text-k-ink4">
                kg quiz --domain {domain} --count {count}
              </span>
            </div>

            <div className="mt-5 flex flex-wrap items-end gap-4">
              <div className="w-full sm:w-[220px]">
                <label htmlFor="quiz-domain" className="mb-1.5 block text-[12.5px] font-medium text-k-ink3">
                  选择知识域
                </label>
                <select
                  id="quiz-domain"
                  value={domain}
                  onChange={(e) => setDomain(e.target.value)}
                  disabled={quizState === 'loading'}
                  className={field}
                >
                  <option value="all">全量域 (All)</option>
                  <option value="algorithm">算法 (Algorithm)</option>
                  <option value="golang">Golang</option>
                </select>
              </div>

              <div className="w-[140px]">
                <label htmlFor="quiz-count" className="mb-1.5 block text-[12.5px] font-medium text-k-ink3">
                  抽取题目数量
                </label>
                <input
                  id="quiz-count"
                  type="number"
                  min={1}
                  max={50}
                  value={count}
                  onChange={(e) => setCount(Math.max(1, Number(e.target.value) || 1))}
                  disabled={quizState === 'loading'}
                  className={field}
                />
              </div>

              <div className="flex flex-col">
                <span className="mb-1.5 text-[12.5px] font-medium text-k-ink3">常用题量</span>
                <div className="k-seg" role="group" aria-label="快捷题目数量">
                  {[3, 5, 10].map((n) => (
                    <button
                      key={n}
                      type="button"
                      aria-pressed={count === n}
                      disabled={quizState === 'loading'}
                      onClick={() => setCount(n)}
                      className="!px-3.5 !py-1 !text-[13.5px]"
                    >
                      {n} 题
                    </button>
                  ))}
                </div>
              </div>

              <div className="ml-auto">
                <button
                  onClick={startQuiz}
                  disabled={quizState === 'loading'}
                  className={btnPrimary}
                >
                  {quizState === 'loading' ? (
                    <>
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      加载中…
                    </>
                  ) : (
                    <>
                      <Play className="h-3.5 w-3.5" />
                      开始测验
                    </>
                  )}
                </button>
              </div>
            </div>

            <div className="mt-5 flex flex-wrap items-center gap-2 border-t border-k-line-soft pt-4 text-[12.5px] text-k-ink4">
              <span className="mr-1">SM-2 评分规则：</span>
              <span className="k-chip" style={tone('--k-hot', '--k-hot-soft')}>
                忘了 · 明天再复习
              </span>
              <span className="k-chip" style={tone('--k-amber-ink', '--k-amber-soft')}>
                模糊 · 7 天后复习
              </span>
              <span className="k-chip" style={tone('--k-ok', '--k-ok-soft')}>
                记得 · 30 天后复习
              </span>
            </div>
          </div>
        </div>
      )}

      {/* Active Quiz Card */}
      {quizState === 'playing' && currentCard && (
        <div className="mt-5">
          {/* Progress strip */}
          <div className="flex flex-wrap items-center justify-between gap-2 text-[13px] text-k-ink4">
            <div className="flex items-center gap-2">
              <span className="k-mono rounded-mark bg-k-sunk px-2 py-0.5 text-[12px] text-k-ink4">
                kg quiz -i
              </span>
              <span>{DOMAIN_LABELS[domain] ?? domain}</span>
            </div>
            <span className="k-num">
              进度 {currentIndex + 1} / {cards.length}（{progressPct}%）
            </span>
          </div>
          <div className="mt-2 h-1.5 w-full overflow-hidden rounded-full bg-k-sunk">
            <div
              className="h-full rounded-full bg-k-accent transition-all duration-300"
              style={{ width: `${progressPct}%` }}
            />
          </div>

          {/* Card */}
          <article className="k-card mt-5 overflow-hidden">
            {/* Metadata header */}
            <header className="flex flex-wrap items-center gap-2 border-b border-k-line-soft px-5 py-3.5 sm:px-7">
              <span className="k-chip" style={tone('--k-accent', '--k-accent-soft')}>
                {currentCard.layer}
              </span>
              {currentCard.confidence !== null && (
                <span className="k-chip plain" style={tone('--k-ink-3', '--k-sunk')}>
                  置信度 {Math.round(currentCard.confidence * 100)}%
                </span>
              )}
              {currentCard.tags.map((t) => (
                <span key={t} className="k-chip plain" style={tone('--k-ink-3', '--k-sunk')}>
                  #{t}
                </span>
              ))}
              {onPreviewEntry && (
                <button
                  onClick={() => onPreviewEntry(currentCard.id)}
                  className={`${btn} ml-auto`}
                >
                  <BookOpen className="h-3.5 w-3.5" />
                  查看原文
                </button>
              )}
            </header>

            {/* Question prompt */}
            <div className="px-5 py-7 sm:px-8">
              <div className="text-[12px] font-semibold tracking-[0.04em] text-k-ink4">题目</div>
              <div className="k-prose mt-3">
                <Markdown remarkPlugins={[remarkGfm]}>
                  {currentCard.question || currentCard.title}
                </Markdown>
              </div>
            </div>

            {/* Reveal control OR revealed answer + SM-2 rating */}
            {!isFlipped ? (
              <div className="flex flex-wrap items-center justify-between gap-3 border-t border-k-line-soft bg-k-sunk px-5 py-4 sm:px-8">
                <span className="text-[13px] text-k-ink4">先独立回忆要点，再展开参考答案进行自评</span>
                <button onClick={() => setIsFlipped(true)} className={btnPrimary}>
                  <Eye className="h-3.5 w-3.5" />
                  显示答案
                </button>
              </div>
            ) : (
              <>
                <div className="border-t border-k-line bg-k-bg px-5 py-6 sm:px-8">
                  <div className="flex flex-wrap items-center gap-2.5">
                    <span className="k-chip" style={tone('--k-ok', '--k-ok-soft')}>
                      参考答案
                    </span>
                    <h3 className="text-[15.5px] font-[650] text-k-ink">{currentCard.title}</h3>
                  </div>
                  <div className="k-prose mt-4">
                    <Markdown remarkPlugins={[remarkGfm]}>{currentCard.answer}</Markdown>
                  </div>
                </div>

                <div className="border-t border-k-line-soft bg-k-surface px-5 py-5 sm:px-8">
                  <div className="mb-3 text-[13px] text-k-ink4">
                    根据回忆情况评分，系统将通过 SM-2 算法自动更新下次复习日期：
                  </div>
                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                    <button
                      onClick={() => handleScore('forgot')}
                      className="flex flex-col items-center gap-1 rounded-tile border px-4 py-3 text-center transition-opacity hover:opacity-85"
                      style={{
                        background: 'var(--k-hot-soft)',
                        borderColor: 'color-mix(in srgb, var(--k-hot) 28%, transparent)',
                      }}
                    >
                      <span className="text-[14px] font-semibold text-k-hot">忘了 (Forgot)</span>
                      <span className="text-[12px] text-k-ink3">明天再复习</span>
                    </button>

                    <button
                      onClick={() => handleScore('partial')}
                      className="flex flex-col items-center gap-1 rounded-tile border px-4 py-3 text-center transition-opacity hover:opacity-85"
                      style={{
                        background: 'var(--k-amber-soft)',
                        borderColor: 'color-mix(in srgb, var(--k-amber) 32%, transparent)',
                      }}
                    >
                      <span className="text-[14px] font-semibold text-k-amber-ink">模糊 (Partial)</span>
                      <span className="text-[12px] text-k-ink3">7 天后复习</span>
                    </button>

                    <button
                      onClick={() => handleScore('confident')}
                      className="flex flex-col items-center gap-1 rounded-tile border px-4 py-3 text-center transition-opacity hover:opacity-85"
                      style={{
                        background: 'var(--k-ok-soft)',
                        borderColor: 'color-mix(in srgb, var(--k-ok) 30%, transparent)',
                      }}
                    >
                      <span className="text-[14px] font-semibold text-k-ok">记得 (Confident)</span>
                      <span className="text-[12px] text-k-ink3">30 天后复习</span>
                    </button>
                  </div>
                </div>
              </>
            )}
          </article>
        </div>
      )}

      {/* Completion Summary */}
      {quizState === 'finished' && (
        <div className="k-card mt-6 max-w-[680px] px-6 py-7 sm:px-8">
          <div className="flex items-start gap-4">
            <div
              className="flex h-11 w-11 shrink-0 items-center justify-center rounded-full border"
              style={{
                background: 'var(--k-ok-soft)',
                borderColor: 'color-mix(in srgb, var(--k-ok) 30%, transparent)',
              }}
            >
              <CheckCircle2 className="h-5 w-5 text-k-ok" />
            </div>
            <div className="min-w-0">
              <h2 className="text-[21px] font-[650] text-k-ink">
                {cards.length === 0 ? '暂无待复习题目' : '测验完成'}
              </h2>
              <p className="mt-1 text-[14px] text-k-ink3">
                {cards.length === 0
                  ? '当前知识域下暂时没有待复习条目，可返回切换筛选范围。'
                  : '复习间隔已根据 SM-2 算法自动更新至 Markdown 元数据中。'}
              </p>
            </div>
          </div>

          {cards.length > 0 && (
            <div className="mt-6 grid grid-cols-3 gap-x-6 gap-y-3 border-y border-k-line-strong py-3.5 sm:flex sm:flex-wrap sm:items-baseline">
              {([
                [scored.confident, '记得', 'var(--k-ok)'],
                [scored.partial, '模糊', 'var(--k-amber-ink)'],
                [scored.forgot, '忘了', scored.forgot > 0 ? 'var(--k-hot)' : undefined],
                [cards.length, '总题数', undefined],
              ] as [number, string, string?][]).map(([val, label, color]) => (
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
            </div>
          )}

          <div className="mt-6 flex flex-wrap items-center gap-2.5">
            <button
              onClick={() => {
                setQuizState('setup')
                setCurrentIndex(0)
              }}
              className={btn}
            >
              返回配置页
            </button>
            {cards.length > 0 && (
              <button onClick={startQuiz} className={btnPrimary}>
                <RotateCcw className="h-3.5 w-3.5" />
                再来一轮
              </button>
            )}
          </div>
        </div>
      )}
    </div>
  )
}
