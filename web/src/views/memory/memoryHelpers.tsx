import type { CSSProperties } from 'react'
import { ExternalLink, FileText } from 'lucide-react'
import { chipVars } from '../../components/k/Chip'
import { useReader } from '../../lib/library'
import type { MemoryCounts, MemoryKind } from '../../lib/memory'

export type TabKey = 'triage' | 'active' | 'hidden' | 'l0' | 'audit' | 'dreaming'

export const EMPTY_COUNTS: MemoryCounts = {
  candidate: 0,
  disputed: 0,
  active: 0,
  l0: 0,
  suppressed: 0,
  tombstoned: 0,
  stale: 0,
}

export const KIND_TONE: Record<MemoryKind, CSSProperties> = {
  preference: chipVars('--k-violet', '--k-violet-soft'),
  rule: chipVars('--k-accent', '--k-accent-soft'),
  fact: chipVars('--k-ok', '--k-ok-soft'),
}

export const STATUS_TONE: Record<string, CSSProperties> = {
  candidate: chipVars('--k-amber-ink', '--k-amber-soft'),
  disputed: chipVars('--k-hot', '--k-hot-soft'),
  active: chipVars('--k-ok', '--k-ok-soft'),
  suppressed: chipVars('--k-ink-3', '--k-line-soft'),
  superseded: chipVars('--k-ink-4', '--k-line-soft'),
  tombstoned: chipVars('--k-hot', '--k-hot-soft'),
}

export const AUDIT_TONE: Record<string, CSSProperties> = {
  add: chipVars('--k-ok', '--k-ok-soft'),
  confirm: chipVars('--k-ok', '--k-ok-soft'),
  restore: chipVars('--k-ok', '--k-ok-soft'),
  propose: chipVars('--k-amber-ink', '--k-amber-soft'),
  import: chipVars('--k-amber-ink', '--k-amber-soft'),
  extract: chipVars('--k-amber-ink', '--k-amber-soft'),
  extract_origin_attached: chipVars('--k-accent', '--k-accent-soft'),
  correct: chipVars('--k-accent', '--k-accent-soft'),
  flag_stale: chipVars('--k-amber-ink', '--k-amber-soft'),
  auto_demote_l0: chipVars('--k-amber-ink', '--k-amber-soft'),
  dream_flag_disputed: chipVars('--k-hot', '--k-hot-soft'),
  forget_soft: chipVars('--k-ink-3', '--k-line-soft'),
  forget_hard: chipVars('--k-hot', '--k-hot-soft'),
  reject: chipVars('--k-hot', '--k-hot-soft'),
  resurrection_blocked: chipVars('--k-hot', '--k-hot-soft'),
}

export const TAB_STATUS: Record<'triage' | 'active' | 'hidden', string> = {
  triage: 'candidate,disputed',
  active: 'active',
  hidden: 'suppressed,tombstoned',
}

export function EvidenceLink({ evidenceRef }: { evidenceRef: string }) {
  const { index, open } = useReader()
  const trimmed = evidenceRef.trim()
  if (!trimmed) return null

  const isExternal = /^https?:\/\//i.test(trimmed)
  if (isExternal) {
    return (
      <a
        href={trimmed}
        target="_blank"
        rel="noreferrer"
        className="inline-flex items-center gap-1 text-k-accent hover:underline"
      >
        <ExternalLink className="h-3.5 w-3.5 shrink-0" />
        <span className="truncate">{trimmed}</span>
      </a>
    )
  }

  const matched = index[trimmed]
  if (matched) {
    const [title, path] = matched
    return (
      <button
        type="button"
        onClick={() => open(path)}
        className="inline-flex items-center gap-1 text-k-accent hover:underline"
        title={path}
      >
        <FileText className="h-3.5 w-3.5 shrink-0" />
        <span className="truncate">{title || trimmed}</span>
      </button>
    )
  }

  if (trimmed.endsWith('.md')) {
    return (
      <button
        type="button"
        onClick={() => open(trimmed)}
        className="inline-flex items-center gap-1 text-k-accent hover:underline"
      >
        <FileText className="h-3.5 w-3.5 shrink-0" />
        <span className="truncate">{trimmed}</span>
      </button>
    )
  }

  return (
    <a
      href={`#read=${encodeURIComponent(trimmed)}`}
      className="inline-flex items-center gap-1 text-k-accent hover:underline"
    >
      <FileText className="h-3.5 w-3.5 shrink-0" />
      <span className="k-mono truncate">{trimmed}</span>
    </a>
  )
}

export function UnconfiguredGuide({ configError }: { configError?: string }) {
  return (
    <div className="k-callout mt-6">
      <div className="k-callout-title">尚未配置信任边界（boundaries.yaml）</div>
      {configError && <p className="text-[13.5px] text-k-hot">配置解析错误：{configError}</p>}
      <p className="text-[14px] text-k-ink2">
        原子记忆库采用 fail-closed 边界隔离。请先在知识库目录初始化 <code>.kg/memory/boundaries.yaml</code>，再通过界面或 CLI 写入第一条记忆：
      </p>
      <pre className="k-mono mt-3 overflow-x-auto rounded-tile border border-k-line bg-k-code-bg p-3 text-[12.5px] leading-[1.6] text-k-ink2">
{`mkdir -p .kg/memory && cat <<'EOF' > .kg/memory/boundaries.yaml
boundaries:
  personal:
    roots:
      - path: ~/projects
        container: true
    exportable: true
  work:
    roots:
      - path: ~/work
        container: true
    exportable: false
EOF`}
      </pre>
      <p className="mt-2 text-[13.5px] text-k-ink3">
        配置完成后刷新本页，或执行 <code className="k-mono">kg memory add "回复尽量简洁直接" --kind preference --boundary personal</code> 初始化记忆库。
      </p>
    </div>
  )
}
