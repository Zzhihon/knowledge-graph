// Canonical incident types shared across control-plane views (Overview, Incidents, Services, Egress, Artifacts).

export type IncidentSeverity = 'info' | 'warning' | 'critical'

/** Minimal incident summary attached to services, ports, and artifacts. */
export interface IncidentSummary {
  id: number
  rule: string
  severity: IncidentSeverity | string
  summary: string
  opened_at: number
}

/** Control-plane incident returned by /api/plane/incidents and /api/plane/egress. */
export interface PlaneIncident extends IncidentSummary {
  resource_id: string
  closed_at: number | null
  severity: IncidentSeverity
  evidence: Record<string, unknown> | null
}
