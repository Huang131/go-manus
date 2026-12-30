import type { Run, SSEEventData } from './api/types'
import { ApiError } from './api/fetch'

// 五次连续失败后停止自动重连，交由用户刷新。
export function reconnectDelay(attempt: number): number | null {
  return attempt < 5 ? 1000 * 2 ** attempt : null
}

type EventIdentity = { run_id?: string; trace_sequence?: number; event_id?: string }

// 同一条 trace 的历史记录和实时事件共用序号。Redis 游标仅在所属 Run 内唯一。
export function appendUniqueEvent(events: SSEEventData[], event: SSEEventData): SSEEventData[] {
  const next = event.data as EventIdentity
  const duplicate = events.some((item) => {
    const previous = item.data as EventIdentity
    if (next?.run_id && previous?.run_id && next.run_id !== previous.run_id) return false
    if (next?.run_id && next.run_id === previous?.run_id &&
        next.trace_sequence !== undefined && previous.trace_sequence !== undefined) {
      return next.trace_sequence === previous.trace_sequence
    }
    return (event.streamId !== undefined && item.streamId === event.streamId) ||
      (next?.event_id !== undefined && previous?.event_id === next.event_id)
  })
  return duplicate ? events : [...events, event]
}

// 仅明确的模型拒绝可安全换模型。网络错误、网关超时和会话不存在都不能推断模型失败。
export function modelRejected(error: unknown): boolean {
  return error instanceof ApiError && [400, 404, 412].includes(error.code)
    && /模型不存在|模型已禁用|model not found/i.test(error.msg)
}

export type PendingSend = {
  fingerprint: string
  modelId?: string
  key: string
  runId: string | null
  replyToMessageId: string | null
}

// 响应丢失时保留第一次请求的目标。新的问题即使答案相同，也属于另一次提交。
export function prepareRunSend(
  pending: PendingSend | null, fingerprint: string, runId: string | null, replyToMessageId: string | null, modelId?: string,
): PendingSend {
  if (pending?.fingerprint === fingerprint &&
    (!replyToMessageId || (pending.runId === runId && pending.replyToMessageId === replyToMessageId))) {
    if (pending.modelId !== modelId) {
      throw new Error('上次发送结果尚未确认，请先使用原模型重试，或在任务历史中确认结果')
    }
    return pending
  }
  return { fingerprint, modelId, key: crypto.randomUUID(), runId: replyToMessageId ? runId : null, replyToMessageId }
}

// 回放中可能包含已经回答过的 wait，真正等待输入时服务端会读完并关闭流。
export function isRunEndEvent(type: SSEEventData['type']): boolean {
  return type === 'done' || type === 'error'
}

type RunStreamRecovery = {
  load: () => Promise<Run>
  isCurrent: () => boolean
  apply: (run: Run) => void
  expired?: boolean
  refreshHistory?: () => Promise<Run | null>
  onActive?: () => void
  onError?: (error: unknown) => void
}

// 断流后的快照可能晚于会话切换返回，成功、失败和重连都只能作用于原来的订阅。
export async function recoverRunStream({
  load, isCurrent, apply, expired, refreshHistory, onActive, onError,
}: RunStreamRecovery): Promise<void> {
  try {
    const run = await load()
    if (!isCurrent()) return
    let latestRun: Run | null = run
    // 已结束的 Run 可能直接返回空流，最终回复只在持久化历史中。历史也包含
    // 更新的 Run 状态，不能再用刷新前的旧快照覆盖它。
    if (refreshHistory && (expired || !isActiveRun(run))) {
      latestRun = await refreshHistory()
    } else {
      apply(run)
    }
    if (isCurrent() && latestRun?.id === run.id && isActiveRun(latestRun)) onActive?.()
  } catch (error) {
    if (isCurrent()) onError?.(error)
  }
}

export function isActiveRun(run: Run): boolean {
  return run.status === 'pending' || run.status === 'running' || run.status === 'cancelling'
}
