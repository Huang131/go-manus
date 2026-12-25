import type { Run } from './api/types'

type RunStreamRecovery = {
  load: () => Promise<Run>
  isCurrent: () => boolean
  apply: (run: Run) => void
  onActive?: () => void
  onError?: (error: unknown) => void
}

// 断流后的快照可能晚于会话切换返回，成功、失败和重连都只能作用于原来的订阅。
export async function recoverRunStream({ load, isCurrent, apply, onActive, onError }: RunStreamRecovery): Promise<void> {
  try {
    const run = await load()
    if (!isCurrent()) return
    apply(run)
    if (isCurrent() && (run.status === 'pending' || run.status === 'running' || run.status === 'cancelling')) {
      onActive?.()
    }
  } catch (error) {
    if (isCurrent()) onError?.(error)
  }
}
