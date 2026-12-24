import { useState, useRef, useCallback } from 'react'
import { post } from '../api/client'
import { fetchResumableSSE } from '../api/sse'

export interface IntegrateEvent {
  seq: number
  event: string
  entry_id?: string
  phase?: string
  message?: string
  [key: string]: unknown
}

export interface IntegrateSummary {
  total_entries: number
  interview_linked: number
  interview_generated: number
  moc_updated: number
  relations_added: number
}

export type IntegratePhase = 'idle' | 'running' | 'complete'

export interface IntegrateState {
  phase: IntegratePhase
  events: IntegrateEvent[]
  currentMessage: string
  totalEntries: number
  processedEntries: number
  summary: IntegrateSummary | null
  errors: string[]
}

export interface IntegrateActions {
  start: (entryIds: string[], opts?: { dryRun?: boolean; skipInterview?: boolean }) => void
  startAll: (opts?: { dryRun?: boolean; skipInterview?: boolean; types?: string[]; domains?: string[] }) => void
  stop: () => void
  dismiss: () => void
}

export function useIntegrate(): [IntegrateState, IntegrateActions] {
  const [phase, setPhase] = useState<IntegratePhase>('idle')
  const [events, setEvents] = useState<IntegrateEvent[]>([])
  const [currentMessage, setCurrentMessage] = useState('')
  const [totalEntries, setTotalEntries] = useState(0)
  const [processedEntries, setProcessedEntries] = useState(0)
  const [summary, setSummary] = useState<IntegrateSummary | null>(null)
  const [errors, setErrors] = useState<string[]>([])

  const jobIdRef = useRef<string | null>(null)
  const lastSeqRef = useRef<number>(-1)
  const abortRef = useRef<AbortController | null>(null)

  const connectStream = useCallback(async (jobId: string) => {
    await fetchResumableSSE({
      buildPath: (lastEventId) => `/integrate/${jobId}/stream?last_event_id=${lastEventId}`,
      getInitialLastSeq: () => lastSeqRef.current,
      onSeq: (seq) => { lastSeqRef.current = seq },
      shouldContinue: () => Boolean(jobIdRef.current),
      setAbortController: (c) => { abortRef.current = c },
      onNotFound: () => {
        setPhase('idle')
        jobIdRef.current = null
      },
      onEvent: (event, data) => {
        const evt: IntegrateEvent = { ...(data as IntegrateEvent), event }
        setEvents(prev => [...prev, evt])

        switch (event) {
          case 'start':
            setTotalEntries((data.total as number) || 0)
            break
          case 'phase':
            setCurrentMessage((data.message as string) || '')
            break
          case 'entry_done':
            setProcessedEntries((data.index as number) || 0)
            break
          case 'error':
            setErrors(prev => [...prev, data.message as string])
            break
          case 'complete':
            setSummary(data as unknown as IntegrateSummary)
            setPhase('complete')
            break
          case 'cancelled':
            setPhase('idle')
            break
        }
      },
      onComplete: () => {
        setPhase(prev => (prev === 'running' ? 'complete' : prev))
      },
      onFatalError: (msg) => {
        setErrors(prev => [...prev, msg])
        setPhase('idle')
      },
    })
  }, [])

  const start = useCallback(
    async (entryIds: string[], opts?: { dryRun?: boolean; skipInterview?: boolean }) => {
      setPhase('running')
      setEvents([])
      setCurrentMessage('启动整合网关...')
      setTotalEntries(0)
      setProcessedEntries(0)
      setSummary(null)
      setErrors([])
      lastSeqRef.current = -1

      try {
        const { job_id } = await post<{ job_id: string }>('/integrate', {
          entry_ids: entryIds,
          dry_run: opts?.dryRun ?? false,
          skip_interview: opts?.skipInterview ?? false,
        })
        jobIdRef.current = job_id
        void connectStream(job_id)
      } catch (err: unknown) {
        setErrors([err instanceof Error ? err.message : '创建整合任务失败'])
        setPhase('idle')
      }
    },
    [connectStream],
  )

  const startAll = useCallback(
    async (opts?: { dryRun?: boolean; skipInterview?: boolean; types?: string[]; domains?: string[] }) => {
      setPhase('running')
      setEvents([])
      setCurrentMessage('收集全部条目...')
      setTotalEntries(0)
      setProcessedEntries(0)
      setSummary(null)
      setErrors([])
      lastSeqRef.current = -1

      try {
        const data = await post<{ job_id?: string; total?: number; error?: string }>('/integrate/all', {
          dry_run: opts?.dryRun ?? false,
          skip_interview: opts?.skipInterview ?? false,
          types: opts?.types ?? null,
          domains: opts?.domains ?? null,
        })

        if (!data.job_id) {
          setErrors([data.error || '没有符合条件的条目'])
          setPhase('idle')
          return
        }

        setTotalEntries(data.total || 0)
        setCurrentMessage(`启动整合: ${data.total} 个条目...`)
        jobIdRef.current = data.job_id
        void connectStream(data.job_id)
      } catch (err: unknown) {
        setErrors([err instanceof Error ? err.message : '创建全量整合任务失败'])
        setPhase('idle')
      }
    },
    [connectStream],
  )

  const stop = useCallback(() => {
    abortRef.current?.abort()
    if (jobIdRef.current) {
      // Best-effort server-side cancellation after client stream is already aborted.
      post(`/integrate/${jobIdRef.current}/cancel`).catch(() => {})
    }
    jobIdRef.current = null
    setPhase('idle')
  }, [])

  const dismiss = useCallback(() => {
    if (phase === 'complete') {
      setPhase('idle')
      setSummary(null)
      setEvents([])
      setErrors([])
      setCurrentMessage('')
      jobIdRef.current = null
    }
  }, [phase])

  const state: IntegrateState = {
    phase, events, currentMessage, totalEntries,
    processedEntries, summary, errors,
  }

  const actions: IntegrateActions = { start, startAll, stop, dismiss }

  return [state, actions]
}
