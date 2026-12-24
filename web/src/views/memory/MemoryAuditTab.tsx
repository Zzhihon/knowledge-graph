import { chipVars } from '../../components/k/Chip'
import { Empty } from '../../components/k/Empty'
import { Section } from '../../components/k/HubBits'
import { AUDIT_ACTION_LABEL, type MemoryAuditEvent } from '../../lib/memory'
import { formatDateTime } from '../../lib/time'
import { AUDIT_TONE } from './memoryHelpers'

export function MemoryAuditTab({ events }: { events: MemoryAuditEvent[] }) {
  return (
    <Section title="不可变审计日志" aside={`最近 ${events.length} 条记录`} className="mt-6">
      {events.length === 0 ? (
        <Empty>暂无审计事件。</Empty>
      ) : (
        <div className="k-card divide-y divide-k-line-soft">
          {events.map((ev) => {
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
                  style={AUDIT_TONE[ev.action] ?? chipVars('--k-ink-3', '--k-line-soft')}
                >
                  {AUDIT_ACTION_LABEL[ev.action] ?? ev.action}
                </span>
                <span className="k-chip plain" style={chipVars('--k-ink-2', '--k-sunk')}>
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
  )
}
