/**
 * 浏览器调试面板弹窗（2026-12）。
 *
 * # 为什么用弹窗而不是侧栏分页
 *
 * 项目布局已定稿（见 AppShell 的注释）：右侧主内容恒为对话区，
 * 定时任务 / 插件市场 / 制品一律以**弹窗覆盖**，不替换对话区 ——
 * 这样打开/关闭面板不会影响对话流式输出、输入草稿与滚动位置。
 *
 * 浏览器调试面板同样遵守这条约定：它是"开着看 Agent 在网页上做什么"的场景，
 * 需要与对话**同时可见**，因此不做侧栏（侧栏会挤掉对话宽度），而用大尺寸浮层覆盖。
 *
 * # 多端可见
 *
 * 弹窗本身是纯订阅端：会话可能由 Agent 通过 browser_open 创建，
 * 也可能由另一台设备（桌面端）创建后在本端观看。移动端进入时 `readonly=true`，
 * 只渲染画面与调试详情，不渲染任何接管控件（服务端另有 403 兜底）。
 */
import { X } from 'lucide-react'

import { BrowserPanel } from './BrowserPanel'

export function BrowserModal({ open, onClose }: { open: boolean; onClose: () => void }) {
  if (!open) return null
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-2 sm:p-6">
      <div className="flex h-full w-full max-w-[1180px] flex-col overflow-hidden rounded-lg border border-edge bg-bg shadow-2xl">
        <div className="flex h-11 shrink-0 items-center gap-2 border-b border-edge bg-panel2/40 px-3">
          <span className="text-[13px] font-semibold tracking-tight">网页调试工作台</span>
          <button
            type="button"
            onClick={onClose}
            className="ml-auto inline-flex h-7 w-7 items-center justify-center rounded-lg text-inkfaint transition-colors hover:bg-panel2 hover:text-ink"
            aria-label="关闭"
          >
            <X size={15} />
          </button>
        </div>
        <div className="min-h-0 flex-1">
          <BrowserPanel />
        </div>
      </div>
    </div>
  )
}
