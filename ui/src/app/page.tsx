'use client'

import {useRef, useState} from 'react'
import {useRouter} from 'next/navigation'
import {ChatInput, type ChatInputRef} from '@/components/chat-input'
import {SuggestedQuestions} from '@/components/suggested-questions'
import {sessionApi} from '@/lib/api/session'
import {runApi} from '@/lib/api/run'
import {modelRejected, prepareRunSend, type PendingSend} from '@/lib/run-stream-recovery'
import type {FileInfo} from '@/lib/api/types'
import {toast} from 'sonner'

export default function Page() {
  const router = useRouter()
  const chatInputRef = useRef<ChatInputRef>(null)
  const [sending, setSending] = useState(false)
  const pendingSendRef = useRef<(PendingSend & {sessionId?: string}) | null>(null)

  const handleQuestionClick = (question: string) => {
    chatInputRef.current?.setInputText(question)
  }

  const handleSend = async (message: string, files: FileInfo[], modelId?: string) => {
    if (sending) return

    setSending(true)
    const attachments = files.map((file) => file.id)
    try {
      const fingerprint = JSON.stringify({ message, attachments })
      const pending: NonNullable<typeof pendingSendRef.current> = prepareRunSend(
        pendingSendRef.current, fingerprint, null, null, modelId,
      )
      pendingSendRef.current = pending
      // 复用本次未确认发送对应的 Session 和 key。Run 创建可能已经在服务端
      // 成功，只是响应丢失。新的 key 会把重试误当成另一项任务。
      let sessionId = pending.sessionId
      if (!sessionId) {
        const session = await sessionApi.createSession()
        sessionId = session.id
        pending.sessionId = sessionId
      }

      // 创建 Run 后再跳转，避免把用户正文放进地址栏、历史记录和代理日志。
      await runApi.create(sessionId, message, attachments, modelId, pending.key)
      pendingSendRef.current = null
      router.push(`/sessions/${sessionId}`)
      
    } catch (error) {
      if (!pendingSendRef.current?.sessionId || modelRejected(error)) pendingSendRef.current = null
      const errorMessage = error instanceof Error ? error.message : '创建会话失败'
      toast.error(errorMessage)
      setSending(false)
      throw error
    }
  }

  return (
    <div className="h-full flex flex-col">
      {/* 顶部 header 已在 root layout 提供（GlobalHeader） */}
      {/* 中间对话框 - 垂直居中，视觉上移一个导航栏高度 */}
      <div className="flex-1 flex items-center justify-center px-4 py-6 sm:py-8 -mt-12 sm:-mt-16">
        <div className="w-full max-w-full sm:max-w-[768px] sm:min-w-[390px] mx-auto">
          {/* 对话提示内容 */}
          <div className="text-[24px] sm:text-[32px] font-bold mb-4 sm:mb-6 text-center sm:text-left">
            <div className="text-gray-500">您好,我能为您做什么?</div>
          </div>
          {/* 对话框 */}
          <ChatInput
            ref={chatInputRef}
            className="mb-4 sm:mb-6"
            onSend={handleSend}
            disabled={sending}
          />
          {/* 推荐对话内容 */}
          <SuggestedQuestions onQuestionClick={handleQuestionClick}/>
        </div>
      </div>
    </div>
  )
}
