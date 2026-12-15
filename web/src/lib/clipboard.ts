/**
 * 剪贴板写入统一入口（web 端唯一出口）。
 *
 * # 为什么必须自己写降级（真实缺陷，2026-12）
 *
 * `navigator.clipboard` 只在**安全上下文**（`https://` 或 `http://localhost`）下存在。
 * 本项目经常用 `http://<局域网 IP>:端口` 访问，此时 `navigator.clipboard` **直接是
 * undefined**。旧代码写的是：
 *
 * ```ts
 * navigator.clipboard?.writeText(id).then(ok, fail)
 * ```
 *
 * 可选链 `?.` 会把**整条链**短路成 `undefined` —— 既不执行 `.then`，也不抛错。
 * 于是「成功提示」和「失败提示」都不会出现，用户看到的正好是**「点了没反应」**。
 * 结论：**任何 `navigator.clipboard?.xxx` 写法都必须在外面套一层降级**，
 * 否则在非安全上下文里必然静默失效。
 *
 * # 两级策略
 * ① 现代异步 API `navigator.clipboard.writeText`（保持用户手势授权、支持异步）；
 * ② 降级 `document.execCommand('copy')` + 离屏只读 textarea（非安全上下文下仍可用）。
 * 二者皆失败时返回 `false`，由调用方负责把内容明文展示给用户手动复制 ——
 * **绝不允许静默失败**。
 */
export async function copyText(text: string): Promise<boolean> {
  if (!text) return false

  // ① 现代 API（安全上下文）。writeText 可能 reject（无权限 / 非用户手势触发）
  try {
    if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch {
    /* 落到 ② 降级 */
  }

  // ② 降级：execCommand('copy')。必须在同步用户手势调用栈内执行，
  //    因此这里全程同步（不 await），由外层 async 包装。
  try {
    if (typeof document === 'undefined') return false
    const ta = document.createElement('textarea')
    ta.value = text
    // 离屏 + 只读：避免移动端弹出软键盘与页面滚动跳动
    ta.setAttribute('readonly', '')
    ta.style.position = 'fixed'
    ta.style.top = '0'
    ta.style.left = '-9999px'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    // iOS Safari 需要显式选区才能复制
    ta.select()
    ta.setSelectionRange(0, text.length)
    const ok = document.execCommand('copy')
    document.body.removeChild(ta)
    return ok
  } catch {
    return false
  }
}
