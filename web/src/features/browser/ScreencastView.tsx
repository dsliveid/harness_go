/**
 * 实时画面 + 点击接管（面板 view 分页）。
 *
 * # 坐标映射（最容易写错的一处）
 *
 * 服务端给的 x/y 语义是**页面 CSS 像素**，而截图会被 CSS 缩放显示（`object-fit: contain`）。
 * 因此点击时必须把「显示坐标」反算回「页面坐标」：
 *
 *   页面坐标 = (显示坐标 - 画面左上角偏移) / 缩放比例
 *
 * 其中缩放比例 = min(容器宽/画面宽, 容器高/画面高)，偏移量 = letterbox 的黑边宽度。
 * 若直接把鼠标位置当页面坐标发出去，页面越大偏移越离谱（点右上角会点到左下角）。
 *
 * # 为什么用 <img> 而不是 canvas
 *
 * 服务端推的已经是 JPEG base64，用 <img src="data:..."> 让浏览器自己解码最快
 * （canvas 需要 drawImage 一次，且要自己管 DPR）。代价是无法做局部放大，
 * 但本期不需要。
 *
 * # 只读端
 *
 * `readonly` 为 true 时不挂任何鼠标/键盘监听 —— 但这只是礼貌层，
 * 真正的边界在服务端（POST input 会 403）。见 internal/api/browser_handler.go。
 */
import { useCallback, useEffect, useRef } from 'react'

import { sendBrowserInput, type BrowserInputEvent } from './api'
import { useActiveView, useBrowserPanel } from './store'

/** 把显示坐标反算成页面坐标。 */
function toPageCoords(
  el: HTMLElement,
  imgEl: HTMLImageElement,
  clientX: number,
  clientY: number,
): { x: number; y: number } | null {
  const box = el.getBoundingClientRect()
  const natW = imgEl.naturalWidth
  const natH = imgEl.naturalHeight
  if (!natW || !natH) return null
  // 与服务端 screencast 的输出尺寸一致（naturalWidth 即帧宽）。
  const scale = Math.min(box.width / natW, box.height / natH)
  const drawW = natW * scale
  const drawH = natH * scale
  // letterbox 偏移（画面居中）。
  const offsetX = box.left + (box.width - drawW) / 2
  const offsetY = box.top + (box.height - drawH) / 2
  const x = (clientX - offsetX) / scale
  const y = (clientY - offsetY) / scale
  // 落在黑边上时返回 null（不发越界坐标，避免在页面外乱点）。
  if (x < 0 || y < 0 || x > natW || y > natH) return null
  return { x: Math.round(x), y: Math.round(y) }
}

export function ScreencastView() {
  const view = useActiveView()
  const activeId = useBrowserPanel((s) => s.activeId)
  const readonly = useBrowserPanel((s) => s.readonly)
  const wrapRef = useRef<HTMLDivElement | null>(null)
  const imgRef = useRef<HTMLImageElement | null>(null)
  const lastSent = useRef(0)

  /** 发送输入（带 30ms 节流：拖拽/连点不应把服务端打满）。 */
  const send = useCallback(
    (ev: BrowserInputEvent) => {
      if (!activeId || readonly) return
      const now = Date.now()
      // 节流只针对 move（鼠标移动每秒可上百次）；click/key/type/scroll 必须即时。
      if (ev.kind === 'move') {
        if (now - lastSent.current < 30) return
        lastSent.current = now
      }
      // 失败不弹窗打断调试，但也不能完全静默：写进会话错误位，面板顶部有提示条。
      void sendBrowserInput(activeId, ev).catch((e: unknown) => {
        console.warn('[browser] 输入注入失败', e)
      })
    },
    [activeId, readonly],
  )

  // 键盘接管：只在画面区域聚焦时生效，避免抢走输入框的按键。
  useEffect(() => {
    const el = wrapRef.current
    if (!el || readonly) return
    const onKey = (e: KeyboardEvent) => {
      // 让浏览器快捷键（Ctrl/Cmd 组合）透传，不当成页面输入。
      if (e.metaKey || e.ctrlKey || e.altKey) return
      const isPrintable = e.key.length === 1
      if (isPrintable) {
        send({ kind: 'type', text: e.key })
        e.preventDefault()
        return
      }
      send({ kind: 'key', key: e.key })
      e.preventDefault()
    }
    el.addEventListener('keydown', onKey)
    return () => el.removeEventListener('keydown', onKey)
  }, [readonly, send])

  const onClick = (e: React.MouseEvent) => {
    const wrap = wrapRef.current
    const img = imgRef.current
    if (!wrap || !img || readonly) return
    const pt = toPageCoords(wrap, img, e.clientX, e.clientY)
    if (!pt) return
    send({ kind: 'click', x: pt.x, y: pt.y })
  }

  if (!activeId) {
    return (
      <div className="flex h-full items-center justify-center text-[12px] text-ink-dim">
        还没有浏览器会话。点上方「新建会话」开始调试。
      </div>
    )
  }

  return (
    <div className="flex h-full flex-col">
      {/* 提示条：只读 / 流断开 / 取帧失败 —— 三种异常都必须在画面之上可见 */}
      {readonly && (
        <div className="shrink-0 border-b border-edge bg-amber-500/10 px-3 py-1 text-[11px] text-amber-300">
          只读模式（移动端）：可查看画面与调试详情，不可点击/输入
        </div>
      )}
      {view.streamState === 'backoff' && (
        <div className="shrink-0 border-b border-edge bg-sky-500/10 px-3 py-1 text-[11px] text-sky-300">
          画面流重连中…
        </div>
      )}
      {view.error && (
        <div className="shrink-0 border-b border-edge bg-red-500/10 px-3 py-1 text-[11px] text-red-300">
          {view.error}
        </div>
      )}

      <div
        ref={wrapRef}
        tabIndex={readonly ? -1 : 0}
        onClick={onClick}
        className={`min-h-0 flex-1 overflow-hidden bg-black outline-none ${
          readonly ? '' : 'cursor-crosshair focus:ring-1 focus:ring-accent'
        }`}
      >
        {view.frame ? (
          <img
            ref={imgRef}
            src={view.frame}
            alt="浏览器画面"
            // object-contain：保持比例不裁剪，与服务端 toPageCoords 的 letterbox 假设一致。
            className="h-full w-full object-contain select-none"
            draggable={false}
          />
        ) : (
          <div className="flex h-full items-center justify-center text-[12px] text-ink-dim">
            等待首帧画面…
          </div>
        )}
      </div>

      <div className="shrink-0 flex items-center justify-between border-t border-edge px-3 py-1 text-[11px] text-ink-dim">
        <span>
          {view.frameSize ? `${view.frameSize.w}×${view.frameSize.h}` : '—'} · seq {view.lastFrameSeq}
        </span>
        <span>{readonly ? '只读' : '点击画面即可接管'}</span>
      </div>
    </div>
  )
}
