/**
 * 下拉菜单「滚动即关闭」的判定器（纯函数，零副作用，便于单测）。
 *
 * # 为什么需要这个判定（真实缺陷）
 *
 * `Sidebar` 的会话/项目「⋯」下拉菜单用 Portal 渲染到 body + `fixed` 定位，
 * 因此**必须**在「让菜单脱位」的滚动发生时关闭它（fixed 不随祖先滚动，留在原地
 * 就会变成悬空菜单）。旧实现是：
 *
 * ```ts
 * window.addEventListener('scroll', () => onClose(), true)
 * ```
 *
 * `scroll` 事件不冒泡，但会在**捕获阶段**经过 window —— 所以上面这句等于
 * 「页面上任何元素发生任何滚动 → 关闭左侧下拉」。用户实际反馈的现象正是：
 * **对话区实时刷新（流式输出自动贴底 `scrollTop = scrollHeight`）时，
 * 左侧已打开的下拉菜单凭空消失**。
 *
 * 对话区滚动**不会**移动侧栏里那一行，菜单坐标依然正确，没有任何理由关闭。
 * 因此判定收紧为「只有真正会让锚点位移的滚动才关闭」：
 *   ① 页面级滚动（window / document / html / body / scrollingElement）→ 全部元素位移，关闭；
 *   ② 滚动目标 Element 是锚点的**祖先容器**（滚动它必然带着锚点走）→ 关闭；
 *   ③ 其它元素的滚动（对话区滚动容器、右栏面板、横向 ScrollFade 等）→ 锚点纹丝不动，忽略。
 *
 * # 保守项
 *
 * 拿不到锚点时（`anchor === null`）无法比对，回落为「关闭」：宁可少一次悬空菜单，
 * 也不要留下一个坐标错乱、点了还可能误操作的菜单。
 */

/** 是否为「页面整体滚动」的目标（这类滚动位移所有元素，菜单必脱位） */
function isPageLevelScrollTarget(target: EventTarget | null, doc: Document): boolean {
  if (!target) return false
  if (target === doc.defaultView) return true
  // 真实浏览器里页面滚动事件的 target 就是 document 本身（不是 Element）
  if (typeof Document !== 'undefined' && target instanceof Document) return true
  if (!(target instanceof Element)) return false
  // 部分环境 scrollingElement 可能为 null（jsdom 早期版本），逐个比对兜底
  return target === doc.scrollingElement
    || target === doc.documentElement
    || target === doc.body
}

/**
 * 该滚动事件是否需要关闭菜单。
 *
 * @param target  滚动事件的 `e.target`（真实滚动容器）
 * @param anchor  菜单的行内隐形锚点（真实 DOM 节点）
 * @param doc     便于单测注入；默认 `document`
 */
export function shouldCloseMenuOnScroll(
  target: EventTarget | null,
  anchor: HTMLElement | null,
  doc: Document = document,
): boolean {
  if (!target) {
    // 无目标可归因（滚动事件理论上必有 target）：不关闭，避免复活「一切滚动都关菜单」
    return false
  }
  if (isPageLevelScrollTarget(target, doc)) return true
  if (!(target instanceof Element)) return false
  if (!anchor) return true
  // 只有「滚动容器包住了锚点」时，滚动才会带着那一行一起走 → 菜单必须让位
  return target.contains(anchor)
}
