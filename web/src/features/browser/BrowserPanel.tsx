/**
 * 浏览器调试面板（2026-12 方案 C：多端可见）。
 *
 * 结构与老版本 harness_mini 的网页调试工作台对齐：
 *   左侧会话列表 + 右侧分页（view / elements / console / network / journal）。
 *
 * # 与老版本的关键差异（也是本期的目标）
 *
 * 老版本是单机 Tauri App，面板和 CDP 在同一进程；本版本面板是**纯订阅端**：
 * 浏览器跑在宿主（服务端本地或桌面端），面板通过 HTTP + SSE 附着观测。
 * 因此「多端可见」天然成立 —— Web / 桌面端 / 移动端订阅同一条流。
 *
 * # 只读端（移动端）
 *
 * `readonly` 为 true 时不渲染任何接管控件（点击画面、键盘、输入框）。
 * 但这只是礼貌层：服务端对 input/创建/关闭一律 403（见 api/browser_handler.go）。
 */
import { useEffect, useState } from 'react'

import { ScreencastView } from './ScreencastView'
import { useBrowserPanel, type BrowserTab } from './store'

/** 分页定义（顺序即展示顺序：画面最常用，放第一）。 */
const TABS: { key: BrowserTab; label: string }[] = [
  { key: 'view', label: '画面' },
  { key: 'elements', label: '元素' },
  { key: 'console', label: '控制台' },
  { key: 'network', label: '网络' },
  { key: 'journal', label: '动作' },
]

/** 状态徽标。 */
function StateBadge({ state }: { state: string }) {
  const map: Record<string, string> = {
    ready: 'bg-emerald-500/15 text-emerald-300 border-emerald-500/40',
    launching: 'bg-sky-500/15 text-sky-300 border-sky-500/40',
    crashed: 'bg-red-500/15 text-red-300 border-red-500/40',
    closed: 'bg-white/5 text-ink-dim border-edge',
    idle: 'bg-white/5 text-ink-dim border-edge',
  }
  const label: Record<string, string> = {
    ready: '就绪',
    launching: '启动中',
    crashed: '已崩溃',
    closed: '已关闭',
    idle: '空闲',
  }
  return (
    <span className={`shrink-0 rounded border px-1.5 py-0.5 text-[10px] ${map[state] ?? map.idle}`}>
      {label[state] ?? state}
    </span>
  )
}

/** 简单日志列表（console / network / journal 三种共用一套渲染）。 */
function EventList({
  items,
  empty,
  render,
}: {
  items: { seq: number; at: number; data?: Record<string, unknown> }[]
  empty: string
  render: (data?: Record<string, unknown>) => React.ReactNode
}) {
  if (items.length === 0) {
    return <div className="p-3 text-[12px] text-ink-dim">{empty}</div>
  }
  return (
    <div className="min-h-0 flex-1 overflow-auto font-mono text-[11px]">
      {items.map((ev) => (
        <div key={ev.seq} className="border-b border-edge/50 px-2 py-1 hover:bg-white/5">
          {render(ev.data)}
        </div>
      ))}
    </div>
  )
}

export function BrowserPanel() {
  const sessions = useBrowserPanel((s) => s.sessions)
  const activeId = useBrowserPanel((s) => s.activeId)
  const tab = useBrowserPanel((s) => s.tab)
  const readonly = useBrowserPanel((s) => s.readonly)
  const loading = useBrowserPanel((s) => s.loading)
  const error = useBrowserPanel((s) => s.error)
  const views = useBrowserPanel((s) => s.views)
  const refresh = useBrowserPanel((s) => s.refresh)
  const setActive = useBrowserPanel((s) => s.setActive)
  const setTab = useBrowserPanel((s) => s.setTab)
  const open = useBrowserPanel((s) => s.open)
  const close = useBrowserPanel((s) => s.close)

  const [urlInput, setUrlInput] = useState('')
  const active = sessions.find((s) => s.id === activeId)
  const view = activeId ? views[activeId] : undefined

  // 首挂载拉一次会话列表（会话可能由 Agent 通过 browser_open 创建）。
  useEffect(() => {
    void refresh()
  }, [refresh])

  const canCreate = !readonly

  return (
    <div className="flex h-full min-h-0 flex-col bg-panel text-ink">
      {/* 顶部工具条 */}
      <div className="shrink-0 flex items-center gap-2 border-b border-edge px-3 py-2">
        <span className="text-[12px] font-medium">网页调试</span>
        {readonly && (
          <span className="rounded border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[10px] text-amber-300">
            只读
          </span>
        )}
        <div className="ml-auto flex items-center gap-2">
          {canCreate && (
            <>
              <input
                value={urlInput}
                onChange={(e) => setUrlInput(e.target.value)}
                placeholder="https://…（留空 = about:blank）"
                className="w-56 rounded border border-edge bg-panel3 px-2 py-1 text-[12px] outline-none focus:border-accent"
              />
              <button
                type="button"
                onClick={() => {
                  void open(urlInput.trim())
                  setUrlInput('')
                }}
                className="rounded border border-edge bg-panel3 px-2 py-1 text-[12px] hover:border-accent"
              >
                新建会话
              </button>
            </>
          )}
          <button
            type="button"
            onClick={() => void refresh()}
            disabled={loading}
            className="rounded border border-edge bg-panel3 px-2 py-1 text-[12px] hover:border-accent disabled:opacity-50"
          >
            刷新
          </button>
        </div>
      </div>

      {error && (
        <div className="shrink-0 border-b border-edge bg-red-500/10 px-3 py-1 text-[11px] text-red-300">
          {error}
        </div>
      )}

      <div className="flex min-h-0 flex-1">
        {/* 左：会话列表 */}
        <div className="w-56 shrink-0 overflow-auto border-r border-edge">
          {sessions.length === 0 ? (
            <div className="p-3 text-[12px] text-ink-dim">
              暂无浏览器会话。
              {canCreate ? '点上方「新建会话」，或让 Agent 调用 browser_open。' : '请在桌面端或 Web 端创建会话。'}
            </div>
          ) : (
            sessions.map((s) => (
              <button
                key={s.id}
                type="button"
                onClick={() => setActive(s.id)}
                className={`block w-full border-b border-edge/50 px-2 py-2 text-left ${
                  s.id === activeId ? 'bg-accent/10' : 'hover:bg-white/5'
                }`}
              >
                <div className="flex items-center gap-1.5">
                  <StateBadge state={s.state} />
                  <span className="truncate text-[12px]">{s.title || s.current_url || s.id}</span>
                </div>
                <div className="mt-0.5 truncate text-[10px] text-ink-dim">
                  {s.host_device_id ? `宿主：设备 ${s.host_device_id}` : '宿主：服务端本地'}
                </div>
                {/* 崩溃原因必须可见，否则用户只看到"已崩溃"而无从下手 */}
                {s.state === 'crashed' && s.reason && (
                  <div className="mt-0.5 text-[10px] text-red-300">{s.reason}</div>
                )}
              </button>
            ))
          )}
        </div>

        {/* 右：分页内容 */}
        <div className="flex min-w-0 flex-1 flex-col">
          <div className="shrink-0 flex items-center gap-1 border-b border-edge px-2 py-1">
            {TABS.map((t) => (
              <button
                key={t.key}
                type="button"
                onClick={() => setTab(t.key)}
                className={`rounded px-2 py-1 text-[12px] ${
                  tab === t.key ? 'bg-accent/15 text-accent' : 'text-ink-dim hover:bg-white/5'
                }`}
              >
                {t.label}
              </button>
            ))}
            <div className="ml-auto flex items-center gap-2">
              {active && <span className="font-mono text-[10px] text-ink-dim">{active.id}</span>}
              {active && canCreate && (
                <button
                  type="button"
                  onClick={() => void close(active.id)}
                  className="rounded border border-edge bg-panel3 px-2 py-0.5 text-[11px] text-red-300 hover:border-red-500/50"
                >
                  关闭会话
                </button>
              )}
            </div>
          </div>

          <div className="min-h-0 flex-1">
            {tab === 'view' && <ScreencastView />}

            {tab === 'elements' && (
              <div className="h-full overflow-auto p-3 font-mono text-[11px] whitespace-pre-wrap text-ink-dim">
                {view?.snapshot?.dom || '（尚无快照：切换到本分页会按需拉取一次）'}
              </div>
            )}

            {tab === 'console' && (
              <div className="flex h-full flex-col">
                <EventList
                  items={view?.console ?? []}
                  empty="暂无控制台输出"
                  render={(d) => (
                    <div className="flex gap-2">
                      <span
                        className={
                          d?.level === 'error'
                            ? 'text-red-300'
                            : d?.level === 'warning'
                              ? 'text-amber-300'
                              : 'text-ink-dim'
                        }
                      >
                        [{String(d?.level ?? 'log')}]
                      </span>
                      <span className="min-w-0 flex-1 break-all">{String(d?.text ?? '')}</span>
                    </div>
                  )}
                />
              </div>
            )}

            {tab === 'network' && (
              <EventList
                items={view?.network ?? []}
                empty="暂无网络请求"
                render={(d) => (
                  <div className="flex gap-2">
                    <span className="text-sky-300">{String(d?.method ?? '')}</span>
                    <span className="min-w-0 flex-1 truncate">{String(d?.url ?? '')}</span>
                    <span className={d?.ok === false ? 'text-red-300' : 'text-emerald-300'}>
                      {d?.phase === 'request' ? '…' : d?.ok === false ? '失败' : '完成'}
                    </span>
                  </div>
                )}
              />
            )}

            {tab === 'journal' && (
              <EventList
                items={view?.journal ?? []}
                empty="暂无动作记录（Agent 或你的点击/输入都会出现在这里）"
                render={(d) => (
                  <div className="flex gap-2">
                    <span className="text-accent">{String(d?.action ?? '')}</span>
                    <span className="min-w-0 flex-1 truncate text-ink-dim">
                      {JSON.stringify(
                        Object.fromEntries(Object.entries(d ?? {}).filter(([k]) => k !== 'action' && k !== 'session_id')),
                      )}
                    </span>
                  </div>
                )}
              />
            )}
          </div>
        </div>
      </div>
    </div>
  )
}
