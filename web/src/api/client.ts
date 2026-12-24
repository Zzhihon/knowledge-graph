const BASE = '/api'

export type QueryParams = Record<string, string | number | boolean | null | undefined>

export interface ApiErrorInit {
  status: number
  message: string
  detail?: string | null
  error?: string | null
  issues?: string[]
  source?: string | null
  body?: unknown
}

/** Structured HTTP/network error preserving FastAPI `{detail}` and hub `{error, issues, source}`. */
export class ApiError extends Error {
  status: number
  detail: string | null
  error: string | null
  issues: string[]
  source: string | null
  body: unknown

  constructor(init: ApiErrorInit) {
    super(init.message)
    this.name = 'ApiError'
    this.status = init.status
    this.detail = init.detail ?? null
    this.error = init.error ?? null
    this.issues = init.issues ?? []
    this.source = init.source ?? null
    this.body = init.body ?? null
  }

  get fromHub(): boolean {
    return this.source === 'hub'
  }
}

export interface ExtractedErrorInfo {
  message: string
  detail: string | null
  error: string | null
  issues: string[]
  source: string | null
}

/** Extract user-facing error fields from FastAPI / hub / plain-text responses. */
export function extractErrorInfo(
  body: unknown,
  status: number,
  fallbackMessage?: string,
): ExtractedErrorInfo {
  let detail: string | null = null
  let error: string | null = null
  let issues: string[] = []
  let source: string | null = null
  let genericMessage: string | null = null

  if (body && typeof body === 'object') {
    const rec = body as Record<string, unknown>
    if (typeof rec.detail === 'string' && rec.detail.trim()) {
      detail = rec.detail.trim()
    } else if (Array.isArray(rec.detail) && rec.detail.length > 0) {
      const msgs = rec.detail
        .map((item) => {
          if (typeof item === 'string') return item.trim()
          if (item && typeof item === 'object' && 'msg' in item) {
            return String((item as Record<string, unknown>).msg ?? '').trim()
          }
          return ''
        })
        .filter(Boolean)
      if (msgs.length > 0) detail = msgs.join('；')
    }
    if (typeof rec.error === 'string' && rec.error.trim()) {
      error = rec.error.trim()
    }
    if (typeof rec.message === 'string' && rec.message.trim()) {
      genericMessage = rec.message.trim()
    }
    if (Array.isArray(rec.issues)) {
      issues = rec.issues.map((x) => String(x)).filter(Boolean)
    }
    if (typeof rec.source === 'string' && rec.source.trim()) {
      source = rec.source.trim()
    }
  } else if (typeof body === 'string' && body.trim()) {
    genericMessage = body.trim()
  }

  const message = error ?? detail ?? genericMessage ?? fallbackMessage ?? `HTTP ${status}`
  return { message, detail, error, issues, source }
}

/** Build an API URL with optional query parameters (works in both browser and Node). */
export function buildUrl(path: string, params?: QueryParams, base = BASE): string {
  const fullPath = `${base}${path}`
  if (!params) return fullPath
  const qs = new URLSearchParams()
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined && value !== null && value !== '') {
      qs.set(key, String(value))
    }
  }
  const encoded = qs.toString()
  if (!encoded) return fullPath
  return fullPath.includes('?') ? `${fullPath}&${encoded}` : `${fullPath}?${encoded}`
}

export interface RequestOptions {
  method?: string
  params?: QueryParams
  body?: unknown
  headers?: Record<string, string>
  signal?: AbortSignal
  base?: string
  networkErrorPrefix?: string
  notFoundMessage?: string
}

function parseJsonSafe(raw: string): unknown {
  if (!raw) return null
  try {
    return JSON.parse(raw)
  } catch {
    return null
  }
}

async function performRequest(
  path: string,
  opts: RequestOptions = {},
): Promise<{ res: Response; raw: string }> {
  const {
    method = 'GET',
    params,
    body,
    headers,
    signal,
    base = BASE,
    networkErrorPrefix = '连不上本地服务',
  } = opts

  const init: RequestInit = { method, signal }
  const nextHeaders: Record<string, string> = { ...(headers ?? {}) }

  if (body !== undefined) {
    if (typeof FormData !== 'undefined' && body instanceof FormData) {
      init.body = body
    } else {
      if (!Object.keys(nextHeaders).some((k) => k.toLowerCase() === 'content-type')) {
        nextHeaders['Content-Type'] = 'application/json'
      }
      init.body = JSON.stringify(body)
    }
  }
  if (Object.keys(nextHeaders).length > 0) {
    init.headers = nextHeaders
  }

  let res: Response
  try {
    res = await fetch(buildUrl(path, params, base), init)
  } catch (err) {
    if (err instanceof Error && err.name === 'AbortError') throw err
    const msg = err instanceof Error ? err.message : String(err)
    throw new ApiError({
      status: 0,
      message: `${networkErrorPrefix}：${msg}`,
    })
  }

  const raw = await res.text()
  return { res, raw }
}

function buildApiError(res: Response, raw: string, opts: RequestOptions): ApiError {
  const parsed = parseJsonSafe(raw)
  const fallback =
    res.status === 404 && opts.notFoundMessage
      ? opts.notFoundMessage
      : `HTTP ${res.status}`
  const info = extractErrorInfo(parsed ?? (raw || null), res.status, fallback)
  return new ApiError({
    status: res.status,
    message: info.message,
    detail: info.detail,
    error: info.error,
    issues: info.issues,
    source: info.source,
    body: parsed ?? (raw || null),
  })
}

export async function requestJson<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const { res, raw } = await performRequest(path, opts)
  if (!res.ok) throw buildApiError(res, raw, opts)
  if (!raw.trim()) return null as T
  try {
    return JSON.parse(raw) as T
  } catch {
    throw new ApiError({
      status: res.status,
      message: '服务端返回了非 JSON 响应',
      body: raw,
    })
  }
}

export async function requestText(path: string, opts: RequestOptions = {}): Promise<string> {
  const { res, raw } = await performRequest(path, opts)
  if (!res.ok) throw buildApiError(res, raw, opts)
  return raw
}

export function get<T>(path: string, params?: QueryParams, opts?: Omit<RequestOptions, 'method' | 'params'>): Promise<T> {
  return requestJson<T>(path, { ...opts, method: 'GET', params })
}

export function post<T>(path: string, body?: unknown, opts?: Omit<RequestOptions, 'method' | 'body'>): Promise<T> {
  return requestJson<T>(path, { ...opts, method: 'POST', body })
}

export function put<T>(path: string, body?: unknown, opts?: Omit<RequestOptions, 'method' | 'body'>): Promise<T> {
  return requestJson<T>(path, { ...opts, method: 'PUT', body })
}

export function del<T>(path: string, opts?: Omit<RequestOptions, 'method'>): Promise<T> {
  return requestJson<T>(path, { ...opts, method: 'DELETE' })
}

export function postForm<T>(path: string, formData: FormData, opts?: Omit<RequestOptions, 'method' | 'body'>): Promise<T> {
  return requestJson<T>(path, { ...opts, method: 'POST', body: formData })
}
