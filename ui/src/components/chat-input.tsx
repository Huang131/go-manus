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
  /** 清空输入框与附件列表（如"切换 Auto 重试"成功发起后） */
  clear: () => void
}

export const ChatInput = forwardRef<ChatInputRef, ChatInputProps>(
  ({ className, onInputValueChange, onSend, disabled = false, sessionId, referencedFiles = [], onRemoveReferencedFile, onClearReferencedFiles, isRunning = false, onStop, modelId: modelIdProp, onModelIdChange }, ref) => {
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
    const [files, setFiles] = useState<FileInfo[]>([])
    const attachedFiles = mergeAttachmentFiles(files, referencedFiles)
    const fileInputRef = useRef<HTMLInputElement>(null)
    const textareaRef = useRef<HTMLTextAreaElement>(null)

    const handleInputChange = (e: React.ChangeEvent<HTMLTextAreaElement>) => {
      const value = e.target.value
      setInputValue(value)
      onInputValueChange?.(value)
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
      clear: () => {
        setInputValue('')
        setFiles([])
        onClearReferencedFiles?.()
        onInputValueChange?.('')
      },
    }))

    const handleFileSelect = async (event: React.ChangeEvent<HTMLInputElement>) => {
      const selectedFiles = event.target.files
      if (!selectedFiles || selectedFiles.length === 0) {
        return
      }

      setUploading(true)

      try {
        const uploadPromises = Array.from(selectedFiles).map(async (file) => {
          try {
            const fileInfo = await fileApi.uploadFile({
              file,
              ...(sessionId && { session_id: sessionId }),
            })
            return fileInfo
          } catch (error) {
            const errorMessage = error instanceof Error ? error.message : '上传失败'
            toast.error(`文件「${file.name}」上传失败: ${errorMessage}`)
            return null
          }
        })

        const uploadedFiles = (await Promise.all(uploadPromises)).filter(
          (file): file is FileInfo => file !== null
        )

        if (uploadedFiles.length > 0) {
          setFiles((prev) => [...prev, ...uploadedFiles])
          toast.success(`成功上传 ${uploadedFiles.length} 个文件`)
        }
      } catch {
        toast.error('文件上传过程中发生错误')
      } finally {
        setUploading(false)
        // 重置input，以便可以重复选择同一文件
        if (fileInputRef.current) {
          fileInputRef.current.value = ''
        }
      }
    }

    const handleUploadClick = () => {
      fileInputRef.current?.click()
    }

    const handleRemoveFile = (fileId: string) => {
      setFiles((prev) => prev.filter((file) => file.id !== fileId))
      onRemoveReferencedFile?.(fileId)
    }

    const handleSend = async () => {
      // 快捷键不会经过发送按钮的 disabled 属性，运行中必须在这里再次拦截。
      if (uploading || sending || disabled || isRunning) return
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
          await onSend(trimmedMessage, attachedFiles, modelId === AUTO_MODEL_ID ? undefined : modelId)
          // 发送成功后清空输入框和文件列表
          setInputValue('')
          setFiles([])
          onClearReferencedFiles?.()
          onInputValueChange?.('')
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
            disabled={uploading || sending}
          />
          <Button
            variant="outline"
            className="rounded-full w-8 h-8 cursor-pointer flex-shrink-0"
            onClick={handleUploadClick}
            disabled={uploading || sending}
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
          {isRunning ? (
            // 任务运行中时显示暂停按钮
            <Button
              variant="outline"
              className="rounded-full w-8 h-8 cursor-pointer"
              onClick={onStop}
              disabled={!onStop}
            >
              <Pause className="size-4" />
            </Button>
          ) : (
            // 任务未运行时显示发送按钮
            <Button
              variant="outline"
              className="rounded-full w-8 h-8 cursor-pointer"
              onClick={handleSend}
              disabled={uploading || sending || disabled || !inputValue.trim()}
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
