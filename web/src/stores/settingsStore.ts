import { create } from 'zustand'
import type { ModelInfo, Provider } from '../types'
import { api } from '../lib/api'
import { DEFAULT_CONTEXT_LIMIT, registerProviderSource } from '../lib/context'
import type { ProviderDTO, ProviderInput } from '../lib/apiTypes'
import { useUI } from './uiStore'

// 能力槽位（demo 命名沿用 types.ts：chat / vision / image / decision）
export type CapSlot = 'chat' | 'vision' | 'image' | 'decision'

/** 模型能力取值全集（服务端 model_caps 里的合法值，用于过滤脏数据） */
const CAP_KEYS: CapSlot[] = ['chat', 'vision', 'image', 'decision']

/** 单个模型的能力列表类型（与 types.ts 的 ModelInfo.capabilities 同名同构） */
type ModelCaps = CapSlot[]

export interface AppSettings {
  providers: Provider[]
  /** 默认对话厂商（桌面端「默认对话」徽标） */
  defaultProviderId: string
  /** 能力槽位 → 'providerId/modelId' | ''（跟随全局；chat 槽禁止 NULL） */
  capabilityModels: Record<CapSlot, string>
  disabledTools: string[]
  proxyEnabled: boolean
  proxyUrl: string
}

/** 已配置密钥时的输入框掩码占位（提交时若仍等于该值，表示「不修改密钥」） */
export const PROVIDER_KEY_MASK = '••••••••'

/** 服务端持久化的能力槽位键（settings 白名单；值为 providerID/modelID 引用） */
const SLOT_KEYS: Record<CapSlot, string> = {
  chat: 'agent.default_model',
  vision: 'agent.vision_model',
  image: 'agent.image_model',
  decision: 'agent.decision_model',
}

const initialSettings: AppSettings = {
  // 厂商来自主库 providers 表（loadProviders 拉取），初始为空态绝不预置演示数据
  providers: [],
  defaultProviderId: '',
  capabilityModels: { chat: '', vision: '', image: '', decision: '' },
  disabledTools: [],
  proxyEnabled: false,
  proxyUrl: '',
}

/**
 * 过滤服务端回传的能力数组：仅保留合法槽位名、去重（脏数据不至于污染 UI）。
 *
 * 语义对齐后端：键缺失（旧数据）补齐 ['chat']；显式空数组视为「用户取消了全部能力」，
 * 必须原样保留 —— 否则又变成「取消勾选读回后自动复现」的非对称读写。
 */
function normalizeCaps(raw: readonly string[] | undefined): ModelCaps {
  if (!raw) return ['chat']
  const seen = new Set<CapSlot>()
  for (const c of raw) if ((CAP_KEYS as string[]).includes(c)) seen.add(c as CapSlot)
  // 回传了内容但全是非法值：保守回落 ['chat']，不放任脏数据把模型变成「无能力孤儿」
  if (seen.size === 0 && raw.length > 0) return ['chat']
  return CAP_KEYS.filter((c) => seen.has(c))
}

/** 服务端 ProviderDTO → UI Provider（密钥恒为掩码，明文永不出栈） */
function toUiProvider(d: ProviderDTO): Provider {
  return {
    id: d.id,
    name: d.name,
    baseUrl: d.base_url,
    enabled: d.enabled,
    apiKeyMasked: d.has_api_key ? PROVIDER_KEY_MASK : '',
    models: (d.models ?? []).map((id) => ({
      id,
      contextLimit: DEFAULT_CONTEXT_LIMIT,
      // 与后端语义一致：model_caps 缺省补齐 ['chat']，绝不硬编码覆盖用户已勾选的能力
      capabilities: normalizeCaps(d.model_caps?.[id]),
      protocol: 'chat_completions',
    })),
  }
}

/** UI Provider → 提交体：掩码占位不得当密钥回传（否则会把「••••」写成真密钥） */
function toProviderInput(p: Provider): ProviderInput {
  const input: ProviderInput = {
    name: p.name,
    base_url: p.baseUrl,
    models: p.models.map((m) => m.id),
    // 能力必须回传：不做省略优化（否则用户取消某模型的 chat 时无法表达）
    model_caps: Object.fromEntries(p.models.map((m) => [m.id, [...m.capabilities]])),
    enabled: p.enabled,
  }
  if (p.apiKeyMasked && p.apiKeyMasked !== PROVIDER_KEY_MASK) input.api_key = p.apiKeyMasked
  return input
}

/**
 * 模型能力签名（id + 能力集合的有序串），用于判断「只改能力不改 id」是否算变更。
 */
function capsSignature(models: ModelInfo[]): string {
  return models.map((m) => `${m.id}:${[...m.capabilities].sort().join('|')}`).join(',')
}

/**
 * 把「草稿里的厂商配置」同步到服务端。
 *
 * 差异提交：新增 → create、字段变化 → update、被删 → delete；
 * 未变化的厂商不发请求（避免无谓写入与密钥覆盖）。
 *
 * 返回 `{ ok, changed }`：`ok=false` 表示同步失败（已弹 error toast），
 * 调用方据此决定是否提示成功；`changed` 表示是否真的发生写入。
 */
async function syncProvidersToServer(
  prev: Provider[],
  next: Provider[],
): Promise<{ ok: boolean; changed: boolean }> {
  const prevMap = new Map(prev.map((p) => [p.id, p]))
  const nextIds = new Set(next.map((p) => p.id))
  let changed = false
  try {
    for (const p of next) {
      const before = prevMap.get(p.id)
      if (!before) {
        await api.createProvider(toProviderInput(p))
        changed = true
        continue
      }
      const same =
        before.name === p.name &&
        before.baseUrl === p.baseUrl &&
        before.enabled === p.enabled &&
        before.apiKeyMasked === p.apiKeyMasked &&
        before.models.map((m) => m.id).join(',') === p.models.map((m) => m.id).join(',') &&
        // 能力也是持久化数据：只改能力不改 id 时同样必须提交（否则勾选丢失）
        capsSignature(before.models) === capsSignature(p.models)
      if (same) continue
      await api.updateProviderById(p.id, toProviderInput(p))
      changed = true
    }
    for (const p of prev) {
      if (nextIds.has(p.id)) continue
      await api.deleteProvider(p.id)
      changed = true
    }
  } catch {
    useUI.getState().toast('error', '同步厂商配置失败，请检查服务状态后重试')
    return { ok: false, changed }
  }
  return { ok: true, changed }
}

/**
 * 提交草稿到服务端：能力槽位（四键一次 PATCH）+ 厂商差异提交。
 * 任一失败即 `ok=false` —— 调用方不得提示成功，也不得清空草稿。
 */
async function commitDraftToServer(
  prevProviders: Provider[],
  draft: AppSettings,
): Promise<{ ok: boolean; changed: boolean }> {
  // 槽位、厂商与代理三条链路互不影响：都执行完毕再汇总（避免一处失败导致另一处没尝试）
  const [slotsOk, providersRes, proxyOk] = await Promise.all([
    syncCapabilitySlots(draft.capabilityModels),
    syncProvidersToServer(prevProviders, draft.providers),
    syncProxySettings(draft.proxyEnabled, draft.proxyUrl),
  ])
  return { ok: slotsOk && providersRes.ok && proxyOk, changed: providersRes.changed }
}

/**
 * 持久化四个能力槽位（chat / vision / image / decision）到 settings 白名单。
 *
 * 一次 PATCH 四个键，避免「只保存 chat，另三个槽位根本没落库」的旧缺陷。
 * 返回是否成功：调用方必须 await 并据此决定是否提示成功（杜绝假成功）。
 */
async function syncCapabilitySlots(slots: Record<CapSlot, string>): Promise<boolean> {
  const patch: Record<string, string> = {}
  for (const cap of CAP_KEYS) patch[SLOT_KEYS[cap]] = slots?.[cap] ?? ''
  try {
    await api.patchSettings(patch)
    return true
  } catch {
    useUI.getState().toast('error', '保存能力模型槽位失败，请检查服务状态后重试')
    return false
  }
}

/** 服务端持久化的代理配置键（settings 白名单；与后端 settingsKeyProxy* 同名） */
const PROXY_KEYS = {
  enabled: 'network.proxy_enabled',
  url: 'network.proxy_url',
} as const

/**
 * 持久化网络代理两键。
 *
 * 旧缺陷（勿回退）：`proxyEnabled` / `proxyUrl` 只活在草稿里，提交链路只 PATCH 能力槽位
 * 与厂商，这两个键从未出门 —— 用户「点应用保存 → 刷新页面」后开关与地址全部回到默认，
 * 界面却已 toast「设置已应用」。故必须与槽位一样纳入同一批提交。
 *
 * 返回是否成功：调用方不得据此跳过其它链路，但必须参与最终 ok 汇总（杜绝假成功）。
 */
async function syncProxySettings(enabled: boolean, url: string): Promise<boolean> {
  try {
    await api.patchSettings({
      [PROXY_KEYS.enabled]: enabled,
      [PROXY_KEYS.url]: (url ?? '').trim(),
    })
    return true
  } catch {
    useUI.getState().toast('error', '保存网络代理配置失败，请检查服务状态后重试')
    return false
  }
}

interface SettingsState {
  /** 已提交生效的设置 */
  settings: AppSettings
  /** 编辑草稿：打开弹窗时从 settings 拷贝，保存时提交；null = 未在编辑 */
  draft: AppSettings | null
  beginEdit: () => void
  /** commit=true 保存（等待落库结果），false=取消丢弃。返回是否保存成功 */
  endEdit: (commit: boolean) => Promise<boolean>
  /** 对草稿做函数式修改（面板统一入口） */
  patchDraft: (fn: (d: AppSettings) => AppSettings) => void
  /**
   * 「应用」语义（对齐桌面端 ModalActions）：提交草稿使其生效，但**不结束编辑**。
   *
   * 与 endEdit(true) 的差异：提交后立刻用最新设置重开草稿，弹窗保持打开，
   * 用户可继续改下一项；会等服务端同步完成再重开草稿，
   * 保证界面回到「已落库」的真值（厂商 id / 密钥掩码都以服务端为准）。
   * 返回是否应用成功（失败时保留草稿，绝不提示成功）。
   */
  applyDraft: () => Promise<boolean>
  /**
   * 直接生效的内置工具启停（「高级 → 工具 → 系统内置」无「保存」按钮，改动立即落库；
   * 若当前正在编辑草稿，则同步草稿避免出现「改了但没保存」的错觉）
   */
  setDisabledTools: (next: string[]) => void
  /** 从服务端拉取厂商列表（登录后调用） */
  loadProviders: () => Promise<void>
}

export const useSettings = create<SettingsState>((set, get) => ({
  settings: initialSettings,
  draft: null,

  beginEdit: () => {
    if (get().draft) return
    set({ draft: structuredClone(get().settings) })
  },
  endEdit: async (commit) => {
    const { draft, settings } = get()
    if (!draft) return true
    if (!commit) {
      set({ draft: null })
      return true
    }
    // 先等落库结果再决定是否提交/清空草稿：失败时保留用户输入，绝不谎报成功
    const res = await commitDraftToServer(settings.providers, draft)
    if (!res.ok) return false
    set({ settings: draft, draft: null })
    if (res.changed) await get().loadProviders()
    return true
  },

  // 登录后拉取厂商列表：服务端为唯一真源（has_api_key 只回布尔，不回明文）
  loadProviders: async () => {
    try {
      const list = (await api.listProviders()).map(toUiProvider)
      set((s) => ({
        settings: {
          ...s.settings,
          providers: list,
          defaultProviderId: list.some((p) => p.id === s.settings.defaultProviderId)
            ? s.settings.defaultProviderId
            : (list[0]?.id ?? ''),
        },
      }))
      // 恢复持久化的四个能力槽位：须命中启用厂商且模型在该厂商模型列表内，否则留空
      try {
        const items = await api.getSettings()
        const restored: Partial<Record<CapSlot, string>> = {}
        for (const cap of CAP_KEYS) {
          const raw = items[SLOT_KEYS[cap]]
          const ref = typeof raw === 'string' ? raw : ''
          if (!ref) continue
          const sep = ref.indexOf('/')
          const pid = sep > 0 ? ref.slice(0, sep) : ''
          const mid = sep > 0 ? ref.slice(sep + 1) : ''
          const p = list.find((x) => x.id === pid)
          if (p?.enabled && p.models.some((m) => m.id === mid)) restored[cap] = ref
        }
        if (Object.keys(restored).length > 0) {
          set((s) => ({
            settings: {
              ...s.settings,
              capabilityModels: { ...s.settings.capabilityModels, ...restored },
            },
          }))
        }
        // 恢复网络代理两键：缺键 = 从没保存过，落回默认（关闭 + 空地址）。
        // 不做这一层回填的话，服务端明明已存下，刷新后界面仍是默认值 —— 用户会判定「没保存上」。
        const proxyEnabled = items[PROXY_KEYS.enabled]
        const proxyUrl = items[PROXY_KEYS.url]
        set((s) => ({
          settings: {
            ...s.settings,
            proxyEnabled: typeof proxyEnabled === 'boolean' ? proxyEnabled : false,
            proxyUrl: typeof proxyUrl === 'string' ? proxyUrl : '',
          },
        }))
      } catch {
        /* 设置读取失败不阻塞厂商加载 */
      }
    } catch {
      /* 服务未起/网络异常：保留现有列表，避免把已配置厂商清空 */
    }
  },
  patchDraft: (fn) =>
    set((s) => (s.draft ? { draft: fn(s.draft) } : s)),

  // 「应用」：提交草稿 → 同步服务端 → 用最新真值重开草稿（弹窗不关）
  applyDraft: async () => {
    const { draft, settings } = get()
    if (!draft) return true
    // 先落库，成功后再生效：失败时不清空草稿，保留用户输入供重试
    const res = await commitDraftToServer(settings.providers, draft)
    if (!res.ok) return false
    set({ settings: draft })
    if (res.changed) await get().loadProviders()
    set((s) => ({ draft: structuredClone(s.settings) }))
    return true
  },
  setDisabledTools: (next) =>
    set((s) => ({
      settings: { ...s.settings, disabledTools: next },
      draft: s.draft ? { ...s.draft, disabledTools: next } : null,
    })),
}))

// ---------------- 草稿层面的派生操作（供各面板复用） ----------------

export function updateProvider(d: AppSettings, id: string, patch: Partial<Provider>): AppSettings {
  return { ...d, providers: d.providers.map((p) => (p.id === id ? { ...p, ...patch } : p)) }
}

export function addProvider(d: AppSettings): AppSettings {
  const id = `pv-${Date.now()}`
  const p: Provider = { id, name: '新厂商', baseUrl: 'https://api.example.com/v1', enabled: true, apiKeyMasked: '', models: [] }
  return { ...d, providers: [...d.providers, p] }
}

export function removeProvider(d: AppSettings, id: string): AppSettings {
  const providers = d.providers.filter((p) => p.id !== id)
  // 默认厂商被删除时自动顺延到第一个还有模型的厂商（与桌面端一致）
  let defaultProviderId = d.defaultProviderId
  if (defaultProviderId === id) {
    defaultProviderId = providers.find((p) => p.models.length > 0)?.id ?? providers[0]?.id ?? ''
  }
  // 清理指向被删厂商的能力槽位
  const capabilityModels = { ...d.capabilityModels }
  ;(Object.keys(capabilityModels) as CapSlot[]).forEach((cap) => {
    if (capabilityModels[cap].startsWith(`${id}/`)) capabilityModels[cap] = ''
  })
  return { ...d, providers, defaultProviderId, capabilityModels }
}

export function updateModel(d: AppSettings, providerId: string, index: number, patch: Partial<ModelInfo>): AppSettings {
  return updateProvider(d, providerId, {
    models: d.providers
      .find((p) => p.id === providerId)!
      .models.map((m, i) => (i === index ? { ...m, ...patch } : m)),
  })
}

export function addModel(d: AppSettings, providerId: string, modelId?: string): AppSettings {
  const id = (modelId ?? '').trim() || 'new-model'
  const p = d.providers.find((x) => x.id === providerId)!
  // 已存在同 ID 模型则不重复添加
  if (p.models.some((m) => m.id === id)) return d
  const m: ModelInfo = { id, contextLimit: DEFAULT_CONTEXT_LIMIT, capabilities: ['chat'], protocol: 'chat_completions' }
  return updateProvider(d, providerId, { models: [...p.models, m] })
}

export function removeModel(d: AppSettings, providerId: string, index: number): AppSettings {
  const p = d.providers.find((x) => x.id === providerId)!
  const m = p.models[index]
  const capabilityModels = { ...d.capabilityModels }
  ;(Object.keys(capabilityModels) as CapSlot[]).forEach((cap) => {
    if (capabilityModels[cap] === `${providerId}/${m.id}`) capabilityModels[cap] = ''
  })
  return updateProvider(d, providerId, { models: p.models.filter((_, i) => i !== index) })
}

export function toggleDisabled(list: string[], id: string): string[] {
  return list.includes(id) ? list.filter((x) => x !== id) : [...list, id]
}

/**
 * 向 lib/context 注册厂商表读取器（消除 contextLimit 对演示数据的直引）。
 *
 * 放在模块末尾：此刻 `useSettings` 已求值完成，回调只读 `settings.providers` 快照，
 * 既不形成 import 循环，也不会在 loop 初始化期被访问到 TDZ。
 * 该表来自 `GET /providers`（ProviderDTO）。
 */
registerProviderSource(() => useSettings.getState().settings.providers)
