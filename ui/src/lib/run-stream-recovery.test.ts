import assert from 'node:assert/strict'
import test from 'node:test'
import { appendUniqueEvent, isRunEndEvent, prepareRunSend, reconnectDelay, recoverRunStream } from './run-stream-recovery'
import type { Run, SSEEventData } from './api/types'

function makeRun(status: Run['status']): Run {
  return { id: 'run-1', session_id: 'session-1', status, created_at: '', updated_at: '' }
}

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (error: unknown) => void
  const promise = new Promise<T>((onResolve, onReject) => { resolve = onResolve; reject = onReject })
  return { promise, resolve, reject }
}

test('旧订阅的快照迟到时不写新会话，也不重新连接旧 Run', async () => {
  const request = deferred<Run>()
  let current = true
  const effects: string[] = []
  const recovery = recoverRunStream({
    load: () => request.promise, isCurrent: () => current,
    apply: () => effects.push('apply'), onActive: () => effects.push('reconnect'),
  })
  current = false
  request.resolve(makeRun('running'))
  await recovery
  assert.deepEqual(effects, [])
})

test('旧订阅的读取失败不覆盖新会话错误', async () => {
  const request = deferred<Run>()
  let current = true
  const errors: unknown[] = []
  const recovery = recoverRunStream({
    load: () => request.promise, isCurrent: () => current,
    apply: () => assert.fail('旧快照不应应用'), onError: (error) => errors.push(error),
  })
  current = false
  request.reject(new Error('旧会话请求失败'))
  await recovery
  assert.deepEqual(errors, [])
})

test('有效订阅先应用快照，只对活跃 Run 重连', async (t) => {
  for (const status of ['pending', 'running', 'cancelling', 'waiting_input', 'succeeded', 'failed', 'cancelled', 'interrupted'] as const) {
    await t.test(status, async () => {
      const effects: string[] = []
      await recoverRunStream({
        load: async () => makeRun(status), isCurrent: () => true,
        apply: (run) => effects.push(run.status), onActive: () => effects.push('reconnect'),
      })
      const active = status === 'pending' || status === 'running' || status === 'cancelling'
      assert.deepEqual(effects, active ? [status, 'reconnect'] : [status])
    })
  }
})

test('过期游标先完成持久化历史刷新，再允许重连', async () => {
  const effects: string[] = []
  await recoverRunStream({
    load: async () => makeRun('running'), isCurrent: () => true,
    apply: () => effects.push('apply'),
    expired: true,
    refreshHistory: async () => {
      effects.push('refresh-start')
      await Promise.resolve()
      effects.push('refresh-end')
      return makeRun('running')
    },
    onActive: () => effects.push('reconnect'),
  })
  assert.deepEqual(effects, ['refresh-start', 'refresh-end', 'reconnect'])
})

test('当前订阅读取失败交给调用者展示', async () => {
  const failure = new Error('读取失败')
  const errors: unknown[] = []
  await recoverRunStream({
    load: async () => { throw failure }, isCurrent: () => true,
    apply: () => assert.fail('失败时不应应用快照'), onError: (error) => errors.push(error),
  })
  assert.deepEqual(errors, [failure])
})

test('终态空流和等待输入都会补齐持久化消息，无需重新订阅', async () => {
  for (const status of ['succeeded', 'failed', 'cancelled', 'interrupted', 'waiting_input'] as const) {
    const effects: string[] = []
    await recoverRunStream({
      load: async () => makeRun(status), isCurrent: () => true,
      apply: () => effects.push('apply'),
      refreshHistory: async () => { effects.push('history'); return makeRun(status) },
      onActive: () => effects.push('reconnect'),
    })
    assert.deepEqual(effects, ['history'])
  }
})

test('恢复旧游标期间切换会话时，不重新订阅旧 Run', async () => {
  let current = true
  const effects: string[] = []
  await recoverRunStream({
    load: async () => makeRun('running'), isCurrent: () => current, expired: true,
    apply: () => effects.push('apply'),
    refreshHistory: async () => { current = false; return makeRun('running') },
    onActive: () => effects.push('reconnect'),
  })
  assert.deepEqual(effects, [])
})

test('历史 wait 不截断后续消息，真正等待时由服务端关闭流', () => {
  const replay = ['wait', 'message_delta', 'message_done', 'done'] as const
  assert.equal(replay.findIndex(isRunEndEvent), 3)
  assert.equal(isRunEndEvent('error'), true)
})

test('等待问题已在其他页面回答，按刷新后的运行状态重连', async () => {
  const effects: string[] = []
  await recoverRunStream({
    load: async () => makeRun('waiting_input'), isCurrent: () => true,
    apply: () => effects.push('stale'),
    refreshHistory: async () => { effects.push('history'); return makeRun('running') },
    onActive: () => effects.push('reconnect'),
  })
  assert.deepEqual(effects, ['history', 'reconnect'])
})

test('游标过期后历史已等待、已结束或对应另一 Run 时，不再续订旧流', async () => {
  for (const latest of [makeRun('waiting_input'), null, { ...makeRun('running'), id: 'run-2' }]) {
    const effects: string[] = []
    await recoverRunStream({
      load: async () => makeRun('running'), isCurrent: () => true, expired: true,
      apply: () => effects.push('stale'),
      refreshHistory: async () => { effects.push('history'); return latest },
      onActive: () => effects.push('reconnect'),
    })
    assert.deepEqual(effects, ['history'])
  }
})

test('过期游标历史恢复失败时报告错误，禁止按旧游标重连', async () => {
  const failure = new Error('历史读取失败')
  const effects: unknown[] = []
  await recoverRunStream({
    load: async () => makeRun('running'), isCurrent: () => true, expired: true,
    apply: () => effects.push('apply'), refreshHistory: async () => { throw failure },
    onActive: () => effects.push('reconnect'), onError: (error) => effects.push(error),
  })
  assert.deepEqual(effects, [failure])
})

test('重连指数退避，连续五次失败后停止自动重试', () => {
  assert.deepEqual([0, 1, 2, 3, 4, 5, 6].map(reconnectDelay), [1000, 2000, 4000, 8000, 16000, null, null])
})

test('重放时按 Redis 游标或事件 ID 去重，不吞掉没有 ID 的事件', () => {
  const event: SSEEventData = { type: 'wait', streamId: '1-0', data: { event_id: 'a' } }
  const events = [event]
  assert.equal(appendUniqueEvent(events, { ...event, data: {} }), events)
  assert.equal(appendUniqueEvent(events, { ...event, streamId: '2-0' }), events)
  const anonymous: SSEEventData = { type: 'wait', data: {} }
  assert.deepEqual(appendUniqueEvent([anonymous], anonymous), [anonymous, anonymous])
})

test('重试沿用原键和回答目标，下一轮相同回答必须换键', () => {
  const original = prepareRunSend(null, '确认', 'run-1', 'question-1')
  assert.equal(prepareRunSend(original, '确认', 'run-1', 'question-1'), original)
  assert.equal(prepareRunSend(original, '确认', null, null), original)
  assert.notEqual(prepareRunSend(original, '确认', 'run-1', 'question-2').key, original.key)
  assert.notEqual(prepareRunSend(original, '取消', 'run-1', 'question-1').key, original.key)
})

test('同一 Run 在历史和 SSE 中按 trace 序号去重，跨 Run 相同序号不冲突', async () => {
  const {historyToEvents} = await import('./history-events')
  const {eventsToTimeline} = await import('./session-events')
  const traces = ['s1', 's1', 's2'].map((id, index) => ({
    event_type: 'step' as const, run_id: 'run-1', sequence: index + 1, created_at: '',
    data: {step: {id, description: id, status: 'running' as const}, status: index === 1 ? 'completed' : 'started'},
  }))
  let events = historyToEvents({
    items: [{run: makeRun('running'), messages: [], events: traces}], total: 1, limit: 50, offset: 0,
  }, [])
  for (const trace of traces) {
    events = appendUniqueEvent(events, {
      type: trace.event_type, streamId: String(trace.sequence) + '-0',
      data: {...trace.data, run_id: trace.run_id, trace_sequence: trace.sequence},
    } as SSEEventData)
  }
  assert.deepEqual(eventsToTimeline(events).filter(item => item.kind === 'step').map(item => item.data.id), ['s1', 's2'])
  assert.equal(appendUniqueEvent(events, {type: 'wait', data: {run_id: 'run-2', trace_sequence: 1}}).length, 4)
})

test('未确认的相同问题不能仅凭切换模型重新生成幂等键', () => {
  const first = prepareRunSend(null, '问题', null, null, 'model-1')
  assert.throws(() => prepareRunSend(first, '问题', null, null, undefined), /原模型/)
  assert.equal(prepareRunSend(first, '问题', null, null, 'model-1'), first)
})
