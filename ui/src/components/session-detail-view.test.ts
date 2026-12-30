import assert from 'node:assert/strict'
import test, {type TestContext} from 'node:test'
import {Window} from 'happy-dom'
import {act, createElement} from 'react'
import {AppRouterContext, type AppRouterInstance} from 'next/dist/shared/lib/app-router-context.shared-runtime'
import {toast} from 'sonner'
import {sessionApi, configApi, runApi, fileApi, ApiError} from '@/lib/api'
import type {FileUploadParams, Run, RunHistoryPage} from '@/lib/api'

// 在独立测试进程内装配浏览器对象，再加载 ReactDOM，保证键盘和表单事件走真实组件。
const browser = new Window({url: 'http://localhost/'})
Object.assign(globalThis, {
  window: browser, document: browser.document, HTMLElement: browser.HTMLElement,
  ResizeObserver: browser.ResizeObserver, getComputedStyle: browser.getComputedStyle.bind(browser),
  IS_REACT_ACT_ENVIRONMENT: true,
})
Object.defineProperty(globalThis, 'localStorage', {value: browser.localStorage, configurable: true})
test.after(() => browser.close())

function pageFor(status?: Run['status']): RunHistoryPage {
  const run: Run = {id: 'r', status: status ?? 'running', session_id: 's', created_at: '', updated_at: ''}
  return {items: status ? [{run, messages: [], events: []}] : [], total: status ? 1 : 0, offset: 0, limit: 50}
}

async function mount(t: TestContext, load?: typeof runApi.listBySession) {
  browser.localStorage.clear()
  const {createRoot} = await import('react-dom/client')
  const {SessionDetailView} = await import('./session-detail-view')
  const {default: Home} = await import('@/app/page')
  const {ModelsProvider} = await import('@/providers/models-provider')
  t.mock.method(configApi, 'listLLMModels', async () => ({models: [{id: 'm', name: 'Model', model_name: 'm'}]}))
  t.mock.method(sessionApi, 'getSessionDetail', async () => ({id: 's', title: 'task'}))
  t.mock.method(sessionApi, 'getSessionFiles', async () => [])
  if (load) t.mock.method(runApi, 'listBySession', load)
  const stream = t.mock.method(runApi, 'streamEvents', (() => () => {}) as typeof runApi.streamEvents)
  const push = t.mock.fn()
  const el = document.createElement('div')
  document.body.append(el)
  const root = createRoot(el)
  t.after(async () => {
    await act(async () => root.unmount())
    el.remove()
  })
  await act(async () => {
    const view = load ? createElement(SessionDetailView, {sessionId: 's'}) : createElement(Home)
    root.render(createElement(AppRouterContext.Provider, {value: {push} as unknown as AppRouterInstance},
      createElement(ModelsProvider, null, view)))
  })
  return {el, stream, push}
}

async function typeMessage(el: HTMLElement, text = '分析报告') {
  const input = el.querySelector('textarea')!
  await act(async () => {
    Object.getOwnPropertyDescriptor(browser.HTMLTextAreaElement.prototype, 'value')!.set!.call(input, text)
    input.dispatchEvent(new browser.Event('input', {bubbles: true}) as unknown as Event)
  })
  assert.equal(input.value, text)
  return input
}

function submit(el: HTMLElement) {
  return [...el.querySelectorAll<HTMLButtonElement>('footer button')].at(-1)!
}

async function selectFiles(el: HTMLElement, ...names: string[]) {
  const input = el.querySelector('input[type=file]')!
  const files = names.map(name => new browser.File(['content'], name))
  Object.defineProperty(input, 'files', {value: files, configurable: true})
  await act(async () => { input.dispatchEvent(new browser.Event('change', {bubbles: true}) as unknown as Event) })
}

test('首页上传和首条消息重试共用会话、附件和幂等键', async t => {
  t.mock.method(console, 'error', () => {})
  const create = t.mock.method(sessionApi, 'createSession', async () => ({id: 's'}))
  let failed = false
  const upload = t.mock.method(fileApi, 'uploadFile', async ({file}: FileUploadParams) => {
    if (file.name === 'a.txt' && !failed) {
      failed = true
      throw new Error('上传失败')
    }
    return {id: file.name, filename: file.name, size: 1}
  })
  let attempts = 0
  const post = t.mock.method(runApi, 'create', async () => {
    if (++attempts === 1) throw new ApiError(408, '响应超时')
    return pageFor('running').items[0].run
  })
  const {el, push} = await mount(t)
  assert.equal(create.mock.callCount(), 0)
  await selectFiles(el, 'a.txt', 'b.txt')
  assert.equal(create.mock.callCount(), 1)
  assert.deepEqual(upload.mock.calls.map(call => call.arguments[0].session_id), ['s', 's'])
  await typeMessage(el)
  assert.equal(submit(el).disabled, true)
  await act(async () => [...el.querySelectorAll('button')].find(b => b.textContent === '重试')!.click())
  assert.equal(upload.mock.calls[2].arguments[0].session_id, 's')
  assert.equal(submit(el).disabled, false)
  await act(async () => submit(el).click())
  assert.equal(push.mock.callCount(), 0)
  await act(async () => submit(el).click())
  assert.equal(create.mock.callCount(), 1)
  assert.equal(upload.mock.callCount(), 3)
  assert.deepEqual(post.mock.calls[0].arguments.slice(0, 3), ['s', '分析报告', ['a.txt', 'b.txt']])
  assert.ok(post.mock.calls[0].arguments[4])
  assert.deepEqual(post.mock.calls[1].arguments, post.mock.calls[0].arguments)
  assert.deepEqual(push.mock.calls[0].arguments, ['/sessions/s'])
})

test('首页首次创建会话失败，保留本地附件以便重试', async t => {
  let attempts = 0
  t.mock.method(sessionApi, 'createSession', async () => {
    if (!attempts++) throw new Error('网络异常')
    return {id: 's'}
  })
  const upload = t.mock.method(fileApi, 'uploadFile', async () => ({id: 'f', filename: 'a.txt', size: 1}))
  const {el} = await mount(t)
  await typeMessage(el)
  await selectFiles(el, 'a.txt')
  assert.equal(upload.mock.callCount(), 0)
  assert.equal(submit(el).disabled, true)
  await act(async () => [...el.querySelectorAll('button')].find(b => b.textContent === '重试')!.click())
  assert.equal(upload.mock.calls[0].arguments[0]?.session_id, 's')
  assert.equal(submit(el).disabled, false)
})

test('部分附件上传失败时禁用发送，只重试失败文件，允许明确移除', async t => {
  const upload = t.mock.method(fileApi, 'uploadFile', async ({file}: FileUploadParams) => {
    if (file.name === 'b.txt') throw new Error('上传失败')
    return {id: file.name, filename: file.name, size: 1}
  })
  const post = t.mock.method(runApi, 'create', async () => pageFor('running').items[0].run)
  const {el} = await mount(t, async () => pageFor())
  const input = await typeMessage(el)
  await selectFiles(el, 'a.txt', 'b.txt')
  assert.equal(submit(el).disabled, true)
  await act(async () => { input.dispatchEvent(new browser.KeyboardEvent('keydown', {key: 'Enter', ctrlKey: true, bubbles: true}) as unknown as Event) })
  assert.equal(post.mock.callCount(), 0)
  assert.match(el.textContent, /b.txt/)
  await act(async () => [...el.querySelectorAll('button')].find(b => b.textContent === '重试')!.click())
  assert.deepEqual(upload.mock.calls.map(call => call.arguments[0].file.name), ['a.txt', 'b.txt', 'b.txt'])
  await act(async () => [...el.querySelectorAll('button')].find(b => b.textContent === '移除')!.click())
  assert.equal(submit(el).disabled, false)
  await act(async () => submit(el).click())
  assert.deepEqual(post.mock.calls[0].arguments[2], ['a.txt'])
})

test('等待回答时可以结束任务，取消请求在途时不再提交回答', async t => {
  const history = pageFor('waiting_input')
  history.items[0].run.waiting_message_id = 'q'
  const reply = t.mock.method(runApi, 'submitInput', () => new Promise<Run>(() => {}))
  let finish!: (run: Run) => void
  const cancel = t.mock.method(runApi, 'cancel', () => new Promise<Run>(resolve => { finish = resolve }))
  const {el, stream} = await mount(t, async () => history)
  const input = await typeMessage(el)
  const stop = [...el.querySelectorAll('button')].find(b => b.textContent === '结束任务')
  assert.ok(stop)
  assert.equal(submit(el).disabled, false)
  await act(async () => stop.click())
  assert.deepEqual(cancel.mock.calls[0].arguments, ['r'])
  assert.equal(submit(el).disabled, true)
  await act(async () => { input.dispatchEvent(new browser.KeyboardEvent('keydown', {key: 'Enter', ctrlKey: true, bubbles: true}) as unknown as Event) })
  assert.equal(reply.mock.callCount(), 0)
  await act(async () => finish(pageFor('cancelling').items[0].run))
  assert.equal(stream.mock.calls[0].arguments[0], 'r')
  assert.equal(submit(el).disabled, true)
})

test('等待输入时取消失败，仍能回答原问题', async t => {
  const history = pageFor('waiting_input')
  history.items[0].run.waiting_message_id = 'q'
  const reply = t.mock.method(runApi, 'submitInput', () => new Promise<Run>(() => {}))
  t.mock.method(runApi, 'cancel', async () => { throw new Error('取消失败') })
  const {el} = await mount(t, async () => history)
  await typeMessage(el)
  await act(async () => [...el.querySelectorAll('button')].find(b => b.textContent === '结束任务')!.click())
  assert.equal(submit(el).disabled, false)
  await act(async () => submit(el).click())
  assert.deepEqual(reply.mock.calls[0].arguments.slice(0, 3), ['r', '分析报告', 'q'])
})

for (const status of ['cancelled', 'cancelling'] as const) {
  test(`回答请求失败后结束任务（${status}），保留草稿但不再回复旧问题`, async t => {
    t.mock.method(console, 'error', () => {})
    const waiting = pageFor('waiting_input')
    waiting.items[0].run.waiting_message_id = 'q'
    const cancelled = pageFor('cancelled')
    let history = waiting
    const reply = t.mock.method(runApi, 'submitInput', async () => { throw new Error('请求超时') })
    const create = t.mock.method(runApi, 'create', async () => pageFor('running').items[0].run)
    t.mock.method(runApi, 'cancel', async () => {
      history = cancelled
      return pageFor(status).items[0].run
    })
    t.mock.method(runApi, 'get', async () => cancelled.items[0].run)
    const {el, stream} = await mount(t, async () => history)
    const input = await typeMessage(el)
    await act(async () => submit(el).click())
    await act(async () => submit(el).click())
    assert.equal(reply.mock.calls[0].arguments[5], reply.mock.calls[1].arguments[5])
    await act(async () => [...el.querySelectorAll('button')].find(b => b.textContent === '结束任务')!.click())
    if (status === 'cancelling') {
      await act(async () => stream.mock.calls.at(-1)!.arguments[2]({type: 'done', data: {}}))
    }
    assert.equal(input.value, '分析报告')
    await act(async () => submit(el).click())
    assert.equal(reply.mock.callCount(), 2)
    assert.equal(create.mock.callCount(), 1)
    assert.notEqual(create.mock.calls[0].arguments[4], reply.mock.calls[0].arguments[5])
  })
}

for (const {edit, nextMessage, nextFiles} of [
  {edit: '未修改', nextMessage: '下一项任务', nextFiles: []},
  {edit: '修改正文', nextMessage: '改为分析第二章', nextFiles: ['a.txt']},
  {edit: '追加附件', nextMessage: '分析报告', nextFiles: ['a.txt', 'b.txt']},
]) {
  test(`回答回执丢失，历史确认后仅清除原草稿（${edit}）`, async t => {
    t.mock.method(console, 'error', () => {})
    const waiting = pageFor('waiting_input')
    waiting.items[0].run.waiting_message_id = 'q'
    const finished = pageFor('succeeded')
    t.mock.method(fileApi, 'uploadFile', async ({file}: FileUploadParams) => ({id: file.name, filename: file.name, size: 1}))
    const reply = t.mock.method(runApi, 'submitInput', async (...args: Parameters<typeof runApi.submitInput>) => {
      finished.items[0].messages.push({
        id: 'a', session_id: 's', run_id: 'r', reply_to_message_id: 'q', role: 'user',
        content: args[1], attachments: args[3], idempotency_key: args[5], created_at: '',
      })
      throw new Error('回执丢失')
    })
    t.mock.method(runApi, 'get', async () => finished.items[0].run)
    const create = t.mock.method(runApi, 'create', async () => pageFor('running').items[0].run)
    const {el, stream} = await mount(t, async () => reply.mock.callCount() ? finished : waiting)
    const input = await typeMessage(el)
    await selectFiles(el, 'a.txt')
    await act(async () => submit(el).click())
    if (edit === '修改正文') await typeMessage(el, nextMessage)
    if (edit === '追加附件') await selectFiles(el, 'b.txt')
    await act(async () => stream.mock.calls[0].arguments[2]({type: 'done', data: {}}))
    assert.equal(reply.mock.callCount(), 1)
    assert.equal(create.mock.callCount(), 0)
    if (edit === '未修改') {
      assert.equal(input.value, '')
      assert.equal(submit(el).disabled, true)
      await typeMessage(el, nextMessage)
    }
    await act(async () => submit(el).click())
    assert.equal(reply.mock.callCount(), 1)
    assert.deepEqual(create.mock.calls[0].arguments.slice(0, 3), ['s', nextMessage, nextFiles])
  })
}

const screenshot = {
  name: 'browser', function_name: 'browser', tool_call_id: 'call', arguments: {action: 'screenshot'},
}

for (const source of ['实时事件', '历史记录']) {
  test(`${source}中的截图引用可用于当前会话的预览`, async t => {
    const history = pageFor('running')
    const data = {...screenshot, result: {success: true, message: '', display: {screenshot: {file_id: 'pic'}}}}
    if (source === '历史记录') {
      history.items[0].events.push({run_id: 'r', sequence: 1, event_type: 'tool_called', data, created_at: ''})
    }
    const {el, stream} = await mount(t, async () => history)
    if (source === '实时事件') {
      const receive = stream.mock.calls[0].arguments[2]
      await act(async () => receive({type: 'tool_calling', data: screenshot}))
      await act(async () => receive({type: 'tool_called', data}))
    }
    const image = el.querySelector('img[alt="浏览器截图"]')
    assert.equal(image?.getAttribute('src'), fileApi.getFileDownloadUrl('pic', 's'))
  })
}

test('截图工具已经结束却缺少文件引用时明确提示预览不可用', async t => {
  const {el, stream} = await mount(t, async () => pageFor('running'))
  await act(async () => stream.mock.calls[0].arguments[2]({
    type: 'tool_called', data: {...screenshot, result: {success: false, message: '截图保存失败'}},
  }))
  assert.doesNotMatch(el.textContent, /等待页面截图|正在截图/)
  assert.match(el.textContent, /截图保存失败/)
})

test('截图动作成功但文件保存失败，展示发布端的预览错误', async t => {
  const {el, stream} = await mount(t, async () => pageFor('running'))
  const result = {
    success: true, message: '', data: {bytes: 256},
    display: {screenshot_error: '文件保存失败，暂时无法预览'},
  }
  await act(async () => stream.mock.calls[0].arguments[2]({type: 'tool_called', data: {...screenshot, result}}))
  assert.match(el.textContent, /文件保存失败，暂时无法预览/)
  assert.equal(el.querySelector('img[alt="浏览器截图"]'), null)
})

test('断流后历史中出现下一轮任务，切换订阅并隔离旧游标、增量和回调', async t => {
  t.mock.method(runApi, 'get', async () => pageFor('succeeded').items[0].run)
  let loads = 0
  const {el, stream} = await mount(t, async () => {
    const history = pageFor('running')
    if (loads++ > 0) history.items[0].run.id = 'r2'
    return history
  })
  const old = stream.mock.calls[0].arguments[2]
  const delta = (text: string) => ({
    type: 'message_delta' as const, streamId: '5-0', data: {message_id: 'msg', delta: text, sequence: 1},
  })
  await act(async () => old(delta('旧输出')))
  assert.match(el.textContent, /旧输出/)
  await act(async () => old({type: 'done', streamId: '6-0', data: {}}))
  assert.equal(stream.mock.callCount(), 2)
  assert.deepEqual(stream.mock.calls[1].arguments.slice(0, 2), ['r2', undefined])
  await act(async () => stream.mock.calls[1].arguments[2](delta('新输出')))
  await act(async () => old({type: 'message_done', data: {message_id: 'msg', content: ''}}))
  assert.doesNotMatch(el.textContent, /旧输出/)
  assert.match(el.textContent, /新输出/)
})

test('初次读取失败，手动重试成功时恢复活跃 Run 的事件订阅', async t => {
  let attempts = 0
  const {el, stream} = await mount(t, async () => {
    if (attempts++ === 0) throw new Error('历史暂不可用')
    return pageFor('running')
  })
  assert.match(el.textContent, /重试/)
  await act(async () => el.querySelector('button')!.click())
  assert.equal(stream.mock.callCount(), 1)
})

test('提交未返回 Run ID 时禁止停止操作', async t => {
  const post = t.mock.method(runApi, 'create', () => new Promise<Run>(() => {}))
  const {el} = await mount(t, async () => pageFor())
  await typeMessage(el)
  await act(async () => submit(el).click())
  assert.equal(post.mock.callCount(), 1)
  assert.equal(submit(el).disabled, true)
})

test('取消请求刚被受理时不宣称任务已停止', async t => {
  const success = t.mock.method(toast, 'success', () => 'id')
  const cancel = t.mock.method(runApi, 'cancel', async () => ({id: 'r', status: 'cancelling'}))
  const {el} = await mount(t, async () => pageFor('running'))
  await act(async () => submit(el).click())
  assert.equal(cancel.mock.callCount(), 1)
  assert.equal(success.mock.callCount(), 0)
})

test('上传未结束时，快捷键与按钮都禁止发送', async t => {
  const post = t.mock.method(runApi, 'create', () => new Promise<Run>(() => {}))
  const upload = t.mock.method(fileApi, 'uploadFile', () => new Promise<never>(() => {}))
  const {el} = await mount(t, async () => pageFor())
  const input = await typeMessage(el)
  const file = el.querySelector('input[type=file]')!
  Object.defineProperty(file, 'files', {value: [new browser.File(['a'], 'a.txt')]})
  await act(async () => { file.dispatchEvent(new browser.Event('change', {bubbles: true}) as unknown as Event) })
  assert.equal(upload.mock.callCount(), 1)
  await act(async () => { input.dispatchEvent(new browser.KeyboardEvent('keydown', {key: 'Enter', ctrlKey: true, bubbles: true}) as unknown as Event) })
  assert.equal(post.mock.callCount(), 0)
  assert.equal(submit(el).disabled, true)
})

test('原请求超时时禁止切 Auto 创建新任务，重发沿用原键', async t => {
  const post = t.mock.method(runApi, 'create', async () => { throw new ApiError(408, '请求超时') })
  t.mock.method(console, 'error', () => {})
  const {el} = await mount(t, async () => pageFor())
  const select = el.querySelector('select')!
  await act(async () => {
    select.value = 'm'
    select.dispatchEvent(new browser.Event('change', {bubbles: true}) as unknown as Event)
  })
  await typeMessage(el)
  await act(async () => submit(el).click())
  assert.equal(post.mock.calls[0].arguments[3], 'm')
  assert.doesNotMatch(el.textContent, /切换 Auto 重试/)
  await act(async () => submit(el).click())
  assert.equal(post.mock.calls[1].arguments[4], post.mock.calls[0].arguments[4])
  await act(async () => {
    select.selectedIndex = 0
    select.dispatchEvent(new browser.Event('change', {bubbles: true}) as unknown as Event)
  })
  await act(async () => submit(el).click())
  assert.equal(post.mock.callCount(), 2, '手动修改模型也不能换键发送同一条未确认请求')
})

test('加载更早记录不影响当前订阅，历史按时间正序显示', async t => {
  const {el, stream} = await mount(t, async (_, _limit, offset = 0) => {
    const page = pageFor(offset ? 'succeeded' : 'running')
    const item = page.items[0]
    item.run.id = offset ? 'old' : 'r'
    item.messages.push({id: 'm', run_id: item.run.id, session_id: 's', role: 'user', content: offset ? '旧任务' : '新任务', created_at: ''})
    return {...page, total: 2, limit: 1, offset}
  })
  const older = [...el.querySelectorAll('button')].find(b => b.textContent.includes('加载更早'))
  assert.ok(older)
  await act(async () => older.click())
  assert.match(el.textContent, /旧任务.*新任务/)
  assert.doesNotMatch(el.textContent, /加载更早/)
  assert.equal(stream.mock.callCount(), 1)
})

test('明确模型不存在时允许切换 Auto 重试，新请求使用新键', async t => {
  const post = t.mock.method(runApi, 'create', async () => { throw new ApiError(404, '模型不存在') })
  t.mock.method(console, 'error', () => {})
  const {el} = await mount(t, async () => pageFor())
  const select = el.querySelector('select')!
  await act(async () => {
    select.value = 'm'
    select.dispatchEvent(new browser.Event('change', {bubbles: true}) as unknown as Event)
  })
  await typeMessage(el)
  await act(async () => submit(el).click())
  const retry = [...el.querySelectorAll('button')].find(b => b.textContent.includes('切换 Auto 重试'))
  assert.ok(retry)
  t.mock.method(fileApi, 'uploadFile', async () => { throw new Error('上传失败') })
  await selectFiles(el, 'a.txt')
  await act(async () => retry.click())
  assert.equal(post.mock.callCount(), 1, '切换 Auto 也不能在附件失败时提交')
  await act(async () => [...el.querySelectorAll('button')].find(b => b.textContent === '移除')!.click())
  await act(async () => retry.click())
  assert.equal(post.mock.calls[1].arguments[3], undefined)
  assert.notEqual(post.mock.calls[1].arguments[4], post.mock.calls[0].arguments[4])
})
