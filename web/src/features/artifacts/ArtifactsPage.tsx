import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  AlertTriangle, Boxes, Check, ChevronDown, ChevronRight, CircleAlert, Download, Inbox,
  MonitorSmartphone, Package, RefreshCw, ShieldAlert, Wrench,
} from 'lucide-react'
import { useUI } from '../../stores/uiStore'
import { useSessions } from '../../stores/sessionStore'
import { useDevices } from '../../stores/deviceStore'
import { ApiError, api } from '../../lib/api'
import type { ArtifactItemDTO, ArtifactsResponseDTO } from '../../lib/apiTypes'
import { Badge, Button, Empty, Modal, cn } from '../../components/ui'

/**
 * 制品管理（工具分发 P1 发布侧的 Web 消费方）。
 *
 * 数据来源（后端契约，本组件不猜字段、不自创端点）：
 *   - GET /api/v1/artifacts?kind=&device_id=   制品目录 + 可选设备差量结论
 *   - GET /api/v1/artifacts/{id}/download      下载描述（本轮 placeholder=true 占位地址）
 *
 * 三条铁律：
 *   1. 差量结论只信服务端：`action` / `action_known` / `reason` 全部原样展示，
 *      **前端绝不自算版本比较**（`checked=false` 或 `action_known=false` 时一律显示「未按设备判定」）。
 *   2. 失败必须真实报错：任何请求失败都落到错误面板（含 code / message / trace_id），
 *      **不 mock、不静默回落空列表**——空列表只表示「服务端确实没有制品」。
 *   3. 没有端点就不做假按钮：后端当前**没有**制品安装触发端点（router.go 中
 *      /api/v1/artifacts 只有两个 GET），安装按钮一律置灰并标注「待服务端安装端点就绪」。
 */

/* ---------------- 三态：错误分档 ---------------- */

interface ArtifactErrorInfo {
  /** 原始 code（用于分档与展示） */
  code: string
  /** 后端 message（原样，不臆造原因） */
  message: string
  traceId: string
  /** 分档标题 */
  title: string
  /** 分档建议（仅在能给出确定建议时展示） */
  hint?: string
}

function toErrorInfo(e: unknown): ArtifactErrorInfo {
  if (e instanceof ApiError) {
    const code = e.code || 'http_error'
    // 分档依据：apperr 码 → 界面话术（与 FsErrorHint 同思路：只做映射，不做判定）
    if (code === 'unavailable' || e.status === 503) {
      return {
        code, message: e.message, traceId: e.traceId,
        title: '制品目录未接线',
        hint: '服务端未装配制品目录子系统（ArtifactCatalog）。需服务端开启该能力后重试，重试无效不必连点。',
      }
    }
    if (code === 'device.not_found' || e.status === 404) {
      return {
        code, message: e.message, traceId: e.traceId,
        title: '设备不存在或已吊销',
        hint: '该设备可能刚被解绑。切到「不按设备判定」可查看纯目录（无差量结论）。',
      }
    }
    if (code === 'unauthorized' || e.status === 401) {
      return { code, message: e.message, traceId: e.traceId, title: '未登录或登录已过期' }
    }
    if (code === 'forbidden' || e.status === 403) {
      return { code, message: e.message, traceId: e.traceId, title: '无权访问制品目录' }
    }
    return { code, message: e.message, traceId: e.traceId, title: '读取制品目录失败' }
  }
  return {
    code: 'network',
    message: e instanceof Error ? e.message : '未知错误',
    traceId: '',
    title: '网络请求失败',
  }
}

function ErrorPanel({ info, onRetry }: { info: ArtifactErrorInfo; onRetry: () => void }) {
  return (
    <div className="rounded-xl border border-err/30 bg-err/[0.07] p-3.5">
      <div className="flex items-start gap-2.5">
        <ShieldAlert size={16} className="text-err shrink-0 mt-0.5" />
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2 flex-wrap">
            <span className="text-[13px] font-medium text-ink">{info.title}</span>
            <Badge tone="red">{info.code}</Badge>
          </div>
          <div className="mt-1 text-[12px] text-inkdim leading-relaxed break-words">{info.message}</div>
          {info.hint && (
            <div className="mt-1.5 text-[11px] text-inkfaint leading-relaxed">{info.hint}</div>
          )}
          {info.traceId && (
            <div className="mt-1.5 font-mono text-[10px] text-inkfaint break-all">trace_id: {info.traceId}</div>
          )}
          <div className="mt-2.5">
            <Button size="sm" variant="outline" onClick={onRetry} className="gap-1.5">
              <RefreshCw size={12} />
              <span>重试</span>
            </Button>
          </div>
        </div>
      </div>
    </div>
  )
}

/* ---------------- 展示用映射（只做文案映射，不做任何判定） ---------------- */

const KIND_LABEL: Record<string, string> = {
  builtin: '内置', mcp: 'MCP', http: 'HTTP', package: '工具包', wasm: 'WASM',
}

const KIND_TONE: Record<string, 'green' | 'blue' | 'purple' | 'cyan' | 'gray'> = {
  builtin: 'green', mcp: 'blue', http: 'cyan', package: 'purple', wasm: 'gray',
}

const RISK_TONE: Record<string, 'green' | 'yellow' | 'red' | 'gray'> = {
  readonly: 'green', write: 'yellow', command: 'red',
}

const RISK_LABEL: Record<string, string> = {
  readonly: '只读', write: '写入', command: '命令',
}

/** 服务端差量动作的展示映射。action 为空 / action_known=false 时走「未知」档，绝不默认成「已是最新」。 */
function ActionChip({ item }: { item: ArtifactItemDTO }) {
  if (!item.action_known || !item.action) {
    return (
      <span className="inline-flex items-center gap-1 text-[11px] text-inkfaint" title="未传入 device_id，服务端未做差量判定">
        <CircleAlert size={11} />
        <span>未按设备判定</span>
      </span>
    )
  }
  switch (item.action) {
    case 'install':
      return <Badge tone="blue">待安装</Badge>
    case 'upgrade':
      return <Badge tone="yellow">可更新</Badge>
    case 'skip':
      return <Badge tone="green">已是最新</Badge>
    case 'blocked':
      return <Badge tone="red">不可安装</Badge>
    default:
      // 未知动作码：原样透出服务端的值，不做降级猜测
      return <Badge tone="gray">{item.action}</Badge>
  }
}

/* ---------------- 主组件 ---------------- */

type LoadState = 'idle' | 'loading' | 'ready' | 'error'

interface ArtifactGroup {
  kind: string
  name: string
  /** 版本按**服务端返回顺序**保留（前端不排序、不做版本比较） */
  versions: ArtifactItemDTO[]
}

/** 按 (kind, name) 归组，用于「多版本展示」。 */
function groupArtifacts(items: ArtifactItemDTO[]): ArtifactGroup[] {
  const map = new Map<string, ArtifactGroup>()
  for (const it of items) {
    const key = `${it.kind}\u0000${it.name}`
    const g = map.get(key)
    if (g) g.versions.push(it)
    else map.set(key, { kind: it.kind, name: it.name, versions: [it] })
  }
  return [...map.values()]
}

export function ArtifactsModal() {
  const { artifactsOpen, setArtifacts, toast } = useUI()
  const { devices, loadDevices, loading: devicesLoading } = useDevices()
  // 当前工作空间绑定的设备：打开弹窗即对齐「我正在哪个端上干活」（与插件市场同口径）
  const workspaces = useSessions((s) => s.workspaces)
  const activeWorkspaceId = useSessions((s) => s.activeWorkspaceId)
  const activeDeviceId = workspaces.find((w) => w.id === activeWorkspaceId)?.deviceId ?? ''

  /** '' = 不按设备判定（服务端 checked=false，不做任何差量猜测） */
  const [deviceId, setDeviceId] = useState('')
  const [kind, setKind] = useState('')
  const [state, setState] = useState<LoadState>('idle')
  const [resp, setResp] = useState<ArtifactsResponseDTO | null>(null)
  const [error, setError] = useState<ArtifactErrorInfo | null>(null)
  /** 正在取下载描述的制品 id（按钮 loading 态） */
  const [downloading, setDownloading] = useState('')
  /** 展开的制品组（默认全展开：版本数通常很小） */
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>({})
  /** 是否已做过一次「自动对齐当前工作空间设备」（每次打开只做一次） */
  const autoPicked = useRef(false)
  /** 列表请求序号（丢弃过期响应，防止慢请求覆盖新结果） */
  const reqSeq = useRef(0)

  const load = useCallback(async (targetDevice: string, targetKind: string) => {
    // 请求序号：打开弹窗时「先无设备、后自动对齐设备」会连发两次请求，
    // 慢的那次若后到就会覆盖新结果（用户看到「明明选了设备却显示未判定」）。
    // 只接受最新一次响应，旧响应直接丢弃。
    const seq = ++reqSeq.current
    setState('loading')
    setError(null)
    try {
      const res = await api.listArtifacts({
        kind: targetKind || undefined,
        deviceId: targetDevice || undefined,
      })
      if (seq !== reqSeq.current) return
      setResp(res)
      setState('ready')
    } catch (e) {
      if (seq !== reqSeq.current) return
      // 🚨 不静默回落：失败即错误面板，items 清空避免展示上一次的陈旧数据冒充本次结果
      setResp(null)
      setError(toErrorInfo(e))
      setState('error')
    }
  }, [])

  // 打开时：先拉设备清单（设备选择器需要），并把判定目标对齐到当前工作空间设备
  useEffect(() => {
    if (!artifactsOpen) return
    void loadDevices()
  }, [artifactsOpen, loadDevices])

  useEffect(() => {
    if (!artifactsOpen) return
    // 仅自动定位**一次**：用户手动切到「不按设备判定」后，本 effect 依赖里 deviceId 变空，
    // 若再判断一次就会把用户的选择覆盖回去（表现为「切不过去」）。
    if (autoPicked.current) return
    if (!activeDeviceId) return
    if (!devices.some((d) => d.id === activeDeviceId)) return
    autoPicked.current = true
    setDeviceId(activeDeviceId)
  }, [artifactsOpen, activeDeviceId, devices])

  useEffect(() => {
    if (!artifactsOpen) return
    void load(deviceId, kind)
  }, [artifactsOpen, deviceId, kind, load])

  // 关闭即重置（下次打开重新拉取真值并重新对齐设备）
  useEffect(() => {
    if (artifactsOpen) return
    autoPicked.current = false
    setError(null)
    setState('idle')
    setResp(null)
  }, [artifactsOpen])

  const items = resp?.items ?? []
  const groups = useMemo(() => groupArtifacts(items), [items])
  /** 有差量结论的条目（checked 为真时才谈「可更新」） */
  const checked = Boolean(resp?.checked)
  const needAction = checked ? items.filter((i) => i.action_known && i.action && i.action !== 'skip') : []

  /**
   * 下载：先取服务端下载描述，再决定能不能真下。
   *
   * 服务端本轮 `placeholder=true`（真实制品存储未接入，url 指向未注册路由）：
   * 必须明确告知「暂不可下载」，绝不能把注定 404 的地址丢给浏览器。
   */
  const onDownload = async (item: ArtifactItemDTO) => {
    setDownloading(item.id)
    try {
      const desc = await api.getArtifactDownload(item.id)
      if (desc.placeholder) {
        toast('info', `「${desc.name} ${desc.version}」暂不可下载：服务端返回的是占位地址（真实制品存储待接入）`)
        return
      }
      await api.downloadArtifactFromUrl(desc.url, `${desc.name}-${desc.version || 'artifact'}.bin`)
      toast('success', `已开始下载 ${desc.name} ${desc.version}`)
    } catch (e) {
      const info = toErrorInfo(e)
      toast('error', `下载失败：${info.message}`)
    } finally {
      setDownloading('')
    }
  }

  const kindOptions = useMemo(() => {
    const seen = new Set<string>()
    for (const it of items) if (it.kind) seen.add(it.kind)
    // 目录里出现过的 kind 才作为筛选项（不凭空列出后端词汇表外的值）
    return [...seen].sort()
  }, [items])

  return (
    <Modal
      open={artifactsOpen}
      onClose={() => setArtifacts(false)}
      title={
        <span className="flex items-center gap-2">
          <Boxes size={15} className="text-accent" />
          <span>制品管理</span>
          <Badge tone="blue">可发布制品 · 设备占用</Badge>
        </span>
      }
      width="max-w-3xl"
      height="h-[min(720px,92dvh)] sm:h-[min(720px,86dvh)]"
    >
      <div className="flex flex-col h-full min-h-0">
        {/* 固定头：判定目标 + 说明（不随列表滚动） */}
        <div className="shrink-0 border-b border-edge/60 bg-panel2/30 px-4 pt-2.5 pb-2">
          <div className="flex items-center gap-2 flex-wrap">
            <span className="text-[12px] font-semibold text-ink">差量判定目标</span>
            <select
              value={deviceId}
              onChange={(e) => setDeviceId(e.target.value)}
              className="h-7 rounded-lg bg-panel2 border border-edge px-2 text-[12px] text-ink outline-none focus:border-accent"
              title="选择设备后由服务端标注 install / upgrade / skip / blocked"
            >
              <option value="">不按设备判定（仅目录）</option>
              {devices.map((d) => (
                <option key={d.id} value={d.id}>
                  {d.name}
                  {d.platform ? `（${d.platform}）` : ''}
                </option>
              ))}
            </select>
            {/* 没有已配对设备时如实说明，而不是让用户对着只有一个选项的下拉猜 */}
            {!devicesLoading && devices.length === 0 && (
              <span className="text-[11px] text-inkfaint">尚无已配对设备，只能查看纯目录</span>
            )}
            {devicesLoading && <span className="text-[11px] text-inkfaint">正在读取设备清单…</span>}
            <Button
              size="sm"
              variant="ghost"
              className="gap-1.5"
              disabled={state === 'loading'}
              onClick={() => void load(deviceId, kind)}
              title="重新向服务端拉取目录与差量结论"
            >
              <RefreshCw size={12} className={cn(state === 'loading' && 'animate-spin')} />
              <span>刷新</span>
            </Button>
          </div>

          <div className="mt-1.5 text-[11px] text-inkfaint leading-relaxed">
            {checked
              ? '差量结论（待安装 / 可更新 / 已是最新 / 不可安装）由服务端按该设备已装投影判定，界面只做展示。'
              : '未选择设备：服务端不会给出任何差量结论（不猜测版本高低）。'}
          </div>

          {kindOptions.length > 1 && (
            <div className="mt-2 flex items-center gap-1.5 flex-wrap">
              <button
                onClick={() => setKind('')}
                className={cn(
                  'px-2 py-0.5 rounded-md text-[11px] border transition-colors',
                  kind === '' ? 'border-accent/40 bg-accent/10 text-accent' : 'border-edge bg-panel2 text-inkdim hover:text-ink',
                )}
              >
                全部
              </button>
              {kindOptions.map((k) => (
                <button
                  key={k}
                  onClick={() => setKind(k)}
                  className={cn(
                    'px-2 py-0.5 rounded-md text-[11px] border transition-colors',
                    kind === k ? 'border-accent/40 bg-accent/10 text-accent' : 'border-edge bg-panel2 text-inkdim hover:text-ink',
                  )}
                >
                  {KIND_LABEL[k] ?? k}
                </button>
              ))}
            </div>
          )}
        </div>

        <div className="flex-1 min-h-0 overflow-y-auto p-4 space-y-4">
          {/* ① 加载中 */}
          {state === 'loading' && (
            <div className="flex items-center justify-center gap-2 py-10 text-[12px] text-inkfaint">
              <RefreshCw size={14} className="animate-spin" />
              <span>正在从服务端读取制品目录…</span>
            </div>
          )}

          {/* ② 错误（分档 + 原始 message + trace_id） */}
          {state === 'error' && error && (
            <ErrorPanel info={error} onRetry={() => void load(deviceId, kind)} />
          )}

          {/* ③ 就绪 */}
          {state === 'ready' && (
            <>
              {/* ---- 区块 1：可更新项（服务端差量结论，前端不自算） ---- */}
              {checked && (
                <section>
                  <SectionTitle
                    icon={<AlertTriangle size={13} className="text-warn" />}
                    title="可更新项"
                    count={needAction.length}
                    note="服务端差量结论：待安装 / 可更新 / 不可安装（blocked）"
                  />
                  {needAction.length === 0 ? (
                    <div className="rounded-xl border border-edge/70 bg-panel2/30 px-3 py-2.5 text-[12px] text-inkfaint flex items-center gap-1.5">
                      <Check size={13} className="text-ok" />
                      <span>该设备没有待执行的制品动作（全部已是最新或目录为空）</span>
                    </div>
                  ) : (
                    <div className="space-y-1.5">
                      {needAction.map((it) => (
                        <div
                          key={it.id}
                          className="rounded-xl border border-edge bg-panel2/40 px-3 py-2 flex items-center gap-2 flex-wrap"
                        >
                          <ActionChip item={it} />
                          <span className="text-[12.5px] font-medium text-ink truncate">{it.name}</span>
                          <span className="font-mono text-[11px] text-inkfaint">v{it.version}</span>
                          <span className="flex-1" />
                          {/* 服务端的可读理由（如「版本不一致：已装 v1.1.0 → 目标 v1.2.0」） */}
                          <span className="text-[11px] text-inkdim">{it.reason ?? ''}</span>
                        </div>
                      ))}
                    </div>
                  )}
                </section>
              )}

              {/* ---- 区块 2：制品列表（多版本） ---- */}
              <section>
                <SectionTitle
                  icon={<Package size={13} className="text-accent" />}
                  title="制品列表"
                  count={items.length}
                  note={`${groups.length} 项制品 / ${items.length} 个版本`}
                />
                {items.length === 0 ? (
                  <Empty
                    icon={<Inbox size={22} className="text-inkfaint" />}
                    title={kind ? '该类型下没有制品' : '暂无可发布制品'}
                    hint={
                      kind
                        ? '当前 kind 筛选下无结果。切换到「全部」查看完整目录。'
                        : '服务端制品目录为空（artifacts 表无数据）。这不是加载失败——接口已成功返回空列表。'
                    }
                    action={
                      kind ? (
                        <Button size="sm" variant="outline" onClick={() => setKind('')}>
                          查看全部
                        </Button>
                      ) : undefined
                    }
                  />
                ) : (
                  <div className="space-y-2">
                    {groups.map((g) => {
                      const key = `${g.kind}/${g.name}`
                      const isCollapsed = Boolean(collapsed[key])
                      const head = g.versions[0]
                      return (
                        <div key={key} className="rounded-xl border border-edge bg-panel overflow-hidden">
                          <div className="flex items-center gap-2 px-3 py-2 bg-panel2/40">
                            <button
                              className="text-inkfaint hover:text-ink shrink-0"
                              title={isCollapsed ? '展开版本' : '折叠版本'}
                              onClick={() => setCollapsed((c) => ({ ...c, [key]: !isCollapsed }))}
                            >
                              {isCollapsed ? <ChevronRight size={13} /> : <ChevronDown size={13} />}
                            </button>
                            <Badge tone={KIND_TONE[g.kind] ?? 'gray'}>{KIND_LABEL[g.kind] ?? g.kind}</Badge>
                            <span className="text-[13px] font-medium text-ink truncate">{g.name}</span>
                            <span className="font-mono text-[11px] text-inkfaint">
                              {g.versions.length > 1 ? `${g.versions.length} 个版本` : `v${head.version}`}
                            </span>
                            <span className="flex-1" />
                            {head.install_mode && (
                              <span className="text-[11px] text-inkdim hidden sm:inline">{head.install_mode}</span>
                            )}
                          </div>

                          {!isCollapsed && (
                            <div className="divide-y divide-edge/60">
                              {g.versions.map((it) => (
                                <div key={it.id} className="px-3 py-2 flex items-center gap-2 flex-wrap">
                                  <span className="font-mono text-[12px] text-ink w-[86px] shrink-0">v{it.version}</span>
                                  <Badge tone={RISK_TONE[it.risk] ?? 'gray'}>
                                    {RISK_LABEL[it.risk] ?? it.risk}
                                  </Badge>
                                  {it.origin && (
                                    <span className="text-[11px] text-inkfaint" title="制品来源">
                                      {it.origin === 'builtin' ? '随程序发布' : it.origin === 'market' ? '市场包' : it.origin === 'extension' ? '拓展生成' : it.origin}
                                    </span>
                                  )}
                                  {it.min_host_version && (
                                    <span className="text-[11px] text-inkfaint">需宿主 ≥ {it.min_host_version}</span>
                                  )}
                                  {it.deps && it.deps.length > 0 && (
                                    <span className="text-[11px] text-inkfaint truncate" title={it.deps.join(', ')}>
                                      依赖 {it.deps.join(', ')}
                                    </span>
                                  )}
                                  <span className="flex-1" />
                                  <ActionChip item={it} />
                                  {it.reason && (
                                    <span className="text-[11px] text-inkdim max-w-[220px] truncate" title={it.reason}>
                                      {it.reason}
                                    </span>
                                  )}
                                  <Button
                                    size="sm"
                                    variant="ghost"
                                    className="gap-1.5"
                                    disabled={downloading === it.id}
                                    title="先向服务端取下载描述；若为占位地址会明确提示暂不可下载"
                                    onClick={() => void onDownload(it)}
                                  >
                                    <Download size={12} />
                                    <span>{downloading === it.id ? '获取中…' : '下载'}</span>
                                  </Button>
                                  {/* 🚨 后端无安装触发端点：按钮置灰 + 明确标注，绝不渲染点了没反应的假按钮 */}
                                  <Button
                                    size="sm"
                                    variant="ghost"
                                    disabled
                                    title="服务端尚未提供制品安装触发端点（/api/v1/artifacts 当前只有目录与下载描述两个 GET）"
                                  >
                                    <Wrench size={12} />
                                    <span>待服务端安装端点就绪</span>
                                  </Button>
                                </div>
                              ))}
                            </div>
                          )}
                        </div>
                      )
                    })}
                  </div>
                )}
              </section>

              {/* ---- 页脚说明：把「能做 / 不能做」一次讲清，避免用户误以为功能残缺 ---- */}
              <div className="rounded-xl border border-edge/70 bg-panel2/30 px-3 py-2.5 text-[11px] text-inkfaint leading-relaxed">
                <div className="font-medium text-inkdim mb-1">说明</div>
                <div>· 目录与差量结论均来自服务端 `GET /api/v1/artifacts`；界面不缓存、不推算版本。</div>
                <div>· 下载走 `GET /api/v1/artifacts/{'{id}'}/download`：本轮服务端返回占位地址（真实制品存储待接入），点击会明确提示「暂不可下载」。</div>
                <div>· 安装触发端点尚未实现，故安装按钮统一置灰；设备侧实际安装请走「插件市场」中该端已支持的能力链路。</div>
                <div className="mt-1 inline-flex items-center gap-1">
                  <MonitorSmartphone size={11} />
                  <span>当前判定目标：{deviceId ? (devices.find((d) => d.id === deviceId)?.name ?? deviceId) : '未选择（仅目录）'}</span>
                </div>
              </div>
            </>
          )}
        </div>
      </div>
    </Modal>
  )
}

function SectionTitle({ icon, title, count, note }: {
  icon: React.ReactNode
  title: string
  count: number
  note?: string
}) {
  return (
    <div className="flex items-center gap-1.5 mb-1.5">
      {icon}
      <span className="text-[12.5px] font-semibold text-ink">{title}</span>
      <span className="font-mono text-[10px] text-inkfaint">({count})</span>
      {note && <span className="text-[11px] text-inkfaint truncate">· {note}</span>}
    </div>
  )
}
