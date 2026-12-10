import { useCallback, useEffect, useRef, useState } from 'react'
import { Paperclip, Coins, Zap, File as FileIcon, Image as ImageIcon, Send, Square, X, Clock, WifiOff, Loader2 } from 'lucide-react'
import { useChat } from '../../stores/chatStore'
import { useSessions } from '../../stores/sessionStore'
import { Button, cn } from '../../components/ui'
import { ContextGauge } from './ContextGauge'
import { api } from '../../lib/api'
import { ATT_CHIP_CLS, ATT_CHIP_ERR_CLS, ATT_THUMB_BOX_CLS, ATT_THUMB_CLS, isImageAttachment } from './attachmentChip'
import type { Attachment } from '../../types'

/**
 * 待发附件（已上传成功 + 上传中两种态）。
 *
 * 为什么要区分 localId 与 hash：
 *   - 上传是异步的，用户可能在图片还没传完时就按了发送；
 *   - 用 `blob:` 本地预览让用户**立刻看到**自己粘的图，不必等往返；
 *   - 发送时只带 hash（服务端凭 hash 寻址），本地上传中的项一律等其完成。
 */
interface PendingAtt {
  /** 前端本地唯一 id（同一文件多次粘贴也不会撞） */
  localId: string
  /** 上传完成后的内容 hash；空 = 上传中 */
  hash?: string
  name: string
  size: number
  isImage: boolean
  /** 服务端归一化后的 MIME（上传成功后回填；发送时随附件一起提交） */
  mime?: string
  /** 图片本地预览地址（blob:）；非图片或已释放为空 */
  previewUrl?: string
  /** 上传中 */
  uploading: boolean
  /** 上传失败原因（保留在列表里让用户能重试或手动移除，绝不静默消失） */
  error?: string
}

const fmtTokens = (n: number) =>
  n >= 1_000_000 ? `${(n / 1_000_000).toFixed(2)}M` : n >= 10_000 ? `${(n / 1000).toFixed(1)}k` : n.toLocaleString('zh-CN')

const fmtSize = (n: number) =>
  n >= 1024 * 1024 ? `${(n / 1024 / 1024).toFixed(1)}MB` : n >= 1024 ? `${(n / 1024).toFixed(0)}KB` : `${n}B`

/** 单附件体积上限（与服务端 AttachmentService.MaxBytes 保持一致，前端先拦能省一次往返） */
const MAX_ATT_BYTES = 32 * 1024 * 1024

export function Composer() {
  const { send, stop, streaming, queued, removeQueued, guide, draft, setDraft, tokensIn, tokensOut, cachedTokens } = useChat()
  const { workspaces, sessions, currentId, activeWorkspaceId } = useSessions()
  const ref = useRef<HTMLTextAreaElement>(null)
  const fileRef = useRef<HTMLInputElement>(null)
  const [atts, setAtts] = useState<PendingAtt[]>([])
  // 附件状态在异步回调里读写（上传完成时），用 ref 镜像避免闭包拿到旧值
  const attsRef = useRef<PendingAtt[]>([])
  const [dragging, setDragging] = useState(false)

  const syncAtts = useCallback((next: PendingAtt[]) => {
    attsRef.current = next
    setAtts(next)
  }, [])

  // 卸载时释放所有 blob: 预览（否则每次粘贴都泄漏一份内存快照，长会话会明显涨内存）
  useEffect(() => {
    return () => {
      for (const a of attsRef.current) {
        if (a.previewUrl) URL.revokeObjectURL(a.previewUrl)
      }
    }
  }, [])

  // 工作空间可发起对话 + 能力提示（2026-11 口径 1）。
  //
  // 🚨 两类"零工具"必须区分开，否则会误杀日常场景：
  //   - 归属设备**离线** → 不可发起对话，仅可查看历史（canChat=false，禁用输入）；
  //   - 未绑定 / 设备已删除 / 已解绑 → 仍可对话，只是没有工具能力（仅提示不阻断）。
  //
  // 判定依据一律取服务端 canChat 权威值，**不自行用 online/deviceId 推导**：
  // 内置服务端空间 deviceId 为空但恒在线，而「未绑定设备」deviceId 同为空中却可对话，
  // 两者无法靠前端字段区分。旧后端缺 canChat 时退化为 true（服务端 409 仍兜底）。
  //
  // 归属取「会话自身的 workspaceId」优先于当前激活空间：两者可能不同（用户切了空间
  // 但当前会话仍归属旧空间），只认激活空间会误判能否发送。
  const curSession = sessions.find((s) => s.id === currentId)
  const wsId = curSession?.workspaceId ?? activeWorkspaceId
  const activeWs = workspaces.find((w) => w.id === wsId)
  const canChat = activeWs?.canChat ?? true
  const policy = activeWs?.toolPolicy ?? 'full'
  const policyHint =
    !canChat
      ? (activeWs?.policyReason ?? '设备已离线，仅可查看历史对话')
      : policy === 'full'
        ? null
        : (activeWs?.policyReason
          ?? (policy === 'readonly' ? '当前空间仅支持只读操作与对话' : '当前空间没有可用设备，可对话但无法调用工具'))

  const total = tokensIn + tokensOut
  const cacheRate = tokensIn > 0 ? Math.round((cachedTokens / tokensIn) * 1000) / 10 : 0

  const uploading = atts.some((a) => a.uploading)
  const readyAtts = atts.filter((a) => a.hash && !a.uploading && !a.error)

  /** 上传单个文件并就地替换列表项（成功得 hash、失败留错误、始终保留条目） */
  const uploadOne = useCallback(
    async (localId: string, file: File) => {
      try {
        const info = await api.uploadAttachment(file)
        syncAtts(
          attsRef.current.map((a) =>
            a.localId === localId ? { ...a, uploading: false, hash: info.hash, name: info.name ?? a.name, size: info.size ?? a.size, mime: info.mime, isImage: (info.mime ?? '').startsWith('image/') || a.isImage } : a,
          ),
        )
      } catch (e) {
        const msg = e instanceof Error ? e.message : '上传失败'
        syncAtts(attsRef.current.map((a) => (a.localId === localId ? { ...a, uploading: false, error: msg } : a)))
      }
    },
    [syncAtts],
  )

  /**
   * 把一批 File 加入待发列表并立刻上传。
   *
   * 这是「选文件」与「粘贴」的**唯一汇聚点**：两条入口的处理必须完全一致，
   * 否则迟早出现「粘贴能发、选文件不能」这类分叉缺陷。
   */
  const addFiles = useCallback(
    (files: File[]) => {
      if (files.length === 0) return
      const added: PendingAtt[] = []
      for (const f of files) {
        // 与气泡端同一判定口径（mime 优先、缺失回退扩展名）：浏览器给某些文件
        // 的 type 会是空串，只按 f.type 判会把 png 当普通文件、白白丢掉本地预览。
        const isImage = isImageAttachment({ mime: f.type, name: f.name })
        if (f.size > MAX_ATT_BYTES) {
          // 超限直接以失败态入列：让用户看见「为什么没发出去」，而不是文件消失。
          added.push({
            localId: `${Date.now()}-${f.name}-${f.size}-${Math.random().toString(36).slice(2, 8)}`,
            name: f.name || '附件',
            size: f.size,
            isImage,
            uploading: false,
            error: `超过 ${fmtSize(MAX_ATT_BYTES)} 上限`,
          })
          continue
        }
        added.push({
          localId: `${Date.now()}-${f.name}-${f.size}-${Math.random().toString(36).slice(2, 8)}`,
          name: f.name || (isImage ? '粘贴的图片' : '附件'),
          size: f.size,
          isImage,
          // 图片给本地立即预览（blob: 不产生网络请求）
          ...(isImage ? { previewUrl: URL.createObjectURL(f) } : {}),
          uploading: true,
        })
      }
      syncAtts([...attsRef.current, ...added])
      // 逐个上传（不并发打满：一次粘贴多张大图时串行更稳，且便于逐个报错）
      void (async () => {
        for (let i = 0; i < added.length; i += 1) {
          const item = added[i]
          if (item.error) continue
          await uploadOne(item.localId, files[i])
        }
      })()
    },
    [syncAtts, uploadOne],
  )

  const removeAtt = useCallback(
    (localId: string) => {
      const target = attsRef.current.find((a) => a.localId === localId)
      if (target?.previewUrl) URL.revokeObjectURL(target.previewUrl)
      syncAtts(attsRef.current.filter((a) => a.localId !== localId))
    },
    [syncAtts],
  )

  const clearAtts = useCallback(() => {
    for (const a of attsRef.current) {
      if (a.previewUrl) URL.revokeObjectURL(a.previewUrl)
    }
    syncAtts([])
  }, [syncAtts])

  const submit = () => {
    // 离线双保险：即使 textarea 被绕过（粘入后按 Enter / 触屏键盘），也不发起 Run。
    // 服务端 CreateRunWithSystem 仍会独立 409（device.offline），这里是体验层短路。
    if (!canChat) return
    const t = draft.trim()
    // 附件上传中不允许发送：此时没有 hash，硬发会让服务端 400 且用户的图白丢。
    if (uploading) return
    const attPayload: Attachment[] = readyAtts.map((a) => ({
      hash: a.hash as string,
      name: a.name,
      size: a.size,
      ...(a.mime ? { mime: a.mime } : {}),
    }))
    if (!t && attPayload.length === 0) return
    send(t, attPayload)
    setDraft('')
    clearAtts()
    if (ref.current) {
      ref.current.style.height = 'auto'
    }
  }

  const grow = () => {
    const el = ref.current
    if (!el) return
    el.style.height = 'auto'
    el.style.height = `${Math.min(el.scrollHeight, 160)}px`
  }

  const onKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault()
      submit()
    }
  }

  /**
   * 粘贴处理（本次需求核心）：支持截图工具直接 Ctrl+V。
   *
   * 三处必须兼容，缺一就会「粘贴没反应」：
   *   ① `clipboardData.files`：Chrome/Edge 截图粘贴走这里；
   *   ② `clipboardData.items` 里的 kind==='file'：Safari / 部分 Firefox 只给 items；
   *   ③ 纯文本粘贴：**不拦截** —— 让浏览器走默认行为把文字插进 textarea，
   *      若这里无条件 preventDefault，用户连文字都粘不进来。
   */
  const onPaste = (e: React.ClipboardEvent<HTMLTextAreaElement>) => {
    if (!canChat) return
    const dt = e.clipboardData
    if (!dt) return
    const files: File[] = []
    // ① files
    for (const f of Array.from(dt.files ?? [])) files.push(f)
    // ② items（去重：同一文件可能同时出现在 files 与 items 里）
    if (files.length === 0) {
      for (const it of Array.from(dt.items ?? [])) {
        if (it.kind !== 'file') continue
        const f = it.getAsFile()
        if (f) files.push(f)
      }
    }
    if (files.length === 0) return // 纯文本：放行默认行为
    // 有文件就接管：否则浏览器可能把图片 URL / 文件名当文本插进输入框
    e.preventDefault()
    addFiles(files)
  }

  const onPickFiles = (e: React.ChangeEvent<HTMLInputElement>) => {
    const files = e.target.files
    if (!files || files.length === 0) return
    addFiles(Array.from(files))
    e.target.value = ''
  }

  /** 拖拽入框（与粘贴/选择走同一 addFiles，行为一致） */
  const onDrop = (e: React.DragEvent<HTMLDivElement>) => {
    e.preventDefault()
    setDragging(false)
    if (!canChat) return
    const files = Array.from(e.dataTransfer?.files ?? [])
    if (files.length > 0) addFiles(files)
  }

  return (
    <div className="px-3 sm:px-5 pb-3 pt-1 select-none">
      {/* 待执行队列 */}
      {queued.length > 0 && (
        <div className="mb-2 flex flex-wrap gap-1.5 slide-up">
          {queued.map((q, i) => (
            <span
              key={i}
              className="inline-flex items-center gap-1.5 rounded-lg border border-accent/30 bg-accent/10 px-2.5 py-1 text-[12px] text-accent font-medium shadow-subtle"
            >
              <Clock size={11} className="opacity-70" />
              <span className="text-[10px] opacity-75">待执行</span>
              <span className="max-w-[180px] truncate">{q}</span>
              {/* 引导（需求 §4.2）：运行中立即介入当前对话（引擎轮次边界注入） */}
              <button
                className="w-4 h-4 rounded hover:bg-accent/20 flex items-center justify-center transition-colors text-accent hover:text-ink"
                onClick={() => {
                  guide(q)
                  removeQueued(i)
                }}
                title="引导：立即介入当前对话"
              >
                <Zap size={11} />
              </button>
              <button
                className="w-4 h-4 rounded hover:bg-accent/20 flex items-center justify-center transition-colors text-accent hover:text-ink"
                onClick={() => removeQueued(i)}
                title="移除该待执行任务"
              >
                <X size={11} />
              </button>
            </span>
          ))}
        </div>
      )}

      {/* 能力提示统一放在输入卡片内（见下方 policyHint），此处不再重复横幅 */}

      {/* 主输入卡片：清晰线框，无阴影 */}
      <div
        className={cn(
          'rounded-2xl border bg-panel transition-all duration-150 overflow-hidden',
          dragging
            ? 'border-accent border-dashed'
            : streaming
              ? 'border-accent'
              : 'border-edge hover:border-edge2 focus-within:border-accent',
        )}
        onDragOver={(e) => {
          // 只在真的拖了文件时才高亮：拖文本进来不该出现「可放置」的暗示
          if (e.dataTransfer?.types?.includes('Files')) {
            e.preventDefault()
            setDragging(true)
          }
        }}
        onDragLeave={() => setDragging(false)}
        onDrop={onDrop}
      >
        {/* 待发附件条（图片给缩略图，非图片给文件芯片） */}
        {atts.length > 0 && (
          <div className="flex items-start gap-2 px-3 pt-2.5 pb-2 overflow-x-auto no-scrollbar border-b border-edge bg-panel2">
            {atts.map((a) => (
              <span
                key={a.localId}
                className={cn('group relative', a.error ? ATT_CHIP_ERR_CLS : ATT_CHIP_CLS)}
                title={a.error ? `上传失败：${a.error}` : a.name}
              >
                {a.isImage && a.previewUrl ? (
                  <img
                    src={a.previewUrl}
                    alt={a.name}
                    className={cn(ATT_THUMB_CLS, a.uploading && 'opacity-50')}
                  />
                ) : a.isImage ? (
                  <span className={cn(ATT_THUMB_BOX_CLS, 'inline-flex items-center justify-center')}>
                    <ImageIcon size={15} className={cn('shrink-0', a.error ? 'text-err' : 'text-accent')} />
                  </span>
                ) : (
                  <span className={cn(ATT_THUMB_BOX_CLS, 'inline-flex items-center justify-center bg-accent/10 border border-accent/20')}>
                    <FileIcon size={15} className={cn('shrink-0', a.error ? 'text-err' : 'text-accent')} />
                  </span>
                )}
                <span className="min-w-0 flex flex-col">
                  <span className="text-[12px] truncate font-medium text-ink leading-tight">{a.name}</span>
                  <span className={cn('text-[10px] font-mono leading-tight', a.error ? 'text-err' : 'text-inkfaint')}>
                    {a.uploading ? '上传中…' : a.error ? a.error : fmtSize(a.size)}
                  </span>
                </span>
                {a.uploading && <Loader2 size={12} className="shrink-0 text-accent animate-spin" />}
                <button
                  className="w-4 h-4 shrink-0 rounded flex items-center justify-center text-inkfaint hover:text-err hover:bg-err/10 transition-colors ml-0.5"
                  title="移除附件"
                  onClick={() => removeAtt(a.localId)}
                >
                  <X size={11} />
                </button>
              </span>
            ))}
          </div>
        )}

        {/* 能力提示条：零工具/只读空间仍可正常输入发送，只是工具会被服务端拒绝；
            离线空间则提示「仅可查看历史」，输入框同时禁用（见下方 textarea） */}
        {policyHint && (
          <div className="mx-2.5 mt-2 px-2.5 py-1.5 rounded-lg bg-warn/10 border border-warn/25 text-[11px] leading-relaxed text-warn flex items-center gap-1.5">
            {!canChat && <WifiOff size={11} className="shrink-0" />}
            <span>{policyHint}</span>
          </div>
        )}

        <textarea
          ref={ref}
          disabled={!canChat}
          className="w-full min-h-[50px] max-h-[160px] px-3.5 pt-3 pb-2 bg-transparent outline-none focus:outline-none focus:ring-0 resize-none text-[14px] leading-relaxed text-ink placeholder:text-inkfaint border-none disabled:cursor-not-allowed disabled:opacity-60"
          placeholder={
            !canChat
              ? '设备已离线，仅可查看历史对话'
              : streaming
                ? '运行中：输入指令将自动加入待执行队列…'
                : '输入指令，Enter 发送 / Shift+Enter 换行（支持 Ctrl+V 粘贴截图）'
          }
          value={draft}
          onChange={(e) => { setDraft(e.target.value); grow() }}
          onKeyDown={onKeyDown}
          onPaste={onPaste}
          rows={1}
        />

        {/* 输入框底栏工具行 */}
        <div className="flex items-center justify-between gap-2 px-2.5 pb-2 pt-1">
          <div className="flex items-center gap-1.5 min-w-0 flex-1">
            <input
              ref={fileRef}
              type="file"
              multiple
              accept="image/*,text/*,.pdf,.json,.log,.zip,.md,.csv"
              className="hidden"
              onChange={onPickFiles}
            />
            <button
              type="button"
              onClick={() => fileRef.current?.click()}
              disabled={!canChat}
              className="w-8 h-8 shrink-0 rounded-lg inline-flex items-center justify-center text-inkdim hover:text-accent hover:bg-panel2 transition-colors disabled:cursor-not-allowed disabled:opacity-40 disabled:hover:bg-transparent disabled:hover:text-inkdim"
              title="添加图片或文件附件（也可直接 Ctrl+V 粘贴截图 / 拖入文件）"
              aria-label="添加附件"
            >
              <Paperclip size={15} />
            </button>

            <ContextGauge />

            <button
              type="button"
              className="inline-flex items-center gap-1.5 px-2 py-1 rounded-md text-[11px] font-mono text-inkdim hover:text-ink hover:bg-panel2 transition-all whitespace-nowrap"
              title={`会话累计消耗: ${total.toLocaleString('zh-CN')} tokens\n输入: ${tokensIn.toLocaleString('zh-CN')}（缓存命中: ${cachedTokens.toLocaleString('zh-CN')} · ${cacheRate.toFixed(1)}%）\n输出: ${tokensOut.toLocaleString('zh-CN')}`}
            >
              <Coins size={12} className="text-amber-400 shrink-0" />
              <span className="font-medium text-inkdim">{fmtTokens(total)}</span>
              <span className="hidden sm:inline text-[10px] text-inkfaint">tokens</span>
              {/* 缓存命中率：输入用量存在即展示（含 0%）。
                  旧实现只在 cacheRate > 0 时渲染，导致「缓存确实没命中」与
                  「端点不提供缓存明细」无法区分，用户以为功能没做。 */}
              {tokensIn > 0 && (
                <span className="ml-0.5 inline-flex items-center gap-0.5 rounded bg-accent2/10 px-1 py-[0.5px] text-[10px] font-medium text-accent2">
                  <Zap size={9} className="shrink-0" />
                  {cacheRate.toFixed(1)}%
                </span>
              )}
            </button>
          </div>

          <div className="shrink-0">
            {streaming ? (
              <Button size="sm" variant="danger" onClick={stop} className="gap-1.5 px-3">
                <Square size={11} fill="currentColor" />
                <span>停止</span>
              </Button>
            ) : (
              <Button
                size="sm"
                variant="primary"
                onClick={submit}
                disabled={!canChat || uploading}
                className="gap-1.5 px-3.5"
                title={uploading ? '附件上传中，请稍候' : undefined}
              >
                <Send size={12} />
                <span>{canChat ? (uploading ? '上传中' : '发送') : '设备离线'}</span>
              </Button>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}
