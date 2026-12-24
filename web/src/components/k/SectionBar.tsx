// Unified top bar for every kg-web view: section sub-tabs on the left, open-incident badge on the right.
// Global actions (sync / ingest / integrate / export) live in the sidebar footer to keep reading areas clean.
import type { ReactNode } from 'react'
import { childrenOf, moduleOf, sectionOf } from '../../lib/modules'

interface Props {
  activeTab: string
  onNavigate: (id: string) => void
  badge?: ReactNode
}

export default function SectionBar({ activeTab, onNavigate, badge }: Props) {
  const sec = sectionOf(activeTab)
  const children = childrenOf(sec.id)
  const mod = moduleOf(activeTab)
  const highlightedId = mod?.under ?? activeTab
  const hasTabs = children.length > 1

  // On narrow screens the mobile header already carries the badge; omit empty SectionBar entirely.
  return (
    <div
      className={`shrink-0 items-center gap-3 px-4 sm:px-10 ${
        hasTabs
          ? 'flex min-h-[52px] border-b border-k-line-soft bg-k-bg/95 py-2 backdrop-blur'
          : 'hidden h-12 bg-k-bg md:flex'
      }`}
    >
      {hasTabs && (
        <div className="k-seg" role="tablist" aria-label={`${sec.label}子页面`}>
          {children.map((m) => (
            <button
              key={m.id}
              type="button"
              role="tab"
              aria-pressed={highlightedId === m.id}
              onClick={() => onNavigate(m.id)}
            >
              {m.tabLabel ?? m.label}
            </button>
          ))}
        </div>
      )}
      {badge && <div className="ml-auto hidden shrink-0 items-center md:flex">{badge}</div>}
    </div>
  )
}
