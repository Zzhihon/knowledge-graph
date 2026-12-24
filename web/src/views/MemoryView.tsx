// 记忆审核: local-only triage, correction, forgetting, L0 preview and audit trail for atomic memories.
import { useCallback, useEffect, useMemo, useState, type CSSProperties, type FormEvent } from 'react'
import {
  AlertTriangle,
  Ban,
  Check,
  ChevronDown,
  ChevronUp,
  Clock,
  ExternalLink,
  EyeOff,
  FileText,
  GitMerge,
  Pencil,
  Pin,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Search,
  ShieldAlert,
  Sparkles,
  Tag,
  Trash2,
  X,
} from 'lucide-react'
import {
  AUDIT_ACTION_LABEL,
  KIND_LABEL,
  SOURCE_LABEL,
  STATUS_LABEL,
  addMemory,
  confirmMemory,
  correctMemory,
  fetchDreamLatest,
  fetchL0Preview,
  fetchMemoryAudit,
  fetchMemoryItems,
  fetchSkillProposals,
  forgetMemory,
  rejectMemory,
  restoreMemory,
  runDream,
  type BoundaryMeta,
  type DreamPromotionProposal,
  type DreamReport,
  type L0SnapshotResponse,
  type MemoryAuditEvent,
  type MemoryCounts,
  type MemoryItem,
  type MemoryKind,
  type ScopeFacet,
  type SkillProposalItem,
} from '../lib/memory'
import { useReader } from '../lib/library'
import { formatDateTime } from '../lib/time'
import { Problem, Section, btn, btnPrimary, field } from '../components/k/HubBits'
import { Empty } from '../components/k/Empty'

type TabKey = 'triage' | 'active' | 'hidden' | 'l0' | 'audit' | 'dreaming'

const EMPTY_COUNTS: MemoryCounts = {
  candidate: 0,
  disputed: 0,
  active: 0,
  l0: 0,
  suppressed: 0,
  tombstoned: 0,
  stale: 0,
}

const chipTone = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

const KIND_TONE: Record<MemoryKind, CSSProperties> = {
  preference: chipTone('--k-violet', '--k-violet-soft'),
  rule: chipTone('--k-accent', '--k-accent-soft'),
  fact: chipTone('--k-ok', '--k-ok-soft'),
}

const STATUS_TONE: Record<string, CSSProperties> = {
  candidate: chipTone('--k-amber-ink', '--k-amber-soft'),
  disputed: chipTone('--k-hot', '--k-hot-soft'),
  active: chipTone('--k-ok', '--k-ok-soft'),
  suppressed: chipTone('--k-ink-3', '--k-line-soft'),
  superseded: chipTone('--k-ink-4', '--k-line-soft'),
  tombstoned: chipTone('--k-hot', '--k-hot-soft'),
}

const AUDIT_TONE: Record<string, CSSProperties> = {
  add: chipTone('--k-ok', '--k-ok-soft'),
  confirm: chipTone('--k-ok', '--k-ok-soft'),
  restore: chipTone('--k-ok', '--k-ok-soft'),
  propose: chipTone('--k-amber-ink', '--k-amber-soft'),
  import: chipTone('--k-amber-ink', '--k-amber-soft'),
  extract: chipTone('--k-amber-ink', '--k-amber-soft'),
  extract_origin_attached: chipTone('--k-accent', '--k-accent-soft'),
  correct: chipTone('--k-accent', '--k-accent-soft'),
  flag_stale: chipTone('--k-amber-ink', '--k-amber-soft'),
  auto_demote_l0: chipTone('--k-amber-ink', '--k-amber-soft'),
  dream_flag_disputed: chipTone('--k-hot', '--k-hot-soft'),
  forget_soft: chipTone('--k-ink-3', '--k-line-soft'),
  forget_hard: chipTone('--k-hot', '--k-hot-soft'),
  reject: chipTone('--k-hot', '--k-hot-soft'),
  resurrection_blocked: chipTone('--k-hot', '--k-hot-soft'),
}

const TAB_STATUS: Record<'triage' | 'active' | 'hidden', string> = {
  triage: 'candidate,disputed',
  active: 'active',
  hidden: 'suppressed,tombstoned',
}

function EvidenceLink({ evidenceRef }: { evidenceRef: string }) {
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

function UnconfiguredGuide({ configError }: { configError?: string }) {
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

interface AddFormProps {
  boundaries: BoundaryMeta[]
  defaultBoundary: string
  busy: boolean
  onCancel: () => void
  onSubmit: (payload: {
    content: string
    kind: MemoryKind
    boundary: string
    scope: string
    canonical_key: string
    promote_l0: boolean
    pinned: boolean
  }) => Promise<boolean>
}

function AddMemoryForm({ boundaries, defaultBoundary, busy, onCancel, onSubmit }: AddFormProps) {
  const writableBoundaries = useMemo(
    () => boundaries.filter((b) => b.allow_write),
    [boundaries],
  )
  const initialBoundary = useMemo(() => {
    if (defaultBoundary && writableBoundaries.some((b) => b.name === defaultBoundary)) {
      return defaultBoundary
    }
    return writableBoundaries[0]?.name ?? ''
  }, [defaultBoundary, writableBoundaries])

  const [content, setContent] = useState('')
  const [kind, setKind] = useState<MemoryKind>('preference')
  const [boundary, setBoundary] = useState(initialBoundary)
  const [scope, setScope] = useState('')
  const [canonicalKey, setCanonicalKey] = useState('')
  const [promoteL0, setPromoteL0] = useState(false)
  const [pinned, setPinned] = useState(false)

  useEffect(() => {
    if (!boundary && initialBoundary) setBoundary(initialBoundary)
  }, [boundary, initialBoundary])

  const selectedMeta = writableBoundaries.find((b) => b.name === boundary)
  const allowL0 = selectedMeta ? selectedMeta.allow_l0 : true

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault()
    if (!content.trim() || !boundary) return
    const ok = await onSubmit({
      content: content.trim(),
      kind,
      boundary,
      scope: scope.trim(),
      canonical_key: canonicalKey.trim(),
      promote_l0: allowL0 ? promoteL0 : false,
      pinned,
    })
    if (ok) {
      setContent('')
      setScope('')
      setCanonicalKey('')
      setPromoteL0(false)
      setPinned(false)
    }
  }

  return (
    <form onSubmit={handleSubmit} className="k-card mt-5 px-5 py-4">
      <div className="flex items-center justify-between gap-2">
        <h2 className="text-[16px] font-[650] text-k-ink">新增原子记忆（人工直接生效）</h2>
        <button type="button" onClick={onCancel} className="rounded-full p-1 text-k-ink4 hover:bg-k-sunk hover:text-k-ink" aria-label="收起表单">
          <X className="h-4 w-4" />
        </button>
      </div>

      {writableBoundaries.length === 0 ? (
        <p className="mt-3 text-[13.5px] text-k-ink3">当前没有允许写入的边界，请先配置 <code>.kg/memory/boundaries.yaml</code>。</p>
      ) : (
        <div className="mt-3 space-y-3">
          <div>
            <div className="mb-1 flex items-center justify-between text-[12.5px] text-k-ink4">
              <label htmlFor="memory-new-content">记忆内容</label>
              <span className="k-mono">{content.length} / 600</span>
            </div>
            <textarea
              id="memory-new-content"
              rows={3}
              maxLength={600}
              required
              value={content}
              onChange={(e) => setContent(e.target.value)}
              placeholder="写一句清晰、可执行的原子偏好、规则或事实（严禁包含密钥、密码或内网地址）"
              className={field}
            />
          </div>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div>
              <label htmlFor="memory-new-kind" className="mb-1 block text-[12.5px] text-k-ink4">类型</label>
              <select
                id="memory-new-kind"
                value={kind}
                onChange={(e) => setKind(e.target.value as MemoryKind)}
                className={field}
              >
                <option value="preference">偏好（preference）</option>
                <option value="rule">规则（rule）</option>
                <option value="fact">事实（fact）</option>
              </select>
            </div>
            <div>
              <label htmlFor="memory-new-boundary" className="mb-1 block text-[12.5px] text-k-ink4">信任边界</label>
              <select
                id="memory-new-boundary"
                value={boundary}
                onChange={(e) => {
                  const next = e.target.value
                  setBoundary(next)
                  const meta = writableBoundaries.find((b) => b.name === next)
                  if (meta && !meta.allow_l0) setPromoteL0(false)
                }}
                className={field}
              >
                {writableBoundaries.map((b) => (
                  <option key={b.name} value={b.name}>
                    {b.name}{!b.exportable ? '（不可导出）' : ''}
                  </option>
                ))}
              </select>
            </div>
            <div>
              <label htmlFor="memory-new-scope" className="mb-1 block text-[12.5px] text-k-ink4">作用域（可选）</label>
              <input
                id="memory-new-scope"
                type="text"
                value={scope}
                onChange={(e) => setScope(e.target.value)}
                placeholder={`默认 boundary:${boundary || 'personal'}`}
                className={field}
              />
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-x-5 gap-y-2 pt-1">
            <div className="min-w-[200px] flex-1">
              <input
                type="text"
                value={canonicalKey}
                onChange={(e) => setCanonicalKey(e.target.value)}
                placeholder="规范键 canonical_key（可选，如 coding.style）"
                aria-label="规范键"
                className={field}
              />
            </div>
            <label className={`inline-flex items-center gap-2 text-[13.5px] ${allowL0 ? 'text-k-ink2' : 'text-k-ink4 opacity-60'}`}>
              <input
                type="checkbox"
                checked={allowL0 && promoteL0}
                disabled={!allowL0}
                onChange={(e) => setPromoteL0(e.target.checked)}
              />
              直接加入 L0 常驻层
            </label>
            <label className="inline-flex items-center gap-2 text-[13.5px] text-k-ink2">
              <input
                type="checkbox"
                checked={pinned}
                onChange={(e) => setPinned(e.target.checked)}
              />
              L0 置顶
            </label>
            <div className="ml-auto flex items-center gap-2">
              <button type="button" className={btn} onClick={onCancel} disabled={busy}>取消</button>
              <button type="submit" className={btnPrimary} disabled={busy || !content.trim() || !boundary}>
                <Check className="h-4 w-4" />
                写入生效
              </button>
            </div>
          </div>
        </div>
      )}
    </form>
  )
}

interface MemoryCardProps {
  item: MemoryItem
  boundaryMeta?: BoundaryMeta
  busy: boolean
  nowSec: number
  onSelectScope?: (boundary: string, scope: string) => void
  onConfirm: (item: MemoryItem, promoteL0: boolean) => Promise<void>
  onReject: (item: MemoryItem, reason: string) => Promise<void>
  onCorrect: (item: MemoryItem, content: string, validFrom?: string, validUntil?: string) => Promise<boolean>
  onForget: (item: MemoryItem, hard: boolean, reason: string) => Promise<void>
  onRestore: (item: MemoryItem) => Promise<void>
}

function MemoryCard({
  item,
  boundaryMeta,
  busy,
  nowSec,
  onSelectScope,
  onConfirm,
  onReject,
  onCorrect,
  onForget,
  onRestore,
}: MemoryCardProps) {
  const [editing, setEditing] = useState(false)
  const [draftContent, setDraftContent] = useState(item.content)
  const [draftFrom, setDraftFrom] = useState(item.valid_from ?? '')
  const [draftUntil, setDraftUntil] = useState(item.valid_until ?? '')

  const [rejecting, setRejecting] = useState(false)
  const [rejectReason, setRejectReason] = useState('')

  const [forgetting, setForgetting] = useState<'soft' | 'hard' | null>(null)
  const [forgetReason, setForgetReason] = useState('')

  const nonExportable = boundaryMeta ? !boundaryMeta.exportable : false
  const allowL0 = boundaryMeta ? boundaryMeta.allow_l0 : true
  const isTriage = item.status === 'candidate' || item.status === 'disputed'
  const isActive = item.status === 'active'
  const isSuppressed = item.status === 'suppressed'
  const restoreExpired = isSuppressed && item.restorable_until !== null && nowSec > item.restorable_until

  const openEditor = () => {
    setDraftContent(item.content)
    setDraftFrom(item.valid_from ?? '')
    setDraftUntil(item.valid_until ?? '')
    setForgetting(null)
    setEditing(true)
  }

  const submitCorrect = async (e: FormEvent) => {
    e.preventDefault()
    if (!draftContent.trim()) return
    const ok = await onCorrect(
      item,
      draftContent.trim(),
      draftFrom.trim() || undefined,
      draftUntil.trim() || undefined,
    )
    if (ok) setEditing(false)
  }

  const submitReject = async (e: FormEvent) => {
    e.preventDefault()
    await onReject(item, rejectReason.trim())
    setRejecting(false)
    setRejectReason('')
  }

  const submitForget = async (e: FormEvent) => {
    e.preventDefault()
    if (!forgetting) return
    await onForget(item, forgetting === 'hard', forgetReason.trim())
    setForgetting(null)
    setForgetReason('')
  }

  return (
    <article
      className="k-card px-5 py-4"
      style={
        item.status === 'disputed'
          ? { borderColor: 'color-mix(in srgb, var(--k-hot) 45%, transparent)' }
          : item.stale && isActive
            ? { borderColor: 'color-mix(in srgb, var(--k-amber) 50%, transparent)' }
            : undefined
      }
    >
      <header className="flex flex-wrap items-center gap-1.5 text-[12.5px]">
        <span className="k-chip" style={KIND_TONE[item.kind]}>{KIND_LABEL[item.kind] ?? item.kind}</span>
        <span
          className={`k-chip ${item.tier === 'L0' ? '' : 'plain'}`}
          style={
            item.tier === 'L0'
              ? chipTone('--k-accent', '--k-accent-soft')
              : chipTone('--k-ink-3', '--k-line-soft')
          }
        >
          {item.tier}
        </span>
        {!isActive && (
          <span className="k-chip" style={STATUS_TONE[item.status] ?? chipTone('--k-ink-3', '--k-line-soft')}>
            {STATUS_LABEL[item.status] ?? item.status}
          </span>
        )}
        {onSelectScope ? (
          <button
            type="button"
            onClick={() => onSelectScope(item.boundary, item.scope)}
            className="k-chip plain cursor-pointer transition-opacity hover:opacity-80"
            style={chipTone('--k-ink-2', '--k-sunk')}
            title={`点击按 ${item.scope} 筛选`}
          >
            {item.boundary} · {item.scope}
          </button>
        ) : (
          <span className="k-chip plain" style={chipTone('--k-ink-2', '--k-sunk')}>
            {item.boundary} · {item.scope}
          </span>
        )}
        {nonExportable && (
          <span
            className="k-chip plain"
            style={chipTone('--k-amber-ink', '--k-amber-soft')}
            title="该边界配置为 exportable=false，不会导出到公共视图"
          >
            <ShieldAlert className="h-3 w-3" />
            不可导出
          </span>
        )}
        <span className="k-chip plain" style={chipTone('--k-ink-3', '--k-line-soft')}>
          {SOURCE_LABEL[item.source_kind] ?? item.source_kind}
        </span>
        {item.pinned && (
          <span className="k-chip plain" style={chipTone('--k-accent', '--k-accent-soft')}>
            <Pin className="h-3 w-3" />
            置顶
          </span>
        )}
        {item.stale && (
          <span
            className="k-chip"
            style={chipTone('--k-hot', '--k-hot-soft')}
            title={item.review_after_iso ? `复核期限：${formatDateTime(item.review_after_iso)}` : undefined}
          >
            <AlertTriangle className="h-3 w-3" />
            已过期 · 待复核
          </span>
        )}
        <span className="k-mono ml-auto text-[12px] text-k-ink4">
          v{item.version} · {item.id}
        </span>
      </header>

      {editing ? (
        <form onSubmit={submitCorrect} className="mt-3 space-y-2.5 rounded-tile border border-k-line bg-k-sunk/60 p-3">
          <div className="flex items-center justify-between text-[12.5px] text-k-ink4">
            <span>修订为新版本（乐观锁期望版本 v{item.version}）</span>
            <span className="k-mono">{draftContent.length} / 600</span>
          </div>
          <textarea
            rows={3}
            maxLength={600}
            required
            value={draftContent}
            onChange={(e) => setDraftContent(e.target.value)}
            className={field}
          />
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
            <input
              type="text"
              value={draftFrom}
              onChange={(e) => setDraftFrom(e.target.value)}
              placeholder="valid_from（可选，YYYY-MM-DD）"
              className={field}
            />
            <input
              type="text"
              value={draftUntil}
              onChange={(e) => setDraftUntil(e.target.value)}
              placeholder="valid_until（可选，YYYY-MM-DD）"
              className={field}
            />
          </div>
          <div className="flex flex-wrap justify-end gap-2">
            <button type="button" className={btn} onClick={() => setEditing(false)} disabled={busy}>取消</button>
            <button type="submit" className={btnPrimary} disabled={busy || !draftContent.trim()}>
              <Check className="h-3.5 w-3.5" />
              保存修订 (v{item.version + 1})
            </button>
          </div>
        </form>
      ) : (
        <p className="mt-2.5 whitespace-pre-wrap break-words text-[15.5px] leading-[1.7] text-k-ink">
          {item.content}
        </p>
      )}

      <div className="mt-2.5 flex flex-wrap items-center gap-x-4 gap-y-1 text-[12.5px] text-k-ink4">
        {item.canonical_key && (
          <span>键 <code className="k-mono rounded bg-k-sunk px-1.5 py-0.5 text-k-ink2">{item.canonical_key}</code></span>
        )}
        <span>创建 {formatDateTime(item.created_at_iso, item.created_at)}</span>
        {item.confirmed_at_iso && <span>确认 {formatDateTime(item.confirmed_at_iso, item.confirmed_at)}</span>}
        {item.review_after_iso && (
          <span className={item.stale ? 'text-k-hot' : undefined}>
            复核期 {formatDateTime(item.review_after_iso, item.review_after)}
          </span>
        )}
        {(item.valid_from || item.valid_until) && (
          <span className="k-mono">
            有效期 {item.valid_from ?? '…'} → {item.valid_until ?? '…'}
          </span>
        )}
        {item.origins_count > 0 && <span>来源记录 ×{item.origins_count}</span>}
        {item.evidence_ref && (
          <span className="inline-flex min-w-0 max-w-full items-center gap-1">
            证据：<EvidenceLink evidenceRef={item.evidence_ref} />
          </span>
        )}
      </div>

      {isSuppressed && item.restorable_until_iso && (
        <div className="mt-2 flex items-center gap-1.5 text-[13px] text-k-amber-ink">
          <Clock className="h-3.5 w-3.5 shrink-0" />
          <span>
            {restoreExpired
              ? `已超过可恢复窗口（截止于 ${formatDateTime(item.restorable_until_iso, item.restorable_until)}）`
              : `30 天可逆隐藏，可恢复截止：${formatDateTime(item.restorable_until_iso, item.restorable_until)}`}
          </span>
        </div>
      )}

      {rejecting && (
        <form onSubmit={submitReject} className="mt-3 flex flex-wrap items-center gap-2 rounded-tile border border-k-line bg-k-sunk/60 p-3">
          <input
            type="text"
            value={rejectReason}
            onChange={(e) => setRejectReason(e.target.value)}
            placeholder="拒绝原因（可选，写入墓碑阻止同类候选复现）"
            className={`${field} flex-1`}
          />
          <button type="button" className={btn} onClick={() => setRejecting(false)} disabled={busy}>取消</button>
          <button
            type="submit"
            className={btn}
            style={{ borderColor: 'var(--k-hot)', color: 'var(--k-hot)' }}
            disabled={busy}
          >
            确认拒绝
          </button>
        </form>
      )}

      {forgetting && (
        <form
          onSubmit={submitForget}
          className="mt-3 space-y-2 rounded-tile border p-3"
          style={
            forgetting === 'hard'
              ? { background: 'var(--k-hot-soft)', borderColor: 'color-mix(in srgb, var(--k-hot) 35%, transparent)' }
              : { background: 'var(--k-sunk)', borderColor: 'var(--k-line)' }
          }
        >
          <p className={`text-[13.5px] font-medium ${forgetting === 'hard' ? 'text-k-hot' : 'text-k-ink2'}`}>
            {forgetting === 'hard'
              ? '二次确认：永久删除将写入硬墓碑且不可恢复，并阻止同类内容再次复活。'
              : '遗忘后记忆将隐藏并保留 30 天可恢复窗口。'}
          </p>
          <div className="flex flex-wrap items-center gap-2">
            <input
              type="text"
              value={forgetReason}
              onChange={(e) => setForgetReason(e.target.value)}
              placeholder="原因（可选）"
              className={`${field} flex-1`}
            />
            <button type="button" className={btn} onClick={() => setForgetting(null)} disabled={busy}>取消</button>
            <button
              type="submit"
              className={btn}
              style={forgetting === 'hard' ? { borderColor: 'var(--k-hot)', color: 'var(--k-hot)' } : undefined}
              disabled={busy}
            >
              {forgetting === 'hard' ? '确认永久删除' : '确认遗忘'}
            </button>
          </div>
        </form>
      )}

      {!editing && (isTriage || isActive || isSuppressed) && (
        <div className="mt-3.5 flex flex-wrap items-center gap-2 border-t border-k-line-soft pt-3">
          {isTriage && (
            <>
              <button
                type="button"
                className={btnPrimary}
                disabled={busy}
                onClick={() => onConfirm(item, false)}
              >
                <Check className="h-3.5 w-3.5" />
                确认生效 (L1)
              </button>
              <button
                type="button"
                className={btn}
                disabled={busy || !allowL0}
                title={allowL0 ? '确认并提升至 L0 常驻层' : '该边界禁止提升到 L0'}
                onClick={() => onConfirm(item, true)}
              >
                <Sparkles className="h-3.5 w-3.5" />
                确认并入 L0
              </button>
              <button
                type="button"
                className={btn}
                style={{ color: 'var(--k-hot)' }}
                disabled={busy}
                onClick={() => setRejecting((v) => !v)}
              >
                <Ban className="h-3.5 w-3.5" />
                拒绝
              </button>
            </>
          )}

          {isActive && (
            <>
              <button type="button" className={btn} disabled={busy} onClick={openEditor}>
                <Pencil className="h-3.5 w-3.5" />
                更正
              </button>
              <button
                type="button"
                className={btn}
                disabled={busy}
                onClick={() => setForgetting((cur) => (cur === 'soft' ? null : 'soft'))}
              >
                <EyeOff className="h-3.5 w-3.5" />
                遗忘（30 天可逆）
              </button>
              <button
                type="button"
                className={btn}
                style={{ color: 'var(--k-hot)' }}
                disabled={busy}
                onClick={() => setForgetting((cur) => (cur === 'hard' ? null : 'hard'))}
              >
                <Trash2 className="h-3.5 w-3.5" />
                永久删除
              </button>
            </>
          )}

          {isSuppressed && (
            <button
              type="button"
              className={btnPrimary}
              disabled={busy || restoreExpired}
              onClick={() => onRestore(item)}
            >
              <RotateCcw className="h-3.5 w-3.5" />
              恢复
            </button>
          )}
        </div>
      )}
    </article>
  )
}

export default function MemoryView() {
  const [tab, setTab] = useState<TabKey>('triage')
  const [selectedBoundary, setSelectedBoundary] = useState<string>('')
  const [searchInput, setSearchInput] = useState('')
  const [selectedScope, setSelectedScope] = useState('')
  const [searchQuery, setSearchQuery] = useState('')
  const [kindFilter, setKindFilter] = useState<MemoryKind | ''>('')
  const [staleOnly, setStaleOnly] = useState(false)
  const [showAddForm, setShowAddForm] = useState(false)

  const [items, setItems] = useState<MemoryItem[]>([])
  const [counts, setCounts] = useState<MemoryCounts>(EMPTY_COUNTS)
  const [boundaries, setBoundaries] = useState<BoundaryMeta[]>([])
  const [scopes, setScopes] = useState<ScopeFacet[]>([])
  const [configured, setConfigured] = useState<boolean>(true)
  const [dbExists, setDbExists] = useState<boolean>(false)
  const [configError, setConfigError] = useState<string | undefined>(undefined)
  const [nowSec, setNowSec] = useState<number>(() => Math.floor(Date.now() / 1000))

  const [l0Boundary, setL0Boundary] = useState<string>('')
  const [l0ProjectInput, setL0ProjectInput] = useState<string>('')
  const [l0Project, setL0Project] = useState<string>('')
  const [l0Snapshot, setL0Snapshot] = useState<L0SnapshotResponse | null>(null)

  const [auditEvents, setAuditEvents] = useState<MemoryAuditEvent[]>([])

  const [dreamReport, setDreamReport] = useState<DreamReport | null>(null)
  const [skillProposals, setSkillProposals] = useState<SkillProposalItem[]>([])
  const [dreamRunning, setDreamRunning] = useState<'dry' | 'apply' | null>(null)
  const [expandedSkillSlug, setExpandedSkillSlug] = useState<string | null>(null)
  const [promotedDreamIds, setPromotedDreamIds] = useState<Record<string, boolean>>({})

  const [loading, setLoading] = useState<boolean>(true)
  const [busy, setBusy] = useState<boolean>(false)
  const [error, setError] = useState<string>('')
  const [notice, setNotice] = useState<string>('')

  const boundaryMap = useMemo(
    () => new Map(boundaries.map((b) => [b.name, b])),
    [boundaries],
  )

  const loadList = useCallback(async () => {
    const statusParam =
      tab === 'triage' || tab === 'active' || tab === 'hidden'
        ? TAB_STATUS[tab]
        : 'active'
    const res = await fetchMemoryItems({
      boundary: selectedBoundary || undefined,
      scope: selectedScope || undefined,
      status: statusParam,
      kind: kindFilter || undefined,
      q: searchQuery || undefined,
      stale_only: tab === 'active' && staleOnly ? true : undefined,
      limit: 200,
    })
    setItems(res.items)
    setCounts(res.counts)
    setBoundaries(res.boundaries)
    setScopes(res.scopes ?? [])
    setConfigured(res.configured)
    setDbExists(res.db_exists)
    setConfigError(res.config_error)
    setNowSec(res.now)
    return res
  }, [tab, selectedBoundary, selectedScope, kindFilter, searchQuery, staleOnly])

  const loadL0 = useCallback(async (boundaryOverride?: string, projectOverride?: string) => {
    const targetBoundary = boundaryOverride ?? (l0Boundary || selectedBoundary)
    const targetProject = (projectOverride ?? l0Project).trim()
    const snap = await fetchL0Preview({
      boundary: targetBoundary || undefined,
      project: targetProject || undefined,
    })
    setL0Snapshot(snap)
    if (snap.boundary) {
      setL0Boundary((cur) => cur || snap.boundary)
    }
  }, [selectedBoundary, l0Boundary, l0Project])

  const loadAudit = useCallback(async () => {
    const res = await fetchMemoryAudit({
      boundary: selectedBoundary || undefined,
      limit: 100,
    })
    setAuditEvents(res.events)
  }, [selectedBoundary])

  const loadDreaming = useCallback(async () => {
    const [latestRes, skillsRes] = await Promise.all([
      fetchDreamLatest(),
      fetchSkillProposals(),
    ])
    setDreamReport(latestRes.report)
    setSkillProposals(skillsRes.proposals)
  }, [])

  const refresh = useCallback(async () => {
    setLoading(true)
    setError('')
    try {
      const listRes = await loadList()
      if (tab === 'l0') {
        const effectiveBoundary =
          l0Boundary || selectedBoundary || listRes.boundaries[0]?.name || ''
        await loadL0(effectiveBoundary, l0Project)
      } else if (tab === 'audit') {
        await loadAudit()
      } else if (tab === 'dreaming') {
        await loadDreaming()
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoading(false)
    }
  }, [loadList, loadL0, loadAudit, loadDreaming, tab, selectedBoundary, l0Boundary, l0Project])

  useEffect(() => {
    void refresh()
  }, [refresh])

  useEffect(() => {
    if (selectedBoundary) setL0Boundary(selectedBoundary)
  }, [selectedBoundary])

  useEffect(() => {
    if (selectedScope.startsWith('project:')) {
      const slug = selectedScope.slice('project:'.length)
      setL0ProjectInput(slug)
      setL0Project(slug)
    } else if (selectedScope === '') {
      setL0ProjectInput('')
      setL0Project('')
    }
  }, [selectedScope])

  const handleBoundarySelect = (nextBoundary: string) => {
    setSelectedBoundary(nextBoundary)
    setSelectedScope('')
  }

  const handleSelectCardScope = (itemBoundary: string, itemScope: string) => {
    if (selectedBoundary && selectedBoundary !== itemBoundary) {
      setSelectedBoundary(itemBoundary)
    }
    setSelectedScope((cur) => (cur === itemScope ? '' : itemScope))
  }

  useEffect(() => {
    const timer = setTimeout(() => setSearchQuery(searchInput.trim()), 200)
    return () => clearTimeout(timer)
  }, [searchInput])

  const runMutation = async (fn: () => Promise<string>): Promise<boolean> => {
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const msg = await fn()
      setNotice(msg)
      await refresh()
      return true
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
      return false
    } finally {
      setBusy(false)
    }
  }

  const handleConfirm = async (item: MemoryItem, promoteL0: boolean) => {
    await runMutation(async () => {
      const res = await confirmMemory(item.id, { promote_l0: promoteL0 })
      return `已确认 ${res.item.id}（${res.item.tier} · 生效中）`
    })
  }

  const handleReject = async (item: MemoryItem, reason: string) => {
    await runMutation(async () => {
      await rejectMemory(item.id, { reason })
      return `已拒绝 ${item.id} 并写入墓碑`
    })
  }

  const handleCorrect = async (
    item: MemoryItem,
    content: string,
    validFrom?: string,
    validUntil?: string,
  ): Promise<boolean> => {
    return runMutation(async () => {
      const payload: {
        content: string
        expected_version: number
        valid_from?: string | null
        valid_until?: string | null
      } = {
        content,
        expected_version: item.version,
      }
      if (validFrom !== undefined || item.valid_from !== null) {
        payload.valid_from = validFrom ?? null
      }
      if (validUntil !== undefined || item.valid_until !== null) {
        payload.valid_until = validUntil ?? null
      }
      const res = await correctMemory(item.id, payload)
      return `已修订为新版本 ${res.item.id}（v${res.item.version}）`
    })
  }

  const handleForget = async (item: MemoryItem, hard: boolean, reason: string) => {
    await runMutation(async () => {
      await forgetMemory(item.id, { hard, reason })
      return hard ? `已永久删除 ${item.id}（已写入硬墓碑）` : `已隐藏 ${item.id}（30 天内可恢复）`
    })
  }

  const handleRestore = async (item: MemoryItem) => {
    await runMutation(async () => {
      await restoreMemory(item.id)
      return `已恢复记忆 ${item.id} 为生效状态`
    })
  }

  const handleAdd = async (form: {
    content: string
    kind: MemoryKind
    boundary: string
    scope: string
    canonical_key: string
    promote_l0: boolean
    pinned: boolean
  }): Promise<boolean> => {
    const ok = await runMutation(async () => {
      const res = await addMemory({
        content: form.content,
        kind: form.kind,
        boundary: form.boundary,
        scope: form.scope || null,
        canonical_key: form.canonical_key || null,
        promote_l0: form.promote_l0,
        pinned: form.pinned,
      })
      return `已新增记忆 ${res.item.id}（${res.item.boundary} · ${res.item.tier}）`
    })
    if (ok) {
      setShowAddForm(false)
      setTab('active')
    }
    return ok
  }

  const handleRunDream = async (apply: boolean) => {
    setDreamRunning(apply ? 'apply' : 'dry')
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const res = await runDream({ apply })
      setDreamReport(res.report)
      setPromotedDreamIds({})
      const [, skillsRes] = await Promise.all([loadList(), fetchSkillProposals()])
      setSkillProposals(skillsRes.proposals)
      const c = res.report.counts
      setNotice(
        apply
          ? `Dreaming 已执行落盘：降级 ${c.demotions}、L0 晋升建议 ${c.promotion_proposals}、重复 ${c.duplicates}、冲突 ${c.conflicts}、技能草案 ${c.skill_proposals}`
          : `Dreaming 预演完成（只读未写入）：待降级 ${c.demotions}、L0 晋升建议 ${c.promotion_proposals}、重复 ${c.duplicates}、冲突 ${c.conflicts}、技能草案 ${c.skill_proposals}`,
      )
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setDreamRunning(null)
      setBusy(false)
    }
  }

  const handlePromoteDreamProposal = async (proposal: DreamPromotionProposal) => {
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const res = await confirmMemory(proposal.memory_id, { promote_l0: true })
      setPromotedDreamIds((prev) => ({ ...prev, [proposal.memory_id]: true }))
      await loadList()
      setNotice(`已人工确认并晋升 ${res.item.id} 至 L0 常驻层`)
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(false)
    }
  }

  const matchesBoundaryAndScope = useCallback(
    (entry: { boundary: string; scope: string }) => {
      if (selectedBoundary && entry.boundary !== selectedBoundary) return false
      if (selectedScope && entry.scope !== selectedScope) return false
      return true
    },
    [selectedBoundary, selectedScope],
  )

  const filteredDreamPromotions = useMemo(() => {
    const list = dreamReport?.promotion_proposals ?? []
    return list.filter(matchesBoundaryAndScope)
  }, [dreamReport, matchesBoundaryAndScope])

  const filteredDreamDemotions = useMemo(() => {
    const list = dreamReport?.demotions ?? []
    return list.filter(matchesBoundaryAndScope)
  }, [dreamReport, matchesBoundaryAndScope])

  const filteredDreamConflicts = useMemo(() => {
    const list = dreamReport?.conflicts ?? []
    return list.filter(matchesBoundaryAndScope)
  }, [dreamReport, matchesBoundaryAndScope])

  const filteredDreamDuplicates = useMemo(() => {
    const list = dreamReport?.duplicates ?? []
    return list.filter(matchesBoundaryAndScope)
  }, [dreamReport, matchesBoundaryAndScope])

  const scopeTotalCount = useMemo(
    () => scopes.reduce((sum, s) => sum + s.count, 0),
    [scopes],
  )

  const projectSlugs = useMemo(
    () => scopes.map((s) => s.project).filter((p): p is string => Boolean(p)),
    [scopes],
  )

  const selectedScopeMissingFromFacets = useMemo(
    () => Boolean(selectedScope) && !scopes.some((s) => s.scope === selectedScope),
    [selectedScope, scopes],
  )

  const unsavedDryRunSkills = useMemo(() => {
    if (!dreamReport) return []
    const diskSlugs = new Set(skillProposals.map((s) => s.slug))
    return dreamReport.skill_proposals.filter((s) => !s.written && !diskSlugs.has(s.slug))
  }, [dreamReport, skillProposals])

  const triageTotal = counts.candidate + counts.disputed
  const hiddenTotal = counts.suppressed + counts.tombstoned

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">记忆审核</h1>
        <span className="text-[15px] text-k-ink3">审核跨宿主候选记忆、争议与 L0 核心规则</span>
        <div className="ml-auto flex items-center gap-2">
          <button
            type="button"
            className={showAddForm ? btnPrimary : btn}
            disabled={!configured}
            onClick={() => setShowAddForm((v) => !v)}
          >
            <Plus className="h-4 w-4" />
            新增记忆
          </button>
          <button type="button" className={btn} onClick={() => void refresh()} disabled={loading || busy}>
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`} />
            刷新
          </button>
        </div>
      </div>

      {/* Top summary stat strip */}
      <div className="mt-5 flex flex-wrap gap-x-8 gap-y-3 border-y border-k-line-strong py-3">
        {(
          [
            [triageTotal, '待审核', triageTotal > 0 ? 'var(--k-amber-ink)' : undefined, () => { setStaleOnly(false); setTab('triage') }],
            [counts.active, '生效中', counts.active > 0 ? 'var(--k-ok)' : undefined, () => { setStaleOnly(false); setTab('active') }],
            [counts.l0, 'L0 核心', counts.l0 > 0 ? 'var(--k-accent)' : undefined, () => setTab('l0')],
            [counts.stale, '已过期', counts.stale > 0 ? 'var(--k-hot)' : undefined, () => { setTab('active'); setStaleOnly(true) }],
            [hiddenTotal, '已隐藏/墓碑', undefined, () => { setStaleOnly(false); setTab('hidden') }],
          ] as [number, string, string | undefined, () => void][]
        ).map(([n, label, color, onClick]) => (
          <button
            key={label}
            type="button"
            onClick={onClick}
            className="inline-flex items-baseline gap-1.5 text-left transition-opacity hover:opacity-80"
          >
            <span className="k-num text-[23px] font-bold leading-none text-k-ink" style={color ? { color } : undefined}>
              {n}
            </span>
            <span className="text-[12.5px] text-k-ink4">{label}</span>
          </button>
        ))}
      </div>

      {/* Boundary filter pills */}
      <div className="mt-4 flex flex-wrap items-center gap-2">
        <span className="text-[12.5px] text-k-ink4">边界：</span>
        <button
          type="button"
          onClick={() => handleBoundarySelect('')}
          className={`inline-flex items-center gap-1.5 rounded-full border px-3 py-1 text-[13px] transition-colors ${
            selectedBoundary === ''
              ? 'border-k-accent bg-k-accent-soft font-semibold text-k-ink'
              : 'border-k-line bg-k-surface text-k-ink3 hover:border-k-line-strong hover:text-k-ink'
          }`}
        >
          全部
        </button>
        {boundaries.map((b) => {
          const active = selectedBoundary === b.name
          return (
            <button
              key={b.name}
              type="button"
              onClick={() => handleBoundarySelect(b.name)}
              className={`inline-flex items-center gap-1.5 rounded-full border px-3 py-1 text-[13px] transition-colors ${
                active
                  ? 'border-k-accent bg-k-accent-soft font-semibold text-k-ink'
                  : 'border-k-line bg-k-surface text-k-ink3 hover:border-k-line-strong hover:text-k-ink'
              }`}
            >
              <span>{b.name}</span>
              {!b.exportable && (
                <span
                  className="rounded-full px-1.5 py-0.5 text-[11px] font-semibold"
                  style={{ color: 'var(--k-amber-ink)', background: 'var(--k-amber-soft)' }}
                >
                  不可导出
                </span>
              )}
              {!b.allow_write && (
                <span className="text-[11px] text-k-ink4">只读</span>
              )}
            </button>
          )
        })}
      </div>

      {/* Project / scope filter pills */}
      {(scopes.length > 0 || selectedScopeMissingFromFacets) && (
        <div className="mt-2.5 flex flex-wrap items-center gap-1.5">
          <span className="text-[12.5px] text-k-ink4">项目：</span>
          <button
            type="button"
            onClick={() => setSelectedScope('')}
            className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[12.5px] transition-colors ${
              selectedScope === ''
                ? 'border-k-accent bg-k-accent-soft font-semibold text-k-ink'
                : 'border-k-line bg-k-surface text-k-ink3 hover:border-k-line-strong hover:text-k-ink'
            }`}
          >
            <span>全部项目</span>
            <span className="k-num text-[11.5px] text-k-ink4">{scopeTotalCount}</span>
          </button>
          {scopes.map((sf) => {
            const active = selectedScope === sf.scope
            return (
              <button
                key={sf.scope}
                type="button"
                onClick={() => setSelectedScope(active ? '' : sf.scope)}
                title={sf.scope}
                className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[12.5px] transition-colors ${
                  active
                    ? 'border-k-accent bg-k-accent-soft font-semibold text-k-ink'
                    : 'border-k-line bg-k-surface text-k-ink3 hover:border-k-line-strong hover:text-k-ink'
                }`}
              >
                <span>{sf.label}</span>
                <span className="k-num text-[11.5px] text-k-ink4">{sf.count}</span>
              </button>
            )
          })}
          {selectedScopeMissingFromFacets && (
            <button
              type="button"
              onClick={() => setSelectedScope('')}
              className="inline-flex items-center gap-1 rounded-full border border-k-accent bg-k-accent-soft px-2.5 py-0.5 text-[12.5px] font-semibold text-k-ink"
              title="点击清除项目筛选"
            >
              <span>{selectedScope.replace(/^project:/, '')}</span>
              <span className="k-num text-[11.5px] text-k-ink4">0</span>
              <X className="h-3 w-3 text-k-ink3" />
            </button>
          )}
        </div>
      )}

      {/* View tabs & search bar */}
      <div className="mt-4 flex flex-wrap items-center gap-3">
        <div className="k-seg" role="tablist" aria-label="记忆视图">
          <button
            type="button"
            role="tab"
            aria-pressed={tab === 'triage'}
            onClick={() => { setStaleOnly(false); setTab('triage') }}
          >
            待审核<small>{triageTotal}</small>
          </button>
          <button
            type="button"
            role="tab"
            aria-pressed={tab === 'active'}
            onClick={() => setTab('active')}
          >
            生效中<small>{counts.active}</small>
          </button>
          <button
            type="button"
            role="tab"
            aria-pressed={tab === 'hidden'}
            onClick={() => { setStaleOnly(false); setTab('hidden') }}
          >
            已隐藏<small>{hiddenTotal}</small>
          </button>
          <button
            type="button"
            role="tab"
            aria-pressed={tab === 'l0'}
            onClick={() => setTab('l0')}
          >
            L0 预览<small>{counts.l0}</small>
          </button>
          <button
            type="button"
            role="tab"
            aria-pressed={tab === 'audit'}
            onClick={() => setTab('audit')}
          >
            审计日志
          </button>
          <button
            type="button"
            role="tab"
            aria-pressed={tab === 'dreaming'}
            onClick={() => setTab('dreaming')}
          >
            Dreaming
          </button>
        </div>

        {(tab === 'triage' || tab === 'active' || tab === 'hidden') && (
          <div className="ml-auto flex min-w-[240px] flex-1 flex-wrap items-center justify-end gap-2">
            <label className="k-search h-9 w-full max-w-[320px]">
              <Search className="h-4 w-4 shrink-0" />
              <input
                value={searchInput}
                onChange={(e) => setSearchInput(e.target.value)}
                placeholder="搜索内容、键、作用域或 ID…"
                aria-label="搜索记忆"
              />
              {searchInput && (
                <button
                  type="button"
                  onClick={() => { setSearchInput(''); setSearchQuery('') }}
                  className="text-k-ink4 hover:text-k-ink"
                  aria-label="清空搜索"
                >
                  <X className="h-3.5 w-3.5" />
                </button>
              )}
            </label>
            <select
              value={kindFilter}
              onChange={(e) => setKindFilter(e.target.value as MemoryKind | '')}
              aria-label="按类型筛选"
              className="h-9 rounded-full border border-k-line bg-k-surface px-3 text-[13px] text-k-ink2 outline-none focus:border-k-accent"
            >
              <option value="">全部类型</option>
              <option value="preference">偏好</option>
              <option value="rule">规则</option>
              <option value="fact">事实</option>
            </select>
            {tab === 'active' && (
              <button
                type="button"
                onClick={() => setStaleOnly((v) => !v)}
                className={`h-9 rounded-full border px-3 text-[13px] transition-colors ${
                  staleOnly
                    ? 'border-k-hot bg-k-hot-soft font-semibold text-k-hot'
                    : 'border-k-line bg-k-surface text-k-ink3 hover:text-k-ink'
                }`}
              >
                仅看已过期
              </button>
            )}
          </div>
        )}
      </div>

      {/* Inline error & notice banners */}
      {error && (
        <div className="mt-4">
          <Problem message={error} onClose={() => setError('')} />
        </div>
      )}
      {notice && (
        <div
          className="mt-4 flex items-center justify-between rounded-tile border px-4 py-2.5 text-[14px] text-k-ok"
          style={{
            background: 'var(--k-ok-soft)',
            borderColor: 'color-mix(in srgb, var(--k-ok) 30%, transparent)',
          }}
        >
          <span>{notice}</span>
          <button type="button" onClick={() => setNotice('')} className="text-[12.5px] text-k-ink4 hover:text-k-ink">
            关闭
          </button>
        </div>
      )}

      {/* Inline collapsible Add Memory form */}
      {showAddForm && configured && (
        <AddMemoryForm
          boundaries={boundaries}
          defaultBoundary={selectedBoundary}
          busy={busy}
          onCancel={() => setShowAddForm(false)}
          onSubmit={handleAdd}
        />
      )}

      {/* Unconfigured empty-state guide */}
      {!loading && !configured && <UnconfiguredGuide configError={configError} />}

      {/* Tab content */}
      {(tab === 'triage' || tab === 'active' || tab === 'hidden') && (
        <div className="mt-5">
          {loading && items.length === 0 ? (
            <Empty>读取中…</Empty>
          ) : !dbExists && configured && items.length === 0 ? (
            <div className="k-card px-6 py-8 text-center">
              <p className="text-[15.5px] font-[650] text-k-ink">记忆库尚未初始化</p>
              <p className="mt-2 text-[14px] text-k-ink3">
                当前还没有写入任何原子记忆（只读查询不会创建数据库文件）。可以点击右上角「新增记忆」，或运行命令初始化第一条记录：
              </p>
              <pre className="k-mono mx-auto mt-3 inline-block max-w-full overflow-x-auto rounded-tile border border-k-line bg-k-code-bg px-4 py-2 text-left text-[12.5px] text-k-ink2">
                kg memory add "回复优先给出结论和下一步" --kind preference --boundary {boundaries[0]?.name ?? 'personal'}
              </pre>
            </div>
          ) : items.length === 0 ? (
            <Empty>
              {tab === 'triage'
                ? '当前没有待审核或争议中的候选记忆。'
                : tab === 'active'
                  ? staleOnly
                    ? '当前没有已过期的生效记忆。'
                    : '当前条件下没有生效中的记忆。'
                  : '当前没有已隐藏或永久删除的记忆。'}
            </Empty>
          ) : (
            <div className="space-y-3">
              {items.map((item) => (
                <MemoryCard
                  key={item.id}
                  item={item}
                  boundaryMeta={boundaryMap.get(item.boundary)}
                  busy={busy}
                  nowSec={nowSec}
                  onSelectScope={handleSelectCardScope}
                  onConfirm={handleConfirm}
                  onReject={handleReject}
                  onCorrect={handleCorrect}
                  onForget={handleForget}
                  onRestore={handleRestore}
                />
              ))}
            </div>
          )}
        </div>
      )}

      {tab === 'l0' && (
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
                  onChange={(e) => {
                    const next = e.target.value
                    setL0Boundary(next)
                    void loadL0(next, l0ProjectInput)
                  }}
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
                  onChange={(e) => setL0ProjectInput(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') {
                      setL0Project(l0ProjectInput.trim())
                      void loadL0(l0Boundary || selectedBoundary, l0ProjectInput)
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
                onClick={() => {
                  setL0Project(l0ProjectInput.trim())
                  void loadL0(l0Boundary || selectedBoundary, l0ProjectInput)
                }}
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
      )}

      {tab === 'audit' && (
        <Section title="不可变审计日志" aside={`最近 ${auditEvents.length} 条记录`} className="mt-6">
          {auditEvents.length === 0 ? (
            <Empty>暂无审计事件。</Empty>
          ) : (
            <div className="k-card divide-y divide-k-line-soft">
              {auditEvents.map((ev) => {
                const detailEntries = Object.entries(ev.detail ?? {}).filter(
                  ([, v]) => v !== null && v !== undefined && v !== '',
                )
                return (
                  <div key={ev.id} className="flex flex-wrap items-baseline gap-x-3 gap-y-1.5 px-4 py-3 text-[13.5px]">
                    <span className="k-mono text-[12px] text-k-ink4">
                      {formatDateTime(ev.ts_iso, ev.ts)}
                    </span>
                    <span
                      className="k-chip"
                      style={AUDIT_TONE[ev.action] ?? chipTone('--k-ink-3', '--k-line-soft')}
                    >
                      {AUDIT_ACTION_LABEL[ev.action] ?? ev.action}
                    </span>
                    <span className="k-chip plain" style={chipTone('--k-ink-2', '--k-sunk')}>
                      {ev.actor}
                    </span>
                    {ev.boundary && (
                      <span className="k-mono text-[12px] text-k-ink3">{ev.boundary}</span>
                    )}
                    {ev.memory_id && (
                      <span className="k-mono text-[12px] text-k-ink4">{ev.memory_id}</span>
                    )}
                    {detailEntries.length > 0 && (
                      <span className="k-mono ml-auto break-all text-[12px] text-k-ink4">
                        {detailEntries
                          .map(([k, v]) => `${k}=${typeof v === 'object' ? JSON.stringify(v) : String(v)}`)
                          .join(' · ')}
                      </span>
                    )}
                  </div>
                )
              })}
            </div>
          )}
        </Section>
      )}

      {tab === 'dreaming' && (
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
                          ? chipTone('--k-amber-ink', '--k-amber-soft')
                          : chipTone('--k-ok', '--k-ok-soft')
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
                <button
                  type="button"
                  className={btn}
                  disabled={busy}
                  onClick={() => void handleRunDream(false)}
                >
                  <Play className={`h-3.5 w-3.5 ${dreamRunning === 'dry' ? 'animate-pulse' : ''}`} />
                  {dreamRunning === 'dry' ? '预演中…' : '预演 Dreaming（只读）'}
                </button>
                <button
                  type="button"
                  className={btnPrimary}
                  disabled={busy}
                  onClick={() => void handleRunDream(true)}
                >
                  <Sparkles className={`h-3.5 w-3.5 ${dreamRunning === 'apply' ? 'animate-pulse' : ''}`} />
                  {dreamRunning === 'apply' ? '执行中…' : '执行 Dreaming（应用安全降级/标争议/写草案）'}
                </button>
              </div>
            </div>

            {dreamReport && (
              <div className="mt-4 grid grid-cols-2 gap-3 border-t border-k-line-soft pt-3.5 sm:grid-cols-5">
                {(
                  [
                    [filteredDreamPromotions.length, 'L0 晋升建议', 'var(--k-accent)'],
                    [filteredDreamDemotions.length, '过期 L0 降级', 'var(--k-amber-ink)'],
                    [filteredDreamConflicts.length, '冲突 / 争议', 'var(--k-hot)'],
                    [filteredDreamDuplicates.length, '重复建议', 'var(--k-ink-2)'],
                    [skillProposals.length + unsavedDryRunSkills.length, 'Skill 草案', 'var(--k-ok)'],
                  ] as [number, string, string][]
                ).map(([count, label, color]) => (
                  <div
                    key={label}
                    className="rounded-tile border border-k-line-soft bg-k-sunk/40 px-3 py-2"
                  >
                    <div className="k-num text-[20px] font-bold leading-tight" style={{ color }}>
                      {count}
                    </div>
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
                aside={`共 ${filteredDreamPromotions.length} 条（Dreaming 永不自动晋升，需人工一键确认）`}
              >
                {filteredDreamPromotions.length === 0 ? (
                  <Empty>当前没有待确认的 L0 晋升建议。</Empty>
                ) : (
                  <div className="space-y-3">
                    {filteredDreamPromotions.map((p) => {
                      const bMeta = boundaryMap.get(p.boundary)
                      const allowL0 = bMeta ? bMeta.allow_l0 : true
                      const alreadyPromoted = Boolean(promotedDreamIds[p.memory_id])
                      return (
                        <article key={p.memory_id} className="k-card px-5 py-4">
                          <header className="flex flex-wrap items-center gap-1.5 text-[12.5px]">
                            <span className="k-chip" style={KIND_TONE[p.kind] ?? chipTone('--k-ink-3', '--k-line-soft')}>
                              {KIND_LABEL[p.kind] ?? p.kind}
                            </span>
                            <span className="k-chip plain" style={chipTone('--k-ink-2', '--k-sunk')}>
                              {p.boundary} · {p.scope}
                            </span>
                            {p.status && (
                              <span
                                className="k-chip plain"
                                style={STATUS_TONE[p.status] ?? chipTone('--k-ink-3', '--k-line-soft')}
                              >
                                {STATUS_LABEL[p.status as keyof typeof STATUS_LABEL] ?? p.status}
                              </span>
                            )}
                            <span className="k-chip plain" style={chipTone('--k-accent', '--k-accent-soft')}>
                              独立会话 ×{p.independent_sources}
                            </span>
                            {p.pinned && (
                              <span className="k-chip plain" style={chipTone('--k-accent', '--k-accent-soft')}>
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
                              onClick={() => void handlePromoteDreamProposal(p)}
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
                aside={`共 ${filteredDreamDemotions.length} 条（仅对未置顶的过期 L0 降级为 L1，仍保留在 L1 可检索）`}
              >
                {filteredDreamDemotions.length === 0 ? (
                  <Empty>没有需要降级的过期 L0 记忆。</Empty>
                ) : (
                  <div className="space-y-2.5">
                    {filteredDreamDemotions.map((d) => (
                      <article key={d.memory_id} className="k-card px-5 py-3.5">
                        <div className="flex flex-wrap items-center gap-1.5 text-[12.5px]">
                          <span
                            className="k-chip"
                            style={
                              d.applied
                                ? chipTone('--k-ok', '--k-ok-soft')
                                : chipTone('--k-amber-ink', '--k-amber-soft')
                            }
                          >
                            <Clock className="h-3 w-3" />
                            {d.applied ? '已降级 L0→L1' : '待降级（预演）'}
                          </span>
                          <span className="k-chip plain" style={chipTone('--k-ink-2', '--k-sunk')}>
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
                aside={`冲突 ${filteredDreamConflicts.length} · 重复建议 ${filteredDreamDuplicates.length}（绝不自动删除生效记忆）`}
              >
                {filteredDreamConflicts.length === 0 && filteredDreamDuplicates.length === 0 ? (
                  <Empty>未发现同边界内的重复或冲突记忆。</Empty>
                ) : (
                  <div className="space-y-3">
                    {filteredDreamConflicts.map((c, idx) => (
                      <article
                        key={`conflict-${c.item_a_id}-${c.item_b_id}-${idx}`}
                        className="k-card px-5 py-4"
                        style={{ borderColor: 'color-mix(in srgb, var(--k-hot) 40%, transparent)' }}
                      >
                        <header className="flex flex-wrap items-center gap-1.5 text-[12.5px]">
                          <span className="k-chip" style={chipTone('--k-hot', '--k-hot-soft')}>
                            <AlertTriangle className="h-3 w-3" />
                            冲突
                          </span>
                          <span className="k-chip" style={KIND_TONE[c.kind] ?? chipTone('--k-ink-3', '--k-line-soft')}>
                            {KIND_LABEL[c.kind] ?? c.kind}
                          </span>
                          <span className="k-chip plain" style={chipTone('--k-ink-2', '--k-sunk')}>
                            {c.boundary} · {c.scope}
                          </span>
                          <span className="k-mono text-[12px] text-k-ink4">
                            相似度 {(c.similarity * 100).toFixed(1)}%
                          </span>
                          {c.flagged_id ? (
                            <span className="k-chip ml-auto" style={chipTone('--k-hot', '--k-hot-soft')}>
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

                    {filteredDreamDuplicates.map((dup, idx) => (
                      <article
                        key={`dup-${dup.keep_id}-${dup.duplicate_id}-${idx}`}
                        className="k-card px-5 py-4"
                      >
                        <header className="flex flex-wrap items-center gap-1.5 text-[12.5px]">
                          <span className="k-chip" style={chipTone('--k-amber-ink', '--k-amber-soft')}>
                            <GitMerge className="h-3 w-3" />
                            重复建议
                          </span>
                          <span className="k-chip" style={KIND_TONE[dup.kind] ?? chipTone('--k-ink-3', '--k-line-soft')}>
                            {KIND_LABEL[dup.kind] ?? dup.kind}
                          </span>
                          <span className="k-chip plain" style={chipTone('--k-ink-2', '--k-sunk')}>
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
                        <span className="k-chip" style={chipTone('--k-ok', '--k-ok-soft')}>
                          {sk.status}
                        </span>
                        <span className="k-chip plain" style={chipTone('--k-accent', '--k-accent-soft')}>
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
                      <span className="k-chip" style={chipTone('--k-amber-ink', '--k-amber-soft')}>
                        预演未落盘
                      </span>
                      <span className="k-chip plain" style={chipTone('--k-accent', '--k-accent-soft')}>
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
      )}
    </div>
  )
}
