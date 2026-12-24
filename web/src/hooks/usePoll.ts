import { useCallback, useEffect, useRef, useState, type Dispatch, type SetStateAction } from 'react'

export const DEFAULT_POLL_MS = 30_000

export interface UsePollOptions {
  /** Polling interval in milliseconds. Defaults to 30_000. */
  intervalMs?: number
  /** When false, performs initial load and manual refreshes without periodic polling. Defaults to true. */
  poll?: boolean
}

export interface UsePollResult<T> {
  data: T | null
  setData: Dispatch<SetStateAction<T | null>>
  error: string
  at: Date | null
  refresh: () => Promise<void>
}

/**
 * Visibility-aware, in-flight-guarded polling hook:
 * - Fetches immediately on mount or when `load` changes.
 * - Pauses interval ticks while `document.hidden` is true.
 * - Immediately refreshes when the tab becomes visible again.
 * - Never overlaps in-flight requests and keeps the last good `data` on failure.
 */
export function usePoll<T>(
  load: () => Promise<T>,
  intervalOrOptions: number | UsePollOptions = DEFAULT_POLL_MS,
): UsePollResult<T> {
  const intervalMs = typeof intervalOrOptions === 'number'
    ? intervalOrOptions
    : (intervalOrOptions.intervalMs ?? DEFAULT_POLL_MS)
  const poll = typeof intervalOrOptions === 'number'
    ? true
    : (intervalOrOptions.poll ?? true)

  const [data, setData] = useState<T | null>(null)
  const [error, setError] = useState('')
  const [at, setAt] = useState<Date | null>(null)
  const busyRef = useRef(false)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const refresh = useCallback(async () => {
    if (busyRef.current) return
    busyRef.current = true
    try {
      const next = await load()
      if (!mountedRef.current) return
      setData(next)
      setError('')
      setAt(new Date())
    } catch (err) {
      if (!mountedRef.current) return
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      busyRef.current = false
    }
  }, [load])

  useEffect(() => {
    void refresh()
    if (!poll || intervalMs <= 0) return

    const timer = window.setInterval(() => {
      if (!document.hidden) void refresh()
    }, intervalMs)

    const onVisibilityChange = () => {
      if (!document.hidden) void refresh()
    }
    document.addEventListener('visibilitychange', onVisibilityChange)

    return () => {
      window.clearInterval(timer)
      document.removeEventListener('visibilitychange', onVisibilityChange)
    }
  }, [refresh, intervalMs, poll])

  return { data, setData, error, at, refresh }
}
