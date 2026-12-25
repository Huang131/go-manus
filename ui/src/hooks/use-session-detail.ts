'use client'

import { useCallback, useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import { sessionApi } from '@/lib/api/session'
import { runApi } from '@/lib/api/run'
import { StreamEndError } from '@/lib/api/fetch'
import { normalizeEvent } from '@/lib/session-events'
import { historyToEvents } from '@/lib/history-events'
import { recoverRunStream } from '@/lib/run-stream-recovery'
import type { Run, SessionDetail, SSEEventData, SessionFile } from '@/lib/api/types'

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
  lastSendError: Error | null
  streamingText: { messageId: string; text: string } | null
  cancelRun: () => Promise<void>
}

/**
 * 任务详情：Session 只提供容器信息，执行生命周期和事件流全部由 Run 驱动。
 */
export function useSessionDetail(sessionId: string | null): UseSessionDetailResult {
  const [session, setSession] = useState<SessionDetail | null>(null)
  const [files, setFiles] = useState<SessionFile[]>([])
  const [events, setEvents] = useState<SSEEventData[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<Error | null>(null)
  // 仅由"发送消息"链路产生的错误（HTTP/SSE），用于驱动"切换 Auto 重试"横幅；
  // 与 refresh 等其他来源的 error 区分开。
  const [lastSendError, setLastSendError] = useState<Error | null>(null)
  // 空流重连定时器：卸载/切会话时必须清除，否则产生孤儿 SSE 连接
  const runStreamTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  // 流式中的 assistant 增量文本（独立于 events，避免每 token 触发 timeline 全量重算）
  const [streamingText, setStreamingText] = useState<{ messageId: string; text: string } | null>(null)
  const [streaming, setStreaming] = useState(false)
  const runStreamCleanupRef = useRef<(() => void) | null>(null)
  const activeRunIdRef = useRef<string | null>(null)
  const waitingMessageIdRef = useRef<string | null>(null)
  const lastEventIdRef = useRef<string | null>(null)
  const streamingDeltaIdsRef = useRef<Set<string>>(new Set())
  // 切会话和取消订阅都会让旧异步返回失效，包括 A -> B -> A 的切换。
  const sessionGenerationRef = useRef(0)
  const streamGenerationRef = useRef(0)
  // 网络错误可能发生在服务端已提交 Run 之后。保留本次请求的幂等键，
  // 只有相同参数再次发送时才复用，避免重试创建第二个 Run。
  const pendingSendRef = useRef<{
    fingerprint: string
    key: string
  } | null>(null)
  // 过期游标只恢复一次。SSE 收到 event_stream_expired 后会立即关闭，
  // onError 的正常重连逻辑必须让位给这次快照恢复。
  const expiredStreamRunRef = useRef<{ runId: string } | null>(null)

  const runToSessionStatus = useCallback((run: Run | null): SessionDetail['status'] => {
    if (!run) return 'completed'
    if (run.status === 'waiting_input') return 'waiting'
    if (run.status === 'pending' || run.status === 'running' || run.status === 'cancelling') return 'running'
    return 'completed'
  }, [])

  const applyRun = useCallback((run: Run | null) => {
    if (!run) {
      activeRunIdRef.current = null
      waitingMessageIdRef.current = null
      setStreaming(false)
      return
    }
    activeRunIdRef.current = run.status === 'succeeded' || run.status === 'failed' || run.status === 'cancelled' || run.status === 'interrupted'
      ? null
      : run.id
    waitingMessageIdRef.current = run.status === 'waiting_input' ? (run.waiting_message_id || null) : null
    setSession((prev) => prev ? { ...prev, status: runToSessionStatus(run) } : prev)
    setStreaming(run.status === 'pending' || run.status === 'running')
  }, [runToSessionStatus])

  const appendEvent = useCallback((ev: SSEEventData) => {
    let evToAppend = ev
    if (ev.data && typeof ev.data === 'object' && ('event' in ev.data || 'type' in ev.data) && 'data' in ev.data) {
      const normalized = normalizeEvent(ev.data as { event?: string; type?: string; data?: unknown })
      if (normalized) evToAppend = { ...normalized, streamId: ev.streamId }
    }

    if (evToAppend.streamId) lastEventIdRef.current = evToAppend.streamId

    const payload = evToAppend.data as { event_id?: string } | undefined
    const streamId = evToAppend.streamId
    const eventId = payload?.event_id

    setEvents((prev) => {
      if (
        prev.some((item) => {
          const itemPayload = item.data as { event_id?: string } | undefined
          return (
            (streamId !== undefined && item.streamId === streamId) ||
            (eventId !== undefined && itemPayload?.event_id === eventId)
          )
        })
      ) {
        return prev
      }
      return [...prev, evToAppend]
    })

    // 更新会话标题
    if (evToAppend.type === 'title' && evToAppend.data && typeof (evToAppend.data as { title?: string }).title === 'string') {
      setSession((prev) =>
        prev ? { ...prev, title: (evToAppend.data as { title: string }).title } : null
      )
    }

    // 监听事件更新会话状态
    if (evToAppend.type === 'step') {
      // 后端 FullStepEvent 同时携带外层 status 与嵌套 step.status：
      // 两种形状都读取，避免其中一种形状下状态机不翻转
      const stepData = evToAppend.data as {
        status?: string
        step?: { status?: string }
      }
      const effectiveStepStatus = stepData.status ?? stepData.step?.status
      if (effectiveStepStatus === 'running') {
        setSession((prev) => prev ? { ...prev, status: 'running' } : null)
      }
      if (effectiveStepStatus === 'waiting') {
        setSession((prev) => prev ? { ...prev, status: 'waiting' } : null)
        setStreaming(false)
      }
    }

    // message_ask_user → 等待用户输入，切换为 waiting
    // chat 流中 tool_calling 事件携带原始字段 function_name（未归一化）
    if (evToAppend.type === 'tool_calling') {
      const toolData = evToAppend.data as { function_name?: string }
      if (toolData.function_name === 'message_ask_user') {
        setSession((prev) => prev ? { ...prev, status: 'waiting' } : null)
        setStreaming(false)
      }
    }

    // wait 事件 → 等待用户输入
    if (evToAppend.type === 'wait') {
      setSession((prev) => prev ? { ...prev, status: 'waiting' } : null)
      setStreaming(false)
    }

    // done 事件时更新为 completed
    if (evToAppend.type === 'done') {
      setSession((prev) => prev ? { ...prev, status: 'completed' } : null)
    }

    // error 事件时也可以认为任务结束
    if (evToAppend.type === 'error') {
      setSession((prev) => prev ? { ...prev, status: 'completed' } : null)
    }
    if (evToAppend.type === 'stream_error') {
      const message = (evToAppend.data as { message?: string })?.message
      if (message) setError(new Error(message))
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

  const startRunStream = useCallback((runId: string) => {
    if (!sessionId || !runId || activeRunIdRef.current !== runId) return
    const sessionGeneration = sessionGenerationRef.current
    const streamGeneration = ++streamGenerationRef.current
    const isCurrent = () => sessionGenerationRef.current === sessionGeneration
      && streamGenerationRef.current === streamGeneration
      && activeRunIdRef.current === runId
    if (runStreamCleanupRef.current) {
      runStreamCleanupRef.current()
      runStreamCleanupRef.current = null
    }
    runStreamCleanupRef.current = runApi.streamEvents(
      runId,
      lastEventIdRef.current || undefined,
      (ev) => {
        // 切换会话后，旧连接可能仍有一个已排队事件，不能写入新会话状态。
        if (!isCurrent()) return
        if (ev.type === 'event_stream_expired') {
          // Redis 只保留短期事件。游标过期时查询 PostgreSQL Run 快照，
          // 不伪造已经丢失的逐 token 历史；活跃执行再从头订阅后续事件。
          if (expiredStreamRunRef.current?.runId === runId) return
          const recovery = { runId }
          expiredStreamRunRef.current = recovery
          lastEventIdRef.current = null
          streamingDeltaIdsRef.current.clear()
          setStreamingText(null)
          void recoverRunStream({
            load: () => runApi.get(runId), isCurrent,
            apply: (run) => { setError(null); applyRun(run) },
            onActive: () => startRunStream(runId),
            onError: (error) => setError(error instanceof Error ? error : new Error('Run 快照读取失败')),
          }).finally(() => {
            if (expiredStreamRunRef.current === recovery) {
              expiredStreamRunRef.current = null
            }
          })
          return
        }
        if (routeStreamingDelta(ev)) return
        appendEvent(ev)
        if (ev.type === 'message_done') setStreamingText(null)
        if (ev.type === 'wait') {
          void recoverRunStream({ load: () => runApi.get(runId), isCurrent, apply: applyRun })
        }
        if (ev.type === 'done' || ev.type === 'error') {
          setStreaming(false)
          setStreamingText(null)
          void recoverRunStream({ load: () => runApi.get(runId), isCurrent, apply: applyRun })
        }
      },
      (err) => {
        if (!isCurrent()) return
        if (err.name === 'AbortError') {
          return
        }
        if (err instanceof StreamEndError) {
          // event_stream_expired 已经安排快照恢复，避免这里再按旧游标重连。
          if (expiredStreamRunRef.current?.runId === runId) return
          runStreamCleanupRef.current = null
          void recoverRunStream({
            load: () => runApi.get(runId), isCurrent, apply: applyRun,
            onActive: () => {
              runStreamTimerRef.current = setTimeout(() => {
                if (isCurrent()) startRunStream(runId)
              }, 500)
            },
          })
          return
        }
        runStreamCleanupRef.current = null
        setError(err)
        runStreamTimerRef.current = setTimeout(() => {
          if (isCurrent()) startRunStream(runId)
        }, 1000)
      }
    )
  }, [sessionId, appendEvent, applyRun, routeStreamingDelta])

  const stopRunStream = useCallback(() => {
    streamGenerationRef.current += 1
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

  const refresh = useCallback(async () => {
    if (!sessionId) return
    const generation = sessionGenerationRef.current
    setError(null)
    try {
      const [detail, fileListRaw, history] = await Promise.all([
        sessionApi.getSessionDetail(sessionId),
        sessionApi.getSessionFiles(sessionId),
        runApi.listBySession(sessionId),
      ])
      if (sessionGenerationRef.current !== generation) return
      setFiles(normalizeFileList(fileListRaw))
      const historyEvents = historyToEvents(history, normalizeFileList(fileListRaw))
      setEvents(historyEvents)
      const active = history.items.find((item) => item.run.status === 'pending' || item.run.status === 'running' || item.run.status === 'waiting_input' || item.run.status === 'cancelling')
      applyRun(active?.run || null)
      setSession({ ...detail, status: runToSessionStatus(active?.run || null) })
    } catch (e) {
      if (sessionGenerationRef.current === generation) {
        setError(e instanceof Error ? e : new Error('加载失败'))
      }
    } finally {
      if (sessionGenerationRef.current === generation) setLoading(false)
    }
  }, [sessionId, normalizeFileList, applyRun, runToSessionStatus])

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
    const generation = ++sessionGenerationRef.current
    // 切会话：清理上一会话的消息流与状态，避免事件串台、游标串用
    stopRunStream()
    activeRunIdRef.current = null
    waitingMessageIdRef.current = null
    expiredStreamRunRef.current = null
    pendingSendRef.current = null
    setEvents([])
    setLastSendError(null)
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
    refresh().then(() => {
      if (sessionGenerationRef.current === generation && activeRunIdRef.current) {
        startRunStream(activeRunIdRef.current)
      }
    })
    return () => {
      sessionGenerationRef.current += 1
      stopRunStream()
    }
  }, [sessionId, refresh, startRunStream, stopRunStream])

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
      setLastSendError(null)

      setSession((prev) => prev ? { ...prev, status: 'running' } : null)
      try {
        const waitingRunId = activeRunIdRef.current
        const waitingMessageId = waitingMessageIdRef.current
        const fingerprint = JSON.stringify({
          sessionId,
          runId: waitingRunId,
          replyToMessageId: waitingMessageId,
          message,
          attachmentIds,
          modelId: modelId || '',
        })
        const pending = pendingSendRef.current
        const key = pending?.fingerprint === fingerprint ? pending.key : crypto.randomUUID()
        pendingSendRef.current = { fingerprint, key }
        // 新 Run 的 Redis Stream 与上一轮完全独立，不能携带旧游标续读。
        if (!waitingRunId || !waitingMessageId) {
          lastEventIdRef.current = null
          streamingDeltaIdsRef.current.clear()
          setStreamingText(null)
        }
        const run = waitingRunId && waitingMessageId
          ? await runApi.submitInput(waitingRunId, message, waitingMessageId, attachmentIds, modelId, key)
          : await runApi.create(sessionId, message, attachmentIds, modelId, key)
        if (sessionGenerationRef.current !== generation) return
        pendingSendRef.current = null
        activeRunIdRef.current = run.id
        waitingMessageIdRef.current = run.waiting_message_id || null
        await refresh()
        if (sessionGenerationRef.current !== generation) return
        startRunStream(run.id)
      } catch (e) {
        if (sessionGenerationRef.current !== generation) return
        const sendErr = e instanceof Error ? e : new Error('Run 创建失败')
        setError(sendErr)
        setLastSendError(sendErr)
        setStreaming(false)
        toast.error(`消息发送失败：${sendErr.message}`)
        throw sendErr
      }
    },
    [sessionId, refresh, startRunStream, stopRunStream]
  )

  const cancelRun = useCallback(async () => {
    const runId = activeRunIdRef.current
    if (!runId) return
    const generation = sessionGenerationRef.current
    const run = await runApi.cancel(runId)
    if (sessionGenerationRef.current !== generation || activeRunIdRef.current !== runId) return
    applyRun(run)
  }, [applyRun])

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
    lastSendError,
    streamingText,
    cancelRun,
  }
}
