package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"harness-go/internal/agent"
	"harness-go/internal/apperr"
	"harness-go/internal/approval"
	"harness-go/internal/events"
	"harness-go/internal/llm"
	"harness-go/internal/model"
	"harness-go/internal/prompt"
	"harness-go/internal/sop"
	"harness-go/internal/store"
)

// ErrRunNotRunning 停止一个不在运行的 Run。
var ErrRunNotRunning = errors.New("service: Run 未在运行")

// RunServiceOptions Run 用例依赖。
type RunServiceOptions struct {
	Main       *store.MainStore
	Sessions   *store.SessionStore
	Engine     *agent.Engine
	SystemBase string
	// CoreSOPFunc 动态核心 SOP 源（agent-core）。
	//
	// 每 Run 调用一次，返回的是「SystemBase 的实质内容」——即出厂内置
	// （internal/sop/builtin/agent-core.md，embed）或运行时覆盖（data/sop/agent-core.md）。
	// 不缓存 → 界面改完**下一轮对话即生效**，无需重启/重编译。
	//
	// 为 nil 或返回空串时退回 SystemBase 静态值（降级不注入空系统提示）。
	CoreSOPFunc func() string
	// RulesFunc 动态原生 SOP 规则源（工程作业程序）。
	//
	// 参数为会话事实（IsSub / PlanMode / SessionID），由本服务按会话如实填写；
	// 返回已渲染的规则行（含序号）。不缓存 → 用户关掉某条规范后下一轮即生效。
	//
	// 与 CoreSOPFunc 的关系：core 是人格段（可被用户覆盖），本字段是规则清单
	// （代码真源、可逐条启停）。两者拼接顺序为 core → ## 工作区 → 规则。
	RulesFunc func(ctx context.Context, rc sop.Context) []string
	// WorkDir 服务端进程工作目录（工具相对路径的实际落盘根）。
	// 仅用于在「会话未绑定工作区」时向模型如实交代边界，不冒充用户的绑定目录。
	WorkDir string
	// SOP 静态 SOP 注入（启动期固定；测试/降级用）。
	SOP []string
	// SOPFunc 动态 SOP 源（阶段 G），按**会话绑定的工作区**读取
	// <ws>/.harness/sop/*.md，返回空切片表示项目无 SOP。
	//
	// 参数 wsPath 由 RunService 在每 Run 时按当前会话传入 —— 改造前本函数不接收
	// 参数、经 host.Workspace() 读目录，而该 root 在进程启动时固化，导致切到
	// 别的项目会话仍读到旧项目 SOP 的串味问题（本次修复）。
	SOPFunc func(wsPath string) []string
	Tools   []prompt.ToolRef
	// ToolRefs 动态工具注入（优先于静态 Tools）：每轮重新取，
	// 保证 PATCH /tools/tiers 改档后「下一轮对话生效」。
	ToolRefs func() []prompt.ToolRef
	// ToolView 按会话归属设备投影工具视图（需求 2：客户端空间只看到该设备实际
	// 装了的工具 + 服务端专属工具）。
	//
	// 装配契约：ToolView.BaseRefs 应绑定**与本字段同一来源**的全量提供者
	// （toolRunner.PromptRefs）。为 nil 时退化为「ToolRefs 原样注入」（改造前行为，
	// 保证既有测试与降级部署零回归）。
	ToolView *ToolView
	// ToolSelector 动态工具检索（D-2）：按本轮输入从索引召回 deferred 工具，
	// 命中者本轮注入全量定义。为 nil 时退化为「deferred 只进索引」（与 D 之前行为一致）。
	ToolSelector ToolSelector
	// Memory 记忆四层召回源（D-3）：每 Run 召回一次 L0/L1 常驻块与 L2/L3 检索块。
	// 为 nil 时不注入记忆（行为与 D-3 之前一致）。召回失败降级为空块，不阻断对话。
	Memory MemorySource
	// Attachments 对话附件存储（对话框粘贴截图/选文件）。
	//
	// 为什么 RunService 要持有它：创建 Run 时必须做**两件不可分割**的事——
	//   ① 校验「前端声称的 hash 确实已上传」（fail-closed，绝不把死链写进消息）；
	//   ② 把附件清单拼进本轮 UserInput（否则模型不知道用户发了图）。
	// 为 nil 时退化为「忽略附件」（旧部署/单测），文本对话行为完全不变。
	Attachments *AttachmentService
	// Gate 审批闸门（B-3）：引擎登记的待决项由本服务经 DecideApproval 提交，
	// 不注入时审批端点返回 unavailable（不静默成功）。
	Gate *approval.Gate
	// StrictApprovalDevice 高风险审批是否**仅限执行端设备**确认（C-7 跨端仲裁）。
	// 默认 false：只做审计不阻断（避免把浏览器端用户锁死）。
	StrictApprovalDevice bool
	// Catalog 工具风险目录（能力天花板过滤用）：nil 时无法得知工具风险级，
	// filterTools 将**保守地保留全部工具**（不能凭空判定谁危险），
	// 此时仅依赖引擎侧 ToolPolicy 兜底短路，安全性不降级。
	Catalog agent.ToolCatalog
	// Hub 设备在线判定（能力天花板用）：nil 时所有设备空间一律视为离线（失败即关闭）。
	//
	// 为什么必须注入：设备空间的能力天花板取决于「归属设备此刻是否在线」——
	// 这是运行时事实，只在设备域 Hub 里。nil Hub 绝不等于「全部在线」，
	// 而是「无法确认在線」→ 按离线处理（fail-closed），宁可降级为零工具。
	Hub HubOnline
	// Events Run 事件发布源（per-Run），用于「未选择模型」的即时收口语义。
	//
	// 为什么服务层也需要它：未选模型的 Run **不进引擎**（不调模型、不耗 token），
	// 因此没有引擎来发终态事件；但前端有乐观气泡在转圈，必须有人告诉它「已结束」。
	// nil 时跳过发布（单测/降级），DB 仍是唯一权威。
	Events agent.EventPublisher
	// SessionChanges 会话列表级变更观察者；nil 时纯写库不广播（单测/降级）。
	//
	// 由装配层（cmd）注入 sessionbus 适配器，让各端对话列表的「运行中」徽标
	// 与 Run 生命周期同步（Run 一创建即可见，终态即消失）。
	SessionChanges SessionChangePublisher
}

// RunService Run 用例：创建（异步执行）/ 停止 / 查询 / 启动恢复。
type RunService struct {
	main       *store.MainStore
	sessions   *store.SessionStore
	engine     *agent.Engine
	systemBase string
	// coreSOPFunc 动态核心 SOP 源（agent-core）；nil 表示用静态 systemBase。
	coreSOPFunc func() string
	// rulesFunc 动态原生 SOP 规则源；nil 表示不注入规则段（降级为旧行为）。
	rulesFunc func(ctx context.Context, rc sop.Context) []string
	workDir   string
	sop       []string
	sopFunc   func(wsPath string) []string
	tools     []prompt.ToolRef
	toolRefs  func() []prompt.ToolRef
	// toolView 按会话投影工具视图；nil 表示不投影（ToolRefs 原样注入）。
	toolView *ToolView
	gate     *approval.Gate
	// toolSelector 动态工具检索（D-2）；nil 表示不做动态检索。
	toolSelector ToolSelector
	// memory 记忆四层召回源（D-3）；nil 表示不注入记忆。
	memory MemorySource
	// attachments 对话附件存储；nil 表示忽略附件（旧部署/单测，文本对话零回归）。
	attachments *AttachmentService
	// strictApproval 跨端审批仲裁是否强制「执行端设备确认」（C-7）。
	strictApproval bool
	// catalog 工具风险目录（能力天花板过滤用）；nil 时 filterTools 保留全部工具。
	catalog agent.ToolCatalog
	// hub 设备在线判定；nil 时设备空间一律按离线处理（fail-closed）。
	hub HubOnline
	// events Run 事件发布源；nil 时不发布终态事件（DB 仍是权威）。
	events agent.EventPublisher
	// changes 会话摘要变更观察者（会话列表级 SSE）；nil 时纯写库不广播。
	//
	// 为什么 RunService 也需要它：Run 创建时会把 last_run_status 投影成 pending
	// （本文件 AddTokensAndStatus 直调 store，**绕过** agent.SummaryWriter），
	// 若不在此处广播，各端的「运行中」脉冲点要等下一帧才出现。
	changes SessionChangePublisher

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	// runDevices 设备 → 进行中 Run 的反向索引（R3 设备离线自动中断）。
	//
	// 为什么需要：cancels 是 runID → cancel 单向表，设备离线时无法反查
	// 「这台设备上还跑着哪些 Run」。缺了它就只能全表扫描 + 逐条查库判断归属。
	//
	// 只登记**执行面归属该设备**的 Run：服务端内置空间（ExecutionDeviceID 为空）
	// 的 Run 永不进索引 —— 服务端恒在线，不该被任何设备离线事件波及。
	runDevices map[string]map[string]struct{}
	// guidanceChans 运行中引导通道（§4.2）：runID → guidanceEntry{ch, sessionID}（容量 16）。
	// 与 cancels 同生命周期：Run 创建时注册、终态注销；Run 已结束的引导返回 409。
	//
	// 【2026-11 缺陷修复 · 勿回退】必须绑定 **owner sessionID**：前端 useChat 的
	// currentRunId 是模块级单例，切会话不重置 ——「A 会话 Run 进行中 → 新建 B 会话发消息」
	// 会 POST 到 /sessions/{B}/runs/{A}/guidance。旧实现只按 runID 命中通道，然后拿
	// URL 里的 B 会话 id 去 Append：消息被写进**错的会话库**（B 库里出现 run_id 属于 A
	// 的孤儿 user 消息，runs 表为空、永无回复），同时被 A 的引擎回灌进历史尾部污染
	// 前缀缓存。故这里必须存下 owner 供入口比对（见 Guidance）。
	guidanceChans sync.Map
}

// guidanceEntry 引导通道 + 归属会话（并发安全：值一经 Store 即不可变）。
type guidanceEntry struct {
	ch        chan *model.Message
	sessionID string
}

// NewRunService 创建 Run 用例。
func NewRunService(opts RunServiceOptions) *RunService {
	return &RunService{
		main:           opts.Main,
		sessions:       opts.Sessions,
		engine:         opts.Engine,
		systemBase:     opts.SystemBase,
		coreSOPFunc:    opts.CoreSOPFunc,
		rulesFunc:      opts.RulesFunc,
		workDir:        opts.WorkDir,
		sop:            opts.SOP,
		sopFunc:        opts.SOPFunc,
		tools:          opts.Tools,
		toolRefs:       opts.ToolRefs,
		toolView:       opts.ToolView,
		gate:           opts.Gate,
		toolSelector:   opts.ToolSelector,
		memory:         opts.Memory,
		attachments:    opts.Attachments,
		strictApproval: opts.StrictApprovalDevice,
		catalog:        opts.Catalog,
		hub:            opts.Hub,
		events:         opts.Events,
		changes:        opts.SessionChanges,
		cancels:        make(map[string]context.CancelFunc),
	}
}

// SetTraceSink 后置注入审计日志端口（启动装配期调用一次）。
//
// 后置注入的原因：审计日志库族依赖 settings 服务，而引擎在 settings 之前构造。
// 禁止在 Run 运行期间热替换（调用方须保证只在启动阶段调用）。
func (s *RunService) SetTraceSink(sink agent.TraceSink) {
	if s == nil || s.engine == nil {
		return
	}
	s.engine.SetTraceSink(sink)
}

// SetHub 后置注入设备在线判定（启动装配期调用一次）。
//
// 为什么必须后置注入：设备域 Hub 的构造依赖 logger / 网关配置，晚于 RunService 装配；
// 若强行走构造注入就要重排 main.go 的装配顺序，牵连更大。
//
// 🚨 未注入（nil）时所有设备空间一律按离线处理（fail-closed → 零工具），
// 这是安全的降级方向；绝不会因为「不知道设备在不在线」就放行工具。
func (s *RunService) SetHub(hub HubOnline) {
	if s == nil {
		return
	}
	s.hub = hub
}

// appendRules 把原生 SOP 规则段追加到系统提示（未装配规则源时原样返回）。
//
// 抽成方法而不是内联：主 Run 与子 Run 必须走同一条装配口径，
// 差异只在 isSub 这个会话事实（决定 main_only / sub_only 的作用域切换）。
func (s *RunService) appendRules(ctx context.Context, system, sessionID string, isSub bool) string {
	if s == nil || s.rulesFunc == nil {
		return system
	}
	rc := sop.Context{SessionID: sessionID, IsSub: isSub}
	return composeRulesSection(system, s.rulesFunc(ctx, rc))
}

// currentTools 返回本轮应注入的工具定义（动态优先）。
func (s *RunService) currentTools() []prompt.ToolRef {
	if s.toolRefs != nil {
		return s.toolRefs()
	}
	return s.tools
}

// currentToolsFor 返回**该会话**可见的工具定义（工具视图唯一入口的调用点）。
//
// 与 currentTools 的分工：
//   - currentTools 保持「无会话上下文的全量」语义（既有测试与 selectTools 复用）；
//   - 本方法是 RunRequest.Tools 的唯一来源 —— 必须带上 sess，才能按归属设备投影。
//
// 🚨 fail-closed：视图解析失败时返回 nil（零工具），绝不回落全量。回落全量等于
// 把「不知道这台设备装了什么」变成「随便调什么」，正是需求 2 要消除的行为。
// 这与 resolveToolPolicy 的 fail-closed 方向一致（两处都宁可少给）。
//
// toolView 为 nil（未装配/降级）时退化为 currentTools，保证零回归。
func (s *RunService) currentToolsFor(ctx context.Context, sess *model.Session) []prompt.ToolRef {
	if s.toolView == nil {
		return s.currentTools()
	}
	return s.toolView.RefsOrNone(ctx, sess)
}

// 执行面归属解析的两类**归属异常**（L1 fail-closed）。
//
// 历史缺陷（勿回退）：executionDeviceID 曾对这两种情形静默返回空串，而空串在
// RunRequest.ExecutionDeviceID 的语义是「服务端内置空间，允许本地执行」——
// 于是「空间查不到（悬空外键）」与「空间没绑设备」都被当成了 ws-server，
// 工具在服务端宿主机上执行，正是用户实测故障的根因。
// 现在它们必须显式报错，由调用点把 Run 收口为 failed 终态。
var (
	// ErrExecutionHostDangling 会话绑定的 workspace_id 在库中查不到（悬空外键/已删除）。
	ErrExecutionHostDangling = apperr.New(apperr.CodeConflict,
		"会话绑定的工作空间不存在（悬空外键），已拒绝降级到服务端本地执行，请重新选择工作空间")
	// ErrExecutionHostUnbound 非内置工作空间没有归属设备（未绑定设备）。
	ErrExecutionHostUnbound = apperr.New(apperr.CodeConflict,
		"会话绑定的工作空间未绑定执行设备，已拒绝降级到服务端本地执行，请先在桌面端绑定该空间")
)

// executionDeviceID 解析本次 Run 的**执行面归属设备**（D7 执行面归属铁律）。
//
// 语义：工具必须落在「会话绑定工作空间所归属的那台设备」上，而不是任意在线设备，
// 更不是服务端本地。返回空串**仅两种情况合法**：
//   - 会话未绑定工作空间（协议 §3.3「无执行面」纯对话）；
//   - 内置服务端空间 ws-server（执行面就是服务端本地）。
//
// 🚨 其余任何「解析不出来」的情形一律返回明确错误（fail-closed），绝不静默返回空串：
// 空串会被下游当成 ws-server → 工具在服务端本地执行 → 错误执行而非功能缺失。
// 这与 resolveToolPolicy 的判定必须同源：一个拒绝工具、另一个却把请求派到本地，
// 两者不对称就是本轮故障的成因。
//
// 为什么必须逐层透传而不是让派发器自己挑：`Dispatcher.candidates` 在未指定
// DeviceID 时会退化为「全部在线设备按 ID 排序取首个」——会话绑的是手机 A，
// 写文件却可能落到桌面端 B 上。这是错误执行而非功能缺失。
func (s *RunService) executionDeviceID(ctx context.Context, sess *model.Session) (string, error) {
	if s == nil || s.main == nil || sess == nil {
		// 装配期防御（非业务场景）：保持既有「空 + nil」语义，不引入新的失败面。
		return "", nil
	}
	wsID := strings.TrimSpace(sess.WorkspaceID)
	if wsID == "" {
		// 纯对话会话（无 workspace_id）：协议 §3.3「无执行面」，空串是正确语义。
		return "", nil
	}
	ws, err := s.main.Workspaces().Get(ctx, wsID)
	if err != nil {
		// 悬空外键：不得当成服务端空间（否则工具落到服务端本地执行）。
		return "", ErrExecutionHostDangling
	}
	// 内置服务端空间：执行面就是服务端本地（唯一合法的空串来源）。
	if ws.ID == store.BuiltinWorkspaceServerID {
		return "", nil
	}
	deviceID := strings.TrimSpace(ws.DeviceID)
	if deviceID == "" {
		// 非内置空间却没有归属设备：归属异常，不得本地执行。
		return "", ErrExecutionHostUnbound
	}
	return deviceID, nil
}

// resolveToolPolicy 判定该会话的**工具能力策略**——工作空间能力天花板的唯一裁决入口。
//
// 【唯一入口铁律】工作空间能力判定**只在本函数实现**，其他任何位置（引擎、API 层、
// 前端）都不得重复实现第二套规则，否则两处漂移会直接变成越权漏洞。
// 依据：docs/工作空间模型与三端能力收口协议.md §4.1。
//
// 规则（fail-closed：查不到一律从严）：
//   - session.WorkspaceID 为空 → none（纯对话，无执行宿主）；
//   - workspace 查不到（悬空外键/已删除）→ none；
//   - workspace 是内置服务端空间（ws-server）→ full（服务端自身恒在线，D8）；
//   - workspace.DeviceID 为空（非内置）→ none（未绑定设备，D1）；
//   - 归属设备已删除 / 已解绑（revoked）→ none（D4：空间保留但无宿主）；
//   - 归属设备不在线 → none（D3：**绝不降级到服务端本地执行**）；
//   - workspace.Kind == mobile → readonly（移动端可对话+图片识别，禁写禁命令）；
//   - kind 为 server/desktop/browser 且设备在线 → full。
//
// 第二个返回值为拒绝文案，用于 Engine 短路时展示给模型。
func (s *RunService) resolveToolPolicy(ctx context.Context, sess *model.Session) (agent.ToolPolicy, string) {
	if sess == nil {
		return agent.ToolPolicyReadonly, policyReasonNoWorkspace
	}
	wsID := strings.TrimSpace(sess.WorkspaceID)
	if wsID == "" {
		// 纯对话会话（无 workspace_id）：协议 §3.3 的「无执行面」。
		//
		// 给 readonly 而非 none 的理由：只读工具（read_file / echo / 检索）不需要
		// 执行宿主参与，纯对话里读代码上下文是正常刚需；而 write / command 必须
		// 有设备或服务端空间承接，无归属时一律拒绝。
		// 这与旧 DenyTools（只拦 command+danger）的差别在于：**write 现在也被拦下**，
		// 补上了「纯对话能偷偷改文件」的漏洞。
		return agent.ToolPolicyReadonly, policyReasonNoWorkspace
	}
	if s.main == nil {
		return agent.ToolPolicyReadonly, policyReasonNoWorkspace
	}
	ws, err := s.main.Workspaces().Get(ctx, wsID)
	if err != nil {
		// 悬空引用：宁可拒绝也不放宽（fail-closed）。
		return agent.ToolPolicyNone, policyReasonUnbound
	}
	if !ws.Kind.Valid() {
		return agent.ToolPolicyNone, policyReasonUnbound
	}
	// 内置服务端空间：恒在线（它就是服务端自身），不参与设备在线判定。
	if ws.ID == store.BuiltinWorkspaceServerID {
		if ws.Kind == model.WorkspaceKindMobile {
			// 移动端工作空间：按端侧真实申报的工具清单裁决（见 mobile_tool_policy.go）。
			// 未申报工具 → None（与 2026-11 收紧口径逐字一致）；申报了 → readonly。
			return mobileToolPolicyOf(ctx, s.main, ws.DeviceID)
		}
		// 【R1b 纯对话无工具调用】绑服务端空间但**无项目** = 纯对话。
		//
		// 语义：纯对话只是「聊天 + 看历史」，不应具备在服务端宿主机上执行命令/写文件的能力。
		// 这与「级联删除不得把会话迁到 ws-server（防提权）」的安全铁律同源：
		// 若迁过去的会话拿到 full，等于给了绕过设备归属的后门。
		//
		// 有项目则维持 full：项目意味着用户已明确声明工作目录与执行意图。
		if strings.TrimSpace(sess.ProjectID) == "" {
			return agent.ToolPolicyReadonly, policyReasonPureChat
		}
		return agent.ToolPolicyFull, ""
	}
	// 非内置空间必须有可用设备宿主，否则任何工具都只能落到服务端本地执行（D8 明令禁止）。
	if strings.TrimSpace(ws.DeviceID) == "" {
		return agent.ToolPolicyNone, policyReasonUnbound
	}
	dev, err := s.main.Devices().Get(ctx, ws.DeviceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return agent.ToolPolicyNone, policyReasonDeviceMissing
		}
		return agent.ToolPolicyNone, policyReasonUnbound
	}
	if dev.RevokedAt != nil {
		return agent.ToolPolicyNone, policyReasonDeviceRevoked
	}
	// 移动端工作空间：按端侧真实申报的工具清单裁决（见 mobile_tool_policy.go）。
	//
	// 🚨 顺序铁律（改造后仍然成立）：必须在「设备离线」判断**之前**裁决。
	// 改造前移动端恒零工具，与设备是否在线无关；改造后若设备申报了工具，离线时下面
	// policyReasonOffline 分支会正确给出「对话已暂停」，语义比原来更准。
	// 反之若放到离线判定之后，未申报工具的移动端会拿到「恢复在线后自动可用」的误导文案
	// ——那正是 workspace_service.go:354-358 记载的历史坑。
	if ws.Kind == model.WorkspaceKindMobile {
		p, reason := mobileToolPolicyOf(ctx, s.main, ws.DeviceID)
		if p == agent.ToolPolicyNone {
			return p, reason
		}
		// 🚨 申报了工具也不得跳过在线判定：移动端没有本地执行面，离线即无宿主。
		// 并且这里必须**显式**返回 readonly —— 掉到函数末尾的 `return Full` 会让
		// 移动端拿到全量工具（write/command 全开），是本改造最高危的错误路径。
		if s.hub == nil || !s.hub.Online(ws.DeviceID) {
			return agent.ToolPolicyNone, policyReasonOffline
		}
		return agent.ToolPolicyReadonly, ""
	}
	if s.hub == nil || !s.hub.Online(ws.DeviceID) {
		return agent.ToolPolicyNone, policyReasonOffline
	}
	return agent.ToolPolicyFull, ""
}

// filterTools 按能力天花板过滤工具注入列表（协议 §4.1）。
//
// 为什么在注入阶段就过滤：让模型**根本看不到**被禁工具的 schema，
// 比"事后拒绝"更省 token、更少无效轮次；引擎侧的 ToolPolicy 短路是兜底
// （防止历史上下文或已被删除的工具名仍被模型尝试调用）。
//
// 保守原则：catalog 为 nil（无法得知风险级）时**不过滤**，宁可依赖引擎兜底，
// 也不凭工具名猜测风险——猜错会把安全工具的注入也砍掉，损害正常对话。
//
// 🚨 policy == none 时不依赖 catalog：那是「全部剔除」的绝对语义，
// 连风险级都不需要知道，因此即使 catalog 为 nil 也必须全量清空
// （否则「零工具」契约在未装配 catalog 的部署下会静默失效）。
func (s *RunService) filterTools(refs []prompt.ToolRef, policy agent.ToolPolicy) []prompt.ToolRef {
	if len(refs) == 0 {
		return refs
	}
	// none：全部剔除，与 catalog 是否装配无关。
	if policy == agent.ToolPolicyNone {
		return nil
	}
	if policy == agent.ToolPolicyFull && s.catalog == nil {
		return refs
	}
	if s.catalog == nil {
		return refs
	}
	out := make([]prompt.ToolRef, 0, len(refs))
	for _, ref := range refs {
		risk, ok := s.catalog.Risk(ref.Name)
		if !ok {
			// 风险级未知：保守保留（catalog 未覆盖 ≠ 危险）。
			out = append(out, ref)
			continue
		}
		if !policy.Allows(risk) {
			continue
		}
		out = append(out, ref)
	}
	return out
}

// currentSOP 返回本轮 SOP 全量注入（动态源优先；空 = 项目未配置 SOP）。
//
// wsPath 传当前会话绑定的工作区，保证「读的是本会话所属项目」的 SOP ——
// 不再依赖进程启动时固化的 host root（原串味问题根因）。
func (s *RunService) currentSOP(wsPath string) []string {
	if s.sopFunc != nil {
		return s.sopFunc(wsPath)
	}
	return s.sop
}

// selectTools 动态检索本轮需注入全量定义的 deferred 工具（D-2）。
//
// 返回 nil 表示「不做动态提升」—— 此时 Builder 的行为与 D 之前完全一致
// （deferred 只进索引），保证未装配检索时零回归。
func (s *RunService) selectTools(ctx context.Context, userInput string) []string {
	if s.toolSelector == nil {
		return nil
	}
	return s.toolSelector.SelectForPrompt(ctx, userInput, s.currentTools())
}

// selectToolsFor 按会话可见集做动态检索（与 currentToolsFor 同源）。
//
// 为什么必须同源：检索器若仍以「全量」为索引，会把本会话压根不可见的 deferred
// 工具提升进本轮注入 —— 等于绕过工具视图（显示层过滤了、检索层又塞回来）。
func (s *RunService) selectToolsFor(ctx context.Context, userInput string, sess *model.Session) []string {
	if s.toolSelector == nil {
		return nil
	}
	return s.toolSelector.SelectForPrompt(ctx, userInput, s.currentToolsFor(ctx, sess))
}

// recallMemory 记忆召回（D-3）。失败返回空块并继续（不阻断对话），
// 错误经返回值上抛的调用方（CreateRunAs）直接丢弃 —— 与 TouchMessage 摘要回写同口径。
func (s *RunService) recallMemory(ctx context.Context, userInput string) (core, tail string) {
	if s.memory == nil || strings.TrimSpace(userInput) == "" {
		return "", ""
	}
	core, tail, err := s.memory.RecallBlocks(ctx, userInput)
	if err != nil {
		return "", "" // 召回降级：空块不阻断 Run（MemorySource 契约）
	}
	return core, tail
}

// validateAttachments 校验并归一化本轮附件清单。
//
// 三件事：
//  1. 去重（同一张图被重复粘贴/一次上传两次回调）——按 hash 去重，保留首个；
//  2. hash 归一化 + 白名单校验（防路径穿越与脏串）；
//  3. 存在性校验（fail-closed：不存在直接 400，不把死链写进消息）。
//
// 附件子系统未接线（s.attachments == nil）时**不清空**而是原样返回：
// 旧部署没有附件存储，前端也不可能上传成功，此时走原路径即可；
// 若强行报错反而会让「装配不全的单测」全部失败。
func (s *RunService) validateAttachments(atts []model.MessageAttachment) ([]model.MessageAttachment, error) {
	if len(atts) == 0 {
		return nil, nil
	}
	if s.attachments == nil {
		return atts, nil
	}
	seen := make(map[string]struct{}, len(atts))
	out := make([]model.MessageAttachment, 0, len(atts))
	hashes := make([]string, 0, len(atts))
	for _, a := range atts {
		hash, err := NormalizeAttachmentHash(a.Hash)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[hash]; dup {
			continue
		}
		seen[hash] = struct{}{}
		a.Hash = hash
		out = append(out, a)
		hashes = append(hashes, hash)
	}
	if missing, err := s.attachments.Satisfy(hashes); err != nil {
		if missing != "" {
			return nil, apperr.New(apperr.CodeInvalidArgument,
				"附件未上传或已过期：%s", missing)
		}
		return nil, err
	}
	return out, nil
}

// buildAttachmentParts 把本轮附件转成可直接下发给模型的多模态片段。
//
// 不符合条件时返回 nil（纯文本轮次，行为与改造前一致）：
//   - 无附件 / 附件子系统未接线；
//   - 主对话模型不具备 vision 能力（此时发 image_url 会被上游直接拒绝整轮请求，
//     比「不发」危险得多 —— 这正是必须按能力裁决而不能无条件发送的原因）；
//   - 单个附件超限或读取失败（跳过该张，不阻断其余图片）。
//
// 上限口径：单张 ≤ 8MB 原始字节、单轮 ≤ 4 张。为什么是这两个数：
// 主流视觉模型的图像 encoder 对超大图会自行缩放，但**请求体本身**仍会被网关按
// base64 后的体积限流（8MB 原始 → 约 11MB base64），4 张足以覆盖「截图 + 对比图」
// 的正常粘贴场景，再多就该引导用户分轮发送。
func (s *RunService) buildAttachmentParts(atts []model.MessageAttachment, modelRef string) []llm.ContentPart {
	if len(atts) == 0 || s.attachments == nil {
		return nil
	}
	// 能力未知（providers 表不可读）时按「不支持 vision」处理（fail-closed）：
	// 宁可退化成文本引导让模型调工具，也绝不发一个会被上游拒绝整轮请求的 image_url。
	if !s.modelSupportsVision(modelRef) {
		return nil
	}
	const (
		maxBytesPerPart = 8 << 20
		maxPartsPerTurn = 4
	)
	parts := make([]llm.ContentPart, 0, maxPartsPerTurn)
	for _, a := range atts {
		if len(parts) >= maxPartsPerTurn {
			slog.DebugContext(context.Background(),
				"本轮附件超出单轮上限，剩余图片不再注入多模态通道（仍出现在文本清单里）",
				"limit", maxPartsPerTurn, "total", len(atts))
			break
		}
		hash, err := NormalizeAttachmentHash(a.Hash)
		if err != nil {
			continue
		}
		data, mime, rErr := s.attachments.ReadRaw(hash)
		if rErr != nil {
			// 读取失败不阻断：该图退化为文本清单里的「文件名 + hash」，模型仍知道它存在。
			slog.WarnContext(context.Background(), "附件字节读取失败，本轮跳过该图片的多模态注入",
				"hash", hash, "error", rErr)
			continue
		}
		if len(data) == 0 {
			continue
		}
		if int64(len(data)) > maxBytesPerPart {
			slog.WarnContext(context.Background(), "附件超过多模态单张上限，本轮跳过该图片",
				"hash", hash, "bytes", len(data), "limit", maxBytesPerPart)
			continue
		}
		// 非图片 MIME 不进 image parts：把 PDF/zip 当图片发会被上游判为非法图片。
		if !strings.HasPrefix(mime, "image/") {
			continue
		}
		parts = append(parts, llm.ContentPart{
			Type:  llm.ContentPartImage,
			Image: data,
			MIME:  mime,
		})
	}
	if len(parts) == 0 {
		return nil
	}
	return parts
}

// modelSupportsVision 判定本轮主对话模型是否具备视觉能力（读 providers.model_caps）。
//
// 为什么必须按真实能力裁决：OpenAI 兼容类上游收到「不支持图像」的模型 + image_url
// 会**整轮 400 失败**（不是忽略该片段）。因此「无条件发送」等于给非视觉模型埋雷。
// 判据来源与「设置 → 模型」界面同源（providers.model_caps_json），保证用户勾选什么
// 就信什么，不引入第二份能力清单。
//
// modelRef 形态为 `providerID/modelID`（会话模型引用），因此先按首个 "/" 切分；
// 找不到厂商或能力字段缺失一律返回 false（fail-closed）。
func (s *RunService) modelSupportsVision(modelRef string) bool {
	ref := strings.TrimSpace(modelRef)
	if ref == "" || s.main == nil {
		return false
	}
	// providerID 本身不含 "/"（UUID 形态），modelID 常含 "/"（如 deepseek/deepseek-v4.1），
	// 因此必须切**第一个**分隔符，不能 LastIndex。
	pid, mid, ok := strings.Cut(ref, "/")
	if !ok || strings.TrimSpace(pid) == "" || strings.TrimSpace(mid) == "" {
		return false
	}
	p, err := s.main.Providers().Get(context.Background(), pid)
	if err != nil || p == nil {
		return false
	}
	for _, c := range p.ModelCaps[strings.TrimSpace(mid)] {
		if strings.EqualFold(strings.TrimSpace(c), "vision") {
			return true
		}
	}
	return false
}

// attachmentPromptPrefix 把附件清单渲染成注入模型输入的前缀段。
//
// 为什么拼进 UserInput 而不是单独一条 system/user 消息：
// Builder 只把「本轮 UserInput」置尾拼进最后一条 user 消息，额外插一条历史消息
// 会打乱轮次边界（压缩与 sinking 都按 user 消息切轮），且会让前缀缓存每轮变化。
//
// 🚨 路径口径铁律（本次修的核心缺陷）：注入的必须是**工作区内可执行的相对路径**。
// 改造前注入的是服务端 data 目录绝对路径（data/attachments/xx/<sha>），而
// read_file / recognize_image 只接受工作区相对路径，且这些工具多数在**端侧设备**
// 上执行 —— 那条绝对路径在端侧根本不存在。实测后果：模型拿到不可执行的路径后
// 只能 glob 猜文件，最终答「本会话没有 recognize_image 可用」并放弃。
// 因此这里先把字节物化到 <workspace>/.harness/tmp/attachments/，再注入相对路径。
func (s *RunService) attachmentPromptPrefix(ctx context.Context, atts []model.MessageAttachment, workspaceDir string) string {
	if len(atts) == 0 {
		return ""
	}
	var pathFor func(string) string
	if s.attachments != nil {
		// 物化失败（工作区不可写、磁盘满）只是降级为「只有文件名与 hash」，
		// 绝不阻断正文送达 —— 附件是增强项，不是正确性前提。
		pathFor = func(hash string) string {
			rel, err := s.attachments.MaterializeForPrompt(hash, workspaceDir)
			if err != nil {
				slog.WarnContext(ctx, "附件物化到工作区失败，本轮降级为仅注入文件名",
					"hash", hash, "workspace", workspaceDir, "error", err)
				return ""
			}
			return rel
		}
	}
	lines := model.FormatAttachmentLines(atts, pathFor)
	if lines == "" {
		return ""
	}
	return "【本轮用户附带以下附件】\n" + lines +
		"\n（附件已保存在工作区，路径为**工作区相对路径**，可直接用 read_file / " +
		"recognize_image(path=\"<上面的路径>\") 读取；不要拼接其它前缀）\n\n"
}

// CreateRun 写入用户消息 + 创建 Run(pending) + 异步执行。
//
// 返回后 Run 可能仍在 pending/running —— 调用方拿 run_id 去订阅 SSE。
func (s *RunService) CreateRun(ctx context.Context, sessionID, userInput, modelRef string) (*model.Run, error) {
	return s.CreateRunAs(ctx, sessionID, userInput, modelRef, "")
}

// CreateRunAs 同 CreateRun，但显式声明**执行端设备**（阶段 C-6）。
//
// deviceID 非空表示该 Run 由端侧发起/驱动：引擎会以它为会话租约持有者，
// 抢占旧端（epoch+1）并推送 lease.revoked。空串 = 服务端本地执行面。
//
// 只做传递不做校验：设备合法性由 WS 网关/执行面路由保证，这里校验会引入
// 「服务端 Run 被设备表状态卡住」的隐性耦合。
func (s *RunService) CreateRunAs(ctx context.Context, sessionID, userInput, modelRef, deviceID string) (*model.Run, error) {
	return s.CreateRunAsWithAttachments(ctx, sessionID, userInput, modelRef, deviceID, nil)
}

// CreateRunAsWithAttachments 同 CreateRunAs，但携带本轮附件（对话框粘贴的截图/文件）。
//
// 附件处理铁律（两条，缺一即是假功能）：
//  1. **校验后再落库**：每个 hash 都必须在附件存储里真实存在，否则 400 拒绝整轮。
//     若把未上传的 hash 写进消息，历史回放就是死链、bundle 打包会静默漏件。
//  2. **必须让模型知道附件存在**：纯文本通道传不了图片字节，因此把附件清单
//     （文件名/类型/体积/服务端绝对路径）拼进本轮 UserInput，模型才能用
//     read_file / recognize_image 主动读取。不注入就等于「用户发了图，模型不知情」。
//
// 落库形态：messages.attachments_json 存元信息数组（model.MessageAttachment），
// 正文 Content 保持**用户原文**不被污染 —— 前端正文与附件是两套渲染。
func (s *RunService) CreateRunAsWithAttachments(
	ctx context.Context, sessionID, userInput, modelRef, deviceID string, atts []model.MessageAttachment,
) (*model.Run, error) {
	return s.createRun(ctx, sessionID, userInput, modelRef, deviceID, "", atts)
}

// CreateRunWithSystem 同 CreateRunAs，但允许覆盖本轮 SystemBase（P1 OpenAI 兼容端点：
// 客户端 system 消息优先）。空串 = 服务默认系统提示（行为不变）。
func (s *RunService) CreateRunWithSystem(ctx context.Context, sessionID, userInput, modelRef, deviceID, systemBase string) (*model.Run, error) {
	return s.createRun(ctx, sessionID, userInput, modelRef, deviceID, systemBase, nil)
}

// createRun Run 创建的**唯一实现**（对外各变体全部转调此处）。
//
// 参数 atts 为本轮附件元信息（可为空）：非空时会先做存在性校验，
// 再把附件清单注入模型输入，并写入 messages.attachments_json。
func (s *RunService) createRun(
	ctx context.Context, sessionID, userInput, modelRef, deviceID, systemBase string, atts []model.MessageAttachment,
) (*model.Run, error) {
	// 附件先校验再放行（在任何落库/建库之前）：失败时整轮零副作用，
	// 绝不留下「消息已存、Run 未建」的半截状态。
	atts, err := s.validateAttachments(atts)
	if err != nil {
		return nil, err
	}
	if userInput == "" {
		// 只有附件也能发送：`userInput` 空但有附件时给一句占位正文，
		// 否则「粘贴截图直接回车」会被判成空输入拒掉（用户视角就是粘贴没反应）。
		if len(atts) > 0 {
			userInput = "（请查看以下附件）"
		} else {
			return nil, invalidArg("用户输入不能为空")
		}
	}

	// 校验会话存在（只读主库）
	sess, err := s.main.Sessions().Get(ctx, sessionID)
	if err != nil {
		return nil, wrapStoreErr(err, apperr.CodeSessionNotFound, "会话不存在")
	}
	// 【R2 对话准入·物理层拦截】归属设备离线 → 拒绝发起 Run。
	//
	// 为什么必须在 sess.Acquire 之前：一旦走到下方便会写用户消息、建会话库文件、
	// 再调模型。离线时这些都该**零发生**——消息不落库、模型不被调用、token 不消耗。
	//
	// 这是与 resolveToolPolicy（工具准入/上下文层）**不同层次**的第二道闸：
	//   - 本层挡「发起」：设备离线时整个对话不可开始，只能查看历史；
	//   - 上层挡「跑一半掉线」：Run 进行中设备离线，工具被拒 → 由 R3 自动中断。
	// 两层是纵深防御，不可互相替代。
	//
	// 判定复用 resolveToolPolicy 的权威结果（唯一入口铁律，不写第二套规则）：
	//   - 仅当策略为 none 且原因是「设备离线」时才拦。其余 none 情形
	//     （未绑定/设备已删/已解绑）沿用既有行为——它们不是「在线状态」问题，
	//     强行拦会改变历史会话的可访问性，超出本次需求范围。
	if policy, reason := s.resolveToolPolicy(ctx, sess); policy == agent.ToolPolicyNone && reason == policyReasonOffline {
		return nil, apperr.New(apperr.CodeDeviceOffline, "%s", reason)
	}
	// 自动标题（对齐桌面端）：会话仍是默认标题时，用首条用户消息前 24 字生成；
	// 用户已手动重命名则不覆盖。失败不阻断对话（标题是体验项不是正确性项）。
	if title := deriveSessionTitle(sess.Title, userInput); title != "" {
		if rErr := s.main.Sessions().Rename(ctx, sessionID, title); rErr == nil {
			sess.Title = title
		}
	}
	if modelRef == "" {
		modelRef = sess.ModelRef
	}
	// 未选择模型 = 只保存消息、不产生回复（2026-11 产品口径）。
	//
	// 🚨 这里**不再**折算为 "default"：旧逻辑会让未选模型的会话静默落到
	// agent.default_model → fake provider 回显，用户「以为自己在聊天，其实是在
	// 跟假模型对答」。新口径：用户消息照常落库（消息记录保留、刷新可见），
	// 但本轮**不进引擎**——不调模型、不消耗 token、不产生 assistant 消息。
	noModel := strings.TrimSpace(modelRef) == ""

	sdb, err := s.sessions.Acquire(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	// ① 用户消息落库（会话库）
	userMsg := &model.Message{
		ID:        newID(),
		Role:      model.RoleUser,
		Content:   userInput,
		CreatedAt: store.NowMillis(),
	}
	// 附件元信息落库（正文保持用户原文，附件单独一列）：
	// 前端据该列渲染缩略图/文件芯片，bundle 打包据其中的 hash 收集字节。
	if len(atts) > 0 {
		if raw, mErr := json.Marshal(atts); mErr == nil {
			userMsg.AttachmentsJSON = raw
		} else {
			// 序列化失败不阻断发送（附件是增强项，正文仍要送达），但必须留痕。
			slog.WarnContext(ctx, "附件元信息序列化失败，本轮按无附件落库",
				"session", sessionID, "count", len(atts), "error", mErr)
		}
	}
	if err := sdb.Messages().Append(ctx, userMsg); err != nil {
		return nil, err
	}
	// ② 摘要回写主库（最终一致）
	_ = s.main.Sessions().TouchMessage(ctx, sessionID, userMsg.CreatedAt)

	// ③ 创建 Run
	executor := model.ExecutorServer
	if deviceID != "" {
		executor = model.ExecutorDevice
	}
	// 未选模型的 Run 直接建为终态 completed：状态机禁止 pending → completed 跳跃
	// （见 agent/state.go），而这一轮**从未真正开始执行**，伪造 pending→running
	// 只会让前端闪一下「运行中」再收口。建库即终态是最诚实的表达：
	// 「本次发送已受理且已结束，只是没有回复」。
	initialStatus := model.RunPending
	if noModel {
		initialStatus = model.RunCompleted
	}
	run := &model.Run{
		ID:        newID(),
		Status:    initialStatus,
		ModelRef:  modelRef,
		Executor:  executor,
		DeviceID:  deviceID,
		CreatedAt: store.NowMillis(),
	}
	if err := sdb.Runs().Create(ctx, run); err != nil {
		return nil, err
	}
	// 主库投影跟随真相（单一真相铁律）：Run 一创建就写 last_run_status=pending。
	//
	// sessions.last_run_status 是 session.db.runs.status 的**投影**，此前只在 Run 终态时
	// 由 SummaryWriter.AddTokensAndStatus 回写 → Run 运行期间主库仍挂着上一轮的 completed，
	// 造成两处实测缺陷：① RecoverInterrupted 按主库筛选时漏扫，进程重启后卡死的 running
	// Run 永远不会被置 interrupted；② 会话列表的「运行中」徽标判据同样永不命中。
	// 这里补写一次即可让投影全程跟随真相，无需新增接口/表/字段。
	// 失败不阻断 Run（投影是展示项，真相在会话库），与 TouchMessage 同口径。
	_ = s.main.Sessions().AddTokensAndStatus(ctx, sessionID, 0, initialStatus)
	// 会话列表实时推送：Run 一创建就让各端看到「运行中」徽标。
	//
	// 必须在投影写库**之后**广播（否则客户端回查读到旧状态）。
	// 走低延迟通道：这是用户点发送后立刻要看到的反馈，1 秒合并窗口不可接受。
	if s.changes != nil {
		s.changes.PublishSessionStatusChanged(sessionID)
	}

	// ③' 未选择模型：到此收口并返回（消息已落库、Run 已终态）。
	//
	// 为什么在引擎之前返回：这一轮的唯一产物是「用户消息被保存」。进引擎意味着
	// 模型解析 / 记忆召回 / SOP 读盘 / 工具检索全部白跑，且一旦 resolver 回退到
	// default/fake provider 就会产出**假回复**——那正是本需求要消除的行为。
	//
	// 事件：前端已乐观上屏了空 assistant 气泡，必须收到终态才会停转圈，
	// 这里补发一次 run.status(completed)，前端据此走既有的单点收口 settleRun。
	if noModel {
		s.publishNoModelCompleted(run.ID, sessionID)
		return run, nil
	}

	// ④ 记忆召回（D-3）：每 Run 一次，core 进稳定前缀、tail 置尾。
	// 召回失败降级为空块（记忆是优化项，绝不阻断对话 —— 与工具检索同口径）。
	memCore, memTail := s.recallMemory(ctx, userInput)

	// ④' 附件注入本轮模型输入（正文保持原文，附件清单走前缀）。
	// 必须在 RunRequest 组装前拼接：引擎只消费 UserInput，不理解附件概念。
	//
	// 工作区目录取 sess.ProjectDir：物化路径必须是**会话归属工作区**下的相对路径，
	// 否则端侧工具读不到；未绑定项目的会话不物化（pathFor 返回空串 → 只注入文件名）。
	engineInput := s.attachmentPromptPrefix(ctx, atts, sess.ProjectDir) + userInput

	// ④'' 多模态片段（图片真正进模型上下文的唯一通道）。
	//
	// 为什么与文本前缀并存而不是二选一：文本前缀走的是「让模型自己调工具读」的
	// 降级路径，要求视觉模型槽位已配置；image parts 走的是「模型原生看图」的主路径，
	// 要求主对话模型具备 vision 能力。两者覆盖面互补，任一失效都不至于让用户
	// 发出去的图彻底失联。字节获取失败/超限一律跳过（降级为纯文本），不阻断 Run。
	userParts := s.buildAttachmentParts(atts, modelRef)

	// ⑤ 异步执行：脱离 HTTP 请求 ctx（否则请求一结束 Run 就被取消）
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	// 执行面归属（D7）提前解析：既用于注册反向索引（R3），也用于装配 RunRequest。
	// 空串（仅「无 workspace_id 纯对话」与「内置 ws-server」两种合法情形）= 服务端本地执行。
	//
	// 🚨 L1 fail-closed：解析失败（悬空外键 / 非内置空间未绑设备）必须让本次 Run
	// 以 failed 终态立即收口，绝不继续装配一个 ExecutionDeviceID 为空的 RunRequest
	// ——那等于把归属异常静默降级成「服务端本地执行」，正是本轮故障的病根。
	execDeviceID, hostErr := s.executionDeviceID(ctx, sess)
	if hostErr != nil {
		return nil, s.failRunByExecutionHost(ctx, sessionID, run.ID, cancel, hostErr)
	}
	s.registerCancelForDevice(run.ID, execDeviceID, cancel)

	system := s.systemBase
	if strings.TrimSpace(systemBase) != "" {
		system = systemBase
	}
	// 核心 SOP（agent-core）动态源：每 Run 取一次 → 界面改完下一轮即生效。
	// 返回空串表示降级（服务未装配），此时保留静态提示，绝不注入空系统提示。
	if s.coreSOPFunc != nil {
		if core := strings.TrimSpace(s.coreSOPFunc()); core != "" {
			system = core
		}
	}
	// 工作区事实按会话注入：绑定/未绑定如实分叉，杜绝「未绑定却说自己在工作区内」的幻觉。
	system = ComposeSystemBase(system, sess.ProjectDir, s.workDir)
	// 原生 SOP 规则段（工程作业程序）：必须拼在「## 工作区」之后 ——
	// 规则正文里「见上方 ## 工作区」的指代才成立。
	system = s.appendRules(ctx, system, sessionID, false)
	// 能力天花板（协议 §4.1）：唯一入口在此，引擎只消费结果。
	// 零工具策略下不注入任何工具（让模型根本看不到），且引擎侧做兜底短路拒绝。
	toolPolicy, policyReason := s.resolveToolPolicy(ctx, sess)
	req := agent.RunRequest{
		RunID:      run.ID,
		SessionID:  sessionID,
		UserInput:  engineInput,
		ModelRef:   modelRef,
		AccessMode: approval.AccessMode(normalizeAccessMode(sess.AccessMode)),
		SystemBase: system,
		SOP:        s.currentSOP(sess.ProjectDir),
		// 项目约束摘要：从会话工作区的 .harness/memory/ 读取大盘与规约。
		//
		// 改造前这里硬编码空串，导致 prompt 里「## 项目约束」的渲染逻辑
		// 永远不执行（死分支）。记忆有两条互补通道，这里是"始终该知道的背景"，
		// 与 memory.Store 的"按相关性召回的命中"是不同用途，不能互相替代。
		//
		// 🔴 关联项目 + 项目自身约束（对齐老版本 project_section）：必须拼在这里，
		// 不能塞进 SystemBase —— prompt.Builder 的渲染顺序是
		// SystemBase → SOP → ## 项目约束 → 核心记忆，而关联段末尾的优先级声明
		// 写的是「与**上方**「项目约束」冲突时以关联项目为准」。若把关联段放进
		// SystemBase，它就跑到约束段之前，「上方」变成指向下方，模型找不到所指段落。
		//
		// 组装失败一律降级为空串：关联项目是背景增强，绝不阻断 Run。
		ProjectSummary: joinNonEmpty(
			s.buildProjectSection(ctx, sess.ProjectID).String(),
			sop.LoadProjectSummary(sess.ProjectDir),
		),
		// 🔴 工具视图唯一入口（需求 2）：注入列表必须按**会话归属设备**投影，
		// 而不是无条件取全局注册表（旧的 s.currentTools() 会在这个桌面端空间里
		// 显示服务端 registry 的全部工具）。失败返回 nil → 零工具（fail-closed）。
		Tools: s.filterTools(s.currentToolsFor(ctx, sess), toolPolicy),
		// 动态检索同样以「本会话可见集」为索引，防止把不可见的 deferred 工具提上来。
		ActiveTools:     s.selectToolsFor(ctx, userInput, sess),
		MemoryCore:      memCore,
		MemoryTail:      memTail,
		LeaseHolder:     deviceID, // C-6：空串 = 服务端本地执行面
		RequesterDevice: deviceID, // C-7：审批跨端仲裁的发起端来源
		ToolPolicy:      toolPolicy,
		PolicyReason:    policyReason,
		// 执行面归属（D7）：工具必须在**会话绑定的设备**上执行，绝不落到服务端本地。
		// 空串 = 服务端内置空间（ws-server），允许本地执行。
		ExecutionDeviceID: execDeviceID,
		// 本轮 user 消息的多模态片段（图片字节 + MIME）：由 service 层按模型 vision
		// 能力裁决后预制，引擎只透传。为 nil 时纯文本行为与改造前完全一致。
		UserParts: userParts,
	}
	// 运行中引导通道（§4.2）：随 Run 注册/注销，Guidance 端点推送、引擎轮次边界消费。
	// 注册时**绑定 owner 会话**，供 Guidance 入口做归属比对（跨会话引导必须 409）。
	guidanceCh := make(chan *model.Message, 16)
	s.guidanceChans.Store(run.ID, guidanceEntry{ch: guidanceCh, sessionID: sessionID})
	req.GuidanceCh = guidanceCh
	go func() {
		defer func() {
			s.unregisterCancel(run.ID)
			s.guidanceChans.Delete(run.ID)
			cancel()
		}()
		// 执行结果以数据库为准，这里只记录日志（由上层 logger 接管前先忽略）
		_ = s.engine.Execute(runCtx, req)
	}()

	return run, nil
}

// failRunByExecutionHost 把「执行面归属解析失败」的 Run 立即收口为 failed 终态。
//
// 为什么必须由服务层自己收口：归属解析发生在**装配 RunRequest 之前**（引擎尚未被调用），
// 此时 Run 已建库（pending）、用户消息已落库。若只 return err 而不迁移终态，库里会留下
// 一条孤儿 pending Run —— 前端 /active-run 永远命中它、会话列表「运行中」徽标永久粘住、
// 且下一次发送会被误判为并发。这与 StopRun 的同步幂等收口同源同口径。
//
// 记账一律脱离请求 ctx：客户端断开 / 请求超时也绝不能让「Run 已失败」这个事实丢失。
func (s *RunService) failRunByExecutionHost(ctx context.Context, sessionID, runID string, cancel context.CancelFunc, cause error) error {
	if cancel != nil {
		cancel()
	}
	dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer dcancel()

	// 错误码：沿用 apperr 的对外稳定码（归属类异常统一 conflict → 409），
	// 具体原因由文案区分（悬空外键 / 未绑定设备），前端不需要再猜。
	errCode, errMsg := "execution_host_unresolved", cause.Error()
	var appErr *apperr.Error
	if errors.As(cause, &appErr) {
		errCode, errMsg = string(appErr.Code), appErr.Message
	}
	const stopReason = "execution_host_unresolved"

	if s.sessions != nil {
		if sdb, err := s.sessions.Acquire(dctx, sessionID); err == nil {
			_ = sdb.Runs().Transition(dctx, runID, model.RunFailed, stopReason, errCode, errMsg)
			// 未完成工具事件收口（本路径通常为零条，幂等无害）
			_, _ = sdb.ToolEvents().FailOpenByRun(dctx, runID, errMsg)
		}
	}
	// 主库投影跟随真相（展示项，失败不阻断收口）
	if s.main != nil {
		_ = s.main.Sessions().AddTokensAndStatus(dctx, sessionID, 0, model.RunFailed)
	}
	// 会话列表实时同步「不再运行中」
	if s.changes != nil {
		s.changes.PublishSessionStatusChanged(sessionID)
	}
	// 终态事件：前端据 stop_reason/error_message 走既有单点收口 settleRun 展示原因，
	// 不必等 active-run 轮询（与 publishNoModelCompleted 同口径）。
	if s.events != nil {
		_, _ = s.events.Publish(runID, events.TypeRunStatus, map[string]any{
			"status":        string(model.RunFailed),
			"session_id":    sessionID,
			"stop_reason":   stopReason,
			"error_code":    errCode,
			"error_message": errMsg,
		})
		s.events.CloseRun(runID)
	}
	return cause
}

// publishNoModelCompleted 为「未选择模型」的 Run 发布终态事件并关闭事件源。
//
// 为什么服务层自己要发事件：这一轮没进引擎，没有引擎替它发 run.status，
// 而前端 startRun 已乐观上屏空 assistant 气泡并在等 SSE。若这里静默返回：
//   - 前端永远转圈（streaming / runPhase 无终态可依据）；
//   - SSE 连接一直挂着直到超时。
//
// 发 completed（不是 failed）+ CloseRun → 前端走既有单点收口 settleRun，
// 页面表现为「消息已发出、没有回复」，与产品口径一致。
//
// 事件发布失败不影响返回（DB 是权威，前端另有 resync 兜底）。
func (s *RunService) publishNoModelCompleted(runID, sessionID string) {
	if s == nil || s.events == nil {
		return
	}
	// usage 全 0：本轮不调模型，token 真实为零（不是缺失值）。
	_, _ = s.events.Publish(runID, events.TypeRunStatus, map[string]any{
		"status":        string(model.RunCompleted),
		"session_id":    sessionID,
		"stop_reason":   "no_model_selected",
		"input_tokens":  int64(0),
		"output_tokens": int64(0),
	})
	s.events.CloseRun(runID)
}

// Guidance 运行中引导（需求 §4.2，对齐桌面端「待执行列表 → 引导」）。
//
// 用户消息**立即落库**（多端立即可见），并推送给引擎在**轮次边界**回灌上下文——
// 当前流结束后模型即看到该引导。Run 已结束（通道已注销）返回 409；
// 引擎通道缓冲满（16）时消息不丢（已落库），只是本轮不再回灌。
//
// 【归属铁律】URL 会话必须先与 Run 的 owner 会话比对：不一致立即 409
// （agent.run_session_mismatch），**绝不执行任何 Append** —— 见 guidanceChans 注释。
func (s *RunService) Guidance(ctx context.Context, sessionID, runID, input string) (*model.Message, error) {
	text := strings.TrimSpace(input)
	if text == "" {
		return nil, invalidArg("引导内容不能为空")
	}
	v, ok := s.guidanceChans.Load(runID)
	if !ok {
		return nil, apperr.New(apperr.CodeConflict, "Run 不在运行中，无法引导")
	}
	entry, _ := v.(guidanceEntry)
	if entry.ch == nil {
		return nil, apperr.New(apperr.CodeConflict, "Run 不在运行中，无法引导")
	}
	// 归属校验放在 Acquire/Append 之前：串台请求必须零副作用地打回。
	if entry.sessionID != sessionID {
		return nil, apperr.New(apperr.CodeRunSessionMismatch,
			"Run 不属于该会话（客户端 Run 归属串台）")
	}
	sdb, err := s.sessions.Acquire(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	msg := &model.Message{
		ID:        newID(),
		RunID:     runID,
		Role:      model.RoleUser,
		Content:   text,
		CreatedAt: store.NowMillis(),
	}
	if err := sdb.Messages().Append(ctx, msg); err != nil {
		return nil, err
	}
	// 摘要回写（最终一致，失败不影响引导本身）
	_ = s.main.Sessions().TouchMessage(ctx, sessionID, msg.CreatedAt)
	select {
	case entry.ch <- msg:
	default:
		// 引导密度超上限：消息已落库不丢失，仅本轮上下文不回灌（可观测，不打断对话）
	}
	return msg, nil
}

// StopRun 停止正在运行的 Run（用户主动中断）。
//
// 【2026-11 缺陷修复 · 勿回退】此前本方法只做 cancel(ctx)，把「Run 落库收口」
// 完全托付给引擎 goroutine。但引擎收尾三步（终态迁移 / 摘要回写 / 终态事件）当时
// 复用的是**已取消的 ctx** —— database/sql 在 ctx 取消后直接返回 context canceled，
// SQL 根本没执行，错误又被引擎 `_ =` 吞掉。实测后果：
//
//	① GET /sessions/{sid}/active-run 仍返回该 Run → 刷新（F5）后界面重建为「正在对话中」；
//	② sessions.last_run_status 停在 running → 会话列表「运行中」徽标永久粘住；
//	③ tool_events 停在 pending/running → 工具卡片（run_command）永久「执行中…」。
//
// 所以这里**同步幂等收口**：取消 → 迁 cancelled → 收口未完成工具事件。
// 引擎随后（若已跑到检查点）会再收一次，Transition 与 FailOpenByRun 均幂等，无副作用。
//
// sessionID 为空时只做取消（无法定位会话库）—— 现存调用点（HTTP 路由 / 任务管理器）
// 都持有 sid，正常路径不会走到这里。
func (s *RunService) StopRun(ctx context.Context, sessionID, runID string) error {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return invalidArg("run_id 不能为空")
	}
	// ① 先取消：停止「继续干活」（引擎在下一个检查点退出，不再产出新内容）
	s.mu.Lock()
	cancel, registered := s.cancels[runID]
	s.mu.Unlock()
	if registered && cancel != nil {
		cancel()
	}
	if strings.TrimSpace(sessionID) == "" {
		if !registered {
			return apperr.New(apperr.CodeRunStateConflict, "Run 未在运行")
		}
		return nil
	}

	// ② 记账脱离请求 ctx：客户端断开 / 超时也绝不能让「已停止」这个事实丢失。
	dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer dcancel()

	sdb, err := s.sessions.Acquire(dctx, sessionID)
	if err != nil {
		return err
	}
	run, err := sdb.Runs().Get(dctx, runID)
	if err != nil {
		return wrapStoreErr(err, apperr.CodeRunNotFound, "Run 不存在")
	}
	// 幂等：双击停止 / 引擎抢先收口都视为成功（前端不该看到「停止失败」）。
	if !run.Status.IsTerminal() {
		if err := sdb.Runs().Transition(dctx, runID, model.RunCancelled, "user_stopped", "", ""); err != nil {
			return err
		}
	}
	// 主库投影跟随真相：漏写会让会话列表徽标与 RecoverInterrupted 筛选继续看到 running。
	// （Main 未装配时跳过：投影是展示项，真相在会话库。）
	if s.main != nil {
		_ = s.main.Sessions().AddTokensAndStatus(dctx, sessionID, 0, model.RunCancelled)
	}
	// 未完成工具事件收口：这是「命令还显示在进行中」的直接修复点。
	_, _ = sdb.ToolEvents().FailOpenByRun(dctx, runID, "已停止（用户中断）")
	// 终态事件：其它端（桌面端/移动端）据此停止转圈，不必等下一次 active-run 轮询。
	if s.events != nil {
		_, _ = s.events.Publish(runID, events.TypeRunStatus, map[string]any{
			"status":      string(model.RunCancelled),
			"session_id":  sessionID,
			"stop_reason": "user_stopped",
		})
		s.events.CloseRun(runID)
	}
	// 注销取消句柄与引导通道（引擎 goroutine 稍后会重复注销，幂等）
	s.unregisterCancel(runID)
	s.guidanceChans.Delete(runID)
	return nil
}

// GetRun 查询 Run 状态。
func (s *RunService) GetRun(ctx context.Context, sessionID, runID string) (*model.Run, error) {
	sdb, err := s.sessions.Acquire(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	run, err := sdb.Runs().Get(ctx, runID)
	if err != nil {
		return nil, wrapStoreErr(err, apperr.CodeRunNotFound, "Run 不存在")
	}
	return run, nil
}

// ToolEvents 查询某 Run 的工具事件（UI 回放）。
func (s *RunService) ToolEvents(ctx context.Context, sessionID, runID string) ([]model.ToolEvent, error) {
	sdb, err := s.sessions.Acquire(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return sdb.ToolEvents().ListByRun(ctx, runID)
}

// ActiveRun 返回某会话当前「进行中」的 Run（无则 nil）。
//
// 用途：前端刷新（F5）后本地流式态全部丢失，但服务端 Run 仍在跑。此用例是
// UI 重建订阅的唯一事实来源——**无进行中 Run 不是错误，返回 (nil, nil)**，
// 与项目既有语义铁律「无租约不是 404」同口径（见 SessionLeaseDTO 注释）。
//
// 取 created_at 最新的一条：同一会话理论上不该并行多个未完成 Run（引擎串行），
// 但进程重启/异常残留可能留下多条，此时以最新者为准（旧的已被 FailOpenRuns 收口）。
func (s *RunService) ActiveRun(ctx context.Context, sessionID string) (*model.Run, error) {
	sdb, err := s.sessions.Acquire(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	runs, err := sdb.Runs().ListUnfinished(ctx)
	if err != nil {
		return nil, err
	}
	var latest *model.Run
	for i := range runs {
		if latest == nil || runs[i].CreatedAt >= latest.CreatedAt {
			latest = &runs[i]
		}
	}
	return latest, nil
}

// UsageSummary 会话用量汇总（GET /api/v1/sessions/{sid}/usage 数据源）。
//
// 🚨 口径铁律：runs.input_tokens 是**逐步累加账单**（每轮 AddUsage 累加），不是单次
// 请求量；命中率必须按 SUM(cached)/SUM(input) 计算 —— 故这里直接透传四个 SUM 真值，
// 不在服务层做任何「除以轮次」的换算。
//
// 空会话（runs 表无行）返回全 0 且无错误：**「还没用」不是 404**，与 active-run 同口径。
func (s *RunService) UsageSummary(ctx context.Context, sessionID string) (tokensIn, tokensOut, cachedTokens, runs int64, err error) {
	sdb, err := s.sessions.Acquire(ctx, sessionID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return sdb.Runs().UsageSummary(ctx)
}

// RunningCount 当前在运行的 Run 数（维护接口用）。
func (s *RunService) RunningCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.cancels)
}

// DecideApproval 提交审批决策（B-3：审批决策端点）。
//
// 校验顺序：决策合法 → Run 归属与状态（waiting_approval）→ 审批项存在 → Gate 命中。
// 「本会话允许」额外写入会话级审批规则；任何一步不满足都返回明确错误码，绝不静默成功。
func (s *RunService) DecideApproval(ctx context.Context, sessionID, runID, approvalID, decision, reason string) error {
	return s.DecideApprovalFromDevice(ctx, sessionID, runID, approvalID, decision, reason, "")
}

// DecideApprovalFromDevice 带决策端身份的审批决策（阶段 C-7 跨端仲裁）。
//
// deviceID 为空 = 浏览器/本地管理端。strict_approval_device=true 且该审批被绑定到
// 执行端设备（danger 风险 + 端侧发起）时，非该设备的决策一律 403 approval.device_mismatch；
// 仲裁在 Gate 提交前完成，被拒时待决项**不被消费**（审批仍可被正确设备确认）。
func (s *RunService) DecideApprovalFromDevice(ctx context.Context, sessionID, runID, approvalID,
	decision, reason, deviceID string) error {
	if s.gate == nil {
		return apperr.New(apperr.CodeUnavailable, "审批闸门未启用")
	}
	var d approval.Decision
	switch approval.Decision(decision) {
	case approval.AllowOnce, approval.AllowSession, approval.Deny:
		d = approval.Decision(decision)
	default:
		return invalidArg("decision 只能是 allow_once / allow_session / deny")
	}
	if approvalID == "" {
		return invalidArg("approval_id 不能为空")
	}

	sdb, err := s.sessions.Acquire(ctx, sessionID)
	if err != nil {
		return err
	}
	run, err := sdb.Runs().Get(ctx, runID)
	if err != nil {
		return wrapStoreErr(err, apperr.CodeRunNotFound, "Run 不存在")
	}
	if run.Status != model.RunWaitingApproval {
		return apperr.New(apperr.CodeRunStateConflict,
			"Run 当前状态为 %s，不在等待审批", string(run.Status))
	}
	ev, err := sdb.ToolEvents().GetByRun(ctx, runID, approvalID)
	if err != nil {
		return wrapStoreErr(err, apperr.CodeApprovalNotFound, "审批请求不存在")
	}

	// 跨端仲裁（C-7）：strict 模式下非执行端设备的决策直接 403，且**不消费**待决项。
	chk := s.gate.CheckDevice(approvalID, deviceID, s.strictApproval)
	if !chk.Known {
		return apperr.New(apperr.CodeApprovalNotFound, "审批请求不存在或已处理")
	}
	if !chk.Allowed {
		return apperr.New(apperr.CodeApprovalDeviceMismatch, "%s", chk.Reason)
	}

	// Gate 提交：未命中说明已被处理或已超时（超时已按拒绝落库）
	if !s.gate.Resolve(approvalID, d) {
		return apperr.New(apperr.CodeApprovalNotFound, "审批请求不存在或已处理")
	}

	// 「本会话允许」→ 写会话级规则（后续同类调用免审）
	if d == approval.AllowSession {
		if err := sdb.ApprovalRules().Add(ctx, ev.ToolName, ""); err != nil {
			return err
		}
	}
	// 审计落库（best-effort：决策已生效，审计失败不回滚决策）
	// C-7：同时记「谁发起 / 谁决策」，供跨端审计与 UI 回放。
	_ = sdb.Approvals().DecideWithDevices(ctx, store.ApprovalDecision{
		ID:                approvalID,
		RunID:             runID,
		ToolEventID:       ev.ID,
		Decision:          string(d),
		Reason:            reason,
		RequestedByDevice: chk.RequestedByDevice,
		DecidedByDevice:   deviceID,
	})
	return nil
}

// RecoverInterrupted 启动恢复：把未完成 Run 置 interrupted（ADR-009 不做断点续跑）。
//
// 只扫主库里 last_run_status 非终态的会话（**不全量扫会话库**）。
func (s *RunService) RecoverInterrupted(ctx context.Context) (int, error) {
	const pageSize = 200
	sessions, err := s.main.Sessions().List(ctx, pageSize, 0)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, sess := range sessions {
		if !sess.LastRunStatus.IsUnfinished() {
			continue
		}
		sdb, err := s.sessions.Acquire(ctx, sess.ID)
		if err != nil {
			continue // 单个会话库打不开不应阻塞启动
		}
		n, err := sdb.Runs().FailOpenRuns(ctx, "process_restart")
		if err != nil {
			continue
		}
		total += n
	}
	return total, nil
}

func (s *RunService) registerCancel(runID string, cancel context.CancelFunc) {
	s.registerCancelForDevice(runID, "", cancel)
}

// registerCancelForDevice 注册 Run 的取消句柄，并按执行面设备建立反向索引（R3）。
//
// deviceID 为空表示服务端内置空间的 Run：登记 cancel 但**不进反向索引**，
// 这样任何设备离线事件都不会误伤服务端会话。
func (s *RunService) registerCancelForDevice(runID, deviceID string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancels[runID] = cancel
	if deviceID == "" {
		return
	}
	if s.runDevices == nil {
		s.runDevices = make(map[string]map[string]struct{})
	}
	set := s.runDevices[deviceID]
	if set == nil {
		set = make(map[string]struct{})
		s.runDevices[deviceID] = set
	}
	set[runID] = struct{}{}
}

func (s *RunService) unregisterCancel(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cancels, runID)
	// 同步清理反向索引，避免设备 → Run 映射无限增长（内存泄漏）。
	for dev, set := range s.runDevices {
		delete(set, runID)
		if len(set) == 0 {
			delete(s.runDevices, dev)
		}
	}
}

// CancelByDevice 中断指定设备上所有进行中的 Run（R3 设备离线自动中断）。
//
// 语义：设备离线意味着本会话已无法在其上执行任何端侧操作，原地空等只会
// 让用户看到一串工具失败。这里直接取消，由引擎把 Run 迁移到 cancelled 终态。
//
// 不中断哪些：服务端内置空间的 Run（登记时 deviceID 为空，不在索引里），
// 以及执行面归属其它设备的 Run。返回被中断的 Run 数量，便于调用方打日志。
func (s *RunService) CancelByDevice(deviceID string) int {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return 0
	}
	s.mu.Lock()
	// 先快照并摘除索引条目，再在锁外执行 cancel：
	// cancel 会触发引擎回调并可能重入本结构，持锁调用有死锁风险。
	set := s.runDevices[deviceID]
	if len(set) == 0 {
		s.mu.Unlock()
		return 0
	}
	runIDs := make([]string, 0, len(set))
	cancels := make([]context.CancelFunc, 0, len(set))
	for runID := range set {
		runIDs = append(runIDs, runID)
		if c, ok := s.cancels[runID]; ok {
			cancels = append(cancels, c)
		}
	}
	delete(s.runDevices, deviceID)
	s.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	return len(runIDs)
}

// defaultSessionTitle 会话默认标题（session_service.Create 兜底值，与前端一致）。
const defaultSessionTitle = "新对话"

// deriveSessionTitle 首条消息自动生成会话标题：仅当会话还是默认标题（空/新对话）时，
// 取输入前 24 字（与桌面端 commands.rs 口径一致）；已有自定义标题返回空串（不覆盖）。
func deriveSessionTitle(current, userInput string) string {
	cur := strings.TrimSpace(current)
	if cur != "" && cur != defaultSessionTitle {
		return ""
	}
	input := strings.TrimSpace(userInput)
	if input == "" {
		return ""
	}
	runes := []rune(input)
	if len(runes) > 24 {
		runes = runes[:24]
	}
	title := strings.TrimSpace(string(runes))
	if title == "" {
		return ""
	}
	return title
}

func normalizeAccessMode(mode string) string {
	switch mode {
	case string(approval.ModeFull):
		return string(approval.ModeFull)
	default:
		return string(approval.ModeConfirm)
	}
}

// normalizeAccessModeStrict 严格归一化访问模式：仅接受 confirm/full，
// 其余值返回空串（调用方以 400 拒绝，避免非法值静默降级为 confirm）。
func normalizeAccessModeStrict(mode string) string {
	switch strings.TrimSpace(mode) {
	case string(approval.ModeConfirm):
		return string(approval.ModeConfirm)
	case string(approval.ModeFull):
		return string(approval.ModeFull)
	default:
		return ""
	}
}
