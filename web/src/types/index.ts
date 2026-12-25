export interface Stats {
  total_items: number
  needs_review: number
  avg_confidence: number
  domains: string[]
  type_counts: Record<string, number>
  layer_counts: Record<string, number>
}

export interface SearchResult {
  id: string
  score: number
  title: string
  domain: string
  type: string
  depth: string
  snippet: string
  file_path: string
  metadata: Record<string, unknown>
}

export interface TypeaheadResult {
  id: string
  title: string
  domain: string | string[]
  type: string
  depth: string
  tags: string[]
  confidence: number | null
  score: number
}

export interface TypeaheadResponse {
  results: TypeaheadResult[]
  total: number
  query: string
}

/** /api/typeahead?kind=artifact: an artifact page (#6) whose indexed, masked text matched. */
export interface ArtifactSearchHit {
  id: string
  title: string
  kind: 'artifact'
  url: string | null
  local_file: string
  snippet: string
  sensitive: boolean
  score: number
}

export interface ArtifactSearchResponse {
  results: ArtifactSearchHit[]
  query: string
  error?: { code: string; message: string; hint?: string }
}

export interface Source {
  id: string
  title: string
  domain: string
  score: number
  /** 'artifact' for an artifact page added to the context (#6); entries leave it out or say 'entry'. */
  kind?: 'entry' | 'artifact'
  url?: string | null
}

export interface HealthItem {
  id: string
  title: string
  last_updated: string
  confidence: number | null
  status: string
  domain: string
  file_path: string
}

export interface HealthReview {
  outdated: HealthItem[]
  low_confidence: HealthItem[]
  drafts: HealthItem[]
}

export interface DiffRecord {
  change_type: string
  timestamp: string
  diff_text: string
  entry_id?: string
  commit?: string
  message?: string
  stats: {
    additions: number
    deletions: number
  }
}

export interface SupersedesNode {
  id: string
  title: string
  created: string
  confidence: number | null
  status: string
  is_current: boolean
}

export interface Backlink {
  source_id: string
  source_title: string
  source_domain: string
  link_type: 'graph_relation' | 'wiki_link'
  rel_type: string
}

export interface ConversationListItem {
  id: string
  title: string
  mode: string
  created_at: string
  updated_at: string
}

export interface ChatMessage {
  id: number
  role: 'user' | 'assistant'
  content: string
  sources: Source[] | null
  created_at: string
}

export interface Conversation extends ConversationListItem {
  messages: ChatMessage[]
}

export interface EntryDetail {
  id: string
  title: string
  domain: string | string[]
  type: string
  depth: string
  status: string
  confidence: number | null
  tags: string[]
  created: string
  updated: string
  review_date: string
  related: string[]
  difficulty: string | null
  content: string
  file_path: string
  relative_path: string
  vault_name: string
}

export interface SyncResult {
  ok?: boolean
  mode?: string
  added?: number
  updated?: number
  deleted?: number
  entries?: number
  chunks?: number
  links?: number
  seconds?: number
  // Backward-compatible optional aliases
  new?: number
  changed?: number
  vector_upserted?: number
}

// --- Network Graph types ---

export interface NetworkNode {
  id: string
  title: string
  domain: string[]
  type: string
  depth: string
  status: string
  confidence: number | null
  tags: string[]
}

export interface NetworkEdge {
  source: string
  target: string
  type: 'references' | 'prerequisites' | 'supersedes'
}

export interface NetworkData {
  nodes: NetworkNode[]
  edges: NetworkEdge[]
  meta: {
    domains: string[]
    edge_types: string[]
    node_count: number
    edge_count: number
  }
}

// --- Domain Overview types ---

export interface DomainMetrics {
  coverage: number
  depth_score: number
  freshness: number
  avg_confidence: number
  total_entries: number
}

export interface DomainEntry {
  id: string
  title: string
  type: string
  depth: string
  confidence: number
  status: string
  domain: string[]
  created: string
  updated: string
}

export interface DomainOverview {
  key: string
  label: string
  icon: string
  sub_domains: string[]
  metrics: DomainMetrics
  entries: DomainEntry[]
}

export interface DomainsOverviewResponse {
  domains: DomainOverview[]
}

// --- Recent Feed types ---

export interface RecentFeedItem {
  id: string
  title: string
  domain: string | string[]
  created: string
  feed_name: string
  type: string
}
