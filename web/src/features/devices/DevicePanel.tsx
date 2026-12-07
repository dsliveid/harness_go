import { useEffect, useMemo, useState, type ReactNode } from 'react'
import { Check, Clock, Copy, Globe, KeyRound, Monitor, Server, Smartphone, Terminal, Trash2, Wifi, WifiOff } from 'lucide-react'
import { useDevices } from '../../stores/deviceStore'
import { useSessions } from '../../stores/sessionStore'
import { useUI } from '../../stores/uiStore'
import { Badge, Button, Empty, Modal, cn, inputCls } from '../../components/ui'
import type { DeviceDTO, DeviceKind } from '../../lib/apiTypes'

/** 配对码状态轮询间隔：码是瞬时失效的，3s 内足以让「已被使用」及时上屏。 */
const PAIR_STATUS_POLL_MS = 3000

/** 设备形态 → 工作空间类型（与后端 workspaceKindForDevice 逐字一致）。 */
function kindForDevice(kind: string): string | null {
  switch (kind) {
    case 'desktop': return 'desktop'
    case 'mobile': return 'mobile'
    case 'browser': return 'browser'
    default: return null // tablet / cli：无对应 WorkspaceKind，无法自动配空间
  }
}

const KIND_META: Record<DeviceKind, { label: string; icon: ReactNode }> = {
  desktop: { label: '桌面端', icon: <Monitor size={13} className="text-emerald-400 shrink-0" /> },
  tablet: { label: '平板', icon: <Smartphone size={13} className="text-purple-400 shrink-0" /> },
  mobile: { label: '移动端', icon: <Smartphone size={13} className="text-purple-400 shrink-0" /> },
  cli: { label: '命令行', icon: <Terminal size={13} className="text-sky-400 shrink-0" /> },
  browser: { label: '浏览器端', icon: <Globe size={13} className="text-accent shrink-0" /> },
}

function fmtAgo(t?: number) {
  if (!t) return '从未'
  const diff = Math.max(0, Date.now() - t)
  const m = Math.floor(diff / 60_000)
  if (m < 1) return '刚刚'
  if (m < 60) return `${m} 分钟前`
  const h = Math.floor(m / 60)
  if (h < 24) return `${h} 小时前`
  return `${Math.floor(h / 24)} 天前`
}

/** 时钟文案（HH:MM:SS，用于展示配对码被使用的时刻） */
function fmtClock(ts?: number) {
  if (!ts) return ''
  const d = new Date(ts)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

function StatusBadge({ status }: { status: DeviceDTO['status'] }) {
  if (status === 'online') return <Badge tone="green">在线</Badge>
  if (status === 'revoked') return <Badge tone="red">已吊销</Badge>
  return <Badge tone="gray">离线</Badge>
}

/** 配对码倒计时（TTL 默认 120s；服务端一次性消费，过期即失效） */
function PairCodeCard() {
  const { pairCode, pairCodeStatus, createPairCode, refreshPairCodeStatus, clearPairCode, pairTTLSec, error } =
    useDevices()
  const { workspaces, loadWorkspaces } = useSessions()
  const { toast } = useUI()
  const [hintName, setHintName] = useState('')
  const [hintKind, setHintKind] = useState<DeviceKind | ''>('')
  const [targetWsId, setTargetWsId] = useState('')
  const [busy, setBusy] = useState(false)
  const [now, setNow] = useState(Date.now())

  // 工作空间列表用于「配对后绑定到哪」的下拉；设备面板可能还没加载过。
  useEffect(() => { void loadWorkspaces() }, [loadWorkspaces])

  /**
   * 可选的目标工作空间 = **未绑定设备** + 形态匹配（选了形态才筛）。
   *
   * 只列未绑定的：已绑定的空间属于另一台在用的设备，抢占会把人家挤掉
   * （服务端签发时也会 409 兜底，前端先筛只是不让用户白点）。
   * 服务端内置空间 ws-server 天然 device_id 为空，但它 kind=server，
   * 不可能匹配 desktop/mobile/browser，因此这里不需要额外特判。
   */
  const wsCandidates = useMemo(() => {
    const wantKind = hintKind ? kindForDevice(hintKind) : null
    return workspaces.filter((w) => {
      if (w.deviceId) return false
      if (!wantKind) return w.kind !== 'server'
      return w.kind === wantKind
    })
  }, [workspaces, hintKind])

  // 已选空间被筛掉（切换了设备形态）时自动清空，避免提交一个不合法的组合。
  useEffect(() => {
    if (targetWsId && !wsCandidates.some((w) => w.id === targetWsId)) setTargetWsId('')
  }, [wsCandidates, targetWsId])

  useEffect(() => {
    if (!pairCode) return
    const t = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(t)
  }, [pairCode])

  /**
   * 轮询服务端状态：兑换是**原子消费**，端侧配对成功的瞬间码就作废，
   * 而签发响应只带 expires_at —— 只靠本地倒计时必然出现「端侧已接入、
   * 控制台仍显示还有 Ns 可用」。故按固定节奏问服务端，一旦 consumed 立刻改文案。
   *
   * 三条纪律：
   *   - 后台标签页不轮询（document.hidden），避免无意义请求；
   *   - consumed / expired 是终态，直接停表；
   *   - 查询失败静默降级到本地倒计时（store 内已兜住，不弹错）。
   */
  useEffect(() => {
    const code = pairCode?.code
    if (!code) return
    const st = pairCodeStatus?.status
    if (st === 'consumed' || st === 'expired') return
    let cancelled = false
    const tick = () => {
      if (cancelled) return
      if (typeof document !== 'undefined' && document.hidden) return
      void refreshPairCodeStatus()
    }
    tick()
    const t = window.setInterval(tick, PAIR_STATUS_POLL_MS)
    return () => {
      cancelled = true
      window.clearInterval(t)
    }
  }, [pairCode?.code, pairCodeStatus?.status, refreshPairCodeStatus])

  const expiresAt = pairCodeStatus?.expires_at ?? pairCode?.expires_at ?? 0
  const left = pairCode ? Math.max(0, Math.ceil((expiresAt - now) / 1000)) : 0
  const consumed = pairCodeStatus?.status === 'consumed'
  const expired = !consumed && (pairCodeStatus?.status === 'expired' || (Boolean(pairCode) && left <= 0))
  const dead = consumed || expired

  const onIssue = async () => {
    setBusy(true)
    const code = await createPairCode({
      name: hintName.trim() || undefined,
      kind: hintKind || undefined,
      workspaceId: targetWsId || undefined,
    })
    setBusy(false)
    if (code) {
      setNow(Date.now())
      toast('success', `配对码已生成，${code.ttl_s}s 内有效`)
    } else {
      toast('error', '生成配对码失败')
    }
  }

  const copy = async () => {
    if (!pairCode) return
    try {
      await navigator.clipboard.writeText(pairCode.code)
      toast('success', '配对码已复制')
    } catch {
      toast('info', `配对码：${pairCode.code}`)
    }
  }

  return (
    <div className="rounded-xl border border-edge bg-panel2/40 p-3.5 space-y-3">
      <div className="flex items-start justify-between gap-3 flex-wrap">
        <div>
          <div className="text-[13px] font-medium flex items-center gap-1.5">
            <KeyRound size={13} className="text-accent shrink-0" />
            添加设备（一次性配对码）
          </div>
          <div className="text-[12px] text-inkdim mt-1.5 leading-relaxed max-w-[560px]">
            在端侧（桌面端 / 移动端 / CLI）输入 6 位配对码即完成接入。配对码
            <span className="text-ink"> {pairTTLSec}s </span>内有效、只能用一次；服务端只保存设备令牌的摘要，明文仅在配对响应中出现一次。
            若在下方选择了「工作空间」，配对成功后该设备将直接接管这个空间（原会话与项目全部保留），而不是新建一个空空间。
          </div>
        </div>
        <div className="flex items-center gap-2 shrink-0">
          <Button variant="primary" onClick={onIssue} disabled={busy}>
            {busy ? '生成中…' : pairCode ? '重新生成' : '生成配对码'}
          </Button>
        </div>
      </div>

      <div className="flex flex-col sm:flex-row gap-2">
        <input
          className={cn(inputCls, 'sm:max-w-[220px]')}
          placeholder="预置设备名（可选，端侧可覆盖）"
          value={hintName}
          onChange={(e) => setHintName(e.target.value)}
        />
        <select
          className={cn(inputCls, 'sm:max-w-[140px]')}
          value={hintKind}
          onChange={(e) => setHintKind(e.target.value as DeviceKind | '')}
        >
          <option value="">形态：不指定</option>
          {(Object.keys(KIND_META) as DeviceKind[]).map((k) => (
            <option key={k} value={k}>{KIND_META[k].label}</option>
          ))}
        </select>
        {/* 配对后绑定到哪个工作空间：解决「设备解绑后重新配对丢失原空间」。
            不选则沿用历史行为（配对成功后自动新建一个空间）。 */}
        <select
          className={cn(inputCls, 'sm:max-w-[200px]')}
          value={targetWsId}
          onChange={(e) => setTargetWsId(e.target.value)}
          title="可选：配对成功后把这台设备绑定到该工作空间（保留其会话与项目）"
        >
          <option value="">空间：自动新建</option>
          {wsCandidates.map((w) => (
            <option key={w.id} value={w.id}>{w.name || w.id}</option>
          ))}
        </select>
      </div>
      {targetWsId && (
        <div className="text-[11.5px] text-inkdim leading-relaxed">
          配对成功后将把该设备绑定到这个已有的工作空间，其
          <span className="text-ink"> 会话与项目全部保留</span>；
          <span className="text-inkfaint">（仅列出未绑定设备且形态匹配的空间）</span>
        </div>
      )}

      {pairCode && (
        <div className="flex items-center gap-3 flex-wrap">
          <span className={cn(
            'font-mono text-[22px] tracking-[0.18em] font-semibold select-all',
            dead ? 'text-inkfaint line-through' : 'text-accent',
          )}>
            {pairCode.code}
          </span>
          {consumed ? (
            <span className="inline-flex items-center gap-1 text-[11.5px] text-emerald-400">
              <Check size={11} className="shrink-0" />
              已被使用，设备已接入{pairCodeStatus?.consumed_at ? `（${fmtClock(pairCodeStatus.consumed_at)}）` : ''}
            </span>
          ) : (
            <span className={cn('inline-flex items-center gap-1 text-[11.5px]', expired ? 'text-err' : 'text-inkdim')}>
              <Clock size={11} className="shrink-0" />
              {expired ? '已过期，请重新生成' : `${left}s 后失效`}
            </span>
          )}
          <Button variant="ghost" onClick={copy} disabled={dead}>
            <Copy size={12} className="mr-1" />复制
          </Button>
          <Button variant="ghost" onClick={clearPairCode}>收起</Button>
        </div>
      )}

      {error && <div className="text-[12px] text-err leading-relaxed">{error}</div>}
    </div>
  )
}

function DeviceCard({ d }: { d: DeviceDTO }) {
  const { revoke, heartbeatSec, offlineAfterSec } = useDevices()
  const { toast } = useUI()
  const [confirmOpen, setConfirmOpen] = useState(false)
  const [openCaps, setOpenCaps] = useState(false)
  const [busy, setBusy] = useState(false)
  const meta = KIND_META[d.kind] ?? { label: d.kind, icon: <Server size={13} className="text-inkdim shrink-0" /> }
  const revoked = d.status === 'revoked'
  const caps = d.capabilities ?? []

  // 一次点击即弹出确认对话框：确认后才真正调用 DELETE /devices/{did}。
  // 旧实现是「点一次变文案、再点一次才执行」，用户容易误以为第一次点击没生效。
  const onRevoke = async () => {
    setConfirmOpen(false)
    setBusy(true)
    const ok = await revoke(d.id)
    setBusy(false)
    toast(
      ok ? 'success' : 'error',
      ok
        ? `已解除「${d.name}」的绑定，令牌立即失效、长连接已断开，端侧将回到配对引导`
        : '解除绑定失败',
    )
  }

  return (
    <div className={cn(
      'rounded-xl border p-3 flex flex-col gap-2 transition-colors',
      revoked ? 'border-edge/50 opacity-70' : 'border-edge hover:border-edge2 bg-panel2/20',
    )}>
      <div className="flex items-start gap-2.5">
        <div className="w-7 h-7 rounded-lg bg-panel2 flex items-center justify-center shrink-0">{meta.icon}</div>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-1.5 flex-wrap">
            <span className="text-[13px] font-semibold text-ink truncate">{d.name || d.id}</span>
            <StatusBadge status={d.status} />
            <span className="px-1 py-[1px] rounded bg-panel3 text-[9.5px] font-mono text-inkdim">{meta.label}</span>
            {d.platform && <span className="px-1 py-[1px] rounded bg-panel3 text-[9.5px] font-mono text-inkdim">{d.platform}</span>}
          </div>
          <div className="flex items-center gap-2 mt-1 text-[11px] text-inkfaint flex-wrap">
            <span className="inline-flex items-center gap-1">
              {d.status === 'online' ? <Wifi size={10} className="text-ok shrink-0" /> : <WifiOff size={10} className="shrink-0" />}
              最后心跳 {fmtAgo(d.last_seen_at)}
            </span>
            <span>· 协议 v{d.protocol_version ?? '-'}</span>
            {d.app_version && <span>· 应用 {d.app_version}</span>}
            <span>· 能力 {caps.length} 项</span>
          </div>
        </div>
        <div className="flex items-center gap-1.5 shrink-0">
          {caps.length > 0 && (
            <Button variant="ghost" onClick={() => setOpenCaps((v) => !v)}>
              {openCaps ? '收起能力' : '能力'}
            </Button>
          )}
          <Button variant="danger" onClick={() => setConfirmOpen(true)} disabled={revoked || busy}>
            <Trash2 size={12} className="mr-1" />
            {revoked ? '已解绑' : busy ? '解绑中…' : '解除绑定'}
          </Button>
        </div>
      </div>

      {openCaps && (
        <div className="flex flex-wrap gap-1.5 pl-10 pt-0.5">
          {caps.map((c) => (
            <span
              key={`${c.device_id ?? d.id}:${c.name}`}
              className="px-1.5 py-[1px] rounded border border-edge bg-panel2 text-[10.5px] font-mono text-inkdim"
            >
              {c.name}{c.version ? `@${c.version}` : ''}
            </span>
          ))}
        </div>
      )}

      <div className="text-[10.5px] text-inkfaint pl-10">
        配对 <span className="font-mono">{fmtAgo(d.paired_at)}</span>
        {' · '}
        心跳间隔 {heartbeatSec}s / 超 {offlineAfterSec}s 无帧判离线
      </div>

      <Modal
        open={confirmOpen}
        onClose={() => setConfirmOpen(false)}
        title="解除设备绑定"
        width="max-w-md"
        footer={
          <>
            <Button variant="ghost" onClick={() => setConfirmOpen(false)}>取消</Button>
            <Button variant="danger" onClick={() => void onRevoke()}>
              <Trash2 size={12} className="mr-1" />
              确认解绑
            </Button>
          </>
        }
      >
        <div className="p-4 space-y-2 text-[12.5px] leading-relaxed text-inkdim">
          <div>
            确认解除「<span className="text-ink font-medium">{d.name || d.id}</span>」的绑定？
          </div>
          <div className="text-inkfaint">
            · 该设备令牌立即失效，长连接断开，端侧将回到配对引导；
          </div>
          <div className="text-inkfaint">
            · 后续所有工具调用回到服务端本地执行（不报错，只是失去端侧能力）；
          </div>
          <div className="text-inkfaint">
            · 如需重新接入，请重新生成配对码。
          </div>
        </div>
      </Modal>
    </div>
  )
}

/**
 * 设备面板（阶段 C-8）：设备列表 / 配对码签发 / 吊销 / 能力查看。
 *
 * 与后端契约一一对应（api/openapi.yaml 设备段）：
 * `GET /devices`、`POST /devices/pair-codes`、`GET /devices/pair-codes?code=`、
 * `DELETE /devices/{did}`。
 * 配对码状态端点用于轮询「码是否已被端侧用掉」（一次性原子消费，签发响应无法预知）。
 * 设备长连接（/devices/ws）与租约（/sessions/{sid}/lease）不在此面板操作：
 * 前者由端侧 Runner 持有，后者随会话上下文展示。
 */
export function DevicePanel() {
  const { devices, loadDevices, loading, heartbeatSec, offlineAfterSec } = useDevices()

  useEffect(() => {
    void loadDevices()
    // 列表随面板打开刷新一次即可；在线状态由端侧心跳驱动，不做前端轮询
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const stats = useMemo(() => {
    const online = devices.filter((d) => d.status === 'online').length
    const offline = devices.filter((d) => d.status === 'offline').length
    return { online, offline }
  }, [devices])

  return (
    <div className="space-y-3">
      <div className="rounded-xl border border-edge bg-panel2/50 p-3 text-[12px] text-inkfaint leading-relaxed space-y-1">
        <div>· 服务端是「大脑」，设备是「肢体」：工具执行可派发到在线设备，端侧缺席时自动降级为服务端本地执行，不报错。</div>
        <div>· 端侧结果一律标记为<span className="text-inkdim">不可信来源</span>（`source_trust=untrusted`），最终消息与事件仍以服务端落库为准。</div>
        <div>· 每个会话同时只允许<span className="text-inkdim">一个写者</span>：新设备接管会使 epoch +1，旧端收到 `lease.revoked`。</div>
      </div>

      <PairCodeCard />

      <div className="flex items-center justify-between gap-2 flex-wrap">
        <div className="flex items-center gap-2 text-[12px] text-inkdim">
          <Server size={13} className="text-inkdim shrink-0" />
          <span>已配对设备</span>
          <Badge tone="green">在线 {stats.online}</Badge>
          <Badge tone="gray">离线 {stats.offline}</Badge>
        </div>
        <Button variant="ghost" onClick={() => void loadDevices()} disabled={loading}>
          {loading ? '刷新中…' : '刷新'}
        </Button>
      </div>

      {devices.length === 0 ? (
        <Empty
          icon={<Monitor size={22} className="text-inkdim" />}
          title="暂无已配对设备"
          hint="生成配对码后，在端侧输入即可接入；解除绑定后设备会立即从此列表消失。未接入时所有工具仍在服务端本地执行。"
        />
      ) : (
        <div className="space-y-2">
          {devices.map((d) => <DeviceCard key={d.id} d={d} />)}
        </div>
      )}

      <div className="flex items-center gap-1.5 text-[11px] text-inkfaint">
        <Check size={11} className="text-ok shrink-0" />
        心跳 {heartbeatSec}s / 离线判定 {offlineAfterSec}s（服务端下发，前端只做展示）
      </div>
    </div>
  )
}
