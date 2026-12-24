// The 事故 page's endpoints (agents/api_routes/incidents.py). Times are Unix seconds.
import { get, post } from './client'
import type { IncidentSeverity, IncidentSummary } from '../types/incident'

export type Severity = IncidentSeverity

export interface TimelineStep { from: string; to: string; status: string; count: number; reasons: string[] }

export interface HealAction {
  id: string
  at: number
  incident: number | null
  action: string
  mode: string
  result: string
  target: string
  detail: Record<string, unknown>
  undo: string
  undo_of: string | null
  undone: boolean
  undoable: boolean
}

export interface Incident extends IncidentSummary {
  resource_id: string
  resource_name: string
  severity: Severity
  closed_at: number | null
  started_at: number | null
  minutes: number
  closed_reason: string | null
  entry_id: string | null
  entry_path: string | null
  timeline: TimelineStep[]
  actions: HealAction[]
}

export interface Silence { rule: string; resource: string; since: number; until: number; reason: string }

export interface IncidentBoard {
  open: Incident[]
  closed: Incident[]
  silenced: Silence[]
  index: { stale: boolean; since: number | null; reason: string }
  now: number
}

export const incidentsApi = {
  board: (days = 7) => get<IncidentBoard>('/plane/incidents/board', { days }),
  undo: (id: string) => post<{ ok: boolean; text: string }>('/plane/heal/undo', { id }),
}
