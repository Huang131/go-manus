import type { Run, SSEEventData } from './api/types'

// 五次连续失败后停止自动重连，交由用户刷新。
export function reconnectDelay(attempt: number): number | null {
  return attempt < 5 ? 1000 * 2 ** attempt : null
}

// 断线重放可能与最后一个已渲染事件重叠，按 Redis 游标或业务事件 ID 去重。
export function appendUniqueEvent(events: SSEEventData[], event: SSEEventData): SSEEventData[] {
  const eventId = (event.data as { event_id?: string })?.event_id
  const duplicate = events.some((item) =>
    (event.streamId !== undefined && item.streamId === event.streamId) ||
    (eventId !== undefined && (item.data as { event_id?: string })?.event_id === eventId)
  )
  return duplicate ? events : [...events, event]
}

export type PendingSend = {
  fingerprint: string
  key: string
  runId: string | null
  replyToMessageId: string | null
}

// 响应丢失时保留第一次请求的目标。新的问题即使答案相同，也属于另一次提交。
export function prepareRunSend(
  pending: PendingSend | null, fingerprint: string, runId: string | null, replyToMessageId: string | null,
): PendingSend {
  if (pending?.fingerprint === fingerprint &&
    (!replyToMessageId || (pending.runId === runId && pending.replyToMessageId === replyToMessageId))) {
    return pending
  }
  return { fingerprint, key: crypto.randomUUID(), runId: replyToMessageId ? runId : null, replyToMessageId }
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

function isActiveRun(run: Run): boolean {
  return run.status === 'pending' || run.status === 'running' || run.status === 'cancelling'
}
