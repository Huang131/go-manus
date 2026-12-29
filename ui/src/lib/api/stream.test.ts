import assert from 'node:assert/strict'
import test from 'node:test'
import { ApiError, createSSEStream, parseSSEStream, StreamEndError } from './fetch'
import { runApi } from './run'
import { sessionApi } from './session'

const encoder = new TextEncoder()

test('逐字节接收中文和 CRLF，保留 SSE 类型、游标和多行 JSON', async () => {
  const bytes = encoder.encode('id: 12-3\r\nevent: title\r\ndata: {\r\ndata: "title":"测试"}\r\n\r\n')
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const byte of bytes) controller.enqueue(Uint8Array.of(byte))
      controller.close()
    },
  })
  const events: unknown[] = []
  await parseSSEStream(stream, (event) => events.push([event.type, event.lastEventId, event.data]))
  assert.deepEqual(events, [['title', '12-3', { title: '测试' }]])
})

for (const source of ['run', 'session'] as const) {
  test(`${source} 解析失败只通知一次，取消旧连接并丢弃同一分片中的后续事件`, async (t) => {
    let cancelled = false
    let signal: AbortSignal | null | undefined
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode('data: {bad}\n\nevent: sessions\ndata: {"sessions":[]}\n\n'))
      },
      cancel() { cancelled = true },
    })
    t.mock.method(globalThis, 'fetch', async (_url: string, init: RequestInit) => {
      signal = init.signal
      return new Response(stream)
    })
    const events: unknown[] = []
    const errors: Error[] = []
    const onEvent = (event: unknown) => events.push(event)
    const onError = (error: Error) => errors.push(error)
    const stop = source === 'run'
      ? runApi.streamEvents('run-1', undefined, onEvent, onError)
      : sessionApi.streamSessions(onEvent, onError)
    t.after(stop)
    await new Promise<void>((resolve) => setImmediate(resolve))
    assert.equal(errors.length, 1)
    assert.ok(errors[0] instanceof SyntaxError)
    assert.deepEqual(events, [])
    assert.equal(signal?.aborted, true)
    assert.equal(cancelled, true)
  })
}

test('Run 续读携带 Last-Event-ID，终态空流通知一次正常结束', async (t) => {
  let cursor = ''
  t.mock.method(globalThis, 'fetch', async (_url: string, init: RequestInit) => {
    cursor = new Headers(init.headers).get('Last-Event-ID') ?? ''
    return new Response('')
  })
  const errors: Error[] = []
  const stop = runApi.streamEvents('run-1', '12-3', () => assert.fail('空流不应产生消息'), (e) => errors.push(e))
  t.after(stop)
  await new Promise<void>((resolve) => setImmediate(resolve))
  assert.equal(cursor, '12-3')
  assert.equal(errors.length, 1)
  assert.ok(errors[0] instanceof StreamEndError)
})

test('连接超时允许自动重连，区别于用户关闭连接', async (t) => {
  t.mock.method(globalThis, 'fetch', async (_url: string, init: RequestInit) => {
    return new Promise((_resolve, reject) => {
      init.signal?.addEventListener('abort', () => reject(new DOMException('cancelled', 'AbortError')))
    })
  })
  await assert.rejects(createSSEStream('/stream', {}, { timeout: 1 }), (e) => e instanceof ApiError && e.code === 408)
  const controller = new AbortController()
  const request = createSSEStream('/stream', {}, { signal: controller.signal })
  controller.abort()
  await assert.rejects(request, { name: 'AbortError' })
})

test('Run 创建和等待输入的重试复用各自的幂等键，请求头与请求体一致', async (t) => {
  const keys: string[][] = []
  t.mock.method(globalThis, 'fetch', async (_url: string, init: RequestInit) => {
    const header = new Headers(init.headers).get('Idempotency-Key') ?? ''
    keys.push([header, JSON.parse(String(init.body)).idempotency_key])
    return Response.json({ code: 0, data: { id: 'run-1' } })
  })
  for (let attempt = 0; attempt < 2; attempt++) {
    await runApi.create('session-1', '消息', [], undefined, 'create-key')
    await runApi.submitInput('run-1', '回答', 'question-1', [], undefined, 'reply-key')
  }
  assert.deepEqual(keys, [
    ['create-key', 'create-key'], ['reply-key', 'reply-key'],
    ['create-key', 'create-key'], ['reply-key', 'reply-key'],
  ])
})
