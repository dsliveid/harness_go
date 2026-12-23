import { useState, useRef, useEffect, useCallback } from 'react'
import { createPortal } from 'react-dom'
import { shouldCloseMenuOnScroll } from './menuScrollGuard'
import {
  Plus, ChevronDown, ChevronRight, Pin, Folder,
  MoreHorizontal, MessageSquare, Sliders, Settings, Pencil,
  Archive, Trash2, FolderKanban, CalendarClock, Blocks, SquarePen, Package, ClipboardList
} from 'lucide-react'
import { useSessions, wsOfProject, wsOfSession } from '../stores/sessionStore'
import { resolveNewSessionProjectId } from './newSessionProject'
import { useUI } from '../stores/uiStore'
import { useSchedule } from '../stores/scheduleStore'
import { Button, cn } from '../components/ui'
import { PromptModal, type PromptField } from '../components/PromptModal'
import { ProjectModal } from '../features/projects/ProjectModal'
import { WorkspaceSwitcher } from '../components/WorkspaceSwitcher'
import { projectDirHost, canCreateProjectIn } from '../lib/workspaceHost'
import { canCreateProject } from '../lib/mobileCapabilities'
import { copyText } from '../lib/clipboard'

interface MenuItem {
  label: string
  icon?: React.ReactNode
  danger?: boolean
  onClick: () => void
}

interface PromptState {
  title: string
  confirmText?: string
  fields: PromptField[]
  onSubmit: (v: Record<string, string>) => void
  /** 需要「浏览」按钮的字段 key（目录路径字段） */
  browseFieldKey?: string
  browseHost?: import('../lib/workspaceHost').HostID
  browseHostLabel?: string
  browseDisabledReason?: string
}

/** 每个分组默认展示的对话条数（对齐桌面端：超出收进「更多」） */
const SESSION_PREVIEW = 5

export function Sidebar({ onNavigate }: { onNavigate?: () => void }) {
  const {
    sessions, projects, currentId, select, create, rename, remove, archive, unarchive,
    createProject, renameProject, removeProject, toggleProjectPin,
    workspaces, activeWorkspaceId,
  } = useSessions()
  const { toast, setAdvanced, setSettings, scheduledOpen, pluginsOpen, artifactsOpen, setScheduled, setPlugins, setArtifacts } = useUI()
  const enabledTasks = useSchedule((s) => s.tasks.filter((t) => t.enabled).length)
  const [menuFor, setMenuFor] = useState<string | null>(null)
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>({})
  // 每组默认只展示最近 SESSION_PREVIEW 条对话，超出收进「更多」
  const [showAllSessions, setShowAllSessions] = useState<Record<string, boolean>>({})
  const [settingsFor, setSettingsFor] = useState<string | null>(null)
  const [prompt, setPrompt] = useState<PromptState | null>(null)

  // 仅展示当前工作空间下的项目与会话（工作空间是项目/会话的归属边界）
  const activeWs = workspaces.find((w) => w.id === activeWorkspaceId)
  // 项目目录宿主：由**当前工作空间**严格派生（D3-C F3.1，唯一入口 projectDirHost）。
  // 设备空间 → `device:<device_id>`，服务端空间 → `'server'`；不提供切换入口。
  // 🚨 无 device_id 时 canBrowse=false 且不给 host（绝不回落 server、也不拼 device:ws-xxx）。
  const wsHostLabel = activeWs?.name ?? '服务端'
  const dirHost = projectDirHost(activeWs)
  // 移动端工作空间只支持纯对话，不提供「新建项目」入口（2026-11 产品决策）。
  // 与壳能力声明（mobileCapabilities.createProject）取「与」：任一为 false 都不渲染。
  const allowNewProject = canCreateProject() && canCreateProjectIn(activeWs)
  const wsProjects = projects.filter((p) => wsOfProject(p) === activeWorkspaceId)
  // 展示顺序：按「最新时间」倒序（对齐老版本口径）。
  //
  // 虽然 store 里的 sessions 已由 sortStable 排过一次，这里再显式排一遍是**故意的**：
  // 侧栏分组只是 filter 结果，任何一次局部 set（乐观壳插入、快照合并、补丁覆盖）
  // 都可能让 filter 后的相对顺序与服务端最新时间不再一致；渲染层直接按 updatedAt
  // 兜底，才能保证用户看到的永远是「刚聊过的在最上」。
  const active = sessions
    .filter((s) => !s.archivedAt && wsOfSession(s, projects) === activeWorkspaceId)
    .sort((a, b) => (b.updatedAt ?? 0) - (a.updatedAt ?? 0))
  const pinnedProjects = wsProjects.filter((p) => p.pinned)
  const otherProjects = wsProjects.filter((p) => !p.pinned)

  // 纯对话（未归属项目）分组同样按 5 条折叠
  const looseSessions = active.filter((s) => !s.projectId)
  const looseExpanded = Boolean(showAllSessions.__loose__)
  const looseVisible = looseExpanded ? looseSessions : looseSessions.slice(0, SESSION_PREVIEW)
  const looseHidden = Math.max(0, looseSessions.length - SESSION_PREVIEW)

  // 顶部「新建对话」的归属项目（对齐老版本 harness_mini 口径）：
  // 当前选中的对话若属于某个项目，则新建对话也创建到同一个项目里；
  // 选中的是纯对话（或没有选中）时，仍落「纯对话」组 —— 行为与改动前一致。
  // 推导规则（含跨工作空间 / 悬空 projectId 两道防御）见 resolveNewSessionProjectId，已单测覆盖。
  const newSessionProjectId = resolveNewSessionProjectId({
    currentId,
    sessions,
    projects,
    activeWorkspaceId,
  })
  const newSessionProject = newSessionProjectId
    ? wsProjects.find((p) => p.id === newSessionProjectId)
    : undefined

  const go = (fn: () => void) => { fn(); onNavigate?.() }
  /** 选中/新建会话：对话区常驻，无需切换页面（仅关闭移动端抽屉） */
  const goChat = (fn: () => void) => { fn(); onNavigate?.() }
  const closeMenu = () => setMenuFor(null)

  // ---------------- 菜单 / 弹窗构造 ----------------
  // 复制服务会话 ID：与桌面端「复制会话 ID」对齐（排查问题时把 ID 给到服务端日志/制品）。
  // 🚨 必须走 copyText 统一入口（2026-12 缺陷「点击没反应」）：
  //    旧写法 `navigator.clipboard?.writeText(id).then(...)` 在非安全上下文
  //    （`http://<局域网IP>:端口`，本项目常态）下 `navigator.clipboard` 为 undefined，
  //    可选链把整条链短路成 undefined —— .then 永不执行、也不抛错，
  //    于是成功与失败提示都不会出现，用户看到的就是「点了没反应」。
  //    现改为「现代 API → execCommand 降级 → 仍失败则明文告知」三段式，绝不静默。
  const copySessionId = (id: string) => {
    void copyText(id).then((ok) => {
      if (ok) toast('success', `已复制服务会话 ID：${id}`)
      // 兜底：复制不通时把 ID 明文给出，用户仍可手动选择复制（总比无反应强）
      else toast('warn', `复制失败，请手动复制服务会话 ID：${id}`)
    })
  }

  const sessionMenu = (s: { id: string; title: string; projectId?: string }): MenuItem[] => [
    {
      label: '复制服务会话 ID',
      icon: <ClipboardList size={12} className="text-inkdim" />,
      onClick: () => copySessionId(s.id),
    },
    {
      label: '重命名',
      icon: <Pencil size={12} className="text-inkdim" />,
      onClick: () => setPrompt({
        title: '重命名会话',
        confirmText: '保存',
        fields: [{ key: 'title', label: '会话标题', value: s.title }],
        onSubmit: (v) => { rename(s.id, v.title.trim()); setPrompt(null); toast('success', '会话已重命名') },
      }),
    },
    {
      label: '归档',
      icon: <Archive size={12} className="text-inkdim" />,
      onClick: () => { archive(s.id); toast('info', '会话已归档，可点击侧栏底部「高级 > 归档会话」恢复') }
    },
    {
      label: '删除',
      icon: <Trash2 size={12} className="text-err" />,
      danger: true,
      // 🚨 不在这里弹成功：成功/失败提示统一由 sessionStore.remove 按结果各弹一次。
      // 此处再无条件 toast('success') 会在请求失败时叠出「已删除 + 删除失败」双提示。
      onClick: () => { remove(s.id) },
    },
  ]

  const projectMenu = (p: { id: string; name: string; path: string; pinned?: boolean }): MenuItem[] => [
    {
      label: '项目设置',
      icon: <Settings size={12} className="text-inkdim" />,
      onClick: () => setSettingsFor(p.id)
    },
    {
      label: '重命名',
      icon: <Pencil size={12} className="text-inkdim" />,
      onClick: () => setPrompt({
        title: '重命名项目',
        confirmText: '保存',
        fields: [{ key: 'name', label: '项目名称', value: p.name }],
        onSubmit: (v) => { renameProject(p.id, v.name); setPrompt(null); toast('success', '项目已重命名') },
      }),
    },
    {
      label: p.pinned ? '取消固定' : '固定到顶部',
      icon: <Pin size={12} className={p.pinned ? 'text-accent' : 'text-inkdim'} />,
      onClick: () => { toggleProjectPin(p.id); toast('success', p.pinned ? '已取消固定' : '已固定到顶部') }
    },
    {
      label: '移除项目',
      icon: <Trash2 size={12} className="text-err" />,
      danger: true,
      // 🚨 必须等落库成功再提示（2026-12 实测缺陷）：removeProject 现在会真的
      // 发 DELETE /projects/{id}。旧写法无条件 toast('success') 会在服务端拒绝时
      // 叠出双提示；而它此前压根没调服务端 → 刷新后项目又出现。
      onClick: () => {
        void removeProject(p.id)
          .then(() => toast('success', '项目已移除，其下会话已移回「纯对话」'))
          .catch(() => {
            /* 失败提示已由 sessionStore.removeProject 统一给出，此处不重复 */
          })
      },
    },
  ]

  const newProject = () => setPrompt({
    title: '新建项目',
    confirmText: '创建',
    fields: [
      // 🚨 「工作区目录」**必须保持必填**：它是项目名兜底的唯一来源。
      // 名称可留空的前提正是「目录一定存在」，否则没有目录可取名，
      // 落出的项目既无名字也无路径 —— 等于凭空造一个空壳项目。
      {
        key: 'name',
        label: '项目名称（可选）',
        value: '',
        placeholder: '留空则使用目录名称',
        hint: '留空时自动取「工作区目录」的目录名作为项目名称',
        optional: true,
      },
      {
        key: 'path',
        label: '工作区目录',
        value: '',
        placeholder: '点「浏览」选择，或直接粘贴路径',
        hint: dirHost.canBrowse ? (dirHost.lockNote ?? `将在此工作区（${wsHostLabel}）中定位目录`) : dirHost.reason,
      },
    ],
    // 目录可视化选择：宿主由**当前工作空间**严格派生，切到哪个空间就只能选那个空间的目录，
    // 且**不提供 host 切换入口**（DirectoryPicker 无切换 UI，host 仅由调用方传入）。
    browseFieldKey: 'path',
    browseHost: dirHost.host,
    browseHostLabel: wsHostLabel,
    browseDisabledReason: dirHost.canBrowse ? undefined : dirHost.reason,
    onSubmit: (v) => {
      // 🚨 必须等落库成功再提示成功（2026-11 实测缺陷）：
      // 旧写法 `createProject(...); setPrompt(null); toast('success', ...)` 在请求发出前
      // 就无条件弹成功，而 store 的失败分支又会弹失败 —— 服务端一拒（桌面端被误判成
      // 移动端 403 时）就是「已创建 + 创建失败」双提示，且项目实际不存在。
      // 现在：成功单独提示；失败由 store 统一提示并 reject，这里静默吞掉即可。
      setPrompt(null)
      void createProject(v.name, v.path ?? '')
        .then((id) => {
          // 名称留空时服务端会回落成目录名，因此**不能回显用户输入**（那是空串），
          // 必须从落库结果里取真实项目名；取不到再退化为路径原文。
          const real = useSessions.getState().projects.find((x) => x.id === id)?.name
          toast('success', `项目「${real || v.path || '未命名'}」已创建`)
        })
        .catch(() => {
          /* 失败提示已由 sessionStore.createProject 统一给出，此处不重复 */
        })
    },
  })

  return (
    <div className="flex flex-col h-full bg-[#fafbfc] dark:bg-panel border-r border-edge select-none">
      {/* 顶部工作空间切换器（服务端内置空间 + 客户端接入空间） */}
      <WorkspaceSwitcher />

      {/* 顶部三段纵向导航：新建对话 / 定时任务 / 插件市场，三行同构（各占一行，样式一致） */}
      <div className="p-2.5 pb-1.5 shrink-0 flex flex-col gap-0.5">
        <NavRow
          icon={<SquarePen size={13} />}
          label="新建对话"
          active={false}
          tag={newSessionProject ? '项目内' : undefined}
          titleHint={newSessionProject ? `在项目「${newSessionProject.name}」内新建对话` : '新建纯对话（不归属项目）'}
          onClick={() => goChat(() => create(newSessionProjectId))}
        />
        <NavRow
          icon={<CalendarClock size={13} />}
          label="定时任务"
          active={scheduledOpen}
          badge={enabledTasks > 0 ? String(enabledTasks) : undefined}
          onClick={() => go(() => setScheduled(true))}
        />
        <NavRow
          icon={<Blocks size={13} />}
          label="插件市场"
          active={pluginsOpen}
          onClick={() => go(() => setPlugins(true))}
        />
        {/* 制品管理（工具分发发布侧）：可发布制品目录 + 设备差量结论 + 下载入口 */}
        <NavRow
          icon={<Package size={13} />}
          label="制品管理"
          active={artifactsOpen}
          onClick={() => go(() => setArtifacts(true))}
        />
      </div>

      {/* 离线工作空间提示：仅可查看历史对话 */}
      {activeWs && !activeWs.online && (
        <div className="mx-2.5 mt-1.5 rounded-lg border border-warn/30 bg-warn/10 px-2 py-1.5 text-[11px] text-warn leading-relaxed shrink-0">
          该工作空间离线，仅可查看历史对话
        </div>
      )}

      {/* 会话与项目列表 */}
      <div className="flex-1 overflow-y-auto px-2 py-1.5 space-y-3">
        {/* 项目分组 */}
        <div>
          <div className="flex items-center justify-between px-2 py-1 text-inkdim">
            <div className="flex items-center gap-1.5">
              <FolderKanban size={13} className="text-inkfaint" />
              <span className="text-[12px] font-medium">项目</span>
              <span className="text-[10px] font-mono text-inkfaint">({wsProjects.length})</span>
            </div>
            {/* 新建项目入口：移动端壳声明 createProject=false 时不渲染（§4.3 能力声明）。
                未注入声明（桌面端 / 浏览器）时为 true，渲染与改动前完全一致。
                注意：这不是安全边界，服务端仍会独立校验（协议 §5.3）。 */}
            {allowNewProject && (
              <button
                className="w-5 h-5 rounded hover:bg-panel2 flex items-center justify-center text-inkfaint hover:text-accent transition-colors"
                title="新建项目"
                onClick={newProject}
              >
                <Plus size={13} />
              </button>
            )}
          </div>

          <div className="space-y-0.5 mt-0.5">
            {[...pinnedProjects, ...otherProjects].map((p) => {
              const list = active.filter((s) => s.projectId === p.id)
              const isCollapsed = Boolean(collapsed[p.id])
              const expanded = Boolean(showAllSessions[p.id])
              const visible = expanded ? list : list.slice(0, SESSION_PREVIEW)
              const hidden = Math.max(0, list.length - SESSION_PREVIEW)
              return (
                <div key={p.id} className="mb-1">
                  <div className="relative flex items-center gap-1 px-1.5 py-1 rounded-lg hover:bg-panel2/80 group transition-colors">
                    <button
                      className="text-inkfaint hover:text-ink w-4 h-4 flex items-center justify-center shrink-0"
                      title={isCollapsed ? '展开' : '折叠'}
                      onClick={() => setCollapsed((c) => ({ ...c, [p.id]: !isCollapsed }))}
                    >
                      {isCollapsed ? <ChevronRight size={12} /> : <ChevronDown size={12} />}
                    </button>
                    <button
                      className="flex-1 min-w-0 flex items-center gap-1.5 text-left text-[12px] text-inkdim font-medium truncate hover:text-ink"
                      title={p.path || p.name}
                      onClick={() => setCollapsed((c) => ({ ...c, [p.id]: !isCollapsed }))}
                    >
                      {p.pinned ? (
                        <Pin size={11} className="text-accent shrink-0 -rotate-45" />
                      ) : (
                        <Folder size={12} className="text-inkfaint shrink-0" />
                      )}
                      <span className="truncate">{p.name}</span>
                    </button>

                    {/* 操作按钮组：移动端与桌面端均常驻显示 */}
                    <div className="flex items-center gap-0.5 shrink-0">
                      <button
                        className="w-5 h-5 rounded hover:bg-panel3 flex items-center justify-center text-inkdim hover:text-accent transition-colors"
                        title="新建对话（归入该项目）"
                        onClick={() => goChat(() => create(p.id))}
                      >
                        <Plus size={12} />
                      </button>
                      <button
                        className={cn(
                          'w-5 h-5 rounded hover:bg-panel3 flex items-center justify-center text-inkdim hover:text-ink transition-colors',
                          menuFor === p.id ? 'text-ink bg-panel3' : 'text-inkdim hover:text-ink'
                        )}
                        title="更多操作"
                        data-menu-toggle
                        onClick={() => setMenuFor(menuFor === p.id ? null : p.id)}
                      >
                        <MoreHorizontal size={13} />
                      </button>
                    </div>
                    {menuFor === p.id && <Menu items={projectMenu(p)} onClose={closeMenu} />}
                  </div>

                  {!isCollapsed && (
                    <div className="pl-3.5 space-y-0.5 my-0.5">
                      {visible.map((s) => (
                        <SessionRow
                          key={s.id}
                          s={s}
                          activeId={currentId}
                          onSelect={() => goChat(() => select(s.id))}
                          menuOpen={menuFor === s.id}
                          onMenu={() => setMenuFor(menuFor === s.id ? null : s.id)}
                          items={sessionMenu(s)}
                          onClose={closeMenu}
                        />
                      ))}
                      {hidden > 0 && (
                        <button
                          className="w-full flex items-center gap-1 px-2 py-1 rounded-md text-[11px] text-inkfaint hover:text-accent hover:bg-panel2/60 transition-colors"
                          title={expanded ? '收起多余对话' : `展开其余 ${hidden} 条对话`}
                          onClick={() => setShowAllSessions((c) => ({ ...c, [p.id]: !c[p.id] }))}
                        >
                          {expanded ? <ChevronDown size={11} className="shrink-0" /> : <ChevronRight size={11} className="shrink-0" />}
                          <span>{expanded ? '收起' : `更多 ${hidden} 条`}</span>
                          <span className="ml-auto font-mono text-[10px] opacity-70">{list.length}</span>
                        </button>
                      )}
                      {list.length === 0 && (
                        <div className="text-[11px] text-inkfaint py-1 px-2 italic">暂无对话</div>
                      )}
                    </div>
                  )}
                </div>
              )
            })}
            {wsProjects.length === 0 && (
              <div className="text-[11px] text-inkfaint py-1.5 px-2 italic">
                该工作空间暂无项目，点击 + 新建
              </div>
            )}
          </div>
        </div>

        {/* 纯对话分组 */}
        <div>
          <div className="flex items-center justify-between px-2 py-1 text-inkdim">
            <div className="flex items-center gap-1.5">
              <MessageSquare size={13} className="text-inkfaint" />
              <span className="text-[12px] font-medium">纯对话</span>
              <span className="text-[10px] font-mono text-inkfaint">({looseSessions.length})</span>
            </div>
            {/* 新建纯对话入口：与项目分组标题行的「+」同构，免去回到顶部点「新建对话」。
                create() 不传 projectId ⇒ 会话落在「纯对话」组，不进任何项目。 */}
            <button
              className="w-5 h-5 rounded hover:bg-panel2 flex items-center justify-center text-inkfaint hover:text-accent transition-colors"
              title="新建对话（不归属项目）"
              onClick={() => goChat(() => create())}
            >
              <Plus size={13} />
            </button>
          </div>
          <div className="space-y-0.5 mt-0.5">
            {looseVisible.map((s) => (
              <SessionRow
                key={s.id}
                s={s}
                activeId={currentId}
                onSelect={() => goChat(() => select(s.id))}
                menuOpen={menuFor === s.id}
                onMenu={() => setMenuFor(menuFor === s.id ? null : s.id)}
                items={sessionMenu(s)}
                onClose={closeMenu}
              />
            ))}
            {looseHidden > 0 && (
              <button
                className="w-full flex items-center gap-1 px-2 py-1 rounded-md text-[11px] text-inkfaint hover:text-accent hover:bg-panel2/60 transition-colors"
                title={looseExpanded ? '收起多余对话' : `展开其余 ${looseHidden} 条对话`}
                onClick={() => setShowAllSessions((c) => ({ ...c, __loose__: !c.__loose__ }))}
              >
                {looseExpanded ? <ChevronDown size={11} className="shrink-0" /> : <ChevronRight size={11} className="shrink-0" />}
                <span>{looseExpanded ? '收起' : `更多 ${looseHidden} 条`}</span>
                <span className="ml-auto font-mono text-[10px] opacity-70">{looseSessions.length}</span>
              </button>
            )}
            {looseSessions.length === 0 && (
              <div className="text-[11px] text-inkfaint py-1 px-2 italic">暂无对话</div>
            )}
          </div>
        </div>
      </div>

      {/* 底部功能区：高级 / 设置 */}
      <div className="shrink-0 border-t border-edge/50 p-2 flex gap-1.5 bg-panel2/20">
        <Button
          variant="ghost"
          size="sm"
          className="flex-1 justify-center gap-1.5 text-inkdim hover:text-ink text-[12px]"
          onClick={() => { setAdvanced(true); onNavigate?.() }}
        >
          <Sliders size={13} />
          <span>高级</span>
        </Button>
        <Button
          variant="ghost"
          size="sm"
          className="flex-1 justify-center gap-1.5 text-inkdim hover:text-ink text-[12px]"
          onClick={() => { setSettings(true); onNavigate?.() }}
        >
          <Settings size={13} />
          <span>设置</span>
        </Button>
      </div>

      <PromptModal
        open={Boolean(prompt)}
        title={prompt?.title ?? ''}
        confirmText={prompt?.confirmText}
        fields={prompt?.fields ?? []}
        browseFieldKey={prompt?.browseFieldKey}
        browseHost={prompt?.browseHost}
        browseHostLabel={prompt?.browseHostLabel}
        browseDisabledReason={prompt?.browseDisabledReason}
        onCancel={() => setPrompt(null)}
        onSubmit={(v) => prompt?.onSubmit(v)}
      />
      <ProjectModal
        project={settingsFor ? (projects.find((p) => p.id === settingsFor) ?? null) : null}
        onClose={() => setSettingsFor(null)}
      />
    </div>
  )
}

function NavRow({ icon, label, active, badge, tag, titleHint, onClick }: {
  icon: React.ReactNode
  label: string
  active: boolean
  badge?: string
  /** 右侧小标签（如「项目内」）：纯数字走 badge，文字标签走 tag（等宽数字字体不适合中文） */
  tag?: string
  /** 悬停提示：缺省用 label（顶部「新建对话」需按归属项目给出不同文案） */
  titleHint?: string
  onClick: () => void
}) {
  return (
    <button
      onClick={onClick}
      title={titleHint ?? label}
      className={cn(
        'w-full h-8 flex items-center gap-2 px-2.5 rounded-lg text-[12.5px] transition-all duration-150 select-none',
        active
          ? 'bg-white dark:bg-panel2 text-accent font-medium shadow-[0_1px_3px_-1px_rgba(0,0,0,0.12)]'
          : 'text-inkdim hover:text-ink hover:bg-panel2/70',
      )}
    >
      <span className={cn('shrink-0', active ? 'text-accent' : 'text-inkfaint')}>{icon}</span>
      <span className="flex-1 text-left truncate">{label}</span>
      {tag && (
        <span className="shrink-0 rounded bg-accent/10 px-1 py-px text-[10px] leading-tight text-accent">
          {tag}
        </span>
      )}
      {badge && <span className="font-mono text-[10px] text-inkfaint">{badge}</span>}
    </button>
  )
}

function Menu({ items, onClose }: { items: MenuItem[]; onClose: () => void }) {
  const anchor = useRef<HTMLSpanElement>(null)
  const popRef = useRef<HTMLDivElement>(null)
  const [pos, setPos] = useState<{ top: number; left: number } | null>(null)

  // 【为何要 Portal + fixed 定位】侧栏会话/项目列表是 overflow-y-auto 滚动容器，原来的
  // absolute 菜单会踩两个坑，表现就是用户看到的「下拉被遮盖」：
  //   1) 行处于列表末尾时，菜单下沿超出滚动容器 → 直接被 overflow 裁掉，看起来「没出来」；
  //   2) SessionRow 自身带 hover:-translate-y-[1px]（transform），行内 absolute 浮层会被
  //      后续兄弟行的独立阴影/位移压住，视觉上就是「被遮住半截」。
  //   → 与 WorkspaceSwitcher（侧栏工作空间下拉）同口径：菜单渲染到 body 并由视口 rect 夹取，
  //     永不参与容器裁剪与层级竞争；下方空间不足时自动向上翻转，避免出视口。
  const measure = useCallback(() => {
    const r = anchor.current?.parentElement?.getBoundingClientRect()
    if (!r) return
    const width = 144 // w-36
    const height = items.length * 30 + 10
    // 右对齐所在行（与旧 absolute right-1 视觉一致），并夹在视口内
    const left = Math.max(8, Math.min(r.right - width, window.innerWidth - width - 8))
    const top = r.bottom + 2 + height > window.innerHeight - 8
      ? Math.max(8, r.top - height - 2)
      : r.bottom + 2
    setPos({ top, left })
  }, [items.length])

  useEffect(() => { measure() }, [measure])

  // onClose 是父组件每次渲染都新建的函数（`closeMenu` 无 memo）；用 ref 取最新值，
  // 监听器只挂一次即可，避免每次父渲染都解绑/重绑 window 监听（顺带消除一次多余重渲染风险）。
  const onCloseRef = useRef(onClose)
  onCloseRef.current = onClose

  useEffect(() => {
    const handleDown = (e: MouseEvent) => {
      const t = e.target as HTMLElement
      // 「⋯」开关按钮自身不做外部关闭：否则 mousedown 先关、click 又开，导致二次点击关不掉
      if (t.closest?.('[data-menu-toggle]')) return
      if (popRef.current && !popRef.current.contains(t)) onCloseRef.current()
    }
    /**
     * 🚨 滚动只在「菜单会脱位」时才关闭（不再无条件 onClose）。
     *
     * 旧实现是 `window.addEventListener('scroll', () => onClose(), true)`：
     * scroll 不冒泡但会在捕获阶段经过 window，这句等价于「页面上任何元素滚动 →
     * 关闭左侧下拉菜单」。用户实际反馈的缺陷正由此产生 —— **对话区流式刷新
     * （自动贴底 `scrollTop = scrollHeight`）时，左侧已打开的下拉菜单凭空消失**。
     * 而对话区滚动并不会移动侧栏里那一行，菜单坐标依然正确，没有关闭的理由。
     * 判定收紧见 menuScrollGuard.ts（页面级滚动 / 锚点祖先滚动才关闭）。
     */
    const handleScroll = (e: Event) => {
      if (shouldCloseMenuOnScroll(e.target, anchor.current)) onCloseRef.current()
    }
    // 视口尺寸变化不会让菜单脱位，只是坐标过期 → 重算位置，绝不关闭
    const handleResize = () => measure()
    window.addEventListener('mousedown', handleDown)
    window.addEventListener('scroll', handleScroll, true)
    window.addEventListener('resize', handleResize)
    return () => {
      window.removeEventListener('mousedown', handleDown)
      window.removeEventListener('scroll', handleScroll, true)
      window.removeEventListener('resize', handleResize)
    }
  }, [measure])

  return (
    <>
      {/* 行内隐形锚点：仅用于测量所在行的位置，不占布局、不参与遮挡 */}
      <span ref={anchor} className="hidden" aria-hidden />
      {pos && createPortal(
        <div
          ref={popRef}
          className="fixed z-[45] w-36 rounded-xl border border-edge bg-panel shadow-modal py-1 fade-in"
          style={{ top: pos.top, left: pos.left }}
          onClick={(e) => e.stopPropagation()}
        >
          {items.map((it) => (
            <button
              key={it.label}
              className={cn(
                'w-full text-left px-2.5 py-1.5 text-[12px] flex items-center gap-2 hover:bg-panel2 transition-colors',
                it.danger ? 'text-err hover:bg-err/10' : 'text-ink',
              )}
              onClick={() => { it.onClick(); onClose() }}
            >
              {it.icon && <span className="shrink-0">{it.icon}</span>}
              <span>{it.label}</span>
            </button>
          ))}
        </div>,
        document.body,
      )}
    </>
  )
}

function SessionRow({ s, activeId, onSelect, menuOpen, onMenu, items, onClose }: {
  s: { id: string; title: string; running?: boolean; unread?: boolean; accessMode: string }
  activeId: string
  onSelect: () => void
  menuOpen: boolean
  onMenu: () => void
  items: MenuItem[]
  onClose: () => void
}) {
  const isActive = activeId === s.id
  return (
    <div
      className={cn(
        'relative group flex items-center gap-2 px-2.5 py-1.5 rounded-xl transition-all duration-200 cursor-pointer select-none',
        isActive
          ? 'bg-white dark:bg-panel2 text-ink font-medium shadow-[0_2px_8px_-2px_rgba(0,0,0,0.08),0_1px_3px_-1px_rgba(0,0,0,0.04)] dark:shadow-[0_4px_12px_-2px_rgba(0,0,0,0.5),0_1px_3px_-1px_rgba(0,0,0,0.3)] -translate-y-[1px]'
          : 'text-inkdim hover:text-ink hover:bg-panel2/60 hover:-translate-y-[1px]',
      )}
      onClick={onSelect}
    >
      {s.running ? (
        <span className="relative flex h-1.5 w-1.5 shrink-0">
          <span className="animate-ping absolute inline-flex h-full w-full rounded-full bg-ok opacity-75" />
          <span className="relative inline-flex rounded-full h-1.5 w-1.5 bg-ok" />
        </span>
      ) : isActive ? (
        <span className="w-1.5 h-1.5 rounded-full bg-accent shrink-0 shadow-[0_0_6px_rgba(59,130,246,0.6)]" />
      ) : (
        <span className="w-1.5 h-1.5 rounded-full bg-edge2 shrink-0 group-hover:bg-inkfaint transition-colors" />
      )}

      <span className="flex-1 text-left text-[12px] truncate leading-snug">
        {s.title}
      </span>

      {/* 未读红点：当前选中的会话**永不显示**（选中即已读，语义强于数据新鲜度）。
          这条兜底能消除「点开会话后红点因 SSE 尚未来得及回推而闪一下」的抖动。 */}
      {s.unread && s.id !== activeId && <span className="w-1.5 h-1.5 rounded-full bg-accent shrink-0" />}

      <button
        className={cn(
          'w-5 h-5 rounded hover:bg-panel3 flex items-center justify-center text-inkdim hover:text-ink shrink-0 transition-colors',
          menuOpen ? 'text-ink bg-panel3' : 'text-inkfaint hover:text-ink',
        )}
        title="更多操作"
        data-menu-toggle
        onClick={(e) => { e.stopPropagation(); onMenu() }}
      >
        <MoreHorizontal size={13} />
      </button>

      {menuOpen && <Menu items={items} onClose={onClose} />}
    </div>
  )
}
