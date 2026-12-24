import type { CSSProperties, ReactNode } from 'react'

export type ChipTone = 'accent' | 'ok' | 'amber' | 'hot' | 'violet' | 'muted' | 'neutral'

/** Build `--c` / `--cs` CSS custom properties consumed by `.k-chip` and `.k-callout`. */
export function chipVars(ink: string, soft: string): CSSProperties {
  return {
    ['--c' as string]: ink.startsWith('var(') ? ink : `var(${ink})`,
    ['--cs' as string]: soft.startsWith('var(') ? soft : `var(${soft})`,
  }
}

export const CHIP_TONES: Record<ChipTone, CSSProperties> = {
  accent: chipVars('--k-accent', '--k-accent-soft'),
  ok: chipVars('--k-ok', '--k-ok-soft'),
  amber: chipVars('--k-amber-ink', '--k-amber-soft'),
  hot: chipVars('--k-hot', '--k-hot-soft'),
  violet: chipVars('--k-violet', '--k-violet-soft'),
  muted: chipVars('--k-ink-4', '--k-line-soft'),
  neutral: chipVars('--k-ink-3', '--k-sunk'),
}

export interface ChipProps {
  tone?: ChipTone
  style?: CSSProperties
  plain?: boolean
  className?: string
  title?: string
  children: ReactNode
}

/** Canonical `.k-chip` pill primitive replacing per-view inline `--c`/`--cs` helpers. */
export function Chip({ tone, style, plain, className = '', title, children }: ChipProps) {
  const resolvedStyle = style ?? (tone ? CHIP_TONES[tone] : undefined)
  return (
    <span
      className={`k-chip${plain ? ' plain' : ''}${className ? ` ${className}` : ''}`}
      style={resolvedStyle}
      title={title}
    >
      {children}
    </span>
  )
}
