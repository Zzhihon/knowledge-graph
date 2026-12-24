import test from 'node:test'
import assert from 'node:assert/strict'
import { createSSEParser, consumeSSEStream } from '../src/api/sse.ts'

test('parses standard single and multiple SSE JSON frames', () => {
  const frames = []
  const parser = createSSEParser((f) => frames.push(f))

  parser.feed(
    'event: status\ndata: {"message":"searching","phase":"search"}\n\n' +
    'event: token\ndata: {"text":"hello "}\n\n' +
    'event: sources\ndata: {"sources":[{"id":"e1"}]}\n\n',
  )
  parser.flush()

  assert.equal(frames.length, 3)
  assert.equal(frames[0].event, 'status')
  assert.deepEqual(frames[0].data, { message: 'searching', phase: 'search' })
  assert.equal(frames[0].parseError, null)

  assert.equal(frames[1].event, 'token')
  assert.deepEqual(frames[1].data, { text: 'hello ' })

  assert.equal(frames[2].event, 'sources')
  assert.deepEqual(frames[2].data, { sources: [{ id: 'e1' }] })
})

test('preserves event name and JSON payload split across arbitrary chunk boundaries', () => {
  const frames = []
  const parser = createSSEParser((f) => frames.push(f))

  // Event line in chunk 1, data split across chunks 2, 3, and 4
  parser.feed('event: entry_done\n')
  parser.feed('id: 42\n')
  parser.feed('data: {"index":')
  parser.feed('3,"title":"分段')
  parser.feed('测试"}\n\n')
  parser.flush()

  assert.equal(frames.length, 1)
  assert.equal(frames[0].event, 'entry_done')
  assert.equal(frames[0].id, '42')
  assert.equal(frames[0].parseError, null)
  assert.deepEqual(frames[0].data, { index: 3, title: '分段测试' })
})

test('handles CRLF line endings, comment keepalives, and multi-line data', () => {
  const frames = []
  const parser = createSSEParser((f) => frames.push(f))

  parser.feed(': keepalive ping\r\n\r\n')
  parser.feed('event: phase\r\ndata: {"a":1,\r\ndata: "b":2}\r\n\r\n')
  parser.flush()

  assert.equal(frames.length, 1)
  assert.equal(frames[0].event, 'phase')
  assert.deepEqual(frames[0].data, { a: 1, b: 2 })
})

test('captures malformed JSON in parseError without dropping subsequent valid frames', () => {
  const frames = []
  const parser = createSSEParser((f) => frames.push(f))

  parser.feed('event: token\ndata: {not valid json\n\n')
  parser.feed('event: token\ndata: {"text":"recovered"}\n\n')
  parser.flush()

  assert.equal(frames.length, 2)
  assert.equal(frames[0].event, 'token')
  assert.equal(frames[0].data, null)
  assert.equal(frames[0].rawData, '{not valid json')
  assert.ok(frames[0].parseError instanceof Error)

  assert.equal(frames[1].event, 'token')
  assert.equal(frames[1].parseError, null)
  assert.deepEqual(frames[1].data, { text: 'recovered' })
})

test('flushes trailing frame on EOF without final blank line', () => {
  const frames = []
  const parser = createSSEParser((f) => frames.push(f))

  parser.feed('event: complete\ndata: {"created":2}')
  assert.equal(frames.length, 0)

  parser.flush()
  assert.equal(frames.length, 1)
  assert.equal(frames[0].event, 'complete')
  assert.deepEqual(frames[0].data, { created: 2 })
})

test('consumeSSEStream handles multi-byte UTF-8 split across Uint8Array chunks', async () => {
  const encoder = new TextEncoder()
  const full = encoder.encode('event: token\ndata: {"text":"你好，知识图谱"}\n\n')
  // Split right in the middle of a multi-byte Chinese UTF-8 sequence
  const cut = 23
  const stream = new ReadableStream({
    start(controller) {
      controller.enqueue(full.slice(0, cut))
      controller.enqueue(full.slice(cut))
      controller.close()
    },
  })

  const frames = []
  await consumeSSEStream(stream, (f) => frames.push(f))

  assert.equal(frames.length, 1)
  assert.equal(frames[0].event, 'token')
  assert.equal(frames[0].parseError, null)
  assert.deepEqual(frames[0].data, { text: '你好，知识图谱' })
})
