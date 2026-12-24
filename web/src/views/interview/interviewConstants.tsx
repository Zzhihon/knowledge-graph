import type { CSSProperties } from 'react'
import { chipVars } from '../../components/k/Chip'

export const DIFFICULTY_TONE: Record<string, CSSProperties> = {
  easy: chipVars('--k-ok', '--k-ok-soft'),
  medium: chipVars('--k-amber-ink', '--k-amber-soft'),
  hard: chipVars('--k-hot', '--k-hot-soft'),
}

export const CATEGORY_ICONS: Record<string, string> = {
  fundamentals: '🔬',
  'tech-choices': '⚖️',
  'real-scenarios': '🛠️',
  'project-deep-dive': '🔍',
}

export interface SkillDomainOption {
  key: string
  label: string
  icon: string
  sub_domains: string[]
}

export function ConfidenceBadge({ value }: { value: number | null }) {
  if (value === null || value === undefined) return <span className="text-k-ink4">—</span>
  const pct = Math.round(value * 100)
  const color = pct >= 80 ? 'text-k-ok' : pct >= 50 ? 'text-k-amber-ink' : 'text-k-hot'
  return <span className={`k-mono text-[12.5px] font-medium ${color}`}>{pct}%</span>
}
