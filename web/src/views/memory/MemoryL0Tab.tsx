import { Empty } from '../../components/k/Empty'
import { Section, btn, field } from '../../components/k/HubBits'
import { KIND_LABEL, type BoundaryMeta, type L0SnapshotResponse } from '../../lib/memory'

interface MemoryL0TabProps {
  boundaries: BoundaryMeta[]
  selectedBoundary: string
  l0Boundary: string
  l0ProjectInput: string
  l0Snapshot: L0SnapshotResponse | null
  projectSlugs: string[]
  loading: boolean
  onBoundaryChange: (next: string) => void
  onProjectInputChange: (next: string) => void
  onApplyProject: (boundary: string, project: string) => void
}

export function MemoryL0Tab({
  boundaries,
  selectedBoundary,
  l0Boundary,
  l0ProjectInput,
  l0Snapshot,
  projectSlugs,
  loading,
  onBoundaryChange,
  onProjectInputChange,
  onApplyProject,
}: MemoryL0TabProps) {
  return (
    <Section
      title="L0 开场常驻预览"
      aside="只读快照（自动隐藏超过复核期的记忆，按置顶与确认时间确定性截断）"
      className="mt-6"
    >
      <div className="k-card px-5 py-4">
        <div className="flex flex-wrap items-end gap-3">
          <div>
            <label htmlFor="l0-boundary-select" className="mb-1 block text-[12.5px] text-k-ink4">预览边界</label>
            <select
              id="l0-boundary-select"
              value={l0Boundary || selectedBoundary}
              onChange={(e) => onBoundaryChange(e.target.value)}
              className={field}
              disabled={boundaries.length === 0}
            >
              {boundaries.length === 0 && <option value="">未配置边界</option>}
              {boundaries.map((b) => (
                <option key={b.name} value={b.name}>
                  {b.name}{!b.exportable ? '（不可导出）' : ''}
                </option>
              ))}
            </select>
          </div>
          <div className="min-w-[200px] flex-1">
            <label htmlFor="l0-project-input" className="mb-1 block text-[12.5px] text-k-ink4">项目作用域（可选）</label>
            <input
              id="l0-project-input"
              type="text"
              list="l0-project-options"
              value={l0ProjectInput}
              onChange={(e) => onProjectInputChange(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  onApplyProject(l0Boundary || selectedBoundary, l0ProjectInput)
                }
              }}
              placeholder="输入或选择项目 slug（如 demo-app）回车以叠加 project 级 L0"
              className={field}
            />
            <datalist id="l0-project-options">
              {projectSlugs.map((slug) => (
                <option key={slug} value={slug} />
              ))}
            </datalist>
          </div>
          <button
            type="button"
            className={btn}
            onClick={() => onApplyProject(l0Boundary || selectedBoundary, l0ProjectInput)}
            disabled={loading}
          >
            刷新预览
          </button>
        </div>

        {l0Snapshot ? (
          <div className="mt-4 space-y-4">
            <div className="flex flex-wrap items-center gap-x-5 gap-y-2 text-[13px] text-k-ink3">
              <span>边界：<b className="text-k-ink">{l0Snapshot.boundary || '—'}</b></span>
              <span>项目：<b className="text-k-ink">{l0Snapshot.project ?? '（仅边界全局）'}</b></span>
              <span>哈希：<code className="k-mono text-k-ink2">{l0Snapshot.snapshot_hash}</code></span>
              <span>
                字符预算：<b className="k-num text-k-ink">{l0Snapshot.total_chars}</b> / 2400
              </span>
            </div>

            <div className="h-1.5 w-full overflow-hidden rounded-full bg-k-sunk">
              <div
                className="h-full bg-k-accent transition-[width]"
                style={{ width: `${Math.min(100, (l0Snapshot.total_chars / 2400) * 100)}%` }}
              />
            </div>

            {l0Snapshot.rendered_text ? (
              <pre className="k-mono overflow-x-auto whitespace-pre-wrap rounded-tile border border-k-line bg-k-code-bg p-4 text-[13px] leading-[1.7] text-k-ink">
                {l0Snapshot.rendered_text}
              </pre>
            ) : (
              <Empty>当前边界/项目下没有生效中的 L0 核心记忆。</Empty>
            )}

            {(l0Snapshot.global_items.length > 0 || l0Snapshot.project_items.length > 0) && (
              <div className="grid grid-cols-1 gap-4 pt-2 sm:grid-cols-2">
                <div>
                  <h3 className="mb-2 text-[13.5px] font-[650] text-k-ink2">
                    边界全局项（{l0Snapshot.global_items.length}）
                  </h3>
                  <ul className="space-y-1.5 text-[13.5px] text-k-ink3">
                    {l0Snapshot.global_items.map((m) => (
                      <li key={m.id} className="rounded-tile border border-k-line-soft bg-k-sunk/50 px-3 py-2">
                        <span className="k-mono mr-1.5 text-[11.5px] text-k-ink4">[{KIND_LABEL[m.kind]}]</span>
                        <span className="text-k-ink">{m.content}</span>
                      </li>
                    ))}
                  </ul>
                </div>
                <div>
                  <h3 className="mb-2 text-[13.5px] font-[650] text-k-ink2">
                    项目专属项（{l0Snapshot.project_items.length}）
                  </h3>
                  {l0Snapshot.project_items.length === 0 ? (
                    <p className="text-[13px] text-k-ink4">无项目级 L0 条目</p>
                  ) : (
                    <ul className="space-y-1.5 text-[13.5px] text-k-ink3">
                      {l0Snapshot.project_items.map((m) => (
                        <li key={m.id} className="rounded-tile border border-k-line-soft bg-k-sunk/50 px-3 py-2">
                          <span className="k-mono mr-1.5 text-[11.5px] text-k-ink4">[{KIND_LABEL[m.kind]}]</span>
                          <span className="text-k-ink">{m.content}</span>
                        </li>
                      ))}
                    </ul>
                  )}
                </div>
              </div>
            )}
          </div>
        ) : (
          <Empty>载入 L0 快照中…</Empty>
        )}
      </div>
    </Section>
  )
}
