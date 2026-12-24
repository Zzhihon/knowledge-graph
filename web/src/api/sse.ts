import type { Source } from '../types'
import { ApiError, buildUrl, extractErrorInfo, type QueryParams } from './client.ts'

export interface SSEFrame<T = Record<string, unknown>> {
  event: string
  data: T | null
  rawData: string
  id: string | null
  parseError: Error | null
}

export interface SSEParser {
  feed(chunk: string): void
  flush(): void
}

/**
 * Stateful SSE parser that preserves event/data/id state across arbitrary chunk boundaries,
 * supports LF and CRLF line endings, ignores comment lines, safely parses JSON payloads,
 * and flushes any trailing unterminated frame on EOF.
 */
export function createSSEParser(onEvent: (frame: SSEFrame) => void): SSEParser {
  let lineBuffer = ''
  let eventName = ''
  let eventId: string | null = null
  let dataLines: string[] = []

  const dispatch = () => {
    if (dataLines.length === 0) {
      eventName = ''
      eventId = null
      return
    }
    const rawData = dataLines.join('\n')
    let parsed: Record<string, unknown> | null = null
    let parseError: Error | null = null
    try {
      parsed = JSON.parse(rawData) as Record<string, unknown>
    } catch (err) {
      parseError = err instanceof Error ? err : new Error(String(err))
    }

    const frame: SSEFrame = {
      event: eventName || 'message',
      data: parsed,
      rawData,
      id: eventId,
      parseError,
    }

    eventName = ''
    eventId = null
    dataLines = []
    onEvent(frame)
  }

  const processLine = (rawLine: string) => {
    const line = rawLine.endsWith('\r') ? rawLine.slice(0, -1) : rawLine
    if (line === '') {
      dispatch()
      return
    }
    if (line.startsWith(':')) {
      return
    }
    const colon = line.indexOf(':')
    const field = colon === -1 ? line : line.slice(0, colon)
    let value = colon === -1 ? '' : line.slice(colon + 1)
    if (value.startsWith(' ')) value = value.slice(1)

    if (field === 'event') {
      eventName = value.trim()
    } else if (field === 'data') {
      dataLines.push(value)
    } else if (field === 'id') {
      eventId = value
    }
  }

  return {
    feed(chunk: string) {
      if (!chunk) return
      lineBuffer += chunk
      const lines = lineBuffer.split('\n')
      lineBuffer = lines.pop() ?? ''
      for (const line of lines) {
        processLine(line)
      }
    },
    flush() {
      if (lineBuffer.length > 0) {
        processLine(lineBuffer)
        lineBuffer = ''
      }
      dispatch()
    },
  }
}

/** Consume a ReadableStream<Uint8Array> and emit parsed SSE frames until EOF. */
export async function consumeSSEStream(
  body: ReadableStream<Uint8Array>,
  onEvent: (frame: SSEFrame) => void,
): Promise<void> {
  const reader = body.getReader()
  const decoder = new TextDecoder()
  const parser = createSSEParser(onEvent)

  try {
    while (true) {
      const { done, value } = await reader.read()
      if (done) {
        const tail = decoder.decode()
        if (tail) parser.feed(tail)
        parser.flush()
        break
      }
      parser.feed(decoder.decode(value, { stream: true }))
    }
  } finally {
    reader.releaseLock()
  }
}

export interface FetchSSEOptions {
  method?: 'GET' | 'POST'
  params?: QueryParams
  body?: unknown
  signal?: AbortSignal
  base?: string
  onOpen?: () => void
  onEvent: (frame: SSEFrame) => void
}

/** Open an SSE HTTP endpoint through the single transport boundary and stream parsed frames. */
export async function fetchSSE(path: string, opts: FetchSSEOptions): Promise<void> {
  const { method = 'GET', params, body, signal, base, onOpen, onEvent } = opts
  const init: RequestInit = { method, signal }
  if (body !== undefined) {
    init.headers = { 'Content-Type': 'application/json' }
    init.body = JSON.stringify(body)
  }

  let res: Response
  try {
    res = await fetch(buildUrl(path, params, base), init)
  } catch (err) {
    if (err instanceof Error && err.name === 'AbortError') throw err
    throw new ApiError({
      status: 0,
      message: `连接错误: ${err instanceof Error ? err.message : String(err)}`,
    })
  }

  if (!res.ok) {
    const raw = await res.text().catch(() => '')
    let parsed: unknown = null
    if (raw) {
      try { parsed = JSON.parse(raw) } catch { parsed = null }
    }
    const info = extractErrorInfo(parsed ?? (raw || null), res.status, `请求失败: ${res.status}`)
    throw new ApiError({
      status: res.status,
      message: info.message,
      detail: info.detail,
      error: info.error,
      issues: info.issues,
      source: info.source,
      body: parsed ?? (raw || null),
    })
  }

  if (!res.body) {
    throw new ApiError({ status: res.status, message: '服务端未返回流式响应' })
  }

  onOpen?.()
  await consumeSSEStream(res.body, onEvent)
}

export interface ResumableSSEOptions {
  buildPath: (lastEventId: number) => string
  getInitialLastSeq?: () => number
  onSeq?: (seq: number) => void
  onEvent: (event: string, data: Record<string, unknown>) => void
  onNotFound?: () => void
  onComplete?: () => void
  onFatalError?: (message: string) => void
  shouldContinue?: () => boolean
  setAbortController?: (controller: AbortController) => void
  maxRetries?: number
  baseDelayMs?: number
}

/**
 * Shared resumable SSE stream client with `last_event_id` tracking and exponential backoff.
 * Used by long-running job streams (`useIntegrate`, `useInterviewGenerate`).
 */
export async function fetchResumableSSE(opts: ResumableSSEOptions): Promise<void> {
  const maxRetries = opts.maxRetries ?? 3
  const baseDelayMs = opts.baseDelayMs ?? 1000
  let lastSeq = opts.getInitialLastSeq ? opts.getInitialLastSeq() : -1
  let retries = 0

  while (!opts.shouldContinue || opts.shouldContinue()) {
    const controller = new AbortController()
    opts.setAbortController?.(controller)

    try {
      await fetchSSE(opts.buildPath(lastSeq), {
        method: 'GET',
        signal: controller.signal,
        onOpen: () => {
          retries = 0
        },
        onEvent: (frame) => {
          if (frame.parseError || !frame.data) return
          if (typeof frame.data.seq === 'number') {
            lastSeq = frame.data.seq
            opts.onSeq?.(lastSeq)
          }
          opts.onEvent(frame.event, frame.data)
        },
      })
      opts.onComplete?.()
      return
    } catch (err) {
      if (err instanceof Error && err.name === 'AbortError') return
      if (err instanceof ApiError && err.status === 404) {
        opts.onNotFound?.()
        return
      }

      retries++
      if (retries > maxRetries || (opts.shouldContinue && !opts.shouldContinue())) {
        opts.onFatalError?.(err instanceof Error ? err.message : '连接失败')
        return
      }

      const delay = baseDelayMs * Math.pow(2, retries - 1)
      await new Promise((resolve) => setTimeout(resolve, delay))
    }
  }
}

export interface StreamSSEOptions {
  onToken: (text: string) => void
  onDone: (sources: Source[]) => void
  onStatus?: (message: string, phase?: string) => void
  onIngested?: (entryId: string) => void
  onError?: (message: string) => void
}

/** Streaming helper for `/ask` chat responses built on the canonical SSE parser. */
export function streamSSE(
  path: string,
  body: unknown,
  onTokenOrOpts: ((text: string) => void) | StreamSSEOptions,
  onDone?: (sources: Source[]) => void,
): AbortController {
  const opts: StreamSSEOptions = typeof onTokenOrOpts === 'function'
    ? { onToken: onTokenOrOpts, onDone: onDone! }
    : onTokenOrOpts

  const controller = new AbortController()
  let failed = false
  let finished = false

  fetchSSE(path, {
    method: 'POST',
    body,
    signal: controller.signal,
    onEvent: (frame) => {
      if (frame.parseError || !frame.data) return
      const data = frame.data
      switch (frame.event) {
        case 'token':
          if (!failed && typeof data.text === 'string') opts.onToken(data.text)
          break
        case 'error':
          failed = true
          opts.onError?.(
            typeof data.hint === 'string' && data.hint
              ? `${String(data.message ?? '')}（${data.hint}）`
              : String(data.message ?? '请求失败'),
          )
          break
        case 'sources':
          finished = true
          opts.onDone((data.sources as Source[]) ?? [])
          break
        case 'status':
          opts.onStatus?.(String(data.message ?? ''), typeof data.phase === 'string' ? data.phase : undefined)
          break
        case 'ingested':
          if (typeof data.entry_id === 'string') opts.onIngested?.(data.entry_id)
          break
      }
    },
  })
    .then(() => {
      // A stream that stops before `sources` or `error` would leave the page waiting forever.
      if (!finished && !failed && !controller.signal.aborted) {
        opts.onError?.('回答中断：服务端没有返回结果，看 kg serve 的日志')
      }
    })
    .catch((err: unknown) => {
      if (err instanceof Error && err.name === 'AbortError') return
      opts.onError?.(err instanceof Error ? err.message : `连接错误: ${String(err)}`)
    })

  return controller
}
