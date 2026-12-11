/**
 * `layout/menuScrollGuard.ts` 契约单测。
 *
 * # 为什么必须钉住
 *
 * 真实缺陷（用户反馈）：**对话区实时刷新时，左侧已打开的下拉菜单凭空消失**。
 * 根因是旧代码 `window.addEventListener('scroll', () => onClose(), true)`：
 * `scroll` 不冒泡，但捕获阶段会经过 window，于是「对话区流式输出自动贴底
 * `scrollTop = scrollHeight`」也被当成「菜单脱位」而关闭。
 *
 * 这类退化**不会报错**：菜单能开、能点、能选，只是被无关的滚动顺手关掉。
 * 唯一可靠的防守就是断言判定函数的真实语义：
 *   ① 侧栏自己滚动（锚点祖先）→ 必须关闭（否则留下坐标错乱的悬空菜单）；
 *   ② 页面整体滚动 → 必须关闭（所有元素一起位移）；
 *   ③ 对话区等**不包含锚点**的容器滚动 → 必须忽略（本次修复的核心）；
 *   ④ 拿不到锚点时保守关闭。
 */
import { describe, expect, it } from 'vitest'
import { shouldCloseMenuOnScroll } from './menuScrollGuard'

/** 构造一棵最小 DOM：侧栏列表（可滚动）→ 行 → 锚点 */
function buildTree() {
  const sidebarScroller = document.createElement('div')
  const row = document.createElement('div')
  const anchor = document.createElement('span')
  row.appendChild(anchor)
  sidebarScroller.appendChild(row)
  document.body.appendChild(sidebarScroller)

  // 对话区：与侧栏完全无关的另一个滚动容器
  const chatScroller = document.createElement('div')
  document.body.appendChild(chatScroller)

  return { sidebarScroller, row, anchor, chatScroller }
}

describe('shouldCloseMenuOnScroll', () => {
  it('对话区（不含锚点）滚动不得关闭菜单 —— 本次缺陷的核心用例', () => {
    const { anchor, chatScroller } = buildTree()
    expect(shouldCloseMenuOnScroll(chatScroller, anchor, document)).toBe(false)
  })

  it('侧栏自身滚动（锚点祖先）必须关闭，避免悬空菜单', () => {
    const { anchor, sidebarScroller } = buildTree()
    expect(shouldCloseMenuOnScroll(sidebarScroller, anchor, document)).toBe(true)
  })

  it('页面级滚动（document / html / body / window）一律关闭', () => {
    const { anchor } = buildTree()
    expect(shouldCloseMenuOnScroll(document, anchor, document)).toBe(true)
    expect(shouldCloseMenuOnScroll(document.documentElement, anchor, document)).toBe(true)
    expect(shouldCloseMenuOnScroll(document.body, anchor, document)).toBe(true)
    expect(shouldCloseMenuOnScroll(window, anchor, document)).toBe(true)
  })

  it('锚点自身作为滚动目标的子元素时仍判定为祖先滚动', () => {
    const { anchor, row } = buildTree()
    // row 包住 anchor：滚动不会传导到 row，但按「包含即关闭」的保守口径仍成立
    expect(shouldCloseMenuOnScroll(row, anchor, document)).toBe(true)
  })

  it('拿不到锚点时保守关闭（宁可少一次悬空菜单）', () => {
    const { chatScroller } = buildTree()
    expect(shouldCloseMenuOnScroll(chatScroller, null, document)).toBe(true)
  })

  it('无 target 时不关闭（不复活「一切滚动都关菜单」）', () => {
    const { anchor } = buildTree()
    expect(shouldCloseMenuOnScroll(null, anchor, document)).toBe(false)
  })

  it('非 Element 的非页面级目标（如自定义 EventTarget）忽略', () => {
    const { anchor } = buildTree()
    expect(shouldCloseMenuOnScroll(new EventTarget(), anchor, document)).toBe(false)
  })
})
