/**
 * 浏览器调试面板的状态（2026-12）。
 *
 * # 为什么帧不走 React state
 *
 * 画面帧是 base64 JPEG（单帧 50~200KB），每秒数帧。若放进 zustand/react state，
 * 每次 setState 都会触发一次完整渲染树 diff —— 面板会直接卡死。
 * 因此帧走**独立的可变引用 + rAF 合并**：store 只保存"最新帧 data URL"这一个字符串，
 * 且由 `ScreencastView` 在 requestAnimationFrame 内消费，避免渲染风暴。
 *
 * # 事件（console/network/journal）走 state
 *
 * 这些是**低频**数据（每秒个位数），且需要按序展示 —— 进 state 才能触发列表更新。
 * 但同样有界：只保留最近 200 条（与服务端缓冲口径一致），否则长会话会把内存吃满。
 */
import { create } from 'zustand'
import {
  closeBrowserSession,
  createBrowserSession,
  fetchBrowserSnapshot,
  isReadOnlyView,
  listBrowserSessions,
  subscribeBrowserStream,
  type BrowserEvent,
  type BrowserSession,
  type BrowserStreamHandle,
  type BrowserSnapshot,
} from './api'

/** 面板内容分页（对齐老版本 harness_mini 的调试工作台口径）。 */
export type BrowserTab = 'view' | 'elements' | 'console' | 'network' | 'journal'

/** 单会话的面板状态。 */
interface SessionView {
  /** 最新一帧的 data URL（`data:image/jpeg;base64,...`）。 */
  frame?: string
  frameSize?: { w: number; h: number }
  /** 最近帧的 seq（用于丢弃乱序旧帧）。 */
  lastFrameSeq: number
  console: BrowserEvent[]
  network: BrowserEvent[]
  journal: BrowserEvent[]
  snapshot?: BrowserSnapshot
  /** 流状态（connecting/open/backoff/closed）。 */
  streamState: string
  /** 最近一次错误（面板顶部提示条）。 */
  error?: string
}

interface BrowserPanelState {
  sessions: BrowserSession[]
  activeId: string | null
  tab: BrowserTab
  /** 当前端是否只读（移动端只能看，不能接管）。 */
  readonly: boolean
  loading: boolean
  error?: string
  /** 会话 ID → 面板状态。 */
  views: Record<string, SessionView>

  refresh: () => Promise<void>
  setActive: (id: string) => void
  setTab: (tab: BrowserTab) => void
  open: (url: string, hostDeviceId?: string) => Promise<void>
  close: (id: string) => Promise<void>
  /** 建立/重建某会话的 SSE 订阅。 */
  attachStream: (id: string) => void
  detachStream: (id: string) => void
  /** 拉一次即时快照（切分页时调用）。 */
  loadSnapshot: (id: string) => Promise<void>
  /** 内部：写入事件。 */
  _ingest: (id: string, ev: BrowserEvent) => void
}

/** 单会话事件缓冲上限（与服务端 200 条口径一致）。 */
const EVENT_LIMIT = 200

/** 订阅句柄（key = sessionId）。刻意放在 store 之外：
 *  它是**可变副作用对象**，不应参与 React 状态比较（否则每次重建连接都触发全树渲染）。 */
const handles = new Map<string, BrowserStreamHandle>()

/** 有界追加。 */
function pushLimited(list: BrowserEvent[], ev: BrowserEvent): BrowserEvent[] {
  const next = [...list, ev]
  return next.length > EVENT_LIMIT ? next.slice(next.length - EVENT_LIMIT) : next
}

/** 空视图。 */
function emptyView(): SessionView {
  return { lastFrameSeq: 0, console: [], network: [], journal: [], streamState: 'idle' }
}

export const useBrowserPanel = create<BrowserPanelState>((set, get) => ({
  sessions: [],
  activeId: null,
  tab: 'view',
  readonly: isReadOnlyView(),
  loading: false,
  views: {},

  refresh: async () => {
    set({ loading: true, error: undefined })
    try {
      const res = await listBrowserSessions()
      const active = get().activeId
      // 会话被回收后不能继续停在它上面（否则面板显示一条永远不会再有数据的流）。
      const stillExists = active && res.items.some((s) => s.id === active)
      set({
        sessions: res.items,
        readonly: res.readonly,
        activeId: stillExists ? active : (res.items[0]?.id ?? null),
        loading: false,
      })
      const next = get().activeId
      if (next) get().attachStream(next)
    } catch (e) {
      set({ loading: false, error: e instanceof Error ? e.message : String(e) })
    }
  },

  setActive: (id) => {
    const prev = get().activeId
    if (prev === id) return
    // 切走时断开旧流：多个会话同时推帧会白耗带宽与 CPU。
    if (prev) get().detachStream(prev)
    set({ activeId: id })
    if (id) get().attachStream(id)
  },

  setTab: (tab) => {
    set({ tab })
    // 切到非画面分页时拉一次快照：避免只靠增量事件拼出"半个历史"。
    const id = get().activeId
    if (id && tab !== 'view') void get().loadSnapshot(id)
  },

  open: async (url, hostDeviceId) => {
    set({ error: undefined })
    try {
      const sess = await createBrowserSession({ url, host_device_id: hostDeviceId })
      await get().refresh()
      get().setActive(sess.id)
    } catch (e) {
      set({ error: e instanceof Error ? e.message : String(e) })
    }
  },

  close: async (id) => {
    try {
      await closeBrowserSession(id)
    } catch (e) {
      // 关闭失败必须显示出来（而不是静默留在列表里让人以为关掉了）。
      set({ error: e instanceof Error ? e.message : String(e) })
    }
    get().detachStream(id)
    await get().refresh()
  },

  attachStream: (id) => {
    // 已订阅则复用；重复订阅会让同一事件被处理两次（列表出现重复行）。
    if (handles.has(id)) return
    const handle = subscribeBrowserStream(id, {
      onHello: (hello) => {
        // 首帧声明告知调用端视角 —— 以服务端为准，覆盖前端的本地猜测。
        set({ readonly: hello.readonly })
      },
      onEvent: (ev) => get()._ingest(id, ev),
      onState: (state) => {
        set((s) => ({
          views: { ...s.views, [id]: { ...(s.views[id] ?? emptyView()), streamState: state } },
        }))
      },
    })
    handles.set(id, handle)
  },

  detachStream: (id) => {
    const h = handles.get(id)
    if (h) {
      h.close()
      handles.delete(id)
    }
  },

  loadSnapshot: async (id) => {
    try {
      const res = await fetchBrowserSnapshot(id)
      set((s) => ({
        readonly: res.readonly,
        views: { ...s.views, [id]: { ...(s.views[id] ?? emptyView()), snapshot: res.snapshot } },
      }))
    } catch (e) {
      set((s) => ({
        views: {
          ...s.views,
          [id]: { ...(s.views[id] ?? emptyView()), error: e instanceof Error ? e.message : String(e) },
        },
      }))
    }
  },

  _ingest: (id, ev) => {
    set((s) => {
      const cur = s.views[id] ?? emptyView()
      const next: SessionView = { ...cur }
      switch (ev.type) {
        case 'browser.frame': {
          // 去乱序：只接受比已显示帧更新的 seq。
          //
          // 注意 seq **跳号是正常的**（服务端对帧采用最新值语义，慢客户端会丢帧），
          // 所以这里只判 "大于"，绝不判 "连续"。
          if (ev.seq <= cur.lastFrameSeq) return s
          const raw = ev.data?.data as string | undefined
          if (!raw) return s
          next.frame = `data:image/jpeg;base64,${raw}`
          next.frameSize = {
            w: Number(ev.data?.w ?? 0),
            h: Number(ev.data?.h ?? 0),
          }
          next.lastFrameSeq = ev.seq
          break
        }
        case 'browser.console':
          next.console = pushLimited(cur.console, ev)
          break
        case 'browser.network':
          next.network = pushLimited(cur.network, ev)
          break
        case 'browser.journal':
          next.journal = pushLimited(cur.journal, ev)
          break
        case 'browser.state':
          // 状态事件同时刷新会话列表里的 state 字段（面板标题要显示"已崩溃"）。
          //
          // 🔴 必须与 views 在**同一次 set** 里返回：
          // 若这里再嵌套调用一次 set（早期实现如此），它会被函数末尾返回的
          // 外层状态覆盖 —— 表现是"崩溃了但列表仍显示就绪"。
          return {
            ...s,
            sessions: s.sessions.map((x) =>
              x.id === id ? { ...x, state: (ev.data?.state as BrowserSession['state']) ?? x.state } : x,
            ),
            views: { ...s.views, [id]: next },
          }
        default:
          return s
      }
      return { ...s, views: { ...s.views, [id]: next } }
    })
  },
}))

/** 取当前会话的视图（无则给空视图，避免组件里到处写 `?? empty`）。 */
export function useActiveView(): SessionView {
  const activeId = useBrowserPanel((s) => s.activeId)
  const view = useBrowserPanel((s) => (activeId ? s.views[activeId] : undefined))
  return view ?? emptyView()
}
