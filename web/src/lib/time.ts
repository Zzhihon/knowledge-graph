// Canonical relative, clock, date-time, and duration formatters shared across kg-web.

export type TimeInput = number | string | Date | null | undefined

const pad = (n: number) => String(n).padStart(2, '0')

/** Convert Unix seconds (< 1e11), Unix ms, ISO string, or Date into a valid Date (or null). */
export function toDate(input: TimeInput): Date | null {
  if (input === null || input === undefined || input === '') return null
  if (input instanceof Date) {
    return Number.isNaN(input.getTime()) ? null : input
  }
  if (typeof input === 'number') {
    if (!Number.isFinite(input) || input === 0) return null
    const ms = Math.abs(input) < 1e11 ? input * 1000 : input
    const d = new Date(ms)
    return Number.isNaN(d.getTime()) ? null : d
  }
  const d = new Date(input)
  return Number.isNaN(d.getTime()) ? null : d
}

export function sameDay(a: Date, b: Date): boolean {
  return a.getFullYear() === b.getFullYear()
    && a.getMonth() === b.getMonth()
    && a.getDate() === b.getDate()
}

/** "HH:MM" in local time. */
export function formatHm(input: TimeInput): string {
  const d = toDate(input)
  if (!d) return ''
  return `${pad(d.getHours())}:${pad(d.getMinutes())}`
}

/** "MM-DD HH:MM" in local time. */
export function formatMonthDayTime(input: TimeInput): string {
  const d = toDate(input)
  if (!d) return ''
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`
}

/** "今天 14:05", "昨天 09:00", or "11-03 09:00". */
export function formatWhen(input: TimeInput, now?: TimeInput, empty = ''): string {
  const d = toDate(input)
  if (!d) return empty
  const ref = toDate(now) ?? new Date()
  const yesterday = new Date(ref)
  yesterday.setDate(ref.getDate() - 1)
  const day = sameDay(d, ref)
    ? '今天'
    : sameDay(d, yesterday)
      ? '昨天'
      : `${pad(d.getMonth() + 1)}-${pad(d.getDate())}`
  return `${day} ${formatHm(d)}`
}

export interface FormatAgoOptions {
  now?: TimeInput
  empty?: string
  allowFuture?: boolean
}

/** Relative time string: "刚刚" / "N 分钟前" / "N 小时前" / "N 天前". */
export function formatAgo(input: TimeInput, opts: FormatAgoOptions = {}): string {
  const d = toDate(input)
  if (!d) return opts.empty ?? ''
  const ref = toDate(opts.now) ?? new Date()
  const s = (ref.getTime() - d.getTime()) / 1000
  if (s < 0 && opts.allowFuture) return `${Math.round(-s / 60)} 分钟后`
  if (s < 90) return '刚刚'
  if (s < 3600) return `${Math.round(s / 60)} 分钟前`
  if (s < 86400) return `${Math.round(s / 3600)} 小时前`
  return `${Math.round(s / 86400)} 天前`
}

/** Countdown string: "到点了" / "N 分钟后" / "N 小时后" / "N 天后". */
export function formatUntil(input: TimeInput, now?: TimeInput): string {
  const d = toDate(input)
  if (!d) return ''
  const ref = toDate(now) ?? new Date()
  const s = (d.getTime() - ref.getTime()) / 1000
  if (s <= 0) return '到点了'
  if (s < 3600) return `${Math.max(1, Math.round(s / 60))} 分钟后`
  if (s < 86400) return `${Math.round(s / 3600)} 小时后`
  return `${Math.round(s / 86400)} 天后`
}

/** Duration between two timestamps: "N 秒" / "N 分钟" / "X.X 小时". */
export function formatDuration(from: TimeInput, to: TimeInput): string {
  const a = toDate(from)
  const b = toDate(to)
  if (!a || !b) return ''
  const s = Math.max(0, (b.getTime() - a.getTime()) / 1000)
  if (s < 60) return `${Math.round(s)} 秒`
  if (s < 3600) return `${Math.round(s / 60)} 分钟`
  return `${(s / 3600).toFixed(1)} 小时`
}

/** Duration given in seconds (coarse, minute+): "N 分钟" / "X.X 小时". */
export function formatDurationSeconds(seconds: number): string {
  const s = Math.max(0, seconds)
  return s < 3600 ? `${Math.round(s / 60)} 分钟` : `${(s / 3600).toFixed(1)} 小时`
}

/** Duration given in minutes: "N 分钟" / "N 小时" / "N 天". */
export function formatDurationMinutes(minutes: number): string {
  if (minutes < 90) return `${minutes} 分钟`
  if (minutes < 2880) return `${Math.round(minutes / 60)} 小时`
  return `${Math.round(minutes / 1440)} 天`
}

/** Countdown clock format "M:SS" (e.g. exam timer). */
export function formatClock(seconds: number): string {
  const clamped = Math.max(0, Math.floor(seconds))
  const m = Math.floor(clamped / 60)
  const s = clamped % 60
  return `${m}:${pad(s)}`
}

/** Day-level relative date: "今天" / "昨天" / "N天前" / "M月D日". */
export function formatRelativeDate(input: TimeInput, now?: TimeInput): string {
  const d = toDate(input)
  if (!d) return ''
  const ref = toDate(now) ?? new Date()
  const diffDays = Math.floor((ref.getTime() - d.getTime()) / 86_400_000)
  if (diffDays <= 0) return '今天'
  if (diffDays === 1) return '昨天'
  if (diffDays < 14) return `${diffDays}天前`
  return `${d.getMonth() + 1}月${d.getDate()}日`
}

/** Full local date-time "YYYY/MM/DD HH:MM" with optional Unix-second fallback. */
export function formatDateTime(iso: string | null | undefined, fallbackTs?: number | null): string {
  const d = toDate(iso) ?? toDate(fallbackTs)
  if (!d) return typeof iso === 'string' ? iso : ''
  return `${d.getFullYear()}/${pad(d.getMonth() + 1)}/${pad(d.getDate())} ${formatHm(d)}`
}
