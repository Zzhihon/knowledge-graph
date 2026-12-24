import { useState, useRef, useCallback } from 'react'
import { post } from '../api/client'
import { fetchResumableSSE } from '../api/sse'

export interface GenQuestionResult {
  index: number
  total: number
  title: string
  category: string
  difficulty: string
  file_path: string
}

export interface GenSummary {
  total_created: number
  total_failed: number
}

export type GenPhase = 'idle' | 'generating' | 'complete'

export interface InterviewGenState {
  phase: GenPhase
  model: string | null
  totalExpected: number
  results: GenQuestionResult[]
  errors: string[]
  summary: GenSummary | null
}

export interface InterviewGenActions {
  start: (params: {
    category: string | null
    project: string | null
    skill_domain: string | null
    focus_topic: string | null
    count: number
  }) => void
  stop: () => void
  dismiss: () => void
}

export function useInterviewGenerate(): [InterviewGenState, InterviewGenActions] {
  const [phase, setPhase] = useState<GenPhase>('idle')
  const [model, setModel] = useState<string | null>(null)
  const [totalExpected, setTotalExpected] = useState(0)
  const [results, setResults] = useState<GenQuestionResult[]>([])
  const [errors, setErrors] = useState<string[]>([])
  const [summary, setSummary] = useState<GenSummary | null>(null)

  const jobIdRef = useRef<string | null>(null)
  const lastSeqRef = useRef<number>(-1)
  const abortRef = useRef<AbortController | null>(null)

  const connectStream = useCallback(async (jobId: string) => {
    await fetchResumableSSE({
      buildPath: (lastEventId) => `/interview/generate/${jobId}/stream?last_event_id=${lastEventId}`,
      getInitialLastSeq: () => lastSeqRef.current,
      onSeq: (seq) => { lastSeqRef.current = seq },
      shouldContinue: () => Boolean(jobIdRef.current),
      setAbortController: (c) => { abortRef.current = c },
      onNotFound: () => {
        setPhase('idle')
        jobIdRef.current = null
      },
      onEvent: (event, data) => {
        switch (event) {
          case 'start':
            setTotalExpected((data.total_expected as number) || 0)
            setModel((data.model as string) || null)
            break
          case 'question_done':
            setResults(prev => [...prev, data as unknown as GenQuestionResult])
            break
          case 'error':
            setErrors(prev => [...prev, data.message as string])
            break
          case 'complete':
            setSummary(data as unknown as GenSummary)
            setPhase('complete')
            break
          case 'cancelled':
            setPhase('idle')
            break
        }
      },
      onComplete: () => {
        setPhase(prev => (prev === 'generating' ? 'complete' : prev))
      },
      onFatalError: (msg) => {
        setErrors(prev => [...prev, msg])
        setPhase('idle')
      },
    })
  }, [])

  const start = useCallback(
    async (params: {
      category: string | null
      project: string | null
      skill_domain: string | null
      focus_topic: string | null
      count: number
    }) => {
      setPhase('generating')
      setModel(null)
      setTotalExpected(0)
      setResults([])
      setErrors([])
      setSummary(null)
      lastSeqRef.current = -1

      try {
        const { job_id } = await post<{ job_id: string }>('/interview/generate', params)
        jobIdRef.current = job_id
        void connectStream(job_id)
      } catch (err: unknown) {
        setErrors([err instanceof Error ? err.message : '创建任务失败'])
        setPhase('idle')
      }
    },
    [connectStream],
  )

  const stop = useCallback(() => {
    abortRef.current?.abort()
    if (jobIdRef.current) {
      // Best-effort server-side cancellation after client stream is already aborted.
      post(`/interview/generate/${jobIdRef.current}/cancel`).catch(() => {})
    }
    jobIdRef.current = null
    setPhase('idle')
  }, [])

  const dismiss = useCallback(() => {
    if (phase === 'complete') {
      setPhase('idle')
      setSummary(null)
      setResults([])
      setErrors([])
      jobIdRef.current = null
    }
  }, [phase])

  const state: InterviewGenState = {
    phase,
    model,
    totalExpected,
    results,
    errors,
    summary,
  }

  const actions: InterviewGenActions = { start, stop, dismiss }

  return [state, actions]
}
