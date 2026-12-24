import test, { afterEach } from 'node:test'
import assert from 'node:assert/strict'
import {
  ApiError,
  buildUrl,
  extractErrorInfo,
  requestJson,
  requestText,
} from '../src/api/client.ts'

const originalFetch = globalThis.fetch

afterEach(() => {
  globalThis.fetch = originalFetch
})

test('buildUrl serializes non-empty query params and skips null/undefined/empty', () => {
  assert.equal(
    buildUrl('/library/entries', { board: '07-Projects', q: 'k8s', limit: 20, empty: '', nil: null, undef: undefined }),
    '/api/library/entries?board=07-Projects&q=k8s&limit=20',
  )
  assert.equal(buildUrl('/hub/state?before=10', { limit: 5 }), '/api/hub/state?before=10&limit=5')
  assert.equal(buildUrl('/stats'), '/api/stats')
})

test('extractErrorInfo parses FastAPI string detail, 422 detail list, hub error+issues+source, and fallbacks', () => {
  const fastapi = extractErrorInfo({ detail: '已经撤销过了' }, 409)
  assert.equal(fastapi.message, '已经撤销过了')
  assert.equal(fastapi.detail, '已经撤销过了')
  assert.equal(fastapi.error, null)
  assert.deepEqual(fastapi.issues, [])

  const validation = extractErrorInfo(
    { detail: [{ msg: 'field required' }, { msg: 'must be positive' }] },
    422,
  )
  assert.equal(validation.message, 'field required；must be positive')
  assert.equal(validation.detail, 'field required；must be positive')

  const hubErr = extractErrorInfo(
    { error: '规则校验失败', issues: ['line 1 bad', 'line 2 bad'], source: 'hub' },
    422,
  )
  assert.equal(hubErr.message, '规则校验失败')
  assert.equal(hubErr.error, '规则校验失败')
  assert.deepEqual(hubErr.issues, ['line 1 bad', 'line 2 bad'])
  assert.equal(hubErr.source, 'hub')

  const fallback = extractErrorInfo(null, 502)
  assert.equal(fallback.message, 'HTTP 502')
})

test('requestJson returns parsed JSON and throws structured ApiError on HTTP failure', async () => {
  globalThis.fetch = async (url, init) => {
    assert.equal(url, '/api/plane/heal/undo')
    assert.equal(init.method, 'POST')
    assert.equal(init.headers['Content-Type'], 'application/json')
    return new Response(JSON.stringify({ detail: '已经撤销过了', source: 'hub', issues: ['already undone'] }), {
      status: 409,
      headers: { 'Content-Type': 'application/json' },
    })
  }

  await assert.rejects(
    () => requestJson('/plane/heal/undo', { method: 'POST', body: { id: 'a1' } }),
    (err) => {
      assert.ok(err instanceof ApiError)
      assert.equal(err.status, 409)
      assert.equal(err.message, '已经撤销过了')
      assert.equal(err.detail, '已经撤销过了')
      assert.deepEqual(err.issues, ['already undone'])
      assert.equal(err.fromHub, true)
      assert.deepEqual(err.body, { detail: '已经撤销过了', source: 'hub', issues: ['already undone'] })
      return true
    },
  )
})

test('requestJson wraps network errors in ApiError with status 0 and preserves AbortError', async () => {
  globalThis.fetch = async () => {
    throw new TypeError('Failed to fetch')
  }

  await assert.rejects(
    () => requestJson('/overview', { networkErrorPrefix: '连不上 kg-web' }),
    (err) => {
      assert.ok(err instanceof ApiError)
      assert.equal(err.status, 0)
      assert.equal(err.message, '连不上 kg-web：Failed to fetch')
      return true
    },
  )

  globalThis.fetch = async () => {
    const abortErr = new Error('aborted')
    abortErr.name = 'AbortError'
    throw abortErr
  }

  await assert.rejects(
    () => requestJson('/overview'),
    (err) => err instanceof Error && err.name === 'AbortError' && !(err instanceof ApiError),
  )
})

test('requestJson throws ApiError when a 200 OK response contains invalid non-JSON text', async () => {
  globalThis.fetch = async () => new Response('<html>not json</html>', {
    status: 200,
    headers: { 'Content-Type': 'text/html' },
  })

  await assert.rejects(
    () => requestJson('/overview'),
    (err) => {
      assert.ok(err instanceof ApiError)
      assert.equal(err.status, 200)
      assert.equal(err.message, '服务端返回了非 JSON 响应')
      assert.equal(err.body, '<html>not json</html>')
      return true
    },
  )

  globalThis.fetch = async () => new Response(null, { status: 204 })
  assert.equal(await requestJson('/empty'), null)
})

test('requestText returns raw text and surfaces plain-text error bodies', async () => {
  globalThis.fetch = async () => new Response('plain ok text', { status: 200 })
  assert.equal(await requestText('/raw'), 'plain ok text')

  globalThis.fetch = async () => new Response('upstream unavailable', { status: 503 })
  await assert.rejects(
    () => requestText('/raw'),
    (err) => {
      assert.ok(err instanceof ApiError)
      assert.equal(err.status, 503)
      assert.equal(err.message, 'upstream unavailable')
      assert.equal(err.body, 'upstream unavailable')
      return true
    },
  )
})
