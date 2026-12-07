import { ApiError } from './api'
import { API_PATHS } from './apiTypes'
import type { Workspace } from '../types'

/**
 * 工作区宿主（WorkspaceHost）抽象 —— 目录选择能力的**唯一入口**。
 *
 * 契约见 docs/工作区宿主与目录选择对接约定.md：
 *  - 目录能力不按「窗口形态（浏览器/桌面/移动）」划分，而归属「在启动中的宿主」；
 *  - host = "server"（服务端本地） | "device:<id>"（某个在线客户端）；
 *  - 前端目录选择器只依赖本抽象，因此**浏览器端与客户端走同一条流程**。
 *
 * 当前进度（L1）：server 宿主本地列举 + device 宿主经 `fs.list` 帧派发。
 * 设备侧能力不再由前端猜测，而是由服务端给出**确定性**结论：
 *  - `fs.host_timeout`：端侧 3 秒无应答，**可重试**（可能只是设备繁忙）；
 *  - `fs.host_unsupported`：端侧未申报能力 / 未实现目录列举，**不可重试**。
 * UI 只需按 code 分档提示，退路始终保留「手动填写路径」。
 */

export type HostID = 'server' | `device:${string}`

/**
 * 目录列举相关错误码（服务端 `apperr` 的字符串 code，原样透传到前端）。
 *
 * 🚨 分档责任在服务端，前端**不做**次数统计与启发式探测：
 * 服务端对同一设备「首次超时」回 `fs.host_timeout`，「连续 ≥2 次超时且从未收到
 * 端侧任何应答」才升级为 `fs.host_unsupported`（见 internal/api/fs_handler.go
 * 与 internal/device/pathquery.go 的 classifyPathQueryFailure）。
 */
export type FsErrorCode =
  | 'fs.host_offline'
  | 'fs.host_timeout'
  | 'fs.host_unsupported'
  // 调用被主动中断（用户取消 / 设备离线自动中断）。与 fs.host_timeout **语义相反**：
  // 前者是「已确定不做」，重试必然再次失败；后者是「设备太慢，可重试一次」。
  // 服务端在 device/workspace_proxy.go 的 ctx.Done() 分支按 ctx.Err() 分档下发。
  | 'fs.invoke_cancelled'
  | 'fs.path_denied'
  | 'fs.path_not_found'

/**
 * 该错误码是否值得用户再点一次「重试」（**仅**超时首次档）。
 *
 * 🚨 白名单式判定，勿扩大（2026-12 实测缺陷）：`fs.invoke_cancelled` 表示对话已被
 * 取消或设备已离线，重试同一请求必然再次失败——若把它加进来，UI 会渲染「重试一次」
 * 按钮诱导用户对必然失败的请求反复点击。这与 `fs.host_unsupported` 同理。
 */
export function isRetryableFsError(code: string): boolean {
  return code === 'fs.host_timeout'
}

/** 一个目录项（只含目录名与宿主本地绝对路径，不含任何文件元数据） */
export interface DirEntry {
  name: string
  path: string
}

/** 一次目录列举结果 */
export interface DirListing {
  host: HostID
  /** 当前目录的绝对路径；空串 = 尚未定位（仅回 roots） */
  path: string
  /** 上级目录；null 表示已在白名单根层级（绝不返回 ".."） */
  parent: string | null
  /** 路径分隔符：Windows `\`，POSIX `/`（用于面包屑切分） */
  separator: string
  /** 可选根（仅在 path 为空时给出） */
  roots: DirEntry[]
  /** 子目录（只目录，不含文件） */
  dirs: DirEntry[]
  /** 目录项过多被截断（超大目录保护） */
  truncated?: boolean
}

/** 宿主是否可参与目录选择 */
export interface HostStatus {
  id: HostID
  online: boolean
  canList: boolean
  /** canList=false 时给用户看的原因 */
  reason?: string
}

/* ============ 宿主映射（纯函数，禁止运行时按在线情况自动挑宿主） ============ */

/**
 * 工作空间 → 宿主 ID。
 *
 * 铁律：这是**纯映射**。绝不能写成「在线就挑某台设备」，否则同一空间在不同时刻
 * 会列出不同机器的目录（对接约定 §1.2）。
 *
 * 推导顺序（前一步不成立才看下一步，最后一档只是一致性兜底）：
 *  1. 内置服务端空间（builtin / kind=server）→ `'server'`；
 *  2. 服务端权威 `host` 字段（`device:<deviceID>`）→ 直接采用；
 *  3. `deviceId`（真实设备 ID，服务端 `device_id` 映射而来）→ 拼 `device:<id>`；
 *  4. 以上都没有（如设备记录缺失的悬空空间）→ 退回 `device:<id>` 仅作占位：
 *     服务端会回「设备不在线/不支持」，前端据此置灰，**绝不**降级成 'server'。
 *
 * 🚨 历史缺陷（2026-11，用户实际报障）：这里曾写作 `ws.clientId || ws.id`。
 * 但 `clientId` 从未被 `toUiWorkspace` 赋值（恒 undefined），而 `ws.id` 是**工作空间
 * 主键**（`ws-<deviceID>` 或 `ws-<随机串>`），于是拼出 `device:ws-9f3a...`：
 * 服务端 `Hub.Get("ws-9f3a...")` 查不到连接 → 桌面端明明在线，新建项目点「浏览」
 * 却提示「该设备当前不在线，无法列举其目录」。**绝不能再用工作空间 id 顶替设备 id。**
 */
export function hostOfWorkspace(ws: Workspace | undefined | null): HostID {
  if (!ws) return 'server'
  if (ws.builtin || ws.kind === 'server') return 'server'
  // 服务端已给出权威 host：原样采用（它是 `device:<真实设备ID>`）。
  const declared = (ws.host ?? '').trim()
  if (declared.startsWith('device:')) return declared as HostID
  // 退一步用真实设备 ID（服务端 device_id）。
  const deviceID = (ws.deviceId ?? '').trim()
  if (deviceID) return `device:${deviceID}`
  // 兜底：只做占位，让服务端如实报错，绝不悄悄回落服务端本地列举。
  return `device:${ws.id}`
}

/**
 * 宿主能力状态（按**工作空间 kind** 精确区分，不按客户端形态）。
 *
 * 2026-11 产品决策：
 *  - `mobile` 工作空间：**不做目录浏览**。App 沙箱根没有浏览价值，且移动端
 *    WebView 里根本拿不到本机文件系统，因此移动端空间一律置灰。
 *  - `desktop` 工作空间：**已支持**。桌面端在 hello/ping 中申报了 `fs.list`，
 *    服务端 `device:<id>` 可真实派发（见 internal/device/pathquery.go）。
 *  - `server` 内置空间：服务端本地列举（L0）。
 *
 * ⚠️ 为什么不在此处探测设备是否真的申报了能力：
 * 前端无法在渲染期同步得知（要额外打请求且结果会随设备重连抖动，而设备重连后
 * 能力也可能变化）。所以这里按 kind 给出**保守但可用**的判断，**不做任何探测、
 * 不发任何额外请求** —— 真正的能力闸门是服务端的 `fsDispatchDevice`。
 *
 * 服务端现在能给出**确定性答案**，前端只需分档展示（2026-11 错误语义重构）：
 *  - `fs.host_timeout`：端侧 3 秒无应答 → **可重试一次**（可能只是设备繁忙）。
 *    若服务端已连续 ≥2 次超时且从未收到端侧任何应答，会升级为下面的 unsupported，
 *    因此用户不会陷入「无限重试」；
 *  - `fs.host_unsupported`：端侧未申报能力 / 客户端未实现目录列举 → **不可重试**，
 *    必须升级客户端或手动填写路径；
 *  - `fs.host_offline`：设备不在线 → 等待上线后重试。
 * 「重试 vs 升级客户端」的判定权完全在服务端，前端**不数次数、不做启发式探测**。
 */
export function hostStatus(ws: Workspace | undefined | null): HostStatus {
  const id = hostOfWorkspace(ws)
  if (id === 'server') {
    return { id, online: true, canList: true }
  }
  const online = !!ws?.online
  // 移动端工作空间：产品决策明确不支持目录浏览。
  if (ws?.kind === 'mobile') {
    return {
      id,
      online,
      canList: false,
      reason: '移动端工作空间支持纯对话，不支持浏览或指定目录',
    }
  }
  // 「没有可用执行宿主」优先于离线判断，否则用户会等一个永远不会来的结果
  // （设备早已删除/解绑，就算等到上线也列不出目录）。
  const hostGone = ws?.deviceRevoked === true || ws?.deviceMissing === true
  if (hostGone) {
    return {
      id,
      online: false,
      canList: false,
      reason: ws?.deviceRevoked
        ? '该工作区已解绑设备，需重新配对后才能浏览目录'
        : '该工作区绑定的设备记录已不存在，需重新配对后才能浏览目录',
    }
  }
  // 桌面端工作空间：服务端已支持派发。
  if (ws?.kind === 'desktop') {
    return {
      id,
      online,
      canList: online,
      reason: online ? undefined : '该工作区离线，无法列举其目录',
    }
  }
  // 其余 kind（如 browser）：尚无列举实现，如实置灰。
  return {
    id,
    online,
    canList: false,
    reason: online
      ? '该客户端工作区暂不支持目录浏览，请手动填写路径'
      : '该工作区离线，无法列举其目录',
  }
}

/* ============ 项目目录场景的严格派生（D3-C F3.1，2026-12） ============ */

/**
 * 「工作空间未绑定可用设备」的唯一解释文案。
 *
 * 🚨 这里刻意**不给** host 值：宁可不列举，也绝不回落 `'server'`。
 * 若在设备空间回落服务端本地列举，用户就会出现「在 A 机器选目录、文件写 B 机器」
 * （docs/D1-D3-执行面归属与项目目录实施方案.md §4.2 F3.1）。
 */
export const PROJECT_DIR_UNBOUND_DEVICE_REASON =
  '该工作空间未绑定可用设备（缺少 device_id），无法确定项目目录归属；请重新配对设备，或直接手动填写路径（不会被当成服务端目录）'

/** `projectDirHost` 的派生结果 */
export interface ProjectDirHostPlan {
  /** 严格派生的宿主；不可浏览时为 undefined（**绝不回落 'server'**） */
  host?: HostID
  /** 是否允许打开目录选择器 */
  canBrowse: boolean
  /** canBrowse=false 时的原因，可直接展示给用户 */
  reason?: string
  /** canBrowse=true 时的锁定说明：解释「为什么不能把目录换到别处」 */
  lockNote?: string
}

/**
 * 严格取「设备宿主」：只用服务端权威值，**不用工作空间主键顶替设备 ID**。
 * 两者都缺失时返回 undefined（由调用方 fail-closed），不编造宿主。
 */
function strictDeviceHost(ws: Workspace): HostID | undefined {
  const declared = (ws.host ?? '').trim()
  if (declared.startsWith('device:')) return declared as HostID
  const deviceID = (ws.deviceId ?? '').trim()
  if (deviceID) return `device:${deviceID}`
  return undefined
}

/**
 * 「创建/编辑项目与会话的项目目录」场景下的宿主派生（F3.1 唯一入口）。
 *
 * 与 `hostStatus` 的差别（为什么不能直接复用）：
 *  1. `hostStatus` 在设备/工作空间信息缺失时会退回 `device:<工作空间主键>` **占位**，
 *     让服务端如实报「设备不在线」——这对普通浏览是合理的，但对项目目录会误导
 *     （真实原因是「未绑定设备」而不是「离线」）；
 *  2. 因此这里对「既无 host 也无 device_id」**fail-closed**：不返回任何 host，
 *     由 UI 置灰并给出确定原因，同时保留手填路径的退路。
 *
 * 铁律：本项目目录的宿主与执行面**强一致**，绝不提供切换入口（本函数只收 workspace，
 * 不接受任何用户输入），因此调用方无从把设备空间的项目目录指到服务端磁盘。
 */
export function projectDirHost(ws: Workspace | undefined | null): ProjectDirHostPlan {
  // ws 缺失（首屏未加载 / 内置空间未落库）→ 按服务端空间处理，与后端
  // 「workspace_id == '' 等同内置 ws-server」的既有语义一致（D3-A 未改动该分支）。
  if (!ws) {
    return { host: 'server', canBrowse: true, lockNote: '目录锁定在服务端本地，不可切换到其他设备' }
  }
  if (ws.builtin || ws.kind === 'server') {
    return { host: 'server', canBrowse: true, lockNote: '目录锁定在服务端本地，不可切换到其他设备' }
  }
  const host = strictDeviceHost(ws)
  if (!host) {
    // 🚨 绝不 `device:${ws.id}` 占位，也绝不回落 'server'。
    return { host: undefined, canBrowse: false, reason: PROJECT_DIR_UNBOUND_DEVICE_REASON }
  }
  // 能否列举沿用 hostStatus 的分档（移动端不支持 / 设备已解绑 / 已删除 / 离线），
  // 避免两处文案漂移；但 host 用上面的 strict 值，杜绝 id 顶替设备 id。
  const st = hostStatus(ws)
  const lockNote = `目录锁定在该工作空间的设备上（device:${host.slice('device:'.length)}），不可切换为服务端目录`
  return st.canList
    ? { host, canBrowse: true, lockNote }
    : { host, canBrowse: false, reason: st.reason ?? '该工作空间暂不支持浏览目录，请手动填写路径' }
}

/**
 * 能否在当前工作空间新建项目。
 *
 * 2026-11 产品决策：**移动端工作空间只支持纯对话，不支持添加项目**。
 *
 * 🚨 这是前端 UX 层面的一道闸，不是安全边界。服务端另有两道真强制：
 *  1. `createProject` 按令牌 kind 拒绝 webview（**移动形态**设备的 WebView 会话；
 *     桌面端走同一套 ticket 免登但签发 web_session，不降级 —— 见服务端
 *     `sessionKindForDevice`，2026-11 修复）；
 *  2. `resolveToolPolicy` 对 `kind=mobile` 的空间返回零工具。
 * 本函数只负责"别让用户点一个注定失败的按钮"。
 */
export function canCreateProjectIn(ws: Workspace | undefined | null): boolean {
  if (!ws) return true
  return ws.kind !== 'mobile'
}

/* ============ 调用 ============ */

const toHost = (h: HostID) => encodeURIComponent(h)

/** hello 分隔符兜底：服务端总会回，这里仅防御异常响应 */
const guessSeparator = (p: string) => (p.includes('\\') ? '\\' : '/')

/**
 * 列出 host 的根（盘符 / 白名单根）。
 */
export async function listHostRoots(host: HostID): Promise<DirListing> {
  const raw = await fetch(`${API_PATHS.fsRoots}?host=${toHost(host)}`, { credentials: 'include' })
  const body = await raw.json().catch(() => null)
  if (!raw.ok) {
    const err = body?.error
    throw new ApiError(err?.message || `列举根目录失败（HTTP ${raw.status}）`, err?.code || 'http_error', raw.status, err?.trace_id || '')
  }
  return {
    host,
    path: '',
    parent: null,
    separator: body?.separator ?? guessSeparator(''),
    roots: body?.roots ?? [],
    dirs: [],
  }
}

/**
 * 列出 host 上 path 的子目录。
 * path 为空 → 等同 listHostRoots（从根开始浏览）。
 */
export async function listHostDirs(host: HostID, path: string): Promise<DirListing> {
  if (!path) return listHostRoots(host)
  const q = `host=${toHost(host)}&path=${encodeURIComponent(path)}`
  const raw = await fetch(`${API_PATHS.fsDirs}?${q}`, { credentials: 'include' })
  const body = await raw.json().catch(() => null)
  if (!raw.ok) {
    const err = body?.error
    throw new ApiError(err?.message || `列举目录失败（HTTP ${raw.status}）`, err?.code || 'http_error', raw.status, err?.trace_id || '')
  }
  return {
    host,
    path: body?.path ?? path,
    parent: body?.parent ?? null,
    separator: body?.separator ?? guessSeparator(path),
    roots: body?.roots ?? [],
    dirs: body?.dirs ?? [],
    truncated: !!body?.truncated,
  }
}

/**
 * 按分隔符把绝对路径切成面包屑段（用于逐级回跳）。
 * 只做展示切分，**不参与安全判断**（安全判断全在服务端）。
 */
export function breadcrumbs(path: string, separator: string): Array<{ name: string; path: string }> {
  if (!path) return []
  const sep = separator || '/'
  const isWin = sep === '\\'
  const parts = path.split(sep).filter(Boolean)
  const out: Array<{ name: string; path: string }> = []
  let acc = ''
  for (const part of parts) {
    acc = acc ? `${acc}${sep}${part}` : part
    // Windows 盘符段（如 "D:"）需补分隔符才构成合法绝对路径
    const full = isWin && acc.length === 2 && acc.endsWith(':') ? `${acc}${sep}` : acc
    out.push({ name: part, path: full })
  }
  return out
}
