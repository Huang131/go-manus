import assert from 'node:assert/strict'
import test, {type TestContext} from 'node:test'
import {Window} from 'happy-dom'
import {act, createElement} from 'react'
import {AppRouterContext, type AppRouterInstance} from 'next/dist/shared/lib/app-router-context.shared-runtime'
import {toast} from 'sonner'
import {sessionApi, configApi, runApi, fileApi, ApiError} from '@/lib/api'
import type {Run, RunHistoryPage} from '@/lib/api'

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

async function mount(t: TestContext, load: (id: string, limit?: number, offset?: number) => Promise<RunHistoryPage>) {
  browser.localStorage.clear()
  const {createRoot} = await import('react-dom/client')
  const {SessionDetailView} = await import('./session-detail-view')
  const {ModelsProvider} = await import('@/providers/models-provider')
  t.mock.method(configApi, 'listLLMModels', async () => ({models: [{id: 'm', name: 'Model', model_name: 'm'}]}))
  t.mock.method(sessionApi, 'getSessionDetail', async () => ({id: 's', title: 'task'}))
  t.mock.method(sessionApi, 'getSessionFiles', async () => [])
  t.mock.method(runApi, 'listBySession', load)
  const stream = t.mock.method(runApi, 'streamEvents', () => () => {})
  const el = document.createElement('div')
  document.body.append(el)
  const root = createRoot(el)
  t.after(async () => {
    await act(async () => root.unmount())
    el.remove()
  })
  await act(async () => {
    const view = createElement(SessionDetailView, {sessionId: 's'})
    root.render(createElement(AppRouterContext.Provider, {value: {} as AppRouterInstance},
      createElement(ModelsProvider, null, view)))
  })
  return {el, stream}
}

async function typeMessage(el: HTMLElement) {
  const input = el.querySelector('textarea')!
  await act(async () => {
    Object.getOwnPropertyDescriptor(browser.HTMLTextAreaElement.prototype, 'value')!.set!.call(input, '分析报告')
    input.dispatchEvent(new browser.Event('input', {bubbles: true}) as unknown as Event)
  })
  assert.equal(input.value, '分析报告')
  return input
}

function submit(el: HTMLElement) {
  return [...el.querySelectorAll<HTMLButtonElement>('footer button')].at(-1)!
}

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
  await act(async () => retry.click())
  assert.equal(post.mock.calls[1].arguments[3], undefined)
  assert.notEqual(post.mock.calls[1].arguments[4], post.mock.calls[0].arguments[4])
})
