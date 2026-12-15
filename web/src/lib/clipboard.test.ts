/**
 * `lib/clipboard.ts` 契约单测。
 *
 * # 为什么必须钉住
 *
 * 真实缺陷（用户反馈）：侧栏「复制服务会话 ID」**点击没有任何反应**。
 * 根因：`navigator.clipboard` 只在**安全上下文**（https / localhost）下存在，
 * 本项目常用 `http://<局域网IP>:端口` 访问，此时它是 `undefined`；而旧代码写的是
 *
 * ```ts
 * navigator.clipboard?.writeText(id).then(ok, fail)
 * ```
 *
 * 可选链把整条链短路成 `undefined` —— `.then` 永不执行、也不抛错，
 * 于是成功/失败提示都不会出现，用户看到的就是「点了没反应」。
 *
 * 因此这里钉住两条不可退化的语义：
 *   ① clipboard API 缺席（非安全上下文）必须**降级** execCommand 成功，绝不静默失败；
 *   ② 两条通路都失败时返回 `false`，让调用方能把内容明文给出（而不是什么都不做）。
 */
import { afterEach, describe, expect, it, vi } from 'vitest'
import { copyText } from './clipboard'

const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard')
const originalExecCommand = Object.getOwnPropertyDescriptor(document, 'execCommand')

/** 临时替换 navigator.clipboard（传 undefined 模拟非安全上下文） */
function setClipboard(value: unknown) {
  Object.defineProperty(navigator, 'clipboard', {
    value,
    configurable: true,
    writable: true,
  })
}

function setExecCommand(value: unknown) {
  Object.defineProperty(document, 'execCommand', {
    value,
    configurable: true,
    writable: true,
  })
}

afterEach(() => {
  if (originalClipboard) Object.defineProperty(navigator, 'clipboard', originalClipboard)
  else setClipboard(undefined)
  if (originalExecCommand) Object.defineProperty(document, 'execCommand', originalExecCommand)
  else setExecCommand(undefined)
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('copyText', () => {
  it('安全上下文：走 navigator.clipboard.writeText', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    setClipboard({ writeText })
    expect(await copyText('abc-123')).toBe(true)
    expect(writeText).toHaveBeenCalledWith('abc-123')
  })

  it('🔴 非安全上下文（clipboard 为 undefined）必须降级成功 —— 本次「点了没反应」缺陷的核心用例', async () => {
    setClipboard(undefined)
    const exec = vi.fn().mockReturnValue(true)
    setExecCommand(exec)
    expect(await copyText('sess-xyz')).toBe(true)
    expect(exec).toHaveBeenCalledWith('copy')
    // 降级用的离屏 textarea 必须被清理，不能残留在 body 里
    expect(document.body.querySelector('textarea')).toBeNull()
  })

  it('clipboard.writeText reject（无权限）时也要落到降级，而不是直接失败', async () => {
    setClipboard({ writeText: vi.fn().mockRejectedValue(new Error('NotAllowedError')) })
    const exec = vi.fn().mockReturnValue(true)
    setExecCommand(exec)
    expect(await copyText('sess-xyz')).toBe(true)
    expect(exec).toHaveBeenCalledWith('copy')
  })

  it('两条通路都失败时返回 false（调用方据此把内容明文给出，绝不静默）', async () => {
    setClipboard(undefined)
    setExecCommand(vi.fn().mockReturnValue(false))
    expect(await copyText('sess-xyz')).toBe(false)
    expect(document.body.querySelector('textarea')).toBeNull()
  })

  it('空文本直接 false，不触发任何剪贴板调用', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    setClipboard({ writeText })
    expect(await copyText('')).toBe(false)
    expect(writeText).not.toHaveBeenCalled()
  })
})
