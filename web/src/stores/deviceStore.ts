import { create } from 'zustand'
import { ApiError, api } from '../lib/api'
import type { DeviceDTO, PairCodeDTO, PairCodeStatusDTO, SessionLeaseDTO } from '../lib/apiTypes'

/**
 * 设备状态（阶段 C-8）：多端协同 HALO 的设备清单 / 配对码 / 会话租约。
 *
 * 设计口径（与 B 阶段 store 一致）：
 * - 数据只来自服务端：本 store 只调 `api.*`，不持有任何本地演示数据；
 * - 服务端是唯一真源：所有变更后 **重拉列表**（不做乐观本地推算），避免「改了没保存」的错觉；
 * - 设备令牌（device_token）**永不进入前端 store 或日志**，只在端侧配对流程中出现一次。
 */
interface DeviceState {
  devices: DeviceDTO[]
  /** 服务端下发的节奏参数（用于 UI 展示 TTL / 心跳 / 离线阈值） */
  pairTTLSec: number
  heartbeatSec: number
  offlineAfterSec: number
  /** 当前展示的配对码（一次性，生成后倒计时过期） */
  pairCode: PairCodeDTO | null
  /**
   * 当前展示配对码的服务端状态（pending / consumed / expired）。
   *
   * 为什么必须由服务端给：兑换是原子消费，端侧配对成功的瞬间码即作废，
   * 而签发响应只有 expires_at —— 只看本地倒计时必然出现「端侧已接入、
   * 服务端仍显示还有 Ns 可用」的错位。null = 尚未查到（UI 回落到本地倒计时）。
   */
  pairCodeStatus: PairCodeStatusDTO | null
  /**
   * 时钟偏移估算：`服务端时间 - 本机时间`（毫秒）。
   *
   * 为什么需要：`expires_at` 是**服务端时钟**，而 UI 倒计时跑在浏览器时钟上。
   * 两者基准不同，客户端快几十秒就会把仍在有效期的码显示成「已过期」，
   * 慢几十秒则显示「还有 Ns」而端侧其实已换不了码。
   *
   * 取值来源：每次拿到带 `server_now` 的响应时用往返中点重算（见 estimateSkew）。
   * 旧服务端不下发该字段时**保持原值**（不清零），避免混布时偏移反复跳变。
   */
  clockSkewMs: number
  /** 会话租约（按会话 id 缓存；无租约 = active=true / epoch=0 / holder=''） */
  leases: Record<string, SessionLeaseDTO>
  loading: boolean
  /** 上一次错误（UI 用于展示错误条；成功后清空） */
  error: string
  loadDevices: () => Promise<void>
  createPairCode: (input?: { name?: string; kind?: DeviceDTO['kind']; workspaceId?: string }) => Promise<PairCodeDTO | null>
  /**
   * 拉取当前配对码的服务端状态；变为 consumed 时自动重拉设备列表。
   *
   * 返回最新状态（查询失败返回 null：轮询失败只做静默降级，不污染 error 条）。
   */
  refreshPairCodeStatus: () => Promise<PairCodeStatusDTO | null>
  clearPairCode: () => void
  revoke: (id: string) => Promise<boolean>
  loadLease: (sessionId: string) => Promise<SessionLeaseDTO | null>
}

/** 设备域错误统一转可读文案（503 device.disabled 属正常降级，不当作故障弹错） */
function deviceErrorText(e: unknown): string {
  if (e instanceof ApiError) {
    if (e.code === 'device.disabled') return '设备功能未启用（服务端未装配 devices 配置段）'
    return e.message || `请求失败（${e.code}）`
  }
  return e instanceof Error ? e.message : '未知错误'
}

/**
 * 估算 `服务端时间 - 本机时间` 的偏移（毫秒）。
 *
 * 为什么用**往返中点**（t0+t1)/2 而不是响应到达时刻 t1：
 * 单程网络延迟假设对称，取中点可抵消约一半延迟误差。TTL 只有 120s，
 * 几十毫秒的残余误差完全无害；而直接用 t1 会在高延迟链路上系统性低估偏移。
 *
 * 返回 null 表示「无法估算」，调用方据此**保留原偏移**而不是清零：
 * 旧服务端不下发 server_now，若每次都清零，混布场景下偏移会随轮询反复跳变。
 */
function estimateSkew(serverNow: number | undefined, t0: number, t1: number): number | null {
  if (typeof serverNow !== 'number' || !Number.isFinite(serverNow) || serverNow <= 0) return null
  return Math.round(serverNow - (t0 + t1) / 2)
}

export const useDevices = create<DeviceState>((set, get) => ({
  devices: [],
  pairTTLSec: 120,
  heartbeatSec: 15,
  offlineAfterSec: 45,
  pairCode: null,
  pairCodeStatus: null,
  clockSkewMs: 0,
  leases: {},
  loading: false,
  error: '',
  loadDevices: async () => {
    set({ loading: true })
    try {
      // 默认不含已吊销设备：吊销 = 解除绑定，列表只展示仍处于绑定关系的设备。
      const res = await api.listDevices()
      set({
        devices: res.items ?? [],
        pairTTLSec: res.pair_ttl_s || 120,
        heartbeatSec: res.heartbeat_s || 15,
        offlineAfterSec: res.offline_after_s || 45,
        loading: false,
        error: '',
      })
    } catch (e) {
      set({ loading: false, error: deviceErrorText(e) })
    }
  },

  createPairCode: async (input) => {
    const t0 = Date.now()
    try {
      const code = await api.createDevicePairCode({
        name: input?.name,
        kind: input?.kind,
        // 空串不发（JSON 里带 workspace_id:'' 会被服务端当作「不指定」，但省掉更干净）
        workspace_id: input?.workspaceId || undefined,
      })
      const t1 = Date.now()
      // 用签发响应校准偏移：它同时给出服务端时刻与准确的 TTL 起点，
      // 是整条链路上**唯一**能让倒计时立刻对齐服务端的时机。
      const skew = estimateSkew(code.server_now, t0, t1)
      set({
        pairCode: code,
        pairCodeStatus: null,
        error: '',
        pairTTLSec: code.ttl_s || get().pairTTLSec,
        ...(skew === null ? {} : { clockSkewMs: skew }),
      })
      return code
    } catch (e) {
      set({ error: deviceErrorText(e) })
      return null
    }
  },

  refreshPairCodeStatus: async () => {
    const code = get().pairCode
    if (!code) return null
    const t0 = Date.now()
    try {
      const st = await api.getDevicePairCodeStatus(code.code)
      const t1 = Date.now()
      // 竞态防护：请求期间用户可能已重新生成/收起，此时结果属于旧码，直接丢弃。
      if (get().pairCode?.code !== code.code) return null
      const prev = get().pairCodeStatus?.status
      const skew = estimateSkew(st.server_now, t0, t1)
      set({
        pairCodeStatus: st,
        // 每次轮询都顺带刷新偏移：浏览器休眠唤醒、系统改时间后偏移会变，
        // 不定期重算就会让倒计时重新漂走。缺字段时保持原值（不清零）。
        ...(skew === null ? {} : { clockSkewMs: skew }),
      })
      // 端侧刚接入 → 列表立刻补上，避免用户还得手动刷新才看到新设备。
      // 只在「首次观测到 consumed」时拉一次，不随每次轮询重复打接口。
      if (st.status === 'consumed' && prev !== 'consumed') {
        await get().loadDevices()
      }
      return st
    } catch {
      // 查询失败（网络抖动 / 码已被清理 / 会话过期）一律静默降级：
      // UI 继续用本地倒计时，不让轮询噪音污染顶部错误条。
      return null
    }
  },

  clearPairCode: () => set({ pairCode: null, pairCodeStatus: null }),

  revoke: async (id) => {
    try {
      await api.revokeDevice(id)
      // 服务端是唯一真源，但「解绑即消失」不应等重拉才生效：
      // 先本地剔除该设备（UI 立刻响应），再重拉校正。
      const leases = { ...get().leases }
      for (const [sid, l] of Object.entries(leases)) {
        if (l.holder === id) leases[sid] = { ...l, active: false }
      }
      set((s) => ({ leases, devices: s.devices.filter((d) => d.id !== id) }))
      await get().loadDevices()
      return true
    } catch (e) {
      set({ error: deviceErrorText(e) })
      return false
    }
  },

  loadLease: async (sessionId) => {
    try {
      const lease = await api.getSessionLease(sessionId)
      set((s) => ({ leases: { ...s.leases, [sessionId]: lease }, error: '' }))
      return lease
    } catch (e) {
      // 设备域关闭（503）不代表会话不可用：按「服务端本地可写」展示
      const fallback: SessionLeaseDTO = {
        session_id: sessionId,
        holder: '',
        holder_kind: 'server',
        epoch: 0,
        active: true,
      }
      if (!(e instanceof ApiError) || e.code !== 'device.disabled') {
        set({ error: deviceErrorText(e) })
      }
      set((s) => ({ leases: { ...s.leases, [sessionId]: fallback } }))
      return fallback
    }
  },
}))
