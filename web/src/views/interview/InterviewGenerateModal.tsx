import { useEffect, useState } from 'react'
import { Check, Loader2, Sparkles, StopCircle, X as XIcon } from 'lucide-react'
import { chipVars } from '../../components/k/Chip'
import { Problem, btn, btnPrimary, field } from '../../components/k/HubBits'
import type { InterviewGenActions, InterviewGenState } from '../../hooks/useInterviewGenerate'
import type { InterviewCategoryInfo } from '../../types'
import { DIFFICULTY_TONE, type SkillDomainOption } from './interviewConstants'

export function InterviewGenBanner({
  genState,
  genActions,
}: {
  genState: InterviewGenState
  genActions: InterviewGenActions
}) {
  if (genState.phase === 'idle') return null

  return (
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
}

interface GenerateModalProps {
  categories: InterviewCategoryInfo[]
  skillDomains: SkillDomainOption[]
  onClose: () => void
  onStart: InterviewGenActions['start']
}

export function InterviewGenerateModal({
  categories,
  skillDomains,
  onClose,
  onStart,
}: GenerateModalProps) {
  const [genCategory, setGenCategory] = useState('')
  const [genProject, setGenProject] = useState('')
  const [genSkillDomain, setGenSkillDomain] = useState('')
  const [genFocusTopic, setGenFocusTopic] = useState('')
  const [genCount, setGenCount] = useState(5)

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [onClose])

  const handleSubmit = () => {
    onStart({
      category: genCategory || null,
      project: genProject || null,
      skill_domain: genSkillDomain || null,
      focus_topic: genFocusTopic.trim() || null,
      count: genCount,
    })
    onClose()
  }

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center p-4"
      role="dialog"
      aria-modal="true"
      aria-label="生成面试题"
    >
      <div
        className="absolute inset-0 bg-[color-mix(in_srgb,var(--k-ink)_22%,transparent)]"
        onClick={onClose}
      />
      <div
        className="k-card relative w-full max-w-md rounded-sheet p-6"
        style={{ boxShadow: 'var(--k-shadow-pop)' }}
      >
        <div className="mb-4 flex items-center justify-between">
          <h3 className="text-[18px] font-[650] text-k-ink">生成面试题</h3>
          <button
            type="button"
            onClick={onClose}
            className="rounded-full p-1.5 text-k-ink3 transition-colors hover:bg-k-sunk hover:text-k-ink"
            aria-label="关闭"
          >
            <XIcon className="h-4 w-4" />
          </button>
        </div>

        <div className="space-y-4">
          <div>
            <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">分类（留空=全部分类）</label>
            <select value={genCategory} onChange={(e) => setGenCategory(e.target.value)} className={field}>
              <option value="">所有分类（每类各生成）</option>
              {categories.map((c) => <option key={c.key} value={c.key}>{c.label}</option>)}
            </select>
          </div>
          <div>
            <label className="mb-1.5 block text-[13px] font-medium text-k-ink3">聚焦项目（可选）</label>
            <select value={genProject} onChange={(e) => setGenProject(e.target.value)} className={field}>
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
            <select value={genSkillDomain} onChange={(e) => setGenSkillDomain(e.target.value)} className={field}>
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
          <button type="button" onClick={onClose} className={btn}>取消</button>
          <button type="button" onClick={handleSubmit} className={btnPrimary}>
            <Sparkles className="h-4 w-4" />
            开始生成
          </button>
        </div>
      </div>
    </div>
  )
}
