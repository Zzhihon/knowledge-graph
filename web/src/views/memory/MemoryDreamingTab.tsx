import { useMemo, useState } from 'react'
import {
  AlertTriangle, Check, ChevronDown, ChevronUp, Clock, GitMerge, Pin, Play, Sparkles, Tag,
} from 'lucide-react'
import { chipVars } from '../../components/k/Chip'
import { Empty } from '../../components/k/Empty'
import { Section, btn, btnPrimary } from '../../components/k/HubBits'
import {
  KIND_LABEL, STATUS_LABEL,
  type BoundaryMeta, type DreamPromotionProposal, type DreamReport, type SkillProposalItem,
} from '../../lib/memory'
import { formatDateTime } from '../../lib/time'
import { KIND_TONE, STATUS_TONE } from './memoryHelpers'

interface MemoryDreamingTabProps {
  dreamReport: DreamReport | null
  skillProposals: SkillProposalItem[]
  boundaryMap: Map<string, BoundaryMeta>
  selectedBoundary: string
  selectedScope: string
  busy: boolean
  loading: boolean
  dreamRunning: 'dry' | 'apply' | null
  promotedDreamIds: Record<string, boolean>
  onRunDream: (apply: boolean) => Promise<void>
  onPromoteProposal: (proposal: DreamPromotionProposal) => Promise<void>
}

export function MemoryDreamingTab({
  dreamReport,
  skillProposals,
  boundaryMap,
  selectedBoundary,
  selectedScope,
  busy,
  loading,
  dreamRunning,
  promotedDreamIds,
  onRunDream,
  onPromoteProposal,
}: MemoryDreamingTabProps) {
  const [expandedSkillSlug, setExpandedSkillSlug] = useState<string | null>(null)

  const matchesFilter = (entry: { boundary: string; scope: string }) => {
    if (selectedBoundary && entry.boundary !== selectedBoundary) return false
    if (selectedScope && entry.scope !== selectedScope) return false
    return true
  }

  const filteredPromotions = useMemo(
    () => (dreamReport?.promotion_proposals ?? []).filter(matchesFilter),
    [dreamReport, selectedBoundary, selectedScope],
  )
  const filteredDemotions = useMemo(
    () => (dreamReport?.demotions ?? []).filter(matchesFilter),
    [dreamReport, selectedBoundary, selectedScope],
  )
  const filteredConflicts = useMemo(
    () => (dreamReport?.conflicts ?? []).filter(matchesFilter),
    [dreamReport, selectedBoundary, selectedScope],
  )
  const filteredDuplicates = useMemo(
    () => (dreamReport?.duplicates ?? []).filter(matchesFilter),
    [dreamReport, selectedBoundary, selectedScope],
  )
  const unsavedDryRunSkills = useMemo(() => {
    if (!dreamReport) return []
    const diskSlugs = new Set(skillProposals.map((s) => s.slug))
    return dreamReport.skill_proposals.filter((s) => !s.written && !diskSlugs.has(s.slug))
  }, [dreamReport, skillProposals])

  return (
    <div className="mt-6 space-y-6">
      <div className="k-card px-5 py-4">
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div>
            <h2 className="text-[16.5px] font-[650] text-k-ink">离线记忆整理（Dreaming）</h2>
            <p className="mt-1 text-[13.5px] text-k-ink3">
              保守执行过期 L0 自动降级、同边界去重与冲突标争议、L0 晋升建议（永不自动晋升）及脱敏 Skill 草案聚合。
            </p>
            {dreamReport && (
              <div className="mt-2.5 flex flex-wrap items-center gap-2 text-[12.5px] text-k-ink4">
                <span
                  className="k-chip"
                  style={
                    dreamReport.dry_run
                      ? chipVars('--k-amber-ink', '--k-amber-soft')
                      : chipVars('--k-ok', '--k-ok-soft')
                  }
                >
                  {dreamReport.dry_run ? '预演结果（未落盘）' : '已执行落盘'}
                </span>
                <span>运行时间：{formatDateTime(dreamReport.ran_at_iso, dreamReport.ran_at)}</span>
                {dreamReport.boundaries_scanned.length > 0 && (
                  <span>扫描边界：{dreamReport.boundaries_scanned.join('、')}</span>
                )}
                {selectedBoundary && (
                  <span className="text-k-accent">当前按边界 {selectedBoundary} 过滤展示</span>
                )}
              </div>
            )}
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <button type="button" className={btn} disabled={busy} onClick={() => void onRunDream(false)}>
              <Play className={`h-3.5 w-3.5 ${dreamRunning === 'dry' ? 'animate-pulse' : ''}`} />
              {dreamRunning === 'dry' ? '预演中…' : '预演 Dreaming（只读）'}
            </button>
            <button type="button" className={btnPrimary} disabled={busy} onClick={() => void onRunDream(true)}>
              <Sparkles className={`h-3.5 w-3.5 ${dreamRunning === 'apply' ? 'animate-pulse' : ''}`} />
              {dreamRunning === 'apply' ? '执行中…' : '执行 Dreaming（应用安全降级/标争议/写草案）'}
            </button>
          </div>
        </div>

        {dreamReport && (
          <div className="mt-4 grid grid-cols-2 gap-3 border-t border-k-line-soft pt-3.5 sm:grid-cols-5">
            {(
              [
                [filteredPromotions.length, 'L0 晋升建议', 'var(--k-accent)'],
                [filteredDemotions.length, '过期 L0 降级', 'var(--k-amber-ink)'],
                [filteredConflicts.length, '冲突 / 争议', 'var(--k-hot)'],
                [filteredDuplicates.length, '重复建议', 'var(--k-ink-2)'],
                [skillProposals.length + unsavedDryRunSkills.length, 'Skill 草案', 'var(--k-ok)'],
              ] as [number, string, string][]
            ).map(([count, label, color]) => (
              <div key={label} className="rounded-tile border border-k-line-soft bg-k-sunk/40 px-3 py-2">
                <div className="k-num text-[20px] font-bold leading-tight" style={{ color }}>{count}</div>
                <div className="mt-0.5 text-[12px] text-k-ink4">{label}</div>
              </div>
            ))}
          </div>
        )}

        {dreamReport && dreamReport.errors.length > 0 && (
          <div className="mt-3 rounded-tile border border-k-hot/30 bg-k-hot-soft px-3.5 py-2.5 text-[13px] text-k-hot">
            <div className="font-semibold">本次 Dreaming 出现异常：</div>
            <ul className="mt-1 list-disc pl-5">
              {dreamReport.errors.map((errMsg, idx) => (
                <li key={idx}>{errMsg}</li>
              ))}
            </ul>
          </div>
        )}
      </div>

      {!dreamReport && skillProposals.length === 0 && !loading && (
        <Empty>
          尚未运行过 Dreaming。点击上方「预演 Dreaming（只读）」可先安全预览结果，不写入数据库或文件。
        </Empty>
      )}

      {dreamReport && (
        <>
          <Section
            title="待确认 L0 晋升建议"
            aside={`共 ${filteredPromotions.length} 条（Dreaming 永不自动晋升，需人工一键确认）`}
          >
            {filteredPromotions.length === 0 ? (
              <Empty>当前没有待确认的 L0 晋升建议。</Empty>
            ) : (
              <div className="space-y-3">
                {filteredPromotions.map((p) => {
                  const bMeta = boundaryMap.get(p.boundary)
                  const allowL0 = bMeta ? bMeta.allow_l0 : true
                  const alreadyPromoted = Boolean(promotedDreamIds[p.memory_id])
                  return (
                    <article key={p.memory_id} className="k-card px-5 py-4">
                      <header className="flex flex-wrap items-center gap-1.5 text-[12.5px]">
                        <span className="k-chip" style={KIND_TONE[p.kind] ?? chipVars('--k-ink-3', '--k-line-soft')}>
                          {KIND_LABEL[p.kind] ?? p.kind}
                        </span>
                        <span className="k-chip plain" style={chipVars('--k-ink-2', '--k-sunk')}>
                          {p.boundary} · {p.scope}
                        </span>
                        {p.status && (
                          <span
                            className="k-chip plain"
                            style={STATUS_TONE[p.status] ?? chipVars('--k-ink-3', '--k-line-soft')}
                          >
                            {STATUS_LABEL[p.status as keyof typeof STATUS_LABEL] ?? p.status}
                          </span>
                        )}
                        <span className="k-chip plain" style={chipVars('--k-accent', '--k-accent-soft')}>
                          独立会话 ×{p.independent_sources}
                        </span>
                        {p.pinned && (
                          <span className="k-chip plain" style={chipVars('--k-accent', '--k-accent-soft')}>
                            <Pin className="h-3 w-3" />
                            已置顶
                          </span>
                        )}
                        <span className="k-mono ml-auto text-[12px] text-k-ink4">{p.memory_id}</span>
                      </header>

                      <p className="mt-2.5 whitespace-pre-wrap break-words text-[15px] leading-[1.7] text-k-ink">
                        {p.content}
                      </p>
                      <p className="mt-1.5 text-[12.5px] text-k-ink3">{p.reason}</p>

                      <div className="mt-3 flex flex-wrap items-center gap-2 border-t border-k-line-soft pt-3">
                        <button
                          type="button"
                          className={btnPrimary}
                          disabled={busy || !allowL0 || alreadyPromoted}
                          title={allowL0 ? '人工确认并提升至 L0 常驻层' : '该边界禁止提升到 L0'}
                          onClick={() => void onPromoteProposal(p)}
                        >
                          {alreadyPromoted ? <Check className="h-3.5 w-3.5" /> : <Sparkles className="h-3.5 w-3.5" />}
                          {alreadyPromoted ? '已晋升至 L0' : '确认并入 L0'}
                        </button>
                        {!allowL0 && (
                          <span className="text-[12.5px] text-k-amber-ink">该边界配置为禁止 L0</span>
                        )}
                      </div>
                    </article>
                  )
                })}
              </div>
            )}
          </Section>

          <Section
            title="已降级 / 待降级过期 L0"
            aside={`共 ${filteredDemotions.length} 条（仅对未置顶的过期 L0 降级为 L1，仍保留在 L1 可检索）`}
          >
            {filteredDemotions.length === 0 ? (
              <Empty>没有需要降级的过期 L0 记忆。</Empty>
            ) : (
              <div className="space-y-2.5">
                {filteredDemotions.map((d) => (
                  <article key={d.memory_id} className="k-card px-5 py-3.5">
                    <div className="flex flex-wrap items-center gap-1.5 text-[12.5px]">
                      <span
                        className="k-chip"
                        style={
                          d.applied
                            ? chipVars('--k-ok', '--k-ok-soft')
                            : chipVars('--k-amber-ink', '--k-amber-soft')
                        }
                      >
                        <Clock className="h-3 w-3" />
                        {d.applied ? '已降级 L0→L1' : '待降级（预演）'}
                      </span>
                      <span className="k-chip plain" style={chipVars('--k-ink-2', '--k-sunk')}>
                        {d.boundary} · {d.scope}
                      </span>
                      <span className="text-k-ink4">
                        复核截止：{formatDateTime(d.review_after_iso, d.review_after)}
                      </span>
                      <span className="k-mono ml-auto text-[12px] text-k-ink4">{d.memory_id}</span>
                    </div>
                    <p className="mt-2 whitespace-pre-wrap break-words text-[14.5px] leading-[1.65] text-k-ink">
                      {d.content}
                    </p>
                  </article>
                ))}
              </div>
            )}
          </Section>

          <Section
            title="重复与冲突项"
            aside={`冲突 ${filteredConflicts.length} · 重复建议 ${filteredDuplicates.length}（绝不自动删除生效记忆）`}
          >
            {filteredConflicts.length === 0 && filteredDuplicates.length === 0 ? (
              <Empty>未发现同边界内的重复或冲突记忆。</Empty>
            ) : (
              <div className="space-y-3">
                {filteredConflicts.map((c, idx) => (
                  <article
                    key={`conflict-${c.item_a_id}-${c.item_b_id}-${idx}`}
                    className="k-card px-5 py-4"
                    style={{ borderColor: 'color-mix(in srgb, var(--k-hot) 40%, transparent)' }}
                  >
                    <header className="flex flex-wrap items-center gap-1.5 text-[12.5px]">
                      <span className="k-chip" style={chipVars('--k-hot', '--k-hot-soft')}>
                        <AlertTriangle className="h-3 w-3" />
                        冲突
                      </span>
                      <span className="k-chip" style={KIND_TONE[c.kind] ?? chipVars('--k-ink-3', '--k-line-soft')}>
                        {KIND_LABEL[c.kind] ?? c.kind}
                      </span>
                      <span className="k-chip plain" style={chipVars('--k-ink-2', '--k-sunk')}>
                        {c.boundary} · {c.scope}
                      </span>
                      <span className="k-mono text-[12px] text-k-ink4">
                        相似度 {(c.similarity * 100).toFixed(1)}%
                      </span>
                      {c.flagged_id ? (
                        <span className="k-chip ml-auto" style={chipVars('--k-hot', '--k-hot-soft')}>
                          已标争议：{c.flagged_id}
                        </span>
                      ) : (
                        <span className="ml-auto text-[12px] text-k-ink4">
                          {dreamReport.dry_run ? '预演未写库' : '仅提示未变更'}
                        </span>
                      )}
                    </header>
                    <p className="mt-2 text-[13px] text-k-ink3">{c.reason}</p>
                    <div className="mt-2.5 grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                      <div className="rounded-tile border border-k-line-soft bg-k-sunk/50 px-3 py-2">
                        <div className="k-mono text-[11.5px] text-k-ink4">基线项 · {c.item_a_id}</div>
                        <p className="mt-1 whitespace-pre-wrap break-words text-[13.5px] text-k-ink">
                          {c.item_a_content}
                        </p>
                      </div>
                      <div className="rounded-tile border border-k-hot/30 bg-k-hot-soft/30 px-3 py-2">
                        <div className="k-mono text-[11.5px] text-k-hot">冲突项 · {c.item_b_id}</div>
                        <p className="mt-1 whitespace-pre-wrap break-words text-[13.5px] text-k-ink">
                          {c.item_b_content}
                        </p>
                      </div>
                    </div>
                  </article>
                ))}

                {filteredDuplicates.map((dup, idx) => (
                  <article key={`dup-${dup.keep_id}-${dup.duplicate_id}-${idx}`} className="k-card px-5 py-4">
                    <header className="flex flex-wrap items-center gap-1.5 text-[12.5px]">
                      <span className="k-chip" style={chipVars('--k-amber-ink', '--k-amber-soft')}>
                        <GitMerge className="h-3 w-3" />
                        重复建议
                      </span>
                      <span className="k-chip" style={KIND_TONE[dup.kind] ?? chipVars('--k-ink-3', '--k-line-soft')}>
                        {KIND_LABEL[dup.kind] ?? dup.kind}
                      </span>
                      <span className="k-chip plain" style={chipVars('--k-ink-2', '--k-sunk')}>
                        {dup.boundary} · {dup.scope}
                      </span>
                      <span className="k-mono ml-auto text-[12px] text-k-ink4">
                        相似度 {(dup.similarity * 100).toFixed(1)}%
                      </span>
                    </header>
                    <p className="mt-2 text-[13px] text-k-ink3">{dup.reason}</p>
                    <div className="mt-2.5 grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                      <div className="rounded-tile border border-k-line-soft bg-k-sunk/50 px-3 py-2">
                        <div className="k-mono text-[11.5px] text-k-ok">建议保留 · {dup.keep_id}</div>
                        <p className="mt-1 whitespace-pre-wrap break-words text-[13.5px] text-k-ink">
                          {dup.keep_content || dup.keep_id}
                        </p>
                      </div>
                      <div className="rounded-tile border border-k-line-soft bg-k-sunk/30 px-3 py-2">
                        <div className="k-mono text-[11.5px] text-k-ink4">疑似重复 · {dup.duplicate_id}</div>
                        <p className="mt-1 whitespace-pre-wrap break-words text-[13.5px] text-k-ink2">
                          {dup.duplicate_content || dup.duplicate_id}
                        </p>
                      </div>
                    </div>
                  </article>
                ))}
              </div>
            )}
          </Section>
        </>
      )}

      <Section
        title="Skill 草案预览"
        aside={`已落盘 ${skillProposals.length} 份${unsavedDryRunSkills.length > 0 ? ` · 预演新增 ${unsavedDryRunSkills.length} 份` : ''}（仅写入 .kg/memory/skill-proposals/，经脱敏门禁校验）`}
      >
        {skillProposals.length === 0 && unsavedDryRunSkills.length === 0 ? (
          <Empty>
            暂无生成的 Skill 草案。当 10-Experience / 03-Debug 中同主题标签累积 ≥3 篇有效条目后，运行 Dreaming 即可自动生成草案。
          </Empty>
        ) : (
          <div className="space-y-3">
            {skillProposals.map((sk) => {
              const expanded = expandedSkillSlug === sk.slug
              return (
                <article key={sk.slug} className="k-card px-5 py-4">
                  <header className="flex flex-wrap items-center gap-2 text-[12.5px]">
                    <span className="k-chip" style={chipVars('--k-ok', '--k-ok-soft')}>
                      {sk.status}
                    </span>
                    <span className="k-chip plain" style={chipVars('--k-accent', '--k-accent-soft')}>
                      <Tag className="h-3 w-3" />
                      {sk.trigger_tag}
                    </span>
                    <span className="k-mono text-[12px] text-k-ink4">{sk.path}</span>
                    {sk.updated_at_iso && (
                      <span className="ml-auto text-[12px] text-k-ink4">
                        更新 {formatDateTime(sk.updated_at_iso, sk.updated_at)}
                      </span>
                    )}
                  </header>

                  <div className="mt-2.5 flex flex-wrap items-start justify-between gap-3">
                    <div className="min-w-0 flex-1">
                      <h3 className="text-[15.5px] font-[650] text-k-ink">{sk.title}</h3>
                      {sk.description && (
                        <p className="mt-1 text-[13.5px] text-k-ink3">{sk.description}</p>
                      )}
                      {sk.source_entries.length > 0 && (
                        <div className="mt-2 flex flex-wrap items-center gap-1.5 text-[12px] text-k-ink4">
                          <span>来源条目（{sk.source_entries.length}）：</span>
                          {sk.source_entries.map((eid) => (
                            <code key={eid} className="k-mono rounded bg-k-sunk px-1.5 py-0.5 text-k-ink2">
                              {eid}
                            </code>
                          ))}
                        </div>
                      )}
                    </div>
                    <button
                      type="button"
                      className={btn}
                      onClick={() => setExpandedSkillSlug(expanded ? null : sk.slug)}
                    >
                      {expanded ? <ChevronUp className="h-3.5 w-3.5" /> : <ChevronDown className="h-3.5 w-3.5" />}
                      {expanded ? '收起 SKILL.md' : '展开查看 SKILL.md'}
                    </button>
                  </div>

                  {expanded && (
                    <pre className="k-mono mt-3 max-h-[460px] overflow-auto whitespace-pre-wrap rounded-tile border border-k-line bg-k-code-bg p-4 text-[12.5px] leading-[1.65] text-k-ink">
                      {sk.content}
                    </pre>
                  )}
                </article>
              )
            })}

            {unsavedDryRunSkills.map((sk) => (
              <article key={`dry-${sk.slug}`} className="k-card px-5 py-4 opacity-90">
                <header className="flex flex-wrap items-center gap-2 text-[12.5px]">
                  <span className="k-chip" style={chipVars('--k-amber-ink', '--k-amber-soft')}>
                    预演未落盘
                  </span>
                  <span className="k-chip plain" style={chipVars('--k-accent', '--k-accent-soft')}>
                    <Tag className="h-3 w-3" />
                    {sk.trigger_tag}
                  </span>
                  <span className="k-mono text-[12px] text-k-ink4">{sk.path}</span>
                </header>
                <h3 className="mt-2 text-[15px] font-[650] text-k-ink">{sk.title}</h3>
                <div className="mt-1.5 flex flex-wrap items-center gap-1.5 text-[12px] text-k-ink4">
                  <span>待聚合条目（{sk.entry_ids.length}）：</span>
                  {sk.entry_ids.map((eid) => (
                    <code key={eid} className="k-mono rounded bg-k-sunk px-1.5 py-0.5 text-k-ink2">
                      {eid}
                    </code>
                  ))}
                </div>
              </article>
            ))}
          </div>
        )}
      </Section>
    </div>
  )
}
