import { useState, useRef, useCallback } from 'react'
import { get } from '../api/client'
import { fetchSSE } from '../api/sse'
import type {
  CourseFileInfo,
  CourseFileResult,
  CourseFilesResponse,
  CourseProcessSummary,
  CourseStats,
} from '../types'

export type CoursePhase = 'idle' | 'process' | 'complete'

export interface CourseProcessState {
  phase: CoursePhase
  files: CourseFileInfo[]
  filesLoaded: boolean
  stats: CourseStats | null
  totalFiles: number
  fileResults: CourseFileResult[]
  summary: CourseProcessSummary | null
  error: string | null
}

export interface CourseProcessActions {
  loadFiles: () => void
  loadStats: () => void
  startProcess: (workers: number, dryRun: boolean, qualityCheck: boolean, courseFiles?: string[]) => void
  stopProcess: () => void
}

export function useCourseProcess(): [CourseProcessState, CourseProcessActions] {
  const [phase, setPhase] = useState<CoursePhase>('idle')
  const [files, setFiles] = useState<CourseFileInfo[]>([])
  const [filesLoaded, setFilesLoaded] = useState(false)
  const [stats, setStats] = useState<CourseStats | null>(null)
  const [totalFiles, setTotalFiles] = useState(0)
  const [fileResults, setFileResults] = useState<CourseFileResult[]>([])
  const [summary, setSummary] = useState<CourseProcessSummary | null>(null)
  const [error, setError] = useState<string | null>(null)
  const abortRef = useRef<AbortController | null>(null)

  const loadFiles = useCallback(async (force = false) => {
    if (filesLoaded && !force) return
    try {
      const data = await get<CourseFilesResponse>('/course/files')
      setFiles(data.files || [])
      setFilesLoaded(true)
    } catch (err) {
      setError(err instanceof Error ? `无法加载课程文件列表：${err.message}` : '无法加载课程文件列表')
    }
  }, [filesLoaded])

  const loadStats = useCallback(async () => {
    try {
      const data = await get<CourseStats>('/course/stats')
      setStats(data)
    } catch (err) {
      setError(err instanceof Error ? `无法加载课程统计：${err.message}` : '无法加载课程统计')
    }
  }, [])

  const handleEvent = useCallback((event: string, data: Record<string, unknown>) => {
    switch (event) {
      case 'phase':
        if (data.phase === 'process') {
          setPhase('process')
          setTotalFiles(data.total_files as number)
        }
        break
      case 'file_done':
        setFileResults(prev => {
          const existing = prev.find(item => item.file_path === data.file_path)
          if (!existing) return [...prev, data as unknown as CourseFileResult]
          return prev.map(item => item.file_path === data.file_path
            ? { ...item, ...(data as unknown as CourseFileResult) }
            : item)
        })
        break
      case 'file_retry':
        setFileResults(prev => {
          const existing = prev.find(item => item.file_path === data.file_path)
          const nextAttempt = data as unknown as NonNullable<CourseFileResult['attempts']>[number]
          if (!existing) {
            return [...prev, {
              index: data.index as number,
              total: data.total as number,
              file_name: data.file_name as string,
              file_path: data.file_path as string,
              course_file: '',
              created: 0,
              merged: 0,
              skipped: 0,
              entries: [],
              retry_count: (data.attempt as number) - 1,
              attempts: [nextAttempt],
            }]
          }
          return prev.map(item => {
            if (item.file_path !== data.file_path) return item
            return {
              ...item,
              retry_count: (data.attempt as number) - 1,
              attempts: [...(item.attempts || []), nextAttempt],
            }
          })
        })
        break
      case 'file_failed':
        setFileResults(prev => [...prev, { ...data, error: data.error as string } as unknown as CourseFileResult])
        break
      case 'complete':
        setSummary(data as unknown as CourseProcessSummary)
        setPhase('complete')
        // Refresh files to pick up persisted status
        void loadFiles(true)
        break
      case 'error':
        setError(data.message as string)
        setPhase('idle')
        break
    }
  }, [loadFiles])

  const startProcess = useCallback(async (workers: number, dryRun: boolean, qualityCheck: boolean, courseFiles?: string[]) => {
    setPhase('process')
    setFileResults([])
    setSummary(null)
    setError(null)
    setTotalFiles(0)

    const controller = new AbortController()
    abortRef.current = controller

    try {
      await fetchSSE('/course/process', {
        method: 'POST',
        body: {
          workers,
          dry_run: dryRun,
          quality_check: qualityCheck,
          course_files: courseFiles && courseFiles.length > 0 ? courseFiles : null,
        },
        signal: controller.signal,
        onEvent: (frame) => {
          if (frame.parseError || !frame.data) return
          handleEvent(frame.event, frame.data)
        },
      })

      // If stream ends without explicit 'complete' event
      setPhase(prev => prev === 'process' ? 'complete' : prev)
    } catch (err: unknown) {
      if (err instanceof Error && err.name !== 'AbortError') {
        setError(err.message)
        setPhase('idle')
      }
    }
  }, [handleEvent])

  const stopProcess = useCallback(() => {
    abortRef.current?.abort()
    setPhase('idle')
  }, [])

  const state: CourseProcessState = {
    phase, files, filesLoaded, stats, totalFiles,
    fileResults, summary, error,
  }

  const actions: CourseProcessActions = { loadFiles: () => { void loadFiles(false) }, loadStats, startProcess, stopProcess }

  return [state, actions]
}
