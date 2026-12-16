/**
 * 浏览器调试面板的传输层封装（2026-12 方案 C：多端可见）。
 *
 * # 端点来源
 *
 * 全部取自 `apiTypes.PATHS`（`contract_test.go` 强制三方一致，禁止前端自造路径）。
 *
 * # 与既有 `browser_*` 工具的关系
 *
 * 那六个是无状态动作工具（每次调用起浏览器、干完即关），本文件对接的是**长驻会话**：
 * 面板通过 session_id 附着观测同一会话的实时画面与调试详情。
 *
 * # 只读语义（移动端）
 *
 * 请求头 `X-Browser-View: readonly` 由 `viewHeaders()` 统一注入。
 * 服务端据此对「注入输入 / 创建 / 关闭」返回 403 —— 前端隐藏按钮只是礼貌，
 * 真正的边界在服务端（见 internal/api/browser_handler.go）。
 */
import { API_PATHS } from '../../lib/apiTypes'
import { ApiError } from '../../lib/api'
import { canControlBrowser, isMobileShell } from '../../lib/mobileCapabilities'
import { SseClient, type SseEvent, type SseState, type SseStateInfo } from '../../lib/sse'

/**
 * 薄 fetch 封装。
 *
 * # 为什么不复用 `lib/api.ts` 的 `api` 客户端
 *
 * 那个是 `ApiClient` 接口的实例，方法集合是**为对话/会话域枚举好的**（startRun、
 * listSessions…）。浏览器会话是一个新的资源族，若为它往 ApiClient 上挂方法，
 * 每加一个端点都要动一次核心接口 —— 而这里的调用点只有本模块。
 *
 * 但**错误语义必须一致**：复用 `ApiError`，保证上层 `catch` 到的东西与其它模块同形
 * （面板据此显示同一套错误提示，而不是自己发明一种）。
 */
async function apiFetch<T>(path: string, init: RequestInit = {}): Promise<T> {
  const res = await fetch(`${location.origin}${path}`, {
    credentials: 'include', // Cookie hg_sess（HttpOnly）与 Bearer 双通道
    headers: {
      ...(init.body ? { 'Content-Type': 'application/json' } : {}),
      ...(init.headers ?? {}),
    },
    ...init,
  })
  if (res.status === 204) return undefined as T
  const text = await res.text()
  if (!res.ok) {
    // 解析服务端统一错误体（{error:{code,message}}），拿不到就退回状态码文案。
    let code = `http_${res.status}`
    let message = text || res.statusText
    try {
      const body = JSON.parse(text) as { error?: { code?: string; message?: string } }
      if (body.error?.code) code = body.error.code
      if (body.error?.message) message = body.error.message
    } catch {
      // 非 JSON 错误体：保留原始文本，排查时比一句"请求失败"有用得多。
    }
    throw new ApiError(message, code, res.status)
  }
  return (text ? JSON.parse(text) : undefined) as T
}

/** 会话状态机（与服务端 session.State 一一对应）。 */
export type BrowserSessionState = 'idle' | 'launching' | 'ready' | 'crashed' | 'closed'

/** 浏览器调试会话。 */
export interface BrowserSession {
  id: string
  /** 宿主的设备 ID：空串 = 服务端本地；非空 = 该桌面端设备。 */
  host_device_id: string
  state: BrowserSessionState
  current_url: string
  title: string
  created_at: string
  last_active_at: string
  /** 处于 crashed 时的原因（UI 必须能说明「为什么不可用」）。 */
  reason?: string
}

/** 下行事件（帧 / console / network / journal / state）。 */
export interface BrowserEvent {
  type: string
  /** 会话内单调递增序号。**帧可丢，seq 会跳号 —— 这是正常现象，不是错误**。 */
  seq: number
  at: number
  data?: Record<string, unknown>
}

/** 首帧 snapshot 声明（含调用端视角）。 */
export interface BrowserStreamHello {
  type: 'browser.snapshot'
  at: number
  readonly: boolean
  session: string
}

/** 即时调试快照（非流式）。 */
export interface BrowserSnapshot {
  url: string
  title: string
  dom?: string
  console?: BrowserEvent[]
  network?: BrowserEvent[]
  journal?: BrowserEvent[]
}

/** 输入事件（与服务端 host.InputEvent 对齐）。 */
export interface BrowserInputEvent {
  kind: 'click' | 'type' | 'key' | 'scroll' | 'move'
  x?: number
  y?: number
  text?: string
  selector?: string
  key?: string
  dx?: number
  dy?: number
}

/**
 * 当前端是否为只读视角（移动端只能看，不能接管）。
 *
 * # 判定顺序（这条顺序本身就是一次缺陷修复）
 *
 * ① **壳内**（注入了 `window.harnessMobile`）→ 以能力声明为准：`!canControlBrowser()`。
 * ② **壳外**（纯浏览器 / 桌面 Tauri）→ 窄屏 + 触摸 兜底只读，防误触。
 *
 * ## 修复前的缺陷（务必别再犯）
 *
 * 旧实现读的是 `window.__HARNESS_VIEW__` —— 这个变量**全项目没有任何一处设置**
 * （移动端注入的是 `window.harnessMobile`）。于是实际生效的只有「窄屏(<900px) + 触摸」
 * 这个猜测兜底。后果：
 *
 *   **平板横屏 / 分屏（宽 ≥900px）被判成可交互端** → `viewHeaders()` 不带
 *   `X-Browser-View: readonly` → 服务端 `isReadOnlyCaller` 认为这是可交互端
 *   → **POST input 被放行，移动端真的能接管浏览器**。
 *
 * 也就是说「移动端只读」这条需求当时是靠屏幕宽度碰巧成立的，换个屏幕就失效。
 * 现在改为消费项目既有真源（`mobileCapabilities.ts`），与屏幕尺寸彻底解耦。
 */
export function isReadOnlyView(): boolean {
  if (typeof window === 'undefined') return false
  // ① 壳内：能力声明是唯一真源（与屏幕宽度无关 —— 平板横屏也必须只读）。
  if (isMobileShell()) return !canControlBrowser()
  // ② 壳外：窄屏 + 触摸 视为移动端（保守判定，宁可少给接管入口）。
  const coarse = typeof window.matchMedia === 'function' && window.matchMedia('(pointer: coarse)').matches
  return coarse && window.innerWidth < 900
}

/** 统一请求头：只读端声明视角（服务端据此强制 403）。 */
function viewHeaders(): Record<string, string> {
  return isReadOnlyView() ? { 'X-Browser-View': 'readonly' } : {}
}

/** 列会话。 */
export async function listBrowserSessions(): Promise<{ items: BrowserSession[]; readonly: boolean }> {
  return apiFetch<{ items: BrowserSession[]; readonly: boolean }>(API_PATHS.browserSessions, {
    headers: viewHeaders(),
  })
}

/** 创建会话（只读端会被服务端 403）。 */
export async function createBrowserSession(body: {
  url?: string
  host_device_id?: string
}): Promise<BrowserSession> {
  return apiFetch<BrowserSession>(API_PATHS.browserSessions, {
    method: 'POST',
    headers: viewHeaders(),
    body: JSON.stringify(body),
  })
}

/** 关闭会话（幂等；只读端会被服务端 403）。 */
export async function closeBrowserSession(sid: string): Promise<{ closed: boolean; id: string }> {
  return apiFetch<{ closed: boolean; id: string }>(
    API_PATHS.browserSession.replace('{sid}', encodeURIComponent(sid)),
    { method: 'DELETE', headers: viewHeaders() },
  )
}

/** 拉即时快照。 */
export async function fetchBrowserSnapshot(
  sid: string,
): Promise<{ snapshot: BrowserSnapshot; readonly: boolean }> {
  return apiFetch<{ snapshot: BrowserSnapshot; readonly: boolean }>(
    API_PATHS.browserSessionSnapshot.replace('{sid}', encodeURIComponent(sid)),
    { headers: viewHeaders() },
  )
}

/** 注入输入（只读端会被服务端 403 —— 这是多端权限的唯一权威边界）。 */
export async function sendBrowserInput(sid: string, ev: BrowserInputEvent): Promise<{ ok: boolean }> {
  return apiFetch<{ ok: boolean }>(API_PATHS.browserSessionInput.replace('{sid}', encodeURIComponent(sid)), {
    method: 'POST',
    headers: { ...viewHeaders(), 'Content-Type': 'application/json' },
    body: JSON.stringify(ev),
  })
}

/** 会话事件流的订阅句柄。 */
export interface BrowserStreamHandle {
  close: () => void
}

/**
 * 订阅会话事件流（SSE）。
 *
 * 复用项目既有 `SseClient`（自带指数退避重连与 visibilitychange 回前台重连），
 * 而不是裸用 EventSource —— 后者退避策略不可控，且移动端切后台断流是常态。
 *
 * 帧语义提醒：服务端对 `browser.frame` 采用**最新值语义**（慢客户端只保留最新一帧），
 * 因此 `seq` 跳号属正常，**不得**当错误处理（否则慢网络下会疯狂告警）。
 */
export function subscribeBrowserStream(
  sid: string,
  handlers: {
    onHello?: (hello: BrowserStreamHello) => void
    onEvent: (ev: BrowserEvent) => void
    onState?: (state: SseState, info: SseStateInfo) => void
  },
): BrowserStreamHandle {
  const base = typeof window !== 'undefined' ? window.location.origin : ''
  const url = base + API_PATHS.browserSessionStream.replace('{sid}', encodeURIComponent(sid))

  const client = new SseClient({
    url,
    withCredentials: true,
    onEvent: (ev: SseEvent) => {
      let parsed: BrowserEvent | BrowserStreamHello
      try {
        parsed = JSON.parse(ev.data) as BrowserEvent | BrowserStreamHello
      } catch {
        // 坏帧跳过（单帧坏掉不该让整条流中断）。
        return
      }
      if ((parsed as BrowserStreamHello).type === 'browser.snapshot') {
        handlers.onHello?.(parsed as BrowserStreamHello)
        return
      }
      handlers.onEvent(parsed as BrowserEvent)
    },
    onState: handlers.onState,
  })
  client.connect()
  return { close: () => client.close() }
}
