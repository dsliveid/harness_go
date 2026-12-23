import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { FileText, Shield, FolderGit2, ShieldAlert, Settings, Zap, Folder, Database, FolderSearch, List, FileCode } from 'lucide-react'
import type { DataScope, DataScopeMode, PlanMode, Project } from '../../types'
import { Button, Modal, Tabs, cn, inputCls } from '../../components/ui'
import { MarkdownLite } from '../../components/MarkdownLite'
import { DirectoryPicker } from '../../components/DirectoryPicker'
import { projectDirHost, type ProjectDirHostPlan } from '../../lib/workspaceHost'
import { DATA_MODE_META, DATA_SCOPES } from '../../lib/dataScopes'
import { useSessions, wsOfProject } from '../../stores/sessionStore'
import { useUI } from '../../stores/uiStore'
import {
  LINKS_TEXT_TEMPLATE,
  linkChangeSummary,
  parseLinks,
  planLinkSync,
  serializeLinks,
} from '../../lib/projectLinks'

type Tab = 'constraints' | 'policy' | 'links' | 'approvals' | 'data'

/** 与桌面端 estimate_tokens 同口径的粗估：非 ASCII 按字计（×0.7）、ASCII 4 字符 1 token */
function estimateTokens(s: string): number {
  let cjk = 0
  let other = 0
  for (const ch of s) {
    if (ch.charCodeAt(0) <= 0x7f) other++
    else cjk++
  }
  return Math.floor(cjk * 0.7) + Math.floor(other / 4)
}

const normPath = (p: string) => p.trim().replace(/\\/g, '/').toLowerCase().replace(/\/+$/, '')

/** 分段切换按钮样式（项目约束「编辑/预览」与关联项目「可视化/文本」共用，避免两处样式漂移） */
const modeBtnCls = (active: boolean) =>
  `px-3 py-1.5 rounded-lg text-[12px] font-medium transition-all flex items-center gap-1.5 ${
    active ? 'bg-panel2 text-ink shadow-subtle' : 'text-inkfaint hover:text-ink'
  }`

/** 分段切换的容器样式（同上两处共用） */
const modeBarCls = 'flex gap-1 shrink-0 p-0.5 rounded-lg bg-panel border border-edge'

// ---------------- 项目约束页（草稿由外壳统一保存） ----------------
function ConstraintsPane({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  const [mode, setMode] = useState<'edit' | 'preview'>(value.trim() ? 'preview' : 'edit')

  return (
    <div className="flex flex-col h-full min-h-0">
      <div className="flex items-center gap-2 mb-2 shrink-0">
        <div className="font-semibold text-[14px] text-ink">项目约束</div>
        <span className="text-[11px] text-inkdim truncate hidden sm:block">
          该项目下每个新对话自动阅读；对话进行中修改，下一条消息生效
        </span>
        <div className={`ml-auto ${modeBarCls}`}>
          <button className={modeBtnCls(mode === 'edit')} onClick={() => setMode('edit')}>编辑</button>
          <button className={modeBtnCls(mode === 'preview')} onClick={() => setMode('preview')}>预览</button>
        </div>
      </div>

      {mode === 'edit' ? (
        <>
          <textarea
            className="flex-1 min-h-[220px] sm:min-h-0 bg-panel2 border border-edge rounded-xl p-3.5 text-[13px] font-mono leading-relaxed outline-none focus:border-accent resize-none text-ink"
            value={value}
            placeholder="使用 Markdown 撰写本项目的规范、注意事项、编码约定等…"
            onChange={(e) => onChange(e.target.value)}
          />
          <div className="shrink-0 mt-1.5 text-[11px] text-inkfaint text-right">
            ≈ {estimateTokens(value)} tokens · {value.length} 字符（约束随 system prompt 常驻上下文，建议精炼）
          </div>
        </>
      ) : value.trim() ? (
        <div className="flex-1 min-h-0 overflow-y-auto bg-panel2 border border-edge rounded-xl p-3.5">
          <MarkdownLite text={value} />
        </div>
      ) : (
        <div className="flex-1 flex items-center justify-center text-inkfaint text-[13px]">
          尚未设置项目约束，切换到「编辑」撰写本项目的规范与注意事项
        </div>
      )}
    </div>
  )
}

// ---------------- 规划与执行策略页（草稿由外壳统一保存） ----------------
const policyOptions: Array<{ id: PlanMode; title: string; badge: string; desc: string; detail: string; icon: ReactNode }> = [
  {
    id: 'standard',
    title: '标准模式 (Standard)',
    badge: '默认模式',
    desc: '灵活自决。面对复杂大改动由 Agent 根据通用准则自主决定，常规任务直接处理。',
    detail: '适合日常对话与普通编码任务。不作强制中断与前置门禁，维持轻量灵活体验。',
    icon: <Settings size={14} className="text-accent" />,
  },
  {
    id: 'always_plan',
    title: '强计划确认模式 (Always Plan)',
    badge: '严格安全风控',
    desc: '凡对项目进行较大改动（预计改动 3+ 文件、架构重构、新增功能），必须先生成计划，由您确认后才可实施。',
    detail: '阶段严格解耦：只读调研 → 物理生成计划并落盘 → 强制停步等待人工确认。未获确认前严格禁止调用任何写入或修改工具。',
    icon: <Shield size={14} className="text-purple-400" />,
  },
  {
    id: 'always_proceed',
    title: '自动推进模式 (Always Proceed)',
    badge: '敏捷连续交付',
    desc: '面对较大改动同样必须生成规范计划，但在生成计划后会自动连续编写代码，无需停步等待确认。',
    detail: '兼顾规范与速度：若您在指令中明确说明「先不改动代码 / 仅出方案」，则仅输出方案；否则出具计划后自动无缝实施修改。',
    icon: <Zap size={14} className="text-amber-400" />,
  },
]

function PolicyPane({ value, onChange }: { value: PlanMode; onChange: (v: PlanMode) => void }) {
  return (
    <div className="flex flex-col h-full min-h-0">
      <div className="flex items-center gap-2 mb-3 shrink-0">
        <div className="font-medium text-[14px]">规划与执行策略</div>
        <span className="text-[11px] text-inkdim truncate hidden sm:block">
          控制复杂工程任务中任务方案拟定与代码落地的交互方式
        </span>
      </div>
      <div className="flex-1 min-h-0 overflow-y-auto flex flex-col gap-2.5 pr-1">
        {policyOptions.map((opt) => {
          const selected = value === opt.id
          return (
            <div
              key={opt.id}
              onClick={() => onChange(opt.id)}
              className={`p-3.5 rounded-xl border cursor-pointer transition-all flex flex-col gap-1.5 ${
                selected
                  ? 'border-accent bg-accent/10 ring-1 ring-accent/30'
                  : 'border-edge bg-panel2/40 hover:bg-panel2'
              }`}
            >
              <div className="flex items-center gap-2.5">
                <span className="text-[15px] shrink-0">{opt.icon}</span>
                <span className="text-[13px] font-medium text-ink">{opt.title}</span>
                <span
                  className={`text-[10px] px-2 py-0.5 rounded-full font-medium ${
                    selected ? 'bg-accent/20 text-accent' : 'bg-panel2 text-inkfaint'
                  }`}
                >
                  {opt.badge}
                </span>
                <div className="ml-auto">
                  <div
                    className={`w-4 h-4 rounded-full border flex items-center justify-center transition-colors ${
                      selected ? 'border-accent bg-accent' : 'border-edge bg-panel'
                    }`}
                  >
                    {selected && <div className="w-1.5 h-1.5 rounded-full bg-white" />}
                  </div>
                </div>
              </div>
              <p className="text-[12px] text-ink leading-relaxed sm:pl-6">{opt.desc}</p>
              <p className="text-[11px] text-inkfaint leading-relaxed sm:pl-6">{opt.detail}</p>
            </div>
          )
        })}
      </div>
    </div>
  )
}

// ---------------- 关联项目页（行内表单确认后立即落库，与原型 store 直写一致） ----------------
function LinksPane({
  project,
  onOpenConstraints,
  onPendingChange,
}: {
  project: Project
  onOpenConstraints: () => void
  /** 文本模式存在未应用的改动时上报 true，外壳据此拦截「保存」以免手写内容静默丢失 */
  onPendingChange: (pending: boolean) => void
}) {
  const { projects, projectLinks, addProjectLink, updateProjectLink, deleteProjectLink, loadProjectSettings } =
    useSessions()
  const toast = useUI((s) => s.toast)
  const links = projectLinks.filter((l) => l.projectId === project.id)
  // 行内表单：id 缺省 = 新增，否则为编辑该条
  const [form, setForm] = useState<{ id?: string; path: string; description: string } | null>(null)
  const [browseOpen, setBrowseOpen] = useState(false)
  const pathRef = useRef<HTMLInputElement | null>(null)
  const descRef = useRef<HTMLTextAreaElement | null>(null)

  // ---------------- 视图模式：可视化（默认）/ 文本直编 ----------------
  //
  // 语义说明：两模式编辑的是**同一份数据**（服务端 project_links），差别只在编辑手段。
  // 可视化沿用 Web 端既有风格「行内即落库」；文本模式手写后点「应用文本」按路径做增量同步
  // （命中改、未命中增、缺失删）。这样既不破坏既有契约，也不会出现「界面上有、服务端没有」。
  const [view, setView] = useState<'visual' | 'text'>('visual')
  // 文本草稿。null = 尚未进入文本模式（首次切入时由当前已保存列表序列化播种），
  // 这样文本里手改的内容不会因为别的 state 变化被静默覆盖。
  const [text, setText] = useState<string | null>(null)
  // 「已应用」快照：差异统计的基准。用它而不是实时 store 列表，避免落库异步回写期间
  // 出现「刚点应用、按钮又亮着可再点一次」的重复提交窗口。
  const [applied, setApplied] = useState<{ path: string; description: string }[]>([])
  // 落库进行中（防止连点造成重复增/删请求）
  const [applying, setApplying] = useState(false)
  // applying 的同步镜像：setState 异步，重入判断必须看 ref（见 applyText 注释）
  const applyingRef = useRef(false)

  /** 进入文本模式：用已保存列表播种草稿与差异基准（单一种子来源，保证可预测） */
  const enterTextMode = () => {
    // 可视化模式的编辑只发生在可视化视图内，因此离开文本视图时草稿必然已应用或为空，
    // 这里放心用「服务端列表」重新播种，避免用户带着过期草稿回来把新条目当「删除」提交。
    setText(serializeLinks(links))
    setApplied(links.map((l) => ({ path: l.path, description: l.description })))
    setView('text')
  }

  // 切换项目时清空文本草稿：面板常驻挂载（见外壳注释），不清会把手写内容带到另一个项目上。
  useEffect(() => {
    setText(null)
    setApplied([])
    setForm(null)
    setView('visual')
  }, [project.id])

  // 🚨 数据安全：文本模式草稿若「用户还没动过」（仍等于播种时的基准），必须跟随服务端列表重播种。
  // 否则会出现这种致命时序：打开设置 → 立刻切文本（此时 loadProjectSettings 还没回来，草稿播种为空）
  // → 列表到达 → 文本框仍是空的 → 用户敲一个字点「应用文本」→ 空文本被当成「全部删除」，数据清空。
  useEffect(() => {
    if (view !== 'text' || text === null) return
    if (text !== serializeLinks(applied)) return // 用户已手改过，绝不覆盖
    const fresh = links.map((l) => ({ path: l.path, description: l.description }))
    if (serializeLinks(fresh) === serializeLinks(applied)) return
    setText(serializeLinks(fresh))
    setApplied(fresh)
  }, [links, view, text, applied])

  /** 文本实时解析：任何格式问题都要立刻可见，禁止带着错误落库 */
  const parsed = useMemo(
    () => (text === null ? null : parseLinks(text, { selfPath: project.path })),
    [text, project.path],
  )
  /** 文本 vs 已应用快照的实时差异 */
  const change = useMemo(
    () => (parsed && parsed.ok ? linkChangeSummary(parsed.links, applied) : null),
    [parsed, applied],
  )

  // 上报「文本里有未应用的改动」（含格式错误的情形）：外壳据此拦截「保存」关窗，
  // 否则用户手写但未点「应用文本」的内容会随弹窗关闭静默消失。
  useEffect(() => {
    onPendingChange(view === 'text' && (!!(parsed && !parsed.ok) || !!change?.changed))
  }, [view, parsed, change, onPendingChange])

  /** 应用文本：按路径增量同步到服务端（命中改 / 未命中增 / 缺失删），完成后回读服务端真值 */
  const applyText = async (): Promise<boolean> => {
    // applyingRef 而非 applying 做重入保护：setState 是异步的，连点时闭包里的 applying 仍是旧值，
    // 单靠它会让同一批增/删请求被发两遍（表现为重复条目或删除 404）。
    if (!parsed || !parsed.ok || applyingRef.current) return false
    const plan = planLinkSync(parsed.links, links)
    if (plan.toAdd.length === 0 && plan.toUpdate.length === 0 && plan.toDelete.length === 0) {
      toast('info', '文本与已保存数据一致，无需应用')
      return true
    }
    // 删除是不可逆的（服务端没有软删除回收站）：文本模式最容易「少写一块就当成删除」，
    // 这里必须显式确认，避免误删掉手上没意识到的条目。
    if (plan.toDelete.length > 0) {
      const names = links
        .filter((l) => plan.toDelete.includes(l.id))
        .map((l) => l.path.split(/[\\/]/).filter(Boolean).pop() || l.path)
        .join('、')
      if (!window.confirm(`文本中已不含以下 ${plan.toDelete.length} 个条目，应用后将从服务端移除：\n${names}\n\n继续？`)) return false
    }
    applyingRef.current = true
    setApplying(true)
    try {
      // 先增/改，后删：若中途失败，宁可多留也不要把已存在的条目先删掉造成数据丢失
      await Promise.all([
        ...plan.toAdd.map((a) => addProjectLink(project.id, a.path, a.description)),
        ...plan.toUpdate.map((u) => updateProjectLink(u.id, u.path, u.description)),
      ])
      for (const d of plan.toDelete) await deleteProjectLink(d)
      // 回读服务端真值作为新的差异基准：若拿本地推演当快照，一旦某条请求失败，
      // 界面会显示「已应用」而服务端并没有，属于典型假成功。
      await loadProjectSettings(project.id)
      const fresh = useSessions.getState().projectLinks.filter((l) => l.projectId === project.id)
      setApplied(fresh.map((l) => ({ path: l.path, description: l.description })))
      toast(
        'success',
        `已应用：新增 ${plan.toAdd.length} · 修改 ${plan.toUpdate.length} · 删除 ${plan.toDelete.length}`,
      )
      return true
    } finally {
      applyingRef.current = false
      setApplying(false)
    }
  }

  /** 切回可视化：先拦格式错误，再把未应用的文本改动落库（否则用户手写内容会静默消失） */
  const backToVisual = async () => {
    if (parsed && !parsed.ok) {
      toast('warn', '文本存在格式问题，请先修正再切回可视化')
      return
    }
    // 应用失败或用户在删除确认里点了取消 → 停留在文本模式，绝不静默丢弃手写内容
    if (change?.changed && !(await applyText())) return
    setForm(null)
    setView('visual')
  }

  // 项目目录宿主由**该项目自身的执行面**派生（D3-C F3.1）：不能跟随侧栏当前选中的
  // 工作空间——否则在空间 A 的项目里点「浏览」却列出空间 B 的目录，路径与执行面失真。
  // 项目未绑定空间时 wsOfProject 落回内置服务端空间（与后端 workspace_id=='' 语义一致）。
  const { workspaces } = useSessions()
  const projectWsId = wsOfProject(project)
  const projectWs = workspaces.find((w) => w.id === projectWsId)
  // 🚨 项目声明了归属空间但列表里查不到（设备记录被删/快照未加载）时不能当服务端处理：
  // 那会让用户在服务端选目录、实际写进别的执行面。这里显式降级为「不可浏览」。
  // 唯一例外是内置服务端空间本身（ws-server / 空）：它不依赖设备信息，可安全按 server 处理。
  const isBuiltinServerId = !projectWsId || projectWsId === 'ws-server'
  const dirHost: ProjectDirHostPlan = projectWs
    ? projectDirHost(projectWs)
    : isBuiltinServerId
      ? projectDirHost(null)
      : {
        host: undefined,
        canBrowse: false,
        reason: `该项目的归属工作空间（${projectWsId}）当前不可用，无法确定项目目录归属；请手动填写路径（不会被当成服务端目录）`,
      }
  const wsHostLabel = projectWs?.name ?? (isBuiltinServerId ? '服务端' : projectWsId)

  const startAdd = () => setForm({ path: '', description: '' })

  const commitForm = () => {
    if (!form) return
    // 以 DOM 值为准做兜底，避免受控 state 未同步时丢输入
    const path = (pathRef.current?.value ?? form.path).trim()
    const description = descRef.current?.value ?? form.description
    if (!path) { toast('warn', '请填写关联目录路径'); return }
    if (project.path && normPath(project.path) === normPath(path)) {
      toast('warn', '不能关联项目自身的目录')
      return
    }
    const dup = links.find((l) => normPath(l.path) === normPath(path) && l.id !== form.id)
    if (dup) {
      toast('warn', '该目录已关联')
      return
    }
    if (form.id) void updateProjectLink(form.id, path, description)
    else void addProjectLink(project.id, path, description)
    setForm(null)
    toast('success', form.id ? '关联项目已更新' : '关联项目已添加')
  }

  const remove = (l: { id: string; path: string }) => {
    const name = l.path.split(/[\\/]/).filter(Boolean).pop() || l.path
    if (!window.confirm(`移除对「${name}」的关联？`)) return
    void deleteProjectLink(l.id)
    if (form?.id === l.id) setForm(null)
    toast('success', '关联已移除')
  }

  // 关联目录若对应本工具中的项目且已设约束 → 注入时会带上其自身约束
  const linkedHasConstraints = (path: string) =>
    projects.some((p) => normPath(p.path) === normPath(path) && (p.constraints ?? '').trim().length > 0)

  return (
    <div className="flex flex-col h-full min-h-0">
      {/* 标题行：只有标题 + 说明 + 靠右的模式切换（添加按钮另起一行，对齐老版本） */}
      <div className="flex items-center gap-2 mb-2 shrink-0">
        <div className="font-medium text-[14px]">关联项目</div>
        <span className="text-[11px] text-inkdim truncate hidden sm:block">
          新对话会一并注入关联说明；与本项目约束冲突时，以关联项目为准
        </span>
        {/* 模式切换：可视化（默认，行内表单）/ 文本（直接手写，实时校验）—— 恒靠右 */}
        <div className={`ml-auto ${modeBarCls}`}>
          <button
            className={modeBtnCls(view === 'visual')}
            title="可视化：选目录 + 行内表单撰写说明"
            onClick={() => view === 'visual' || void backToVisual()}
          >
            <List size={12} />
            <span className="hidden sm:inline">可视化</span>
          </button>
          <button
            className={modeBtnCls(view === 'text')}
            title="文本：按「path: 目录」分块直接手写"
            onClick={() => view === 'text' || enterTextMode()}
          >
            <FileCode size={12} />
            <span className="hidden sm:inline">文本</span>
          </button>
        </div>
      </div>

      {view === 'text' ? (
        // ---------------- 文本模式：直接手写，实时校验 + 差异监控 ----------------
        <div className="flex-1 min-h-0 flex flex-col">
          <textarea
            className="flex-1 min-h-[200px] sm:min-h-0 bg-panel2 border border-edge rounded-xl p-3.5 text-[13px] font-mono leading-relaxed outline-none focus:border-accent resize-none text-ink"
            value={text ?? ''}
            spellCheck={false}
            placeholder={LINKS_TEXT_TEMPLATE}
            onChange={(e) => setText(e.target.value)}
          />
          {parsed && !parsed.ok ? (
            <div className="shrink-0 mt-2 border border-err/40 bg-err/10 rounded-lg px-3 py-2 text-[11px] text-err flex flex-col gap-0.5 max-h-24 overflow-y-auto">
              <span className="font-medium">文本格式有问题，修正后才能应用或切回可视化：</span>
              {parsed.issues.map((it, i) => (
                <span key={i}>· {it.message}</span>
              ))}
            </div>
          ) : (
            <div className="shrink-0 mt-2 text-[11px] flex items-center gap-2 flex-wrap">
              <span className="text-ok shrink-0">格式正确</span>
              <span className="text-inkdim shrink-0">识别 {change?.total ?? 0} 个关联项目</span>
              <span className="text-inkfaint shrink-0">·</span>
              {change?.changed ? (
                <span className="flex items-center gap-1.5 shrink-0">
                  <span className="px-1.5 py-0.5 rounded bg-ok/15 text-ok">新增 {change.added}</span>
                  <span className="px-1.5 py-0.5 rounded bg-warn/15 text-warn">修改 {change.updated}</span>
                  <span className="px-1.5 py-0.5 rounded bg-err/15 text-err">删除 {change.removed}</span>
                  <span className="text-ink/80">相对已保存数据 · 待应用</span>
                </span>
              ) : (
                <span className="text-inkdim">与已保存数据一致</span>
              )}
              <Button
                size="sm"
                variant="primary"
                className="ml-auto shrink-0"
                disabled={!change?.changed || applying}
                onClick={() => void applyText()}
              >
                {applying ? '应用中…' : '应用文本'}
              </Button>
            </div>
          )}
          <div className="shrink-0 mt-1 text-[11px] text-inkfaint">
            每块以「path: 目录」开头，其后所有行属于该块说明；「---」仅作视觉分隔。
            目录名、对方项目约束等由服务端按路径实时派生，无需手写。
          </div>
        </div>
      ) : (
        // 可视化分支：添加按钮固定在滚动区之外（列表滚动时按钮不跟着滚走），与老版本一致
        <div className="flex-1 min-h-0 flex flex-col">
          {/* 添加按钮独占一行靠右（参照老版本 harness_mini 的 justify-end 排布） */}
          <div className="shrink-0 flex items-center justify-end mb-2">
            <Button size="sm" variant="soft" onClick={startAdd}>
              <FolderGit2 size={13} />
              添加关联项目
            </Button>
          </div>

          <div className="flex-1 min-h-0 overflow-y-auto flex flex-col gap-2 pr-1">
            {/* 添加 / 编辑表单 */}
            {form && (
              <div className="border border-accent/40 rounded-xl p-3 bg-panel2/40 flex flex-col gap-2 shrink-0">
                <label className="block">
                  <div className="text-[12px] text-inkdim mb-1">关联目录</div>
                  <div className="flex items-center gap-1.5">
                    <input
                      ref={pathRef}
                      className={inputCls}
                      placeholder="点「浏览」选择，或直接粘贴路径"
                      value={form.path}
                      onChange={(e) => setForm({ ...form, path: e.target.value })}
                    />
                    <Button
                      size="sm"
                      variant="soft"
                      className="shrink-0"
                      disabled={!dirHost.canBrowse || !dirHost.host}
                      title={dirHost.canBrowse ? (dirHost.lockNote ?? `在「${wsHostLabel}」中选择目录`) : dirHost.reason}
                      onClick={() => setBrowseOpen(true)}
                    >
                      <FolderSearch size={13} />
                      浏览
                    </Button>
                  </div>
                  <div className="text-[11px] text-inkfaint mt-1">
                    {dirHost.canBrowse ? (dirHost.lockNote ?? `将从当前工作区（${wsHostLabel}）列举目录`) : dirHost.reason}
                  </div>
                </label>
                <label className="block">
                  <div className="text-[12px] text-inkdim mb-1">说明</div>
                  <textarea
                    ref={descRef}
                    className="w-full min-h-[80px] p-2.5 rounded-lg bg-panel2 border border-edge text-[13px] leading-relaxed outline-none focus:border-accent resize-none"
                    placeholder="说明该关联项目：用途、依赖关系、目录约定、注意事项等（Markdown）…"
                    value={form.description}
                    onChange={(e) => setForm({ ...form, description: e.target.value })}
                  />
                </label>
                <div className="flex justify-end gap-2">
                  <Button size="sm" variant="ghost" onClick={() => setForm(null)}>取消</Button>
                  <Button size="sm" variant="primary" onClick={commitForm}>确定</Button>
                </div>
              </div>
            )}

            {/* 当前项目：列表首行，只读 */}
            <div className="border border-edge rounded-xl p-3 bg-panel2/60 shrink-0">
              <div className="flex items-center gap-2">
                <span className="text-[13px] font-medium truncate">{project.name}</span>
                <span className="text-[11px] text-inkdim font-mono truncate flex-1" title={project.path}>
                  {project.path || '未绑定目录'}
                </span>
                <span className="text-[11px] text-inkdim shrink-0 hidden sm:block">当前项目 · 只读</span>
                {(project.constraints ?? '').trim() ? (
                  <button
                    className="text-[11px] text-accent hover:underline shrink-0"
                    title="查看项目约束"
                    onClick={onOpenConstraints}
                  >
                    已设约束
                  </button>
                ) : null}
              </div>
            </div>

            {/* 关联项目条目 */}
            {links.map((l) => (
              <div key={l.id} className="border border-edge rounded-xl p-3 bg-panel2/30 shrink-0">
                <div className="flex items-center gap-2">
                  <Folder size={14} className="text-accent shrink-0" />
                  <span className="text-[13px] font-medium shrink-0">
                    {l.path.split(/[\\/]/).filter(Boolean).pop() || l.path}
                  </span>
                  <span className="text-[11px] text-inkdim font-mono truncate flex-1" title={l.path}>{l.path}</span>
                  {linkedHasConstraints(l.path) && (
                    <span className="text-[11px] text-accent shrink-0 hidden sm:block" title="该目录对应的项目已设置约束，注入时一并带上">
                      已注入该项目约束
                    </span>
                  )}
                  <Button size="sm" variant="ghost" className="shrink-0" onClick={() => setForm({ id: l.id, path: l.path, description: l.description })}>编辑</Button>
                  <Button size="sm" variant="ghost" className="text-err hover:text-err shrink-0" onClick={() => remove(l)}>删除</Button>
                </div>
                {l.description.trim() && (
                  <div className="text-[12px] text-inkdim mt-1.5 whitespace-pre-wrap break-words max-h-20 overflow-y-auto">
                    {l.description}
                  </div>
                )}
              </div>
            ))}

            {links.length === 0 && !form && (
              <div className="flex-1 flex items-center justify-center text-inkfaint text-[13px]">
                暂无关联项目。点击「添加关联项目」并撰写说明，或切到「文本」直接手写
              </div>
            )}
          </div>
        </div>
      )}

      {/* 目录选择器：host 由项目自身执行面严格派生（不可切换宿主），选中即回填路径 */}
      <DirectoryPicker
        open={browseOpen && !!dirHost.host}
        host={dirHost.host ?? 'server'}
        hostLabel={wsHostLabel}
        initialPath={form?.path ?? ''}
        onClose={() => setBrowseOpen(false)}
        onPick={(p) => {
          setForm((f) => (f ? { ...f, path: p } : { path: p, description: '' }))
          setBrowseOpen(false)
        }}
      />
    </div>
  )
}

// ---------------- 审批规则页（原设置弹窗「审批规则」迁入，项目级） ----------------
function ApprovalsPane({ projectId }: { projectId: string }) {
  const { approvalRules, addApprovalRule, removeApprovalRule, projects, setProjectDefaultAccessMode } = useSessions()
  const toast = useUI((s) => s.toast)
  const rules = approvalRules.filter((r) => r.projectId === projectId)
  const project = projects.find((p) => p.id === projectId)
  const [toolName, setToolName] = useState('')
  const [pattern, setPattern] = useState('')
  const toolRef = useRef<HTMLInputElement | null>(null)
  const patternRef = useRef<HTMLInputElement | null>(null)

  const submit = () => {
    // 以 DOM 值为准做兜底，避免受控 state 未同步时丢输入
    const t = (toolRef.current?.value ?? toolName).trim()
    const p = (patternRef.current?.value ?? pattern).trim()
    if (!t || !p) {
      toast('warn', '请填写工具名与路径/命令模式')
      return
    }
    addApprovalRule(projectId, t, p)
    setToolName('')
    setPattern('')
    toast('success', '审批规则已添加')
  }

  return (
    <div className="flex flex-col h-full min-h-0">
      <div className="flex items-center gap-2 mb-2 shrink-0">
        <div className="font-medium text-[14px]">审批规则</div>
        <span className="text-[11px] text-inkdim truncate hidden sm:block">
          该项目下会话的工具放行规则；审批时选「本会话允许」也会自动生成
        </span>
      </div>

      <div className="flex-1 min-h-0 overflow-y-auto flex flex-col gap-3 pr-1">
        {/* 默认控制权限：项目级继承源，只影响此后新建的对话 */}
        <div className="rounded-xl border border-edge bg-panel2/40 p-3 shrink-0">
          <div className="flex items-center justify-between gap-3">
            <div className="min-w-0">
              <div className="font-medium text-[13px]">默认控制权限</div>
              <div className="text-[11px] text-inkfaint mt-0.5">
                仅对**之后在该项目内新建**的对话生效；已有对话各自保留当前设置
              </div>
            </div>
            <div className="flex items-center gap-1 shrink-0">
              {(['confirm', 'full'] as const).map((mode) => {
                const active = (project?.defaultAccessMode ?? 'confirm') === mode
                return (
                  <button
                    key={mode}
                    type="button"
                    onClick={() => {
                      // 成功提示必须等保存结果返回后再弹：否则与失败提示同时出现（用户看到互相矛盾的两条）
                      void setProjectDefaultAccessMode(projectId, mode)
                        .then(() =>
                          toast(
                            'success',
                            mode === 'full' ? '已设为完全访问（仅影响新对话）' : '已设为变更前确认（仅影响新对话）',
                          ),
                        )
                        .catch(() => {
                          /* 失败提示由 store 统一给出，此处不再重复 */
                        })
                    }}
                    className={cn(
                      'px-2.5 py-1 rounded-md text-[12px] border transition-colors',
                      active
                        ? 'bg-sky-500/15 border-sky-400/60 text-sky-300'
                        : 'border-edge text-inkdim hover:text-ink hover:border-inkfaint',
                    )}
                  >
                    {mode === 'full' ? '完全访问' : '变更前确认'}
                  </button>
                )
              })}
            </div>
          </div>
        </div>

        {/* 添加表单 */}
        <div className="rounded-xl border border-edge bg-panel2/40 p-3 flex flex-col sm:flex-row gap-2 shrink-0">
          <input
            ref={toolRef}
            className={`${inputCls} sm:w-48 font-mono`}
            placeholder="工具名，如 run_command"
            value={toolName}
            onChange={(e) => setToolName(e.target.value)}
          />
          <input
            ref={patternRef}
            className={`${inputCls} flex-1 font-mono`}
            placeholder="路径 / 命令模式，如 go test"
            value={pattern}
            onChange={(e) => setPattern(e.target.value)}
            onKeyDown={(e) => { if (e.key === 'Enter') submit() }}
          />
          <Button variant="primary" className="shrink-0" onClick={submit}>添加规则</Button>
        </div>

        {/* 规则列表 */}
        <div className="space-y-1.5">
          {rules.map((r) => (
            <div key={r.id} className="flex items-center gap-2 rounded-lg border border-edge px-2.5 py-2 bg-panel2/30">
              <span className="font-mono text-[12px] text-inkdim shrink-0">{r.toolName}</span>
              <span className="font-mono text-[12px] text-inkfaint flex-1 truncate">{r.pattern}</span>
              <Button size="sm" variant="ghost" onClick={() => removeApprovalRule(r.id)}>删除</Button>
            </div>
          ))}
          {rules.length === 0 && <div className="text-[12px] text-inkfaint">暂无规则（审批时选「本会话允许」会自动生成）</div>}
        </div>

        <div className="rounded-lg border border-edge p-3 text-[12px] text-inkfaint space-y-1 shrink-0">
          <div>· 只读工具自动放行；写入/命令默认需审批；高危命令强制逐次确认</div>
          <div>· 外部插件（MCP/HTTP）默认按 write 风险处理</div>
          <div>· 拒绝原因会作为工具结果回传模型</div>
        </div>
      </div>
    </div>
  )
}

// ---------------- 数据权限页：数据范围 × 拒绝/询问/允许 ----------------
const MODE_ACTIVE_CLS: Record<DataScopeMode, string> = {
  deny: 'border-err/45 bg-err/10 text-err font-medium',
  ask: 'border-warn/45 bg-warn/10 text-warn font-medium',
  allow: 'border-ok/45 bg-ok/10 text-ok font-medium',
}

function DataScopePane({ projectId }: { projectId: string }) {
  const { dataGrants, setDataScope } = useSessions()
  const toast = useUI((s) => s.toast)

  const modeOf = (scope: DataScope): DataScopeMode =>
    dataGrants.find((g) => g.projectId === projectId && g.scope === scope)?.mode ?? 'ask'

  return (
    <div className="flex flex-col h-full min-h-0">
      <div className="flex items-center gap-2 mb-2 shrink-0">
        <div className="font-semibold text-[14px] text-ink">数据权限</div>
        <span className="text-[11px] text-inkdim truncate hidden sm:block">
          独立于工具审批：控制 Agent 能触达哪些数据，越界一律进入审批闸门
        </span>
      </div>

      <div className="flex-1 min-h-0 overflow-y-auto pr-1 flex flex-col gap-2">
        {DATA_SCOPES.map((s) => {
          const mode = modeOf(s.key)
          return (
            <div key={s.key} className="rounded-xl border border-edge bg-panel2/30 p-2.5">
              <div className="flex items-start gap-2">
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-1.5 flex-wrap">
                    <span className="text-[13px] font-medium text-ink">{s.label}</span>
                    <code className="font-mono text-[10px] text-inkfaint bg-panel2 px-1 py-0.5 rounded border border-edge/70">
                      {s.key}
                    </code>
                  </div>
                  <div className="text-[11px] text-inkfaint mt-0.5 leading-relaxed">{s.hint}</div>
                  <div className="text-[11px] text-inkfaint/85 mt-0.5 font-mono truncate" title={s.example}>
                    {s.example}
                  </div>
                </div>
              </div>

              <div className="mt-2 flex gap-1">
                {DATA_MODE_META.map((m) => {
                  const active = mode === m.key
                  return (
                    <button
                      key={m.key}
                      className={cn(
                        'flex-1 rounded-lg border px-2 py-1 text-[11px] transition-all duration-150',
                        active
                          ? MODE_ACTIVE_CLS[m.key]
                          : 'border-edge bg-panel text-inkfaint hover:text-ink hover:border-edge2',
                      )}
                      title={m.desc}
                      onClick={() => {
                        setDataScope(projectId, s.key, m.key)
                        toast('success', `「${s.label}」策略已更新为「${m.label}」`)
                      }}
                    >
                      {m.label}
                    </button>
                  )
                })}
              </div>
            </div>
          )
        })}

        <div className="rounded-lg border border-edge p-2.5 text-[11px] text-inkfaint space-y-1 shrink-0">
          <div>· 工具审批管「能不能执行动作」，数据权限管「这次能触达哪些数据」</div>
          <div>· 「询问」= 每次触达弹审批条；「允许」= 自动放行并记审计日志；「拒绝」= 直接回传失败</div>
          <div>· 审批时选「本项目允许」会自动把对应范围置为「允许」，可在本页回收</div>
          {/* 0014 起策略已落服务端，刷新/换端/重启均保留，故不再有「未持久化」提示 */}
          <div>· 本页策略已保存到服务端，刷新页面或换设备后依然生效</div>
        </div>
      </div>
    </div>
  )
}

// ---------------- 弹窗外壳：左侧菜单 + 右侧内容 + 统一操作条（对齐桌面端） ----------------
export function ProjectModal({ project, onClose }: { project: Project | null; onClose: () => void }) {
  const { setProjectConstraints, setProjectPlanMode, loadProjectSettings } = useSessions()
  const toast = useUI((s) => s.toast)
  const [tab, setTab] = useState<Tab>('constraints')
  // 草稿：约束文本 + 计划模式；打开时装载，「应用 / 保存」时统一落服务端（关联项目 / 审批规则为行内即时提交）
  const [constraints, setConstraints] = useState('')
  const [planMode, setPlanMode] = useState<PlanMode>('standard')
  // 关联项目「文本」模式里是否有未应用的改动（由 LinksPane 上报）：
  // 保存 = 关窗，若不拦，用户手写完但没点「应用文本」的内容会随关窗静默消失。
  const [linksPending, setLinksPending] = useState(false)

  // 打开（或切换项目）时重置页面与草稿
  useEffect(() => {
    if (!project) return
    setTab('constraints')
    setConstraints(project.constraints ?? '')
    setPlanMode(project.planMode ?? 'standard')
    // 0014：关联项目 + 数据权限改为服务端持久化，打开设置时按项目拉取一次
    // （首屏不批量拉，避免为 N 个项目发 2N 个请求）。
    void loadProjectSettings(project.id)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [project?.id])

  if (!project) return null
  const dirty =
    constraints !== (project.constraints ?? '') ||
    planMode !== (project.planMode ?? 'standard')

  // 应用：把草稿统一写入服务端（约束 + 计划模式），不关闭窗口
  const apply = () => {
    if (constraints !== (project.constraints ?? '')) void setProjectConstraints(project.id, constraints)
    if (planMode !== (project.planMode ?? 'standard')) void setProjectPlanMode(project.id, planMode)
    toast('success', '项目设置已应用')
  }

  // 保存：保存数据并关闭窗口
  const save = () => {
    // 关联项目文本模式还有未应用的改动时不许直接关窗（见 linksPending 注释）
    if (linksPending) {
      toast('warn', '「关联项目」文本还有未应用的改动，请先点「应用文本」或修正格式')
      setTab('links')
      return
    }
    if (dirty) apply()
    onClose()
  }

  return (
    <Modal
      open
      onClose={onClose}
      title={
        <span className="flex items-center gap-2 min-w-0">
          <span className="shrink-0">项目设置</span>
          <span className="text-[13px] text-inkdim font-normal truncate">
            · {project.name}（{project.path || '未绑定目录'}）
          </span>
        </span>
      }
      width="max-w-4xl"
      height="h-[min(600px,92dvh)] sm:h-[min(600px,86dvh)]"
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>取消</Button>
          <Button variant="outline" disabled={!dirty} onClick={apply}>应用</Button>
          <Button variant="primary" onClick={save}>保存</Button>
        </>
      }
    >
      <div className="flex flex-col sm:flex-row h-full min-h-0">
        <div className="sm:w-44 border-b sm:border-b-0 sm:border-r border-edge/80 p-2.5 shrink-0 flex flex-col bg-panel2/20">
          <Tabs
            items={[
              { key: 'constraints', label: <span className="flex items-center gap-2"><FileText size={13} className="text-accent" /><span>项目约束</span></span> },
              { key: 'policy', label: <span className="flex items-center gap-2"><Shield size={13} className="text-purple-400" /><span>规划与执行</span></span> },
              { key: 'links', label: <span className="flex items-center gap-2"><FolderGit2 size={13} className="text-emerald-400" /><span>关联项目</span></span> },
              { key: 'approvals', label: <span className="flex items-center gap-2"><ShieldAlert size={13} className="text-warn" /><span>审批规则</span></span> },
              { key: 'data', label: <span className="flex items-center gap-2"><Database size={13} className="text-sky-400" /><span>数据权限</span></span> },
            ]}
            value={tab}
            onChange={(v) => setTab(v as Tab)}
            className="sm:flex-col sm:items-stretch"
          />
        </div>

        <div className="flex-1 p-3 sm:p-4 min-w-0 min-h-0">
          {/* 各页常驻挂载（仅隐藏）：切 tab 不卸载，避免关联项目「文本」页里尚未通过解析的
              手写内容随卸载静默消失（与老版本 harness_mini 同一约束）。 */}
          <div className={tab === 'constraints' ? 'h-full min-h-0' : 'hidden'}>
            <ConstraintsPane value={constraints} onChange={setConstraints} />
          </div>
          <div className={tab === 'policy' ? 'h-full min-h-0' : 'hidden'}>
            <PolicyPane value={planMode} onChange={setPlanMode} />
          </div>
          <div className={tab === 'links' ? 'h-full min-h-0' : 'hidden'}>
            <LinksPane
              project={project}
              onOpenConstraints={() => setTab('constraints')}
              onPendingChange={setLinksPending}
            />
          </div>
          <div className={tab === 'approvals' ? 'h-full min-h-0' : 'hidden'}>
            <ApprovalsPane projectId={project.id} />
          </div>
          <div className={tab === 'data' ? 'h-full min-h-0' : 'hidden'}>
            <DataScopePane projectId={project.id} />
          </div>
        </div>
      </div>
    </Modal>
  )
}
