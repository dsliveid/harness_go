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
    if (e.code === 'device.disabled') return '设备功能未启用（服务端未装配 devices 段）'
    return e.message || `请求失败（${e.code}）`
  }
  return e instanceof Error ? e.message : '未知错误'
}

export const useDevices = create<DeviceState>((set, get) => ({
  devices: [],
  pairTTLSec: 120,
  heartbeatSec: 15,
  offlineAfterSec: 45,
  pairCode: null,
  pairCodeStatus: null,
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
    try {
      const code = await api.createDevicePairCode({
        name: input?.name,
        kind: input?.kind,
        // 空串不发（JSON 里带 workspace_id:'' 会被服务端当作「不指定」，但省掉更干净）
        workspace_id: input?.workspaceId || undefined,
      })
      // 新码必须清空旧状态：否则上一把码的 consumed 会被误挂在新码上。
      set({ pairCode: code, pairCodeStatus: null, error: '', pairTTLSec: code.ttl_s || get().pairTTLSec })
      return code
    } catch (e) {
      set({ error: deviceErrorText(e) })
      return null
    }
  },

  refreshPairCodeStatus: async () => {
    const code = get().pairCode
    if (!code) return null
    try {
      const st = await api.getDevicePairCodeStatus(code.code)
      // 竞态防护：请求期间用户可能已重新生成/收起，此时结果属于旧码，直接丢弃。
      if (get().pairCode?.code !== code.code) return null
      const prev = get().pairCodeStatus?.status
      set({ pairCodeStatus: st })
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
