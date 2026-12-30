'use client'

import {useState, useRef, forwardRef, useImperativeHandle, useCallback, useEffect} from 'react'
import {cn, formatFileSize} from '@/lib/utils'
import {AUTO_MODEL_ID, useModels} from '@/providers/models-provider'


import {ScrollArea, ScrollBar} from '@/components/ui/scroll-area'
import {Item, ItemActions, ItemContent, ItemDescription, ItemMedia, ItemTitle} from '@/components/ui/item'
import {Avatar, AvatarGroupCount} from '@/components/ui/avatar'
import {ArrowUp, FileText, Paperclip, XCircle, Loader2, Pause} from 'lucide-react'
import {Button} from '@/components/ui/button'
import {fileApi} from '@/lib/api/file'
import type {FileInfo} from '@/lib/api/types'
import {mergeAttachmentFiles} from '@/lib/session-files'
import {toast} from 'sonner'

interface ChatInputProps {
  className?: string
  onInputValueChange?: (value: string) => void
  onSend?: (message: string, files: FileInfo[], modelId?: string) => Promise<void>
  /** 当前选中的模型（受控）。可选：不传时内部自持状态、默认 Auto（如首页） */
  modelId?: string
  onModelIdChange?: (id: string) => void
  disabled?: boolean
  /** 当前会话 ID，上传附件时会关联到该会话 */
  sessionId?: string | null
  /** 首页尚无会话时按需创建 */
  ensureSession?: () => Promise<string>
  /** 用户本轮显式选择复用的历史文件 */
  referencedFiles?: FileInfo[]
  /** 移除一个显式选择的历史文件 */
  onRemoveReferencedFile?: (fileId: string) => void
  /** 发送或外部清空时同步清除历史文件选择 */
  onClearReferencedFiles?: () => void
  /** 任务是否正在运行中 */
  isRunning?: boolean
  /** 点击暂停按钮的回调 */
  onStop?: () => void
}

export interface ChatInputRef {
  setInputText: (text: string) => void
  getInputValue: () => string
  getFiles: () => FileInfo[]
  clearIfConfirmed: (message: string, attachmentIds: string[]) => void
  retryWithAuto: () => void
}

export const ChatInput = forwardRef<ChatInputRef, ChatInputProps>(
  ({ className, onInputValueChange, onSend, disabled = false, sessionId, ensureSession, referencedFiles = [], onRemoveReferencedFile, onClearReferencedFiles, isRunning = false, onStop, modelId: modelIdProp, onModelIdChange }, ref) => {
    // 受控/非受控双模式：父组件传 modelId 则受控（支持外部干预，如切 Auto 重试）；
    // 不传则内部自持，默认 Auto。
    const [internalModelId, setInternalModelId] = useState<string>(AUTO_MODEL_ID)
    const modelId = modelIdProp ?? internalModelId
    const handleModelChange = useCallback((id: string) => {
      if (modelIdProp === undefined) setInternalModelId(id)
      onModelIdChange?.(id)
    }, [modelIdProp, onModelIdChange])
  const {models: allModels, loading: modelsLoading} = useModels()
  const models = allModels.filter((m) => m.is_enabled !== false)

  // 持久化的 model id 失效校验：模型被删除/禁用后回落 Auto，
  // 避免 select 显示空白、发送时才 404
  useEffect(() => {
    if (!modelsLoading && modelId && modelId !== AUTO_MODEL_ID && !models.some((m) => m.id === modelId)) {
      onModelIdChange?.(AUTO_MODEL_ID)
    }
  }, [modelsLoading, models, modelId, onModelIdChange])
    const [uploading, setUploading] = useState(false)
    const [sending, setSending] = useState(false)
    const [inputValue, setInputValue] = useState('')
    // 上传成功后只保留服务端文件信息，失败时保留原文件供重试。
    const [files, setFiles] = useState<(FileInfo | File)[]>([])
    const failed = files.filter((file): file is File => !('id' in file))
    const attachedFiles = mergeAttachmentFiles(files.filter(file => 'id' in file), referencedFiles)
    const sendBlocked = uploading || sending || disabled || isRunning || failed.length > 0
    const fileInputRef = useRef<HTMLInputElement>(null)
    const textareaRef = useRef<HTMLTextAreaElement>(null)

    const handleInputChange = (e: React.ChangeEvent<HTMLTextAreaElement>) => {
      const value = e.target.value
      setInputValue(value)
      onInputValueChange?.(value)
    }

    const clearDraft = () => {
      setInputValue('')
      setFiles([])
      onClearReferencedFiles?.()
      onInputValueChange?.('')
    }

    useImperativeHandle(ref, () => ({
      setInputText: (text: string) => {
        setInputValue(text)
        onInputValueChange?.(text)
        // 聚焦到输入框
        textareaRef.current?.focus()
      },
      getInputValue: () => inputValue,
      getFiles: () => attachedFiles,
      clearIfConfirmed: (message, ids) => {
        // 历史确认可能晚于下一次编辑，不能清掉新正文、附件或仍待重试的文件。
        if (uploading || failed.length || inputValue.trim() !== message) return
        if (attachedFiles.length !== ids.length || attachedFiles.some((file, i) => file.id !== ids[i])) return
        clearDraft()
      },
      retryWithAuto: () => {
        if (uploading || failed.length) {
          toast.error('请先完成附件上传或移除失败的文件')
          return
        }
        if (sendBlocked) return
        handleModelChange(AUTO_MODEL_ID)
        void handleSend(AUTO_MODEL_ID)
      },
    }))

    const uploadFiles = async (selected: File[], retry?: File) => {
      setUploading(true)
      try {
        const id = sessionId || await ensureSession?.()
        if (!id) throw new Error('未能获取上传会话')
        const results = await Promise.all(selected.map(async file => {
          try {
            return await fileApi.uploadFile({file, session_id: id})
          } catch (error) {
            const errorMessage = error instanceof Error ? error.message : '上传失败'
            toast.error(`文件「${file.name}」上传失败: ${errorMessage}`)
            return file
          }
        }))
        setFiles(prev => retry ? prev.map(file => file === retry ? results[0] : file) : [...prev, ...results])
      } catch (error) {
        if (!retry) setFiles(prev => [...prev, ...selected])
        toast.error(error instanceof Error ? error.message : '创建上传会话失败')
      } finally {
        setUploading(false)
      }
    }

    const handleFileSelect = (event: React.ChangeEvent<HTMLInputElement>) => {
      const selected = Array.from(event.target.files ?? [])
      event.target.value = ''
      if (selected.length) void uploadFiles(selected)
    }

    const handleUploadClick = () => {
      fileInputRef.current?.click()
    }

    const handleRemoveFile = (fileId: string) => {
      setFiles((prev) => prev.filter((file) => !('id' in file) || file.id !== fileId))
      onRemoveReferencedFile?.(fileId)
    }

    const handleSend = async (selectedModel = modelId) => {
      // 快捷键不会经过发送按钮的 disabled 属性，运行中必须在这里再次拦截。
      if (sendBlocked) return
      const trimmedMessage = inputValue.trim()
      
      // 验证消息不为空
      if (!trimmedMessage) {
        toast.error('请输入消息内容')
        textareaRef.current?.focus()
        return
      }

      // 如果提供了 onSend 回调，使用它
      if (onSend) {
        setSending(true)
        try {
          await onSend(trimmedMessage, attachedFiles, selectedModel === AUTO_MODEL_ID ? undefined : selectedModel)
          // 发送成功后清空输入框和文件列表
          clearDraft()
        } catch (error) {
          // 错误处理由 onSend 内部处理
          console.error('发送消息失败:', error)
        } finally {
          setSending(false)
        }
      }
    }

    const handleKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
      // 支持 Ctrl/Cmd + Enter 发送
      if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
        e.preventDefault()
        handleSend()
      }
    }

    return (
    <div className={cn('flex flex-col bg-white w-full rounded-2xl py-3 border shadow-sm', className)}>
      {/* 顶部的文件列表 */}
      {attachedFiles.length > 0 && (
        <div className="w-full px-4 mb-1">
          <ScrollArea className="w-full whitespace-nowrap">
            <div className="flex w-max space-x-4 pb-4">
              {attachedFiles.map((file) => (
                <Item
                  key={file.id}
                  variant="muted"
                  className="p-2 flex-shrink-0 gap-2"
                >
                  {/* 左侧文件图标 */}
                  <ItemMedia>
                    <Avatar className="size-8">
                      <AvatarGroupCount>
                        <FileText/>
                      </AvatarGroupCount>
                    </Avatar>
                  </ItemMedia>
                  {/* 文件信息 */}
                  <ItemContent className="gap-0">
                    <ItemTitle className="text-sm text-gray-700">{file.filename}</ItemTitle>
                    <ItemDescription className="text-xs">
                      {file.extension} · {formatFileSize(file.size)}
                    </ItemDescription>
                  </ItemContent>
                  <ItemActions>
                    <Button
                      variant="ghost"
                      size="icon-xs"
                      className="cursor-pointer"
                      onClick={() => handleRemoveFile(file.id)}
                      disabled={uploading || sending}
                    >
                      <XCircle/>
                    </Button>
                  </ItemActions>
                </Item>
              ))}
            </div>
            <ScrollBar orientation="horizontal"/>
          </ScrollArea>
        </div>
      )}
      {failed.map((file, index) => (
        <div key={index} className="flex items-center gap-2 px-4 mb-2 text-xs" role="alert">
          <span className="truncate text-red-600">{file.name} 上传失败</span>
          <Button size="xs" variant="outline" disabled={uploading || disabled} onClick={() => uploadFiles([file], file)}>重试</Button>
          <Button size="xs" variant="ghost" disabled={uploading || disabled} onClick={() => setFiles(prev => prev.filter(item => item !== file))}>移除</Button>
        </div>
      ))}
      {/* 中间输入框 */}
      <div className="px-4 mb-3">
        <textarea
          ref={textareaRef}
          rows={2}
          value={inputValue}
          onChange={handleInputChange}
          onKeyDown={handleKeyDown}
          placeholder="分配一个任务或提问任何问题..."
          className="scrollbar-hide outline-none w-full text-sm resize-none h-[46px] min-h-[40px]"
          disabled={sending || disabled}
        />
      </div>
      {/* 底部上传&发送按钮 */}
      <footer className="flex flex-row justify-between items-center w-full px-3 gap-2">
        {/* 左侧：模型选择 + 上传 */}
        <div className="flex gap-2 items-center min-w-0 flex-1">
          <input
            ref={fileInputRef}
            type="file"
            multiple
            className="hidden"
            onChange={handleFileSelect}
            disabled={uploading || sending || disabled}
          />
          <Button
            variant="outline"
            className="rounded-full w-8 h-8 cursor-pointer flex-shrink-0"
            onClick={handleUploadClick}
            disabled={uploading || sending || disabled}
          >
            {uploading ? (
              <Loader2 className="size-4 animate-spin"/>
            ) : (
              <Paperclip/>
            )}
          </Button>
          {/* 模型选择下拉（原生 select，零依赖；Auto 始终可选，用户切换即下次发送生效） */}
          <select
            value={modelId}
            onChange={(e) => handleModelChange(e.target.value)}
            disabled={modelsLoading}
            className="text-xs bg-transparent border rounded-full px-2 py-1 max-w-[180px] truncate cursor-pointer hover:bg-gray-50 focus:outline-none focus:ring-1 focus:ring-primary"
            title={modelId === AUTO_MODEL_ID ? 'Auto（跟随系统）' : models.find((m) => m.id === modelId)?.model_name || '选择模型'}
          >
            <option value={AUTO_MODEL_ID}>⚡ Auto · 跟随系统</option>
            {models.map((m) => (
              <option key={m.id} value={m.id}>
                {m.is_default ? '★ ' : ''}{m.name} · {m.model_name}
              </option>
            ))}
          </select>
        </div>
        {/* 发送/暂停按钮 */}
        <div className="flex gap-2">
          {!isRunning && onStop && (
            <Button size="sm" variant="outline" onClick={onStop} disabled={sending || disabled}>
              结束任务
            </Button>
          )}
          {isRunning ? (
            // 任务运行中时显示暂停按钮
            <Button
              variant="outline"
              className="rounded-full w-8 h-8 cursor-pointer"
              onClick={onStop}
              disabled={!onStop || disabled}
            >
              <Pause className="size-4" />
            </Button>
          ) : (
            // 任务未运行时显示发送按钮
            <Button
              variant="outline"
              className="rounded-full w-8 h-8 cursor-pointer"
              onClick={() => handleSend()}
              disabled={sendBlocked || !inputValue.trim()}
            >
              {sending ? (
                <Loader2 className="size-4 animate-spin"/>
              ) : (
                <ArrowUp/>
              )}
            </Button>
          )}
        </div>
      </footer>
    </div>
    )
  }
)

ChatInput.displayName = 'ChatInput'
