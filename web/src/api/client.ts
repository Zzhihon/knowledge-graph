import type { Source } from '../types'

const BASE = '/api'

export async function get<T>(path: string, params?: Record<string, string | number | boolean | null | undefined>): Promise<T> {
  const url = new URL(`${BASE}${path}`, window.location.origin)
  if (params) {
    Object.entries(params).forEach(([k, v]) => {
      if (v !== undefined && v !== null && v !== '') url.searchParams.set(k, String(v))
    })
  }
  const res = await fetch(url.toString())
  if (!res.ok) throw new Error(`GET ${path} failed: ${res.status}`)
  return res.json()
}

export async function post<T>(path: string, body: unknown): Promise<T> {
  const res = await fetch(`${BASE}${path}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) throw new Error(`POST ${path} failed: ${res.status}`)
  return res.json()
}

export async function put<T>(path: string, body: unknown): Promise<T> {
  const res = await fetch(`${BASE}${path}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) throw new Error(`PUT ${path} failed: ${res.status}`)
  return res.json()
}

export async function del<T>(path: string): Promise<T> {
  const res = await fetch(`${BASE}${path}`, { method: 'DELETE' })
  if (!res.ok) throw new Error(`DELETE ${path} failed: ${res.status}`)
  return res.json()
}

export async function postForm<T>(path: string, formData: FormData): Promise<T> {
  const res = await fetch(`${BASE}${path}`, {
    method: 'POST',
    body: formData,
  })
  if (!res.ok) throw new Error(`POST ${path} failed: ${res.status}`)
  return res.json()
}

export interface StreamSSEOptions {
  onToken: (text: string) => void
  onDone: (sources: Source[]) => void
  onStatus?: (message: string, phase?: string) => void
  onIngested?: (entryId: string) => void
  onError?: (message: string) => void
}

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

  fetch(`${BASE}${path}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
    signal: controller.signal,
  }).then(async (res) => {
    if (!res.ok || !res.body) {
      opts.onError?.(`请求失败: ${res.status}`)
      return
    }
    const reader = res.body.getReader()
    const decoder = new TextDecoder()
    let buffer = ''
    let failed = false
    let finished = false

    while (true) {
      const { done, value } = await reader.read()
      if (done) {
        // A stream that stops before `sources` or `error` would leave the page waiting forever.
        if (!finished && !failed) opts.onError?.('回答中断：服务端没有返回结果，看 kg serve 的日志')
        break
      }
      buffer += decoder.decode(value, { stream: true })

      const lines = buffer.split('\n')
      buffer = lines.pop() || ''

      let currentEvent = ''
      for (const line of lines) {
        if (line.startsWith('event: ')) {
          currentEvent = line.slice(7).trim()
        } else if (line.startsWith('data: ')) {
          try {
            const data = JSON.parse(line.slice(6))
            switch (currentEvent) {
              case 'token':
                // The server follows an error event with the same reason as a token, for older pages.
                if (!failed) opts.onToken(data.text)
                break
              case 'error':
                failed = true
                opts.onError?.(data.hint ? `${data.message}（${data.hint}）` : data.message)
                break
              case 'sources':
                finished = true
                opts.onDone(data.sources)
                break
              case 'status':
                opts.onStatus?.(data.message, data.phase)
                break
              case 'ingested':
                opts.onIngested?.(data.entry_id)
                break
            }
          } catch { /* ignore parse errors */ }
        }
      }
    }
  }).catch((err: unknown) => {
    if (err instanceof Error && err.name !== 'AbortError') {
      opts.onError?.(`连接错误: ${err.message}`)
    }
  })

  return controller
}
