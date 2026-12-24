import { useState, type FormEvent } from 'react'
import {
  AlertTriangle, Ban, Check, Clock, EyeOff, Pencil, Pin, RotateCcw, ShieldAlert, Sparkles, Trash2,
} from 'lucide-react'
import { chipVars } from '../../components/k/Chip'
import { btn, btnPrimary, field } from '../../components/k/HubBits'
import {
  KIND_LABEL, SOURCE_LABEL, STATUS_LABEL,
  type BoundaryMeta, type MemoryItem,
} from '../../lib/memory'
import { formatDateTime } from '../../lib/time'
import { EvidenceLink, KIND_TONE, STATUS_TONE } from './memoryHelpers'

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

export function MemoryCard({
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
              ? chipVars('--k-accent', '--k-accent-soft')
              : chipVars('--k-ink-3', '--k-line-soft')
          }
        >
          {item.tier}
        </span>
        {!isActive && (
          <span className="k-chip" style={STATUS_TONE[item.status] ?? chipVars('--k-ink-3', '--k-line-soft')}>
            {STATUS_LABEL[item.status] ?? item.status}
          </span>
        )}
        {onSelectScope ? (
          <button
            type="button"
            onClick={() => onSelectScope(item.boundary, item.scope)}
            className="k-chip plain cursor-pointer transition-opacity hover:opacity-80"
            style={chipVars('--k-ink-2', '--k-sunk')}
            title={`点击按 ${item.scope} 筛选`}
          >
            {item.boundary} · {item.scope}
          </button>
        ) : (
          <span className="k-chip plain" style={chipVars('--k-ink-2', '--k-sunk')}>
            {item.boundary} · {item.scope}
          </span>
        )}
        {nonExportable && (
          <span
            className="k-chip plain"
            style={chipVars('--k-amber-ink', '--k-amber-soft')}
            title="该边界配置为 exportable=false，不会导出到公共视图"
          >
            <ShieldAlert className="h-3 w-3" />
            不可导出
          </span>
        )}
        <span className="k-chip plain" style={chipVars('--k-ink-3', '--k-line-soft')}>
          {SOURCE_LABEL[item.source_kind] ?? item.source_kind}
        </span>
        {item.pinned && (
          <span className="k-chip plain" style={chipVars('--k-accent', '--k-accent-soft')}>
            <Pin className="h-3 w-3" />
            置顶
          </span>
        )}
        {item.stale && (
          <span
            className="k-chip"
            style={chipVars('--k-hot', '--k-hot-soft')}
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
              <button type="button" className={btnPrimary} disabled={busy} onClick={() => onConfirm(item, false)}>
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
