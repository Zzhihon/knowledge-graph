import { useEffect, useMemo, useState, type FormEvent } from 'react'
import { Check, X } from 'lucide-react'
import { btn, btnPrimary, field } from '../../components/k/HubBits'
import type { BoundaryMeta, MemoryKind } from '../../lib/memory'

export interface AddFormPayload {
  content: string
  kind: MemoryKind
  boundary: string
  scope: string
  canonical_key: string
  promote_l0: boolean
  pinned: boolean
}

interface AddFormProps {
  boundaries: BoundaryMeta[]
  defaultBoundary: string
  busy: boolean
  onCancel: () => void
  onSubmit: (payload: AddFormPayload) => Promise<boolean>
}

export function AddMemoryForm({ boundaries, defaultBoundary, busy, onCancel, onSubmit }: AddFormProps) {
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
