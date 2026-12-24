import { useState, useEffect, useCallback, type CSSProperties } from 'react'
import {
  Play, Pause, CheckCircle, XCircle, Loader2, FileText,
  ChevronDown, ChevronRight, Plus, GitMerge, SkipForward, Search,
  ChevronLeft, ChevronRight as ChevronRightIcon, FolderOpen, RotateCcw,
} from 'lucide-react'
import { get } from '../api/client'
import { Problem, Section, btn, btnPrimary, field } from '../components/k/HubBits'
import type { CourseProcessState, CourseProcessActions } from '../hooks/useCourseProcess'
import type { CourseEntryListResponse, CourseEntryItem } from '../types'

interface Props {
  onPreviewEntry?: (entryId: string) => void
  processState: CourseProcessState
  processActions: CourseProcessActions
}

const chipVars = (c: string, cs: string): CSSProperties => ({
  ['--c' as string]: `var(${c})`,
  ['--cs' as string]: `var(${cs})`,
})

export default function CourseKnowledgeView({ onPreviewEntry, processState, processActions }: Props) {
  const { files, filesLoaded, stats, phase, fileResults, summary, totalFiles, error } = processState
  const { loadFiles, loadStats, startProcess, stopProcess } = processActions

  const [workers, setWorkers] = useState(3)
  const [dryRun, setDryRun] = useState(false)
  const [qualityCheck, setQualityCheck] = useState(true)
  const [expandedFiles, setExpandedFiles] = useState<Set<number>>(new Set())
  const [selectedFiles, setSelectedFiles] = useState<Set<string>>(new Set())

  // Entry browsing state
  const [entries, setEntries] = useState<CourseEntryItem[]>([])
  const [entriesLoaded, setEntriesLoaded] = useState(false)
  const [entriesTotal, setEntriesTotal] = useState(0)
  const [entriesPage, setEntriesPage] = useState(1)
  const [entriesTotalPages, setEntriesTotalPages] = useState(1)
  const [entriesSearch, setEntriesSearch] = useState('')
  const [entriesFilter, setEntriesFilter] = useState('')

  // Load files + stats on first render
  useEffect(() => {
    if (!filesLoaded) loadFiles()
    loadStats()
  }, []) // eslint-disable-line react-hooks/exhaustive-deps

  // Reload entries when process completes
  useEffect(() => {
    if (phase === 'complete') {
      loadStats()
      fetchEntries()
    }
  }, [phase]) // eslint-disable-line react-hooks/exhaustive-deps

  const fetchEntries = useCallback(async () => {
    try {
      const params: Record<string, string> = {
        page: String(entriesPage),
        page_size: '15',
      }
      if (entriesSearch) params.search = entriesSearch
      if (entriesFilter) params.course_file = entriesFilter
      const res = await get<CourseEntryListResponse>('/course/entries', params)
      setEntries(res.items)
      setEntriesTotal(res.total)
      setEntriesTotalPages(res.total_pages)
      setEntriesLoaded(true)
    } catch {
      // backend may not be up
    }
  }, [entriesPage, entriesSearch, entriesFilter])

  useEffect(() => { fetchEntries() }, [fetchEntries])

  const toggleFile = (index: number) => {
    setExpandedFiles((prev) => {
      const next = new Set(prev)
      if (next.has(index)) next.delete(index)
      else next.add(index)
      return next
    })
  }

  const processedCount = fileResults.filter(
    (item) => item.created > 0 || item.merged > 0 || item.skipped > 0 || !!item.error,
  ).length
  // Failed files: combine in-memory SSE results + persisted backend status
  const failedFromResults = fileResults
    .filter((item) => !!item.error)
    .map((item) => item.course_file || files.find((file) => file.file_path === item.file_path)?.course_file || '')
    .filter(Boolean)
  const failedFromPersisted = files
    .filter((f) => f.last_status === 'failed')
    .map((f) => f.course_file)
  const failedCourseFiles = Array.from(new Set([...failedFromResults, ...failedFromPersisted]))
  const progressPct = totalFiles > 0 ? Math.round((processedCount / totalFiles) * 100) : 0
  const isProcessing = phase === 'process'
  const isIdle = phase === 'idle' || phase === 'complete'

  const toggleFileSelection = (courseFile: string) => {
    setSelectedFiles((prev) => {
      const next = new Set(prev)
      if (next.has(courseFile)) next.delete(courseFile)
      else next.add(courseFile)
      return next
    })
  }

  const toggleSelectAll = () => {
    if (selectedFiles.size === files.length) {
      setSelectedFiles(new Set())
    } else {
      setSelectedFiles(new Set(files.map((f) => f.course_file)))
    }
  }

  const handleStartSelected = () => {
    if (isProcessing || selectedFiles.size === 0) return
    startProcess(workers, dryRun, qualityCheck, Array.from(selectedFiles))
  }

  const handleStartAll = () => {
    if (isProcessing) return
    startProcess(workers, dryRun, qualityCheck)
  }

  const handleRetryFailed = () => {
    if (isProcessing || failedCourseFiles.length === 0) return
    startProcess(workers, dryRun, qualityCheck, failedCourseFiles)
  }

  const formatSize = (bytes: number) => {
    if (bytes < 1024) return `${bytes} B`
    if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
    return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
  }

  const statItems: [string | number, string][] = stats
    ? [
        [stats.total_files, '份课件'],
        [stats.total_entries, '条知识'],
        [stats.avg_confidence != null ? `${Math.round(stats.avg_confidence * 100)}%` : '—', '平均置信度'],
        [Object.keys(stats.domain_counts).length, '个知识域'],
      ]
    : []

  return (
    <div className="mx-auto w-full max-w-[1180px] pb-16">
      {/* Header */}
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-2">
        <h1 className="text-[28px] font-[650] tracking-[0.01em] text-k-ink">课程知识</h1>
        <span className="text-[15px] text-k-ink3">从课程课件中提取知识点，便于复习和应对考试</span>
      </div>

      {/* Metrics Strip */}
      {statItems.length > 0 && (
        <div className="mt-5 grid grid-cols-2 gap-x-8 gap-y-3 border-y border-k-line-strong py-3 sm:flex sm:flex-wrap sm:items-baseline">
          {statItems.map(([n, unit]) => (
            <span key={unit} className="inline-flex items-baseline gap-1.5">
              <span className="k-num text-[23px] font-bold leading-none tracking-[-0.02em] text-k-ink">
                {n}
              </span>
              <span className="text-[12.5px] text-k-ink4">{unit}</span>
            </span>
          ))}
        </div>
      )}

      {/* Error */}
      {error && (
        <div className="mt-5">
          <Problem message={error} />
        </div>
      )}

      {/* Source Directory + Lecture Files + Controls */}
      <Section
        title="课件源目录"
        aside={files.length > 0 ? `共 ${files.length} 个课件，已选 ${selectedFiles.size} 个` : undefined}
      >
        <div className="k-card p-5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex min-w-0 items-center gap-2 text-[13.5px] font-medium text-k-ink2">
              <FolderOpen className="h-4 w-4 shrink-0 text-k-accent" />
              <span>源路径</span>
            </div>
            {files.length > 0 && isIdle && (
              <button
                type="button"
                onClick={toggleSelectAll}
                className="text-[13px] text-k-ink3 transition-colors hover:text-k-accent"
              >
                {selectedFiles.size === files.length ? '取消全选' : '全选'}
              </button>
            )}
          </div>

          <div className="k-mono mt-2.5 break-all rounded-control border border-k-line-soft bg-k-sunk px-3 py-2 text-[12.5px] text-k-ink3">
            {stats?.source_dir || files[0]?.file_path?.replace(/\/[^/]+$/, '') || '—'}
          </div>

          <div className="mt-3 divide-y divide-k-line-soft rounded-tile border border-k-line-soft">
            {files.map((f) => {
              const checked = selectedFiles.has(f.course_file)
              return (
                <label
                  key={f.file_name}
                  className={`flex flex-wrap items-center justify-between gap-2 px-3.5 py-2.5 text-[13.5px] transition-colors ${
                    isIdle ? 'cursor-pointer hover:bg-k-sunk/60' : ''
                  } ${checked ? 'bg-k-accent-soft' : ''}`}
                >
                  <div className="flex min-w-0 flex-1 items-center gap-2.5">
                    {isIdle && (
                      <input
                        type="checkbox"
                        checked={checked}
                        onChange={() => toggleFileSelection(f.course_file)}
                        className="h-4 w-4 shrink-0 rounded-mark border-k-line-strong accent-[var(--k-accent)]"
                      />
                    )}
                    <FileText className="h-4 w-4 shrink-0 text-k-accent" />
                    <span className="min-w-0 truncate font-medium text-k-ink">{f.file_name}</span>
                    {f.last_status === 'failed' && (
                      <span
                        className="k-chip shrink-0"
                        style={chipVars('--k-hot', '--k-hot-soft')}
                        title={f.last_error || undefined}
                      >
                        失败
                      </span>
                    )}
                    {f.last_status === 'success' && (
                      <span className="k-chip shrink-0" style={chipVars('--k-ok', '--k-ok-soft')}>
                        成功
                      </span>
                    )}
                  </div>
                  <div className="flex shrink-0 items-center gap-3 text-[12.5px] text-k-ink4">
                    <span className="k-mono">{formatSize(f.size_bytes)}</span>
                    {stats?.course_file_counts[f.course_file] != null && (
                      <span className="k-chip plain" style={chipVars('--k-accent', '--k-accent-soft')}>
                        <span className="k-num">{stats.course_file_counts[f.course_file]}</span> 条目
                      </span>
                    )}
                  </div>
                </label>
              )
            })}
            {!filesLoaded && files.length === 0 && (
              <div className="py-6 text-center text-[13.5px] text-k-ink4">读取中…</div>
            )}
            {filesLoaded && files.length === 0 && (
              <div className="py-6 text-center text-[13.5px] text-k-ink4">目录中无 PDF 文件</div>
            )}
          </div>
        </div>

        {/* Extraction Controls */}
        <div className="k-card mt-3 p-5">
          <div className="flex flex-wrap items-end gap-4">
            <div>
              <label className="mb-1.5 block text-[12.5px] text-k-ink4">并发数</label>
              <select
                value={workers}
                onChange={(e) => setWorkers(Number(e.target.value))}
                disabled={isProcessing}
                className={`${field} !w-auto min-w-[116px]`}
              >
                <option value={1}>1 线程</option>
                <option value={2}>2 线程</option>
                <option value={3}>3 线程</option>
                <option value={4}>4 线程</option>
                <option value={6}>6 线程</option>
              </select>
            </div>
            <label className="flex cursor-pointer items-center gap-2 pb-2 text-[14px] text-k-ink2">
              <input
                type="checkbox"
                checked={dryRun}
                onChange={(e) => setDryRun(e.target.checked)}
                disabled={isProcessing}
                className="h-4 w-4 rounded-mark border-k-line-strong accent-[var(--k-accent)]"
              />
              预览模式
            </label>
            <label className="flex cursor-pointer items-center gap-2 pb-2 text-[14px] text-k-ink2">
              <input
                type="checkbox"
                checked={qualityCheck}
                onChange={(e) => setQualityCheck(e.target.checked)}
                disabled={isProcessing}
                className="h-4 w-4 rounded-mark border-k-line-strong accent-[var(--k-accent)]"
              />
              质量评估
            </label>
            <div className="ml-auto flex flex-wrap items-center gap-2">
              {isIdle ? (
                <>
                  {failedCourseFiles.length > 0 && (
                    <button
                      type="button"
                      onClick={handleRetryFailed}
                      style={{
                        background: 'var(--k-amber-soft)',
                        borderColor: 'color-mix(in srgb, var(--k-amber) 35%, transparent)',
                        color: 'var(--k-amber-ink)',
                      }}
                      className="inline-flex shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-full border px-3.5 py-1.5 text-[13.5px] font-semibold transition-opacity hover:opacity-85"
                    >
                      <RotateCcw className="h-4 w-4" />
                      重试失败 (<span className="k-num">{failedCourseFiles.length}</span>)
                    </button>
                  )}
                  <button
                    type="button"
                    onClick={handleStartSelected}
                    disabled={selectedFiles.size === 0}
                    className={btn}
                  >
                    <Play className="h-4 w-4" />
                    处理选中 (<span className="k-num">{selectedFiles.size}</span>)
                  </button>
                  <button
                    type="button"
                    onClick={handleStartAll}
                    disabled={files.length === 0}
                    className={btnPrimary}
                  >
                    <Play className="h-4 w-4" />
                    {dryRun ? '预览全部' : '提取全部'}
                  </button>
                </>
              ) : (
                <button
                  type="button"
                  onClick={stopProcess}
                  style={{
                    background: 'var(--k-hot-soft)',
                    borderColor: 'color-mix(in srgb, var(--k-hot) 35%, transparent)',
                    color: 'var(--k-hot)',
                  }}
                  className="inline-flex shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-full border px-4 py-1.5 text-[13.5px] font-semibold transition-opacity hover:opacity-85"
                >
                  <Pause className="h-4 w-4" />
                  停止
                </button>
              )}
            </div>
          </div>
        </div>
      </Section>

      {/* Progress & Summary */}
      {(phase === 'process' || phase === 'complete') && totalFiles > 0 && (
        <Section title="提取进度" aside={`${processedCount} / ${totalFiles} 个文件 (${progressPct}%)`}>
          <div className="k-card p-5">
            <div className="flex flex-wrap items-center justify-between gap-2 text-[14px]">
              <span className="flex items-center gap-2 font-medium text-k-ink">
                {phase === 'process' && <Loader2 className="h-4 w-4 animate-spin text-k-accent" />}
                {phase === 'complete' && <CheckCircle className="h-4 w-4 text-k-ok" />}
                {phase === 'complete' ? '课件提取完成' : '正在解析并提取知识点…'}
              </span>
              <span className="k-num text-[13.5px] text-k-ink3">
                {processedCount} / {totalFiles} ({progressPct}%)
              </span>
            </div>
            <div className="mt-3 h-2 w-full overflow-hidden rounded-full bg-k-sunk">
              <div
                className={`h-full rounded-full transition-all duration-300 ${
                  phase === 'complete' ? 'bg-k-ok' : 'bg-k-accent'
                }`}
                style={{ width: `${progressPct}%` }}
              />
            </div>

            {summary && (
              <div className="mt-4 grid grid-cols-2 gap-3 sm:grid-cols-4">
                {[
                  { label: '创建', value: summary.created, color: 'text-k-ok', bg: 'var(--k-ok-soft)', border: 'var(--k-ok)' },
                  { label: '合并', value: summary.merged, color: 'text-k-amber-ink', bg: 'var(--k-amber-soft)', border: 'var(--k-amber)' },
                  { label: '跳过', value: summary.skipped, color: 'text-k-ink3', bg: 'var(--k-sunk)', border: 'var(--k-line-strong)' },
                  { label: '失败', value: summary.failed, color: 'text-k-hot', bg: 'var(--k-hot-soft)', border: 'var(--k-hot)' },
                ].map((s) => (
                  <div
                    key={s.label}
                    className="rounded-tile border px-4 py-3 text-center"
                    style={{
                      background: s.bg,
                      borderColor: `color-mix(in srgb, ${s.border} 24%, transparent)`,
                    }}
                  >
                    <div className={`k-num text-[24px] font-bold leading-none ${s.color}`}>{s.value}</div>
                    <div className="mt-1.5 text-[12px] text-k-ink4">{s.label}</div>
                  </div>
                ))}
              </div>
            )}
          </div>
        </Section>
      )}

      {/* File Results */}
      {fileResults.length > 0 && (
        <Section title="文件处理结果" aside={`${processedCount} / ${totalFiles}`}>
          <div className="k-card max-h-[420px] divide-y divide-k-line-soft overflow-y-auto">
            {fileResults.map((fr, i) => {
              const hasEntries = fr.entries && fr.entries.length > 0
              const isExpanded = expandedFiles.has(fr.index)
              return (
                <div key={i}>
                  <div
                    className={`flex items-center justify-between gap-3 px-4 py-3 text-[13.5px] transition-colors ${
                      hasEntries ? 'cursor-pointer hover:bg-k-sunk/60' : ''
                    }`}
                    onClick={() => hasEntries && toggleFile(fr.index)}
                  >
                    <div className="flex min-w-0 items-center gap-2">
                      {hasEntries ? (
                        isExpanded
                          ? <ChevronDown className="h-4 w-4 shrink-0 text-k-ink4" />
                          : <ChevronRight className="h-4 w-4 shrink-0 text-k-ink4" />
                      ) : fr.error ? (
                        <XCircle className="h-4 w-4 shrink-0 text-k-hot" />
                      ) : (
                        <CheckCircle className="h-4 w-4 shrink-0 text-k-ok" />
                      )}
                      <span className={`truncate font-medium ${fr.error ? 'text-k-hot' : 'text-k-ink'}`}>
                        {fr.file_name}
                      </span>
                    </div>
                    <div className="flex shrink-0 items-center gap-2">
                      {(fr.retry_count ?? 0) > 0 && (
                        <span className="k-chip plain" style={chipVars('--k-accent', '--k-accent-soft')}>
                          重试 <span className="k-num">{fr.retry_count}</span> 次
                        </span>
                      )}
                      {fr.error ? (
                        <span className="k-chip" style={chipVars('--k-hot', '--k-hot-soft')}>失败</span>
                      ) : (
                        <span className="k-mono flex items-center gap-2 text-[12.5px]">
                          {(fr.created ?? 0) > 0 && <span className="text-k-ok">+{fr.created}</span>}
                          {(fr.merged ?? 0) > 0 && <span className="text-k-amber-ink">~{fr.merged}</span>}
                          {(fr.skipped ?? 0) > 0 && <span className="text-k-ink4">-{fr.skipped}</span>}
                        </span>
                      )}
                    </div>
                  </div>

                  {isExpanded && (
                    <div className="space-y-2.5 border-t border-k-line-soft bg-k-sunk/50 px-5 py-3.5">
                      {fr.attempts && fr.attempts.length > 0 && (
                        <div className="space-y-1 border-b border-k-line-soft pb-2.5">
                          {fr.attempts.map((attempt, idx) => (
                            <div key={idx} className="flex flex-wrap items-center gap-2 text-[12px] text-k-ink4">
                              <span className={`k-mono font-semibold ${attempt.success ? 'text-k-ok' : 'text-k-amber-ink'}`}>
                                #{attempt.attempt}
                              </span>
                              <span className="text-k-ink3">{attempt.strategy}</span>
                              <span>{attempt.quality_check ? '质量评估开启' : '质量评估关闭'}</span>
                              {attempt.error && <span className="truncate text-k-hot">{attempt.error}</span>}
                            </div>
                          ))}
                        </div>
                      )}
                      {fr.entries && fr.entries.map((entry, j) => (
                        <div key={j} className="flex items-start gap-2.5 text-[13px]">
                          {entry.action === 'create' && <Plus className="mt-0.5 h-3.5 w-3.5 shrink-0 text-k-ok" />}
                          {entry.action === 'merge' && <GitMerge className="mt-0.5 h-3.5 w-3.5 shrink-0 text-k-amber-ink" />}
                          {entry.action === 'skip' && <SkipForward className="mt-0.5 h-3.5 w-3.5 shrink-0 text-k-ink4" />}
                          <div className="min-w-0">
                            <button
                              type="button"
                              className={`text-left font-medium hover:underline ${
                                entry.action === 'create'
                                  ? 'text-k-ink'
                                  : entry.action === 'merge'
                                  ? 'text-k-amber-ink'
                                  : 'text-k-ink4'
                              }`}
                              onClick={() => entry.id && onPreviewEntry?.(entry.id)}
                            >
                              {entry.title}
                            </button>
                            <div className="mt-1 flex flex-wrap items-center gap-1.5">
                              {entry.domain && (
                                <span className="k-chip plain" style={chipVars('--k-ink-3', '--k-surface')}>
                                  {entry.domain}
                                </span>
                              )}
                              {entry.type && (
                                <span className="k-chip plain" style={chipVars('--k-ink-4', '--k-surface')}>
                                  {entry.type}
                                </span>
                              )}
                              {entry.merge_target && (
                                <span className="text-[12px] text-k-amber-ink">&rarr; {entry.merge_target}</span>
                              )}
                            </div>
                          </div>
                        </div>
                      ))}
                      {(!fr.entries || fr.entries.length === 0) && fr.error && (
                        <div className="text-[13px] text-k-hot">{fr.error}</div>
                      )}
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        </Section>
      )}

      {/* Course Entry List */}
      <Section title="课程知识条目" aside={`共 ${entriesTotal} 条`}>
        <div className="mb-4 flex flex-wrap items-center gap-3">
          <label className="k-search min-w-[220px] flex-1">
            <Search className="h-4 w-4 shrink-0" />
            <input
              type="text"
              placeholder="搜索条目…"
              value={entriesSearch}
              onChange={(e) => { setEntriesSearch(e.target.value); setEntriesPage(1) }}
              aria-label="搜索课程知识条目"
            />
          </label>
          <select
            value={entriesFilter}
            onChange={(e) => { setEntriesFilter(e.target.value); setEntriesPage(1) }}
            aria-label="按课件筛选"
            className={`${field} !w-auto min-w-[180px]`}
          >
            <option value="">所有课件</option>
            {files.map((f) => (
              <option key={f.course_file} value={f.course_file}>{f.file_stem}</option>
            ))}
          </select>
        </div>

        <div className="k-card overflow-hidden">
          <div className="overflow-x-auto">
            <table className="w-full text-[14px]">
              <thead>
                <tr className="border-b border-k-line bg-k-sunk/60 text-[12.5px] text-k-ink4">
                  <th className="px-4 py-3 text-left font-medium">标题</th>
                  <th className="w-28 px-4 py-3 text-left font-medium">类型</th>
                  <th className="w-32 px-4 py-3 text-left font-medium">知识域</th>
                  <th className="w-36 px-4 py-3 text-left font-medium">课件</th>
                  <th className="w-20 px-4 py-3 text-right font-medium">置信度</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-k-line-soft">
                {entries.length === 0 ? (
                  <tr>
                    <td colSpan={5} className="py-12 text-center text-[14px] text-k-ink4">
                      {!entriesLoaded ? '读取中…' : '暂无课程知识条目，点击「提取全部」处理课件'}
                    </td>
                  </tr>
                ) : (
                  entries.map((e) => (
                    <tr
                      key={e.id}
                      className="cursor-pointer transition-colors hover:bg-k-sunk/60"
                      onClick={() => onPreviewEntry?.(e.id)}
                    >
                      <td className="px-4 py-3 font-medium text-k-ink">{e.title}</td>
                      <td className="px-4 py-3">
                        <span className="k-chip plain" style={chipVars('--k-ink-3', '--k-sunk')}>
                          {e.type}
                        </span>
                      </td>
                      <td className="max-w-[140px] truncate px-4 py-3 text-[12.5px] text-k-ink4">
                        {e.domain || '—'}
                      </td>
                      <td className="max-w-[160px] truncate px-4 py-3 text-[12.5px] text-k-ink4">
                        {e.course_file || '—'}
                      </td>
                      <td className="px-4 py-3 text-right">
                        {e.confidence != null ? (
                          <span
                            className={`k-mono text-[12.5px] font-medium ${
                              Math.round(e.confidence * 100) >= 80
                                ? 'text-k-ok'
                                : Math.round(e.confidence * 100) >= 50
                                ? 'text-k-amber-ink'
                                : 'text-k-hot'
                            }`}
                          >
                            {Math.round(e.confidence * 100)}%
                          </span>
                        ) : (
                          <span className="text-k-ink4">—</span>
                        )}
                      </td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
        </div>

        {entriesTotalPages > 1 && (
          <div className="mt-4 flex items-center justify-between text-[13.5px]">
            <span className="k-num text-k-ink4">共 {entriesTotal} 条目</span>
            <div className="flex items-center gap-2">
              <button
                type="button"
                disabled={entriesPage <= 1}
                onClick={() => setEntriesPage((p) => p - 1)}
                className={btn}
                aria-label="上一页"
              >
                <ChevronLeft className="h-4 w-4" />
                上一页
              </button>
              <span className="k-num px-2 text-k-ink3">
                {entriesPage} / {entriesTotalPages}
              </span>
              <button
                type="button"
                disabled={entriesPage >= entriesTotalPages}
                onClick={() => setEntriesPage((p) => p + 1)}
                className={btn}
                aria-label="下一页"
              >
                下一页
                <ChevronRightIcon className="h-4 w-4" />
              </button>
            </div>
          </div>
        )}
      </Section>
    </div>
  )
}
