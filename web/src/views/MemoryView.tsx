// 记忆审核: local-only triage, correction, forgetting, L0 preview and audit trail for atomic memories.
import { useCallback, useEffect, useMemo, useState } from 'react'
import { Plus, RefreshCw, Search, X } from 'lucide-react'
import {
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
import { Problem, btn, btnPrimary } from '../components/k/HubBits'
import { Empty } from '../components/k/Empty'
import { AddMemoryForm, type AddFormPayload } from './memory/AddMemoryForm'
import { MemoryAuditTab } from './memory/MemoryAuditTab'
import { MemoryCard } from './memory/MemoryCard'
import { MemoryDreamingTab } from './memory/MemoryDreamingTab'
import { MemoryL0Tab } from './memory/MemoryL0Tab'
import { EMPTY_COUNTS, TAB_STATUS, UnconfiguredGuide, type TabKey } from './memory/memoryHelpers'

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

  useEffect(() => {
    const timer = setTimeout(() => setSearchQuery(searchInput.trim()), 200)
    return () => clearTimeout(timer)
  }, [searchInput])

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
      } = { content, expected_version: item.version }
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

  const handleAdd = async (form: AddFormPayload): Promise<boolean> => {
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

  const scopeTotalCount = useMemo(() => scopes.reduce((sum, s) => sum + s.count, 0), [scopes])
  const projectSlugs = useMemo(
    () => scopes.map((s) => s.project).filter((p): p is string => Boolean(p)),
    [scopes],
  )
  const selectedScopeMissingFromFacets = useMemo(
    () => Boolean(selectedScope) && !scopes.some((s) => s.scope === selectedScope),
    [selectedScope, scopes],
  )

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
              {!b.allow_write && <span className="text-[11px] text-k-ink4">只读</span>}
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
          <button type="button" role="tab" aria-pressed={tab === 'triage'} onClick={() => { setStaleOnly(false); setTab('triage') }}>
            待审核<small>{triageTotal}</small>
          </button>
          <button type="button" role="tab" aria-pressed={tab === 'active'} onClick={() => setTab('active')}>
            生效中<small>{counts.active}</small>
          </button>
          <button type="button" role="tab" aria-pressed={tab === 'hidden'} onClick={() => { setStaleOnly(false); setTab('hidden') }}>
            已隐藏<small>{hiddenTotal}</small>
          </button>
          <button type="button" role="tab" aria-pressed={tab === 'l0'} onClick={() => setTab('l0')}>
            L0 预览<small>{counts.l0}</small>
          </button>
          <button type="button" role="tab" aria-pressed={tab === 'audit'} onClick={() => setTab('audit')}>
            审计日志
          </button>
          <button type="button" role="tab" aria-pressed={tab === 'dreaming'} onClick={() => setTab('dreaming')}>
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

      {showAddForm && configured && (
        <AddMemoryForm
          boundaries={boundaries}
          defaultBoundary={selectedBoundary}
          busy={busy}
          onCancel={() => setShowAddForm(false)}
          onSubmit={handleAdd}
        />
      )}

      {!loading && !configured && <UnconfiguredGuide configError={configError} />}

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
        <MemoryL0Tab
          boundaries={boundaries}
          selectedBoundary={selectedBoundary}
          l0Boundary={l0Boundary}
          l0ProjectInput={l0ProjectInput}
          l0Snapshot={l0Snapshot}
          projectSlugs={projectSlugs}
          loading={loading}
          onBoundaryChange={(next) => {
            setL0Boundary(next)
            void loadL0(next, l0ProjectInput)
          }}
          onProjectInputChange={setL0ProjectInput}
          onApplyProject={(boundary, project) => {
            setL0Project(project.trim())
            void loadL0(boundary, project)
          }}
        />
      )}

      {tab === 'audit' && <MemoryAuditTab events={auditEvents} />}

      {tab === 'dreaming' && (
        <MemoryDreamingTab
          dreamReport={dreamReport}
          skillProposals={skillProposals}
          boundaryMap={boundaryMap}
          selectedBoundary={selectedBoundary}
          selectedScope={selectedScope}
          busy={busy}
          loading={loading}
          dreamRunning={dreamRunning}
          promotedDreamIds={promotedDreamIds}
          onRunDream={handleRunDream}
          onPromoteProposal={handlePromoteDreamProposal}
        />
      )}
    </div>
  )
}
