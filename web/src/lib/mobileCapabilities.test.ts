/**
 * 移动端能力声明读取层的契约测试（2026-12 新增浏览器接管位）。
 *
 * # 为什么这个文件值得单独存在
 *
 * 本次修复的是**一个真实的安全缺口**：`isReadOnlyView()` 原先读的
 * `window.__HARNESS_VIEW__` 全项目没有任何一处设置，于是「移动端只读」
 * 只靠「窄屏(<900px) + 触摸」这个猜测成立。平板横屏（宽 ≥900px）就会被判成
 * 可交互端 → 不带 `X-Browser-View: readonly` 头 → 服务端 403 永远不触发
 * → 移动端真的能接管浏览器。
 *
 * 因此这里钉死三件事：
 *  ① 未注入能力声明 → 全部宽松 true（桌面端/纯浏览器零回归）；
 *  ② 壳内 `browserControl=false` → 只读，**且与屏幕宽度无关**；
 *  ③ 字段名逐字为 `browserControl`（写错名会静默回落 true，等于修复失效）。
 */
import { afterEach, describe, expect, it, vi } from 'vitest'

import {
  canControlBrowser,
  canDecideApproval,
  canExec,
  getMobileCapabilities,
  isMobileShell,
} from './mobileCapabilities'

/** 在 window 上注入（或清除）移动端壳对象。 */
function injectShell(capabilities?: Record<string, unknown>, version = '1.0.0') {
  const w = window as unknown as { harnessMobile?: unknown }
  if (!capabilities) {
    delete w.harnessMobile
    return
  }
  w.harnessMobile = { installed: 'true', version, capabilities }
}

/** 设置屏幕宽度与指针类型（供 isReadOnlyView 的壳外兜底用）。 */
function setViewport(width: number, coarse: boolean) {
  Object.defineProperty(window, 'innerWidth', { value: width, configurable: true, writable: true })
  vi.stubGlobal('matchMedia', (q: string) => ({
    matches: q.includes('coarse') ? coarse : false,
    media: q,
    onchange: null,
    addEventListener: () => {},
    removeEventListener: () => {},
    addListener: () => {},
    removeListener: () => {},
    dispatchEvent: () => false,
  }))
}

afterEach(() => {
  injectShell()
  vi.unstubAllGlobals()
})

describe('mobileCapabilities', () => {
  it('未注入壳对象 → isMobileShell 为 false 且能力全部宽松 true（桌面/浏览器零回归）', () => {
    injectShell()
    expect(isMobileShell()).toBe(false)
    const caps = getMobileCapabilities()
    expect(caps.approvalDecide).toBe(true)
    expect(caps.createProject).toBe(true)
    expect(caps.fileUpload).toBe(true)
    expect(caps.exec).toBe(true)
    // 🔴 未注入必须是 true：否则桌面端/纯浏览器会失去浏览器接管能力（功能性回归）。
    expect(caps.browserControl).toBe(true)
    expect(canControlBrowser()).toBe(true)
  })

  it('注入壳对象 → isMobileShell 为 true，并如实读出各能力位', () => {
    injectShell({ approvalDecide: false, createProject: false, fileUpload: true, exec: false, browserControl: false })
    expect(isMobileShell()).toBe(true)
    expect(canDecideApproval()).toBe(false)
    expect(canExec()).toBe(false)
    expect(canControlBrowser()).toBe(false)
  })

  it('字段名逐字为 browserControl（写错名会静默回落 true，等于限制失效）', () => {
    // 用「错误字段名」注入：期望读不到 → 回落宽松 true。
    // 这条断言的意义是把「名字必须一致」变成可执行契约，而不是靠注释提醒。
    injectShell({ approvalDecide: false, creatProject: false, browser_control: false })
    expect(canControlBrowser()).toBe(true)
    // 正确名字才会生效。
    injectShell({ browserControl: false })
    expect(canControlBrowser()).toBe(false)
  })

  it('个别字段缺失 → 该字段按 true 宽松兜底（不因缺字段整体降权）', () => {
    injectShell({ browserControl: false })
    const caps = getMobileCapabilities()
    expect(caps.browserControl).toBe(false)
    expect(caps.exec).toBe(true)
    expect(caps.approvalDecide).toBe(true)
  })
})

describe('isReadOnlyView（浏览器面板的只读判定）', () => {
  it('壳内 browserControl=false → 只读，即使屏幕很宽（修复前的漏判场景）', async () => {
    // 平板横屏：宽 1400px 且指针为 fine（真实平板横屏的外设形态）。
    setViewport(1400, false)
    injectShell({ browserControl: false })
    // 动态 import：确保读到的是注入后的 window 状态。
    const { isReadOnlyView } = await import('../features/browser/api')
    expect(isReadOnlyView()).toBe(true)
  })

  it('壳内 browserControl=true → 可交互（宽屏移动端若显式放开也不误判为只读）', async () => {
    setViewport(400, true)
    injectShell({ browserControl: true })
    const { isReadOnlyView } = await import('../features/browser/api')
    expect(isReadOnlyView()).toBe(false)
  })

  it('壳外窄屏 + 触摸 → 只读兜底（纯浏览器手机访问防误触）', async () => {
    setViewport(400, true)
    injectShell()
    const { isReadOnlyView } = await import('../features/browser/api')
    expect(isReadOnlyView()).toBe(true)
  })

  it('壳外宽屏 → 可交互（桌面端不得被误伤）', async () => {
    setViewport(1400, false)
    injectShell()
    const { isReadOnlyView } = await import('../features/browser/api')
    expect(isReadOnlyView()).toBe(false)
  })
})
