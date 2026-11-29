// Typed API client and display helpers for /api/memory/* (agents/api_routes/memory.py).
// Every POST carries Content-Type: application/json so agents/local_guard.py accepts it.

export type MemoryKind = 'preference' | 'rule' | 'fact'
export type MemoryStatus = 'candidate' | 'active' | 'disputed' | 'suppressed' | 'superseded' | 'tombstoned'
export type MemoryTier = 'L0' | 'L1'
export type SourceKind = 'user_explicit' | 'user_claimed' | 'imported' | 'extracted'

export interface OriginRecord {
  id: number | null
  memory_id: string
  source: string
  session_id: string
  locator: string
  role: string
  quote_sha: string
  verified: boolean
  created_at: number
}

export interface MemoryItem {
  id: string
  lineage_id: string
  version: number
  kind: MemoryKind
  content: string
  canonical_key: string | null
  boundary: string
  scope: string
  source_kind: SourceKind
  status: MemoryStatus
  tier: MemoryTier
  pinned: boolean
  evidence_ref: string | null
  valid_from: string | null
  valid_until: string | null
  review_after: number | null
  created_at: number
  confirmed_at: number | null
  superseded_at: number | null
  superseded_by: string | null
  restorable_until: number | null
  idempotency_key: string | null
  request_hash: string | null
  content_sha: string
  embedding_dim: number | null
  embedding_model: string | null
  origins: OriginRecord[]
  stale: boolean
  origins_count: number
  created_at_iso: string | null
  confirmed_at_iso: string | null
  superseded_at_iso: string | null
  review_after_iso: string | null
  restorable_until_iso: string | null
}

export interface MemoryCounts {
  candidate: number
  disputed: number
  active: number
  l0: number
  suppressed: number
  tombstoned: number
  stale: number
}

export interface BoundaryMeta {
  name: string
  exportable: boolean
  allow_write: boolean
  allow_l0: boolean
}

export interface ScopeFacet {
  scope: string
  label: string
  project: string | null
  count: number
}

export interface MemoryListResponse {
  items: MemoryItem[]
  counts: MemoryCounts
  boundaries: BoundaryMeta[]
  scopes?: ScopeFacet[]
  configured: boolean
  db_exists: boolean
  now: number
  config_error?: string
}

export interface MemoryAuditEvent {
  id: number
  ts: number
  ts_iso: string | null
  actor: string
  action: string
  memory_id: string | null
  lineage_id: string | null
  boundary: string | null
  detail: Record<string, unknown>
}

export interface MemoryAuditResponse {
  events: MemoryAuditEvent[]
  count: number
}

export interface L0SnapshotResponse {
  boundary: string
  project: string | null
  snapshot_hash: string
  total_chars: number
  rendered_text: string
  global_items: MemoryItem[]
  project_items: MemoryItem[]
}

export interface MemoryWriteResponse {
  ok: boolean
  item: MemoryItem
}

export interface MemoryItemsParams {
  boundary?: string
  scope?: string
  status?: string
  tier?: MemoryTier | ''
  kind?: MemoryKind | ''
  q?: string
  stale_only?: boolean
  limit?: number
}

export interface MemoryAuditParams {
  boundary?: string
  limit?: number
}

export interface L0PreviewParams {
  boundary?: string
  project?: string
  cwd?: string
}

export interface ConfirmMemoryPayload {
  promote_l0?: boolean
  supersedes_id?: string | null
  pinned?: boolean | null
}

export interface RejectMemoryPayload {
  reason?: string
}

export interface CorrectMemoryPayload {
  content: string
  expected_version?: number | null
  valid_from?: string | null
  valid_until?: string | null
}

export interface ForgetMemoryPayload {
  reason?: string
  hard?: boolean
}

export interface AddMemoryPayload {
  content: string
  kind: MemoryKind
  boundary: string
  scope?: string | null
  canonical_key?: string | null
  promote_l0?: boolean
  pinned?: boolean
  evidence_ref?: string | null
  valid_from?: string | null
  valid_until?: string | null
}

export interface DreamDemotion {
  memory_id: string
  boundary: string
  scope: string
  content: string
  review_after: number
  review_after_iso: string | null
  applied: boolean
}

export interface DreamPromotionProposal {
  memory_id: string
  boundary: string
  scope: string
  kind: MemoryKind
  content: string
  independent_sources: number
  pinned: boolean
  reason: string
  status: string
}

export interface DreamDuplicateProposal {
  boundary: string
  scope: string
  kind: MemoryKind
  keep_id: string
  duplicate_id: string
  similarity: number
  reason: string
  keep_content: string
  duplicate_content: string
}

export interface DreamConflictProposal {
  boundary: string
  scope: string
  kind: MemoryKind
  item_a_id: string
  item_b_id: string
  item_a_content: string
  item_b_content: string
  reason: string
  similarity: number
  flagged_id: string | null
}

export interface DreamSkillProposalSummary {
  slug: string
  title: string
  path: string
  trigger_tag: string
  entry_ids: string[]
  entry_titles: string[]
  written: boolean
}

export interface DreamReportCounts {
  demotions: number
  promotion_proposals: number
  duplicates: number
  conflicts: number
  skill_proposals: number
  errors: number
}

export interface DreamReport {
  ran_at: number
  ran_at_iso: string | null
  dry_run: boolean
  boundaries_scanned: string[]
  counts: DreamReportCounts
  demotions: DreamDemotion[]
  promotion_proposals: DreamPromotionProposal[]
  duplicates: DreamDuplicateProposal[]
  conflicts: DreamConflictProposal[]
  skill_proposals: DreamSkillProposalSummary[]
  errors: string[]
}

export interface DreamLatestResponse {
  report: DreamReport | null
}

export interface DreamRunPayload {
  apply?: boolean
  consolidate?: boolean
  demote_stale?: boolean
  propose_skills?: boolean
  min_cluster?: number
}

export interface DreamRunResponse {
  ok: boolean
  report: DreamReport
}

export interface SkillProposalItem {
  slug: string
  name: string
  title: string
  description: string
  status: string
  generated_by: string
  trigger_tag: string
  source_entries: string[]
  path: string
  updated_at: number
  updated_at_iso: string | null
  preview: string
  content: string
}

export interface SkillProposalsResponse {
  proposals: SkillProposalItem[]
  count: number
}

export class MemoryApiError extends Error {
  status: number

  constructor(status: number, message: string) {
    super(message)
    this.name = 'MemoryApiError'
    this.status = status
  }
}

function buildQuery(params?: Record<string, string | number | boolean | undefined | null>): string {
  if (!params) return ''
  const qs = new URLSearchParams()
  for (const [key, value] of Object.entries(params)) {
    if (value === undefined || value === null || value === '' || value === false) continue
    qs.set(key, String(value))
  }
  const encoded = qs.toString()
  return encoded ? `?${encoded}` : ''
}

function extractErrorMessage(data: unknown, status: number): string {
  if (data && typeof data === 'object') {
    const rec = data as Record<string, unknown>
    if (typeof rec.detail === 'string' && rec.detail.trim()) return rec.detail
    if (Array.isArray(rec.detail) && rec.detail.length > 0) {
      const msgs = rec.detail
        .map((item) => {
          if (typeof item === 'string') return item
          if (item && typeof item === 'object' && 'msg' in item) {
            return String((item as Record<string, unknown>).msg)
          }
          return ''
        })
        .filter(Boolean)
      if (msgs.length > 0) return msgs.join('；')
    }
    if (typeof rec.error === 'string' && rec.error.trim()) return rec.error
  }
  return `请求失败（HTTP ${status}）`
}

async function callApi<T>(method: 'GET' | 'POST', path: string, body?: unknown): Promise<T> {
  let res: Response
  try {
    const init: RequestInit = { method }
    if (method === 'POST') {
      init.headers = { 'Content-Type': 'application/json' }
      init.body = JSON.stringify(body ?? {})
    }
    res = await fetch(`/api/memory${path}`, init)
  } catch (err) {
    throw new MemoryApiError(0, `无法连接到本地服务：${err instanceof Error ? err.message : String(err)}`)
  }

  const raw = await res.text()
  let parsed: unknown = null
  if (raw) {
    try {
      parsed = JSON.parse(raw)
    } catch {
      parsed = null
    }
  }

  if (!res.ok) {
    throw new MemoryApiError(res.status, extractErrorMessage(parsed, res.status))
  }
  return parsed as T
}

export function fetchMemoryItems(params?: MemoryItemsParams): Promise<MemoryListResponse> {
  const query = buildQuery(params as Record<string, string | number | boolean | undefined> | undefined)
  return callApi<MemoryListResponse>('GET', `/items${query}`)
}

export function fetchMemoryAudit(params?: MemoryAuditParams): Promise<MemoryAuditResponse> {
  const query = buildQuery(params as Record<string, string | number | boolean | undefined> | undefined)
  return callApi<MemoryAuditResponse>('GET', `/audit${query}`)
}

export function fetchL0Preview(params?: L0PreviewParams): Promise<L0SnapshotResponse> {
  const query = buildQuery(params as Record<string, string | number | boolean | undefined> | undefined)
  return callApi<L0SnapshotResponse>('GET', `/l0-preview${query}`)
}

export function confirmMemory(
  memoryId: string,
  body: ConfirmMemoryPayload = {},
): Promise<MemoryWriteResponse> {
  return callApi<MemoryWriteResponse>('POST', `/items/${encodeURIComponent(memoryId)}/confirm`, body)
}

export function rejectMemory(
  memoryId: string,
  body: RejectMemoryPayload = {},
): Promise<MemoryWriteResponse> {
  return callApi<MemoryWriteResponse>('POST', `/items/${encodeURIComponent(memoryId)}/reject`, body)
}

export function correctMemory(
  memoryId: string,
  body: CorrectMemoryPayload,
): Promise<MemoryWriteResponse> {
  return callApi<MemoryWriteResponse>('POST', `/items/${encodeURIComponent(memoryId)}/correct`, body)
}

export function forgetMemory(
  memoryId: string,
  body: ForgetMemoryPayload = {},
): Promise<MemoryWriteResponse> {
  return callApi<MemoryWriteResponse>('POST', `/items/${encodeURIComponent(memoryId)}/forget`, body)
}

export function restoreMemory(memoryId: string): Promise<MemoryWriteResponse> {
  return callApi<MemoryWriteResponse>('POST', `/items/${encodeURIComponent(memoryId)}/restore`, {})
}

export function addMemory(body: AddMemoryPayload): Promise<MemoryWriteResponse> {
  return callApi<MemoryWriteResponse>('POST', '/items', body)
}

export function fetchDreamLatest(): Promise<DreamLatestResponse> {
  return callApi<DreamLatestResponse>('GET', '/dream/latest')
}

export function runDream(body: DreamRunPayload = {}): Promise<DreamRunResponse> {
  return callApi<DreamRunResponse>('POST', '/dream/run', body)
}

export function fetchSkillProposals(): Promise<SkillProposalsResponse> {
  return callApi<SkillProposalsResponse>('GET', '/skill-proposals')
}

export const KIND_LABEL: Record<MemoryKind, string> = {
  preference: '偏好',
  rule: '规则',
  fact: '事实',
}

export const STATUS_LABEL: Record<MemoryStatus, string> = {
  candidate: '待审核',
  disputed: '争议中',
  active: '生效中',
  suppressed: '已隐藏',
  superseded: '已修订',
  tombstoned: '已永久删除',
}

export const SOURCE_LABEL: Record<SourceKind, string> = {
  user_explicit: '人工写入',
  user_claimed: '对话提议',
  imported: '导入候选',
  extracted: '自动抽取',
}

export const AUDIT_ACTION_LABEL: Record<string, string> = {
  add: '新增生效',
  propose: '提议候选',
  import: '单向导入',
  extract: '影子抽取',
  extract_origin_attached: '追加独立来源',
  confirm: '确认生效',
  reject: '拒绝并立墓碑',
  correct: '修订新版本',
  forget_soft: '可逆遗忘',
  forget_hard: '永久删除',
  restore: '恢复生效',
  resurrection_blocked: '墓碑拦截复活',
  flag_stale: '过期巡检',
  auto_demote_l0: '自动降级 L0→L1',
  dream_flag_disputed: 'Dreaming 标记争议',
}

export function formatDateTime(iso: string | null | undefined, fallbackTs?: number | null): string {
  const raw = iso ?? (fallbackTs ? new Date(fallbackTs * 1000).toISOString() : null)
  if (!raw) return ''
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return raw
  return d.toLocaleString('zh-CN', {
    hour12: false,
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  })
}
