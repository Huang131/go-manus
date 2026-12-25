import assert from 'node:assert/strict'
import test from 'node:test'
import { recoverRunStream } from './run-stream-recovery'
import type { Run } from './api/types'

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

test('当前订阅读取失败交给调用者展示', async () => {
  const failure = new Error('读取失败')
  const errors: unknown[] = []
  await recoverRunStream({
    load: async () => { throw failure }, isCurrent: () => true,
    apply: () => assert.fail('失败时不应应用快照'), onError: (error) => errors.push(error),
  })
  assert.deepEqual(errors, [failure])
})
