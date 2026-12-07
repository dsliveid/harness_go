package service

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"harness-go/internal/model"
	"harness-go/internal/prompt"
	"harness-go/internal/store"
)

// ============ 工具视图（按会话归属设备投影已装工具） ============
//
// ## 为什么需要这一层（用户需求 2 的核心）
// 「程序包安装后相当于在本地注册了一个工具；客户端工作空间的对话，工具列表
// 都只能以客户端实际的工具为准。」
//
// 改造前：RunService 每轮直接取 toolRunner.PromptRefs()（全局注册表 InjectedSpecs），
// 与会话毫无关系 —— 用户在为桌面端工作空间配的会话里，看到的却是服务端注册表里
// 的全部工具（fs / command / browser / subagent ...）。模型照着这份清单发起调用，
// 结果要么在执行面上缺少对应实现，要么落到服务端本地执行。
//
// ## 唯一入口铁律（禁止第二套规则）
// 本文件是「会话 → 可见工具清单」的**唯一实现**。任何其他位置（引擎 / API / 前端）
// 都不得自行按设备能力再筛一遍，否则两处漂移就是一个「显示 A 但派发拒绝 A」
// 的死循环（模型反复重试）。这与 resolveToolPolicy 的「唯一入口铁律」同源。
//
// ## 与能力策略（resolveToolPolicy）的关系：互补而非替代
//   - resolveToolPolicy 裁决「这个会话有没有执行面、工具档位是什么」
//     （none / readonly / full），是**能不能用**的问题；
//   - ToolView 裁决「在这个会话里，哪些工具是**这台设备真的装了**的」，
//     是**有哪些**的问题。
//
// 两者读**同一批库行**（workspaces.DeviceID → devices / capabilities），且本层
// 绝不重复任何策略判定、**宁严不宽**：
//   - 策略已在 ToolView 之前裁决（none → filterTools 全量清空，ToolView 的结果
//     根本不会被注入）；
//   - ToolView 自身解析失败一律 fail-closed（返回错误 → 调用方注入零工具），
//     绝不会出现「策略说不行、视图却放行全量」的漂移方向。
//
// ## 匹配判据（易错点，勿改）
// 设备已装清单来自 capabilities 表的 `plugin:` 命名空间，读出后是**裸 key**：
//
//	plugin:tool:<name>   → 裸 key: tool:<name>   （内置工具）
//	plugin:mcp:<server>  → 裸 key: mcp:<server>  （MCP Server）
//	plugin:skill:<name>  → 裸 key: skill:<name>  （技能）
//
// 因此「工具的 Spec.Name 是否在 PluginKeys 结果中」**不是**直接相等 ——
// 内置工具的裸 key 带 `tool:` 前缀。本层同时接受 `tool:<name>` 与裸 `<name>`
// 两种写法（后者兼容历史/手工写入的清单），但绝不做模糊通配（协议能力
// `fs.list` 与 `plugin:` 命名空间零交集是既有安全红线）。

// ToolView 按会话解析工具视图的唯一入口。
//
// 装配要点：baseRefs 必须是**现有的全量提供者**（toolRunner.PromptRefs），
// 通过函数注入而非直接依赖 *tools.Runner —— 避免 service 包与 tools 包互相引用的
// 循环依赖，同时让「改档（PATCH /tools/tiers）下一轮生效」的既有特性保持不变
// （每轮调用 baseRefs 重新取）。
type ToolView struct {
	main     *store.MainStore
	baseRefs func() []prompt.ToolRef
	// serverOnly 判定某工具是否「服务端专属」（executor == server）。
	//
	// 为什么用注入的函数：执行面归属的真源是 toolapi.Spec.Executor，它在 tools
	// 注册表里；service 包不认识 *tools.Runner（循环依赖），故由装配层把
	// `func(name) bool` 传进来。
	//
	// 🚨 nil 时一律视为「非服务端专属」（保守方向：不显示）；宁可少显示，
	// 也不把端侧没有的工具显示给模型 —— 与「显示必须可派发」同源。
	serverOnly func(name string) bool
	now        func() int64

	mu    sync.Mutex
	cache map[string]installedEntry
}

// installedEntry 某设备的已装清单缓存项。
//
// 缓存键 = devices.capabilities_hash（pkg 侧 hash 一变即失效）。
// 为什么必须缓存：ToolRefs 每轮 Run 都调用，若每次都查 capabilities 表，
// 一个高频对话会把同一台设备的清单查上千遍。
type installedEntry struct {
	hash      string
	fetchedAt int64
	keys      map[string]struct{}
}

// emptyHashTTL 设备未上报 capabilities_hash 时的缓存有效期（毫秒）。
//
// 为什么需要：旧设备（P0 桥接改造前）hash 可能为空串，此时无法用 hash 判失效。
// 若长期缓存，用户「刚在桌面端装了工具」就得重启服务端才可见。用 5 秒的短 TTL
// 换取「最多晚 5 秒生效」，且仍然避免同一轮内的重复查询。
const emptyHashTTL = 5000

// ToolViewOptions ToolView 依赖。
type ToolViewOptions struct {
	// Main 主库（读 workspaces / devices / capabilities 投影）。
	Main *store.MainStore
	// BaseRefs 全量工具提供者（toolRunner.PromptRefs）。
	BaseRefs func() []prompt.ToolRef
	// ServerOnly 服务端专属判定（executor == server）。nil → 一律不算专属。
	ServerOnly func(name string) bool
	// Now 时钟（毫秒）；nil → store.NowMillis。测试可注入。
	Now func() int64
}

// NewToolView 创建工具视图。
func NewToolView(opts ToolViewOptions) *ToolView {
	now := opts.Now
	if now == nil {
		now = store.NowMillis
	}
	return &ToolView{
		main:       opts.Main,
		baseRefs:   opts.BaseRefs,
		serverOnly: opts.ServerOnly,
		now:        now,
		cache:      make(map[string]installedEntry),
	}
}

// 工具视图的两类归属异常（fail-closed）。
var (
	// ErrToolViewHostUnbound 非内置工作空间没有归属设备。
	//
	// 语义：设备未知 → 无法判定「装了哪些工具」→ 只允许服务端专属工具可见，
	// 绝不因「不知道」就放行全量。
	ErrToolViewHostUnbound = fmt.Errorf("工具视图：工作空间未绑定执行设备，已按最小集注入")
	// ErrToolViewDeviceGone 归属设备已删除或已吊销。
	ErrToolViewDeviceGone = fmt.Errorf("工具视图：归属设备不存在或已解绑，已按最小集注入")
)

// RefsForSession 返回该会话可见的工具列表（按会话归属设备投影）。
//
// 规则（与 resolveToolPolicy 读同一批库行，且**只做投影不做策略**）：
//   - 会话无 workspace_id（纯对话）→ 全量（现状不变，由策略层决定档位）；
//   - workspace 为内置 ws-server → 全量（服务端自身就是执行面）；
//   - workspace.host = device:X → 只保留「X 已装的工具」+「服务端专属工具」；
//   - 解析失败 → 返回错误（调用方必须注入零工具，绝不放行全量）。
//
// 服务端专属工具在设备空间里**保留可见**（用户明确要求，如 spawn_subagent
// 必须在服务端跑），其描述追加「（仅服务端执行）」标注 —— 标注只加在视图副本上，
// 绝不改动全局 registry 的 Spec（否则服务端空间也会多出这行字）。
func (v *ToolView) RefsForSession(ctx context.Context, sess *model.Session) ([]prompt.ToolRef, error) {
	base := v.base()
	// 装配期防御（非业务场景）：无 store / 无会话时保持既有语义（全量）。
	if v == nil || v.main == nil || sess == nil {
		return base, nil
	}
	wsID := strings.TrimSpace(sess.WorkspaceID)
	if wsID == "" {
		// 纯对话会话（无 workspace_id）：协议 §3.3「无执行面」，工具档位由策略层裁决。
		return base, nil
	}
	ws, err := v.main.Workspaces().Get(ctx, wsID)
	if err != nil {
		// 悬空外键：无法确定执行宿主 → fail-closed（绝不返回全量）。
		return nil, fmt.Errorf("工具视图：会话绑定的工作空间查询失败: %w", err)
	}
	if ws.ID == store.BuiltinWorkspaceServerID {
		// 内置服务端空间：执行面就是服务端本地 → 全量可见。
		return base, nil
	}
	deviceID := strings.TrimSpace(ws.DeviceID)
	if deviceID == "" {
		return nil, ErrToolViewHostUnbound
	}
	keys, err := v.installedKeys(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	out := make([]prompt.ToolRef, 0, len(base))
	for _, ref := range base {
		if keys.hasTool(ref.Name) {
			out = append(out, ref)
			continue
		}
		// 未装但服务端专属（如 spawn_subagent）：保留可见 + 标注执行面。
		if v.isServerOnly(ref.Name) {
			marked := ref
			marked.Description = appendServerOnlyNote(ref.Description)
			out = append(out, marked)
		}
	}
	return out, nil
}

// RefsOrNone 是 RefsForSession 的「fail-closed 便捷形态」：出错时返回 nil（零工具）。
//
// 供只有 `func() []prompt.ToolRef` 形状的装配点使用（RunService.ToolRefs 兼容路径、
// ChildRunner）。🚨 出错返回 nil 而非 base：显示不出来就去掉，绝不「不知道就全给」。
func (v *ToolView) RefsOrNone(ctx context.Context, sess *model.Session) []prompt.ToolRef {
	refs, err := v.RefsForSession(ctx, sess)
	if err != nil {
		return nil
	}
	return refs
}

// base 取全量基线（每轮重新取，保证改档下一轮生效）。
func (v *ToolView) base() []prompt.ToolRef {
	if v == nil || v.baseRefs == nil {
		return nil
	}
	return v.baseRefs()
}

func (v *ToolView) isServerOnly(name string) bool {
	if v == nil || v.serverOnly == nil {
		return false
	}
	return v.serverOnly(name)
}

// installedKeys 读取设备已装工具清单（带 capabilities_hash 缓存）。
//
// 读路径：devices.Get（拿 capabilities_hash / revoked_at）→ capabilities.ListByDevice。
// 复用 partitionPluginKeys 这一**唯一判据纯函数**（与 DeviceService.PluginKeys 同源），
// 不重复实现 `plugin:` 前缀剥离逻辑。
func (v *ToolView) installedKeys(ctx context.Context, deviceID string) (installedSet, error) {
	dev, err := v.main.Devices().Get(ctx, deviceID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrToolViewDeviceGone, err)
	}
	if dev.RevokedAt != nil {
		return nil, ErrToolViewDeviceGone
	}
	hash := strings.TrimSpace(dev.CapabilitiesHash)
	if keys, ok := v.cacheGet(deviceID, hash); ok {
		return keys, nil
	}
	caps, err := v.main.Capabilities().ListByDevice(ctx, deviceID)
	if err != nil {
		return nil, fmt.Errorf("工具视图：读取设备已装清单失败: %w", err)
	}
	keys := newInstalledSet(partitionPluginKeys(caps))
	v.cachePut(deviceID, hash, keys)
	return keys, nil
}

// cacheGet 命中判定：hash 相同（或空 hash 且未超短 TTL）才算命中。
func (v *ToolView) cacheGet(deviceID, hash string) (installedSet, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.cache[deviceID]
	if !ok {
		return nil, false
	}
	if hash != "" {
		if e.hash != hash {
			return nil, false
		}
		return e.keys, true
	}
	// 空 hash：只认短 TTL（见 emptyHashTTL 注释）。
	if v.now()-e.fetchedAt > emptyHashTTL {
		return nil, false
	}
	return e.keys, true
}

func (v *ToolView) cachePut(deviceID, hash string, keys installedSet) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cache == nil {
		v.cache = make(map[string]installedEntry)
	}
	v.cache[deviceID] = installedEntry{hash: hash, fetchedAt: v.now(), keys: keys}
}

// InvalidateDevice 主动失效某设备的清单缓存（配对/安装回执/解绑后可调用）。
//
// 说明：正常路径**不需要**显式调用 —— capabilities_hash 一变缓存自动失效；
// 本方法只是给「hash 未上报」的旧设备留一条立即生效的通道。
func (v *ToolView) InvalidateDevice(deviceID string) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.cache, strings.TrimSpace(deviceID))
}

// InvalidateAll 清空全部缓存（装配期 / 测试）。
func (v *ToolView) InvalidateAll() {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.cache = make(map[string]installedEntry)
}

// installedSet 设备已装工具 key 集合。
type installedSet map[string]struct{}

func newInstalledSet(keys []string) installedSet {
	out := make(installedSet, len(keys))
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		out[k] = struct{}{}
	}
	return out
}

// hasTool 判定某工具是否在该设备的已装清单里。
//
// 接受两种口径：`tool:<name>`（当前写入口径）与裸 `<name>`（历史/手工清单）。
func (s installedSet) hasTool(name string) bool {
	if len(s) == 0 || name == "" {
		return false
	}
	if _, ok := s[name]; ok {
		return true
	}
	if _, ok := s[pluginToolKeyPrefix+name]; ok {
		return true
	}
	return false
}

// pluginToolKeyPrefix 内置工具在插件清单里的 key 前缀（`plugin:tool:` 剥掉 plugin: 后）。
//
// 与 web/src/stores/pluginStore.ts 的 KEY_PREFIX 约定对齐，勿改。
const pluginToolKeyPrefix = "tool:"

// serverOnlyNote 服务端专属工具在客户端空间的描述标注。
//
// 🚨 D1 决策（2026-12）调整了措辞，原因如下：
//
// 旧文案「（仅服务端执行）」在**新行为**下容易误导模型：D1 之后，这类工具
// 在设备空间里是**可以正常调用的**（回落服务端本地执行），但旧文案读起来像
// 「端侧不可用 / 调了会失败」，模型可能因此不敢调用，白白浪费一个可用能力。
//
// 新文案同时表达两件事：
//  1. 执行位置在服务端（用户不该以为跑在自己机器上）；
//  2. **无需在本机安装**（明确告诉模型：可以直接调用，不存在「未安装」问题）。
//
// ⚠️ 本标注只加在客户端空间的**视图副本**上，绝不改全局 registry 的 Spec
// （否则服务端空间也会多出这行字）。
const serverOnlyNote = "（在服务端执行，无需在本机安装）"

// appendServerOnlyNote 追加标注（幂等：已标注则不重复追加）。
func appendServerOnlyNote(desc string) string {
	if strings.Contains(desc, serverOnlyNote) {
		return desc
	}
	desc = strings.TrimRight(desc, " \t\r\n")
	if desc == "" {
		return serverOnlyNote
	}
	return desc + serverOnlyNote
}
