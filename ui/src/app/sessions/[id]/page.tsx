'use client'

import { useEffect, useState } from 'react'
import { SessionDetailView } from '@/components/session-detail-view'

interface PageProps {
  params: Promise<{ id: string }>
}

/**
 * 任务详情页只从路由读取 Session ID。
 * 初始消息已经在首页创建 Run，不再通过 URL 传递正文。
 */
export default function SessionDetailPage({ params }: PageProps) {
  const [sessionId, setSessionId] = useState<string | null>(null)

  useEffect(() => {
    params.then(({ id }) => setSessionId(id))
  }, [params])

  if (!sessionId) {
    return <div className="flex items-center justify-center h-full">加载中...</div>
  }

  return <SessionDetailView sessionId={sessionId} hasInitialMessage={false} />
}
