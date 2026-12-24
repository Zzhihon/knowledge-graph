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
 * - Never overlaps in-flight requests for the same `load` generation, while allowing a newer
 *   `load` (e.g. changed filter params) to run immediately and supersede any older in-flight poll.
 * - Keeps the last good `data` on failure.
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
  const genRef = useRef(0)
  const inFlightGenRef = useRef<number | null>(null)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      genRef.current++
    }
  }, [])

  const runLoad = useCallback(async (gen: number) => {
    // Skip overlapping ticks for the same load generation, but never block a newer generation.
    if (inFlightGenRef.current === gen) return
    inFlightGenRef.current = gen
    try {
      const next = await load()
      if (!mountedRef.current || gen !== genRef.current) return
      setData(next)
      setError('')
      setAt(new Date())
    } catch (err) {
      if (!mountedRef.current || gen !== genRef.current) return
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      if (inFlightGenRef.current === gen) {
        inFlightGenRef.current = null
      }
    }
  }, [load])

  const refresh = useCallback(() => runLoad(genRef.current), [runLoad])

  useEffect(() => {
    const gen = ++genRef.current
    void runLoad(gen)
    if (!poll || intervalMs <= 0) return

    const timer = window.setInterval(() => {
      if (!document.hidden) void runLoad(gen)
    }, intervalMs)

    const onVisibilityChange = () => {
      if (!document.hidden) void runLoad(gen)
    }
    document.addEventListener('visibilitychange', onVisibilityChange)

    return () => {
      window.clearInterval(timer)
      document.removeEventListener('visibilitychange', onVisibilityChange)
    }
  }, [runLoad, intervalMs, poll])

  return { data, setData, error, at, refresh }
}
