/**
 * 网页调试工作台的入口（浮动按钮 + 浮层）。
 *
 * # 为什么不做成顶栏按钮 / 侧栏分页
 *
 *   - 顶栏：`TopBar` 的按钮顺序与 `uiStore.SidePanel` 枚举都是稳定契约，
 *     为一个新面板改枚举会波及 SidePanel 的 7 处类型收窄（TITLES / PANEL_ICONS / 分支），
 *     收益（少一个小浮动按钮）远低于风险（漏改某处导致面板空白）。
 *   - 侧栏：会挤掉对话区宽度，而"看 Agent 在网页上做什么"与对话**必须同时可见**。
 *
 * 因此采用浮动入口 + 大尺寸浮层，与市场/制品弹窗同一形态。
 *
 * # 入口何时可见
 *
 * 常驻可见（不依赖"当前有会话"）：用户需要能在 Agent 尚未创建会话时
 * 先打开面板看到"暂无会话 + 如何创建"的引导，而不是找不到入口。
 */
import { Globe } from 'lucide-react'
import { useState } from 'react'

import { BrowserModal } from '../features/browser/BrowserModal'

export function BrowserEntry() {
  const [open, setOpen] = useState(false)
  return (
    <>
      {/* 入口位置：宽屏右下角；窄屏（<640px）改为底部居中并抬高，
          避开对话输入区的发送热区（历史缺陷：HostSettingsFab 曾因压住热区被投诉）。 */}
      <button
        type="button"
        onClick={() => setOpen(true)}
        title="网页调试工作台（实时画面 / 控制台 / 网络 / 动作流水）"
        className="fixed bottom-20 left-1/2 z-40 inline-flex h-10 -translate-x-1/2 items-center gap-1.5 rounded-full border border-edge bg-panel2/90 px-3 text-[12px] text-ink shadow-lg backdrop-blur transition-colors hover:border-accent hover:text-accent sm:left-auto sm:right-4 sm:translate-x-0"
      >
        <Globe size={14} />
        <span className="hidden sm:inline">网页调试</span>
      </button>
      <BrowserModal open={open} onClose={() => setOpen(false)} />
    </>
  )
}
