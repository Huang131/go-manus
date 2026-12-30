'use client'

import { useCallback, useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import { sessionApi } from '@/lib/api/session'
import { runApi } from '@/lib/api/run'
import { StreamEndError } from '@/lib/api/fetch'
import { normalizeEvent } from '@/lib/session-events'
import { historyToEvents } from '@/lib/history-events'
import { appendUniqueEvent, isActiveRun, isRunEndEvent, modelRejected, prepareRunSend, reconnectDelay, recoverRunStream, type PendingSend } from '@/lib/run-stream-recovery'
import type { Run, RunHistoryPage, RunMessage, SessionDetail, SSEEventData, SessionFile } from '@/lib/api/types'

export type UseSessionDetailResult = {
  session: SessionDetail | null
  files: SessionFile[]
  events: SSEEventData[]
  loading: boolean
  error: Error | null
  refresh: () => Promise<void>
  refreshFiles: () => Promise<void>
  sendMessage: (message: string, attachmentIds: string[], modelId?: string) => Promise<void>
  streaming: boolean
  hasOlder: boolean
  loadingOlder: boolean
  loadOlder: () => Promise<void>
  canCancel: boolean
  streamingText: { messageId: string; text: string } | null
  cancelRun: () => Promise<Run | null>
}

// 历史接口按时间倒序分页，新 Run 插入可能造成前后页重叠。
function mergeHistory(latest: RunHistoryPage, older: RunHistoryPage): RunHistoryPage {
  const known = new Set(latest.items.map(item => item.run.id))
  return { ...latest, items: [...latest.items, ...older.items.filter(item => !known.has(item.run.id))] }
}

/**
 * 任务详情：Session 只提供容器信息，执行生命周期和事件流全部由 Run 驱动。
 */
export function useSessionDetail(sessionId: string | null, onSendRecovered: (message: RunMessage) => void): UseSessionDetailResult {
  const [session, setSession] = useState<SessionDetail | null>(null)
  const [files, setFiles] = useState<SessionFile[]>([])
  const [events, setEvents] = useState<SSEEventData[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<Error | null>(null)
  const [canCancel, setCanCancel] = useState(false)
  const [hasOlder, setHasOlder] = useState(false)
  const [loadingOlder, setLoadingOlder] = useState(false)
  const historyRef = useRef<RunHistoryPage | null>(null)
  // 空流重连定时器：卸载/切会话时必须清除，否则产生孤儿 SSE 连接
  const runStreamTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  // 流式中的 assistant 增量文本（独立于 events，避免每 token 触发 timeline 全量重算）
  const [streamingText, setStreamingText] = useState<{ messageId: string; text: string } | null>(null)
  const [streaming, setStreaming] = useState(false)
  const runStreamCleanupRef = useRef<(() => void) | null>(null)
  const runReconnectAttemptRef = useRef(0)
  const activeRunIdRef = useRef<string | null>(null)
  const waitingMessageIdRef = useRef<string | null>(null)
  const lastEventIdRef = useRef<string | null>(null)
  const streamingDeltaIdsRef = useRef<Set<string>>(new Set())
  // 切会话和取消订阅都会让旧异步返回失效，包括 A -> B -> A 的切换。
  const sessionGenerationRef = useRef(0)
  const streamGenerationRef = useRef(0)
  // 网络错误可能发生在服务端已提交 Run 之后。保留本次请求的幂等键，
  // 只有相同参数再次发送时才复用，避免重试创建第二个 Run。
  const pendingSendRef = useRef<PendingSend | null>(null)

  const runToSessionStatus = useCallback((run: Run | null): SessionDetail['status'] => {
    if (!run) return 'completed'
    if (run.status === 'waiting_input') return run.waiting_message_id ? 'waiting' : 'running'
    if (run.status === 'pending' || run.status === 'running' || run.status === 'cancelling') return 'running'
    return 'completed'
  }, [])

  const applyRun = useCallback((run: Run | null) => {
    const nextId = run && (isActiveRun(run) || run.status === 'waiting_input') ? run.id : null
    // 游标和增量去重只在同一条 Run 流中有效。回答同一 Run 时仍沿用旧游标。
    if (activeRunIdRef.current !== nextId) {
      // 原任务已结束或已切换到下一项，保留未发送的草稿，但不能再回复旧问题。
      if (activeRunIdRef.current && pendingSendRef.current?.runId === activeRunIdRef.current) {
        pendingSendRef.current = null
      }
      lastEventIdRef.current = null
      streamingDeltaIdsRef.current.clear()
      runReconnectAttemptRef.current = 0
      setStreamingText(null)
    }
    activeRunIdRef.current = nextId
    waitingMessageIdRef.current = run?.status === 'waiting_input' ? (run.waiting_message_id || null) : null
    setCanCancel(run?.status === 'pending' || run?.status === 'running' || run?.status === 'waiting_input')
    setSession((prev) => prev ? { ...prev, status: runToSessionStatus(run) } : prev)
    setStreaming(run?.status === 'pending' || run?.status === 'running')
  }, [runToSessionStatus])

  const appendEvent = useCallback((ev: SSEEventData) => {
    let evToAppend = ev
    if (ev.data && typeof ev.data === 'object' && ('event' in ev.data || 'type' in ev.data) && 'data' in ev.data) {
      const normalized = normalizeEvent(ev.data as { event?: string; type?: string; data?: unknown })
      if (normalized) evToAppend = { ...normalized, streamId: ev.streamId }
    }

    if (evToAppend.streamId) lastEventIdRef.current = evToAppend.streamId

    setEvents((prev) => appendUniqueEvent(prev, evToAppend))

    // 更新会话标题
    if (evToAppend.type === 'title' && evToAppend.data && typeof (evToAppend.data as { title?: string }).title === 'string') {
      setSession((prev) =>
        prev ? { ...prev, title: (evToAppend.data as { title: string }).title } : null
      )
    }
  }, [])

  // 流式增量路由：message_delta 进独立 state（O(1) 更新），
  // 不进 events 数组——那会每个 token 触发 timeline 全量重算 O(n²)。
  // 返回 true 表示该事件已被路由，调用方不要再 appendEvent。
  const routeStreamingDelta = useCallback((ev: SSEEventData): boolean => {
    if (ev.type !== 'message_delta') return false
    // 实时流与断线重放可能交叠，按 Redis streamId 去重后再拼接增量。
    if (ev.streamId) {
      if (streamingDeltaIdsRef.current.has(ev.streamId)) return true
      streamingDeltaIdsRef.current.add(ev.streamId)
      lastEventIdRef.current = ev.streamId
    }
    const d = ev.data as { message_id?: string; delta?: string }
    const mid = d?.message_id
    const delta = d?.delta
    if (!mid || typeof delta !== 'string') return false
    setStreamingText((prev) =>
      prev && prev.messageId === mid
        ? { messageId: mid, text: prev.text + delta }
        : { messageId: mid, text: delta }
    )
    return true
  }, [])

  const stopRunStream = useCallback(() => {
    streamGenerationRef.current += 1
    runReconnectAttemptRef.current = 0
    if (runStreamTimerRef.current) {
      clearTimeout(runStreamTimerRef.current)
      runStreamTimerRef.current = null
    }
    if (runStreamCleanupRef.current) {
      runStreamCleanupRef.current()
      runStreamCleanupRef.current = null
    }
  }, [])

  const normalizeFileList = useCallback((raw: unknown): SessionFile[] => {
    if (Array.isArray(raw)) return raw as SessionFile[]
    if (raw && typeof raw === 'object' && 'files' in raw && Array.isArray((raw as { files: unknown }).files)) {
      return (raw as { files: SessionFile[] }).files
    }
    if (raw && typeof raw === 'object' && 'data' in raw && Array.isArray((raw as { data: unknown }).data)) {
      return (raw as { data: SessionFile[] }).data
    }
    return []
  }, [])

  const loadSession = useCallback(async (): Promise<Run | null> => {
    if (!sessionId) return null
    const generation = sessionGenerationRef.current
    const streamGeneration = streamGenerationRef.current
    const isCurrent = () => sessionGenerationRef.current === generation && streamGenerationRef.current === streamGeneration
    setError(null)
    try {
      const [detail, fileListRaw, history] = await Promise.all([
        sessionApi.getSessionDetail(sessionId),
        sessionApi.getSessionFiles(sessionId),
        runApi.listBySession(sessionId),
      ])
      if (!isCurrent()) return null
      const fileList = normalizeFileList(fileListRaw)
      // 刷新只更新第一页，保留已展开的旧页。翻页和首屏的请求可能重叠，按 Run ID 合并。
      const loaded = historyRef.current
      const retained = loaded && loaded.items.length > history.limit
        ? mergeHistory(history, loaded) : history
      historyRef.current = retained
      setHasOlder(retained.items.length < retained.total)
      const historyEvents = historyToEvents(retained, fileList)
      // 响应丢失时，持久化历史中的同一幂等键也能确认本次发送已成功。
      const pending = pendingSendRef.current
      if (pending) {
        for (const {run, messages} of history.items) {
          if (pending.runId && pending.runId !== run.id) continue
          const confirmed = messages.find(m => m.role === 'user' && m.idempotency_key === pending.key)
          if (!confirmed) continue
          pendingSendRef.current = null
          onSendRecovered(confirmed)
          break
        }
      }
      setFiles(fileList)
      setEvents(historyEvents)
      const active = history.items.find((item) => item.run.status === 'pending' || item.run.status === 'running' || item.run.status === 'waiting_input' || item.run.status === 'cancelling')
      if (!active || active.run.status === 'waiting_input') setStreamingText(null)
      applyRun(active?.run || null)
      setSession({ ...detail, status: runToSessionStatus(active?.run || null) })
      return active?.run || null
    } catch (e) {
      if (isCurrent()) {
        setError(e instanceof Error ? e : new Error('加载失败'))
      }
      throw e
    } finally {
      if (sessionGenerationRef.current === generation) setLoading(false)
    }
  }, [sessionId, normalizeFileList, applyRun, runToSessionStatus, onSendRecovered])

  // 只前插更早的任务，保留翻页过程中刚收到的实时消息和续读游标。
  const loadOlder = useCallback(async () => {
    const history = historyRef.current
    if (!sessionId || !history || loadingOlder || history.items.length >= history.total) return
    const generation = sessionGenerationRef.current
    setLoadingOlder(true)
    try {
      const page = await runApi.listBySession(sessionId, history.limit, history.items.length)
      if (historyRef.current !== history || generation !== sessionGenerationRef.current) return
      const merged = mergeHistory(history, page)
      const added = merged.items.slice(history.items.length)
      historyRef.current = merged
      setHasOlder(added.length > 0 && merged.items.length < merged.total)
      const olderEvents = historyToEvents({ ...page, items: added }, files)
      setEvents(current => [...olderEvents, ...current])
    } catch (e) {
      if (generation === sessionGenerationRef.current) toast.error(e instanceof Error ? e.message : '读取历史失败')
    } finally {
      if (generation === sessionGenerationRef.current) setLoadingOlder(false)
    }
  }, [sessionId, files, loadingOlder])

  const startRunStream = useCallback(function connect(runId: string) {
    if (!sessionId || !runId || activeRunIdRef.current !== runId) return
    const sessionGeneration = sessionGenerationRef.current
    const streamGeneration = ++streamGenerationRef.current
    const isCurrent = () => sessionGenerationRef.current === sessionGeneration
      && streamGenerationRef.current === streamGeneration
      && activeRunIdRef.current === runId
    runStreamCleanupRef.current?.()

    // 恢复历史失败也消耗同一份重试次数，避免一直留在错误循环。
    const schedule = (retry: () => void) => {
      if (!isCurrent() || runStreamTimerRef.current) return
      const delay = reconnectDelay(runReconnectAttemptRef.current)
      if (delay === null) {
        const error = new Error('Run 事件流多次重连失败，请刷新页面后重试')
        setError(error)
        toast.error(error.message)
        setStreaming(false)
        return
      }
      runReconnectAttemptRef.current++
      runStreamTimerRef.current = setTimeout(() => {
        runStreamTimerRef.current = null
        if (isCurrent()) retry()
      }, delay)
    }

    // 同一连接的终止事件和正常关闭只能触发一次恢复。
    let recovering = false
    const recover = (expired = false) => {
      if (!isCurrent() || recovering) return
      recovering = true
      runStreamCleanupRef.current?.()
      runStreamCleanupRef.current = null
      const restore = () => recoverRunStream({
        load: () => runApi.get(runId), isCurrent, expired, apply: applyRun,
        refreshHistory: async () => {
          const latest = await loadSession()
          // 历史可能已包含另一个标签页创建的新 Run，旧流的重连回调只负责原 Run。
          if (latest && latest.id !== runId && isActiveRun(latest)
            && sessionGenerationRef.current === sessionGeneration && streamGenerationRef.current === streamGeneration) {
            connect(latest.id)
          }
          return latest
        },
        onActive: () => schedule(() => connect(runId)),
        onError: (error) => {
          setError(error instanceof Error ? error : new Error('Run 历史读取失败'))
          schedule(restore)
        },
      })
      void restore()
    }
    runStreamCleanupRef.current = runApi.streamEvents(
      runId,
      lastEventIdRef.current || undefined,
      (ev) => {
        if (!isCurrent() || recovering) return
        if (ev.type === 'event_stream_expired') {
          lastEventIdRef.current = null
          streamingDeltaIdsRef.current.clear()
          setStreamingText(null)
          recover(true)
          return
        }
        if (ev.type === 'stream_error') {
          setError(new Error(ev.data.message || 'Run 事件流暂时不可用'))
          recover()
          return
        }
        // 只有业务事件表示订阅恢复，控制事件不能清零连续失败次数。
        if (runReconnectAttemptRef.current > 0) {
          runReconnectAttemptRef.current = 0
          setError(null)
        }
        if (routeStreamingDelta(ev)) return
        appendEvent(ev)
        if (ev.type === 'message_done') setStreamingText(null)
        if (isRunEndEvent(ev.type)) recover()
      },
      (err) => {
        if (!isCurrent() || recovering || err.name === 'AbortError') return
        if (!(err instanceof StreamEndError)) setError(err)
        recover()
      }
    )
  }, [sessionId, appendEvent, applyRun, loadSession, routeStreamingDelta])

  // 首次加载和手动重试共用订阅逻辑，迟到的旧请求由 loadSession 丢弃。
  const refresh = useCallback(async () => {
    stopRunStream()
    try {
      const run = await loadSession()
      if (run && isActiveRun(run)) startRunStream(run.id)
    } catch { /* loadSession 已记录页面错误。 */ }
  }, [loadSession, startRunStream, stopRunStream])

  const refreshFiles = useCallback(async () => {
    if (!sessionId) return
    const generation = sessionGenerationRef.current
    try {
      const fileListRaw = await sessionApi.getSessionFiles(sessionId)
      if (sessionGenerationRef.current !== generation) return
      setFiles(normalizeFileList(fileListRaw))
    } catch (e) {
      console.error('刷新文件列表失败:', e)
    }
  }, [sessionId, normalizeFileList])

  useEffect(() => {
    sessionGenerationRef.current += 1
    // 切会话：清理上一会话的消息流与状态，避免事件串台、游标串用
    stopRunStream()
    activeRunIdRef.current = null
    waitingMessageIdRef.current = null
    pendingSendRef.current = null
    setEvents([])
    historyRef.current = null
    setHasOlder(false)
    setLoadingOlder(false)
    setCanCancel(false)
    setSession(null)
    setStreaming(false)
    setStreamingText(null)
    streamingDeltaIdsRef.current.clear()
    lastEventIdRef.current = ''
    if (!sessionId) {
      setLoading(false)
      setSession(null)
      setFiles([])
      setEvents([])
      setError(null)
      stopRunStream()
      return
    }
    setLoading(true)
    void refresh()
    return () => {
      sessionGenerationRef.current += 1
      stopRunStream()
    }
  }, [sessionId, refresh, stopRunStream])

  // 组件卸载时清理消息流与重连定时器
  useEffect(() => {
    return () => {
      stopRunStream()
    }
  }, [stopRunStream])

  const sendMessage = useCallback(
    async (message: string, attachmentIds: string[], modelId?: string) => {
      if (!sessionId) return
      const generation = sessionGenerationRef.current
      stopRunStream()
      setStreaming(true)
      setCanCancel(false)

      const previousStatus = session?.status || 'completed'
      const previousRunId = activeRunIdRef.current
      const previousWaitingMessageId = waitingMessageIdRef.current
      setSession((prev) => prev ? { ...prev, status: 'running' } : null)
      let acceptedRun: Run
      try {
        const fingerprint = JSON.stringify({ sessionId, message, attachmentIds })
        const pending = prepareRunSend(pendingSendRef.current, fingerprint, previousRunId, previousWaitingMessageId, modelId)
        pendingSendRef.current = pending
        acceptedRun = pending.runId && pending.replyToMessageId
          ? await runApi.submitInput(pending.runId, message, pending.replyToMessageId, attachmentIds, modelId, pending.key)
          : await runApi.create(sessionId, message, attachmentIds, modelId, pending.key)
      } catch (e) {
        if (sessionGenerationRef.current !== generation) return
        const sendErr = e instanceof Error ? e : new Error('Run 创建失败')
        activeRunIdRef.current = previousRunId
        waitingMessageIdRef.current = previousWaitingMessageId
        setSession((prev) => prev ? { ...prev, status: previousStatus } : prev)
        setError(sendErr)
        if (modelRejected(sendErr)) pendingSendRef.current = null
        setStreaming(previousStatus === 'running')
        setCanCancel(canCancel)
        if (previousRunId) startRunStream(previousRunId)
        throw sendErr
      }
      if (sessionGenerationRef.current !== generation) return
      // POST 已明确成功，历史接口故障也不能回滚成发送失败并诱导重复发送。
      pendingSendRef.current = null
      applyRun(acceptedRun)
      let latest: Run | null = acceptedRun
      try {
        latest = await loadSession()
      } catch {
        if (sessionGenerationRef.current !== generation) return
        toast.error('消息已发送，历史暂时加载失败，正在继续接收执行结果')
      }
      if (sessionGenerationRef.current === generation && latest && isActiveRun(latest)) {
        startRunStream(latest.id)
      }
    },
    [sessionId, session?.status, canCancel, loadSession, applyRun, startRunStream, stopRunStream]
  )

  const cancelRun = useCallback(async () => {
    const runId = activeRunIdRef.current
    if (!runId || !canCancel) return null
    const generation = sessionGenerationRef.current
    const run = await runApi.cancel(runId)
    if (sessionGenerationRef.current !== generation || activeRunIdRef.current !== runId) return null
    applyRun(run)
    if (run.status === 'cancelling' && !runStreamCleanupRef.current) {
      stopRunStream()
      startRunStream(runId)
    }
    return run
  }, [applyRun, canCancel, startRunStream, stopRunStream])

  return {
    session,
    files,
    events,
    loading,
    error,
    refresh,
    refreshFiles,
    sendMessage,
    streaming,
    hasOlder,
    loadOlder,
    loadingOlder,
    canCancel,
    streamingText,
    cancelRun,
  }
}
