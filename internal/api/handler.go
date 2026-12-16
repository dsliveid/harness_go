package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/approval"
	"harness-go/internal/auth"
	"harness-go/internal/device"
	"harness-go/internal/events"
	"harness-go/internal/logvault"
	"harness-go/internal/model"
	"harness-go/internal/service"
	"harness-go/internal/sessionbus"
)

// Deps 传输层依赖（全部经 service/auth，不接触 store）。
type Deps struct {
	Version     string
	Log         *slog.Logger
	Sessions    *service.SessionService
	Runs        *service.RunService
	Maintenance *service.MaintenanceService
	Tools       *service.ToolService
	Providers   *service.ProviderService
	Settings    *service.SettingsService
	Logs        *service.LogService
	// LogConfig 报文抓取档位与保留天数的运行时配置（nil 时相关端点降级）
	LogConfig *service.LogConfigService
	// Vault 审计日志天分片库族（nil 时审计端点返回 unavailable）
	Vault *logvault.Querier
	// LogWriter 审计日志写入管道（仅用于暴露 dropped/written 诊断计数）
	LogWriter *logvault.Writer
	// Shard 天分片管理器（暴露 AvailableRange/TotalSizeBytes 给界面明示保留边界）
	Shard   *logvault.Shard
	Devices *service.DeviceService
	// MCP / Packages 外部插件子系统（阶段 E；nil 时相关端点返回 unavailable）
	MCP      *service.MCPService
	Packages *service.PackageService
	// Skills 技能库（.harness/skills 唯一真源的服务端通道；nil 时相关端点返回 unavailable）
	Skills *service.SkillService
	// Market 外部市场（远端 registry 拉取 + 下载安装；nil 时相关端点返回 unavailable）
	Market *service.MarketService
	// Rollback 快照回滚（阶段 G / S10；nil 时相关端点返回 unavailable）
	Rollback *service.RollbackService
	// Artifacts 制品下载（R4：按快照 CAS 引用寻址；nil 时相关端点返回 unavailable）
	Artifacts *service.ArtifactService
	// ArtifactCatalog 可发布制品目录（工具分发 P1 发布侧，迁移 0016）。
	// 职责：列出服务端可发布制品，并可按 device_id 标注该设备的差量动作
	// （install/upgrade/skip/blocked，口径复用 artifact_plan.PlanInstall）。
	// 与 Artifacts 的区别：后者取「已产出的快照二进制」，本项回答「能发布/该装什么」。
	// nil 时 /artifacts 与 /artifacts/{id}/download 返回 unavailable。
	ArtifactCatalog *service.ArtifactCatalogService
	// ArtifactStorage 制品二进制存储（<dataDir>/artifacts/<kind>/<name>/<version>/pkg.zip）。
	// 职责单一：把目录行映射到磁盘文件并做防目录穿越校验（三段字段全部校验）。
	// 与 ArtifactCatalog 的分工：Catalog 回答「有什么」，Storage 回答「字节在哪」。
	// nil 时 /artifacts/{id}/download 返回 unavailable（不回落占位 URL ——
	// 宁可明说不支持，也不给客户端一个注定 404 的地址）。
	ArtifactStorage *service.ArtifactStorage
	// Attachments 对话附件存储（对话框粘贴截图 / 选择文件；<dataDir>/attachments/<xx>/<sha256>）。
	// nil 或初始化失败时 /api/v1/attachments 端点返回 503 unavailable ——
	// 附件是可选项，绝不能因为它没装配而影响文本对话主流程。
	Attachments *service.AttachmentService
	// Bundles 会话导出包（R2 会话导出；nil 时相关端点返回 unavailable）
	Bundles *service.BundleService
	// Backups 全量备份 / 恢复（R2；nil 时相关端点返回 unavailable）
	Backups *service.BackupService
	// Webhooks / OpenAI 接入增强（P1；nil 时相关端点返回 unavailable）
	Webhooks *service.WebhookService
	OpenAI   *service.OpenAICompatService
	// Projects 项目域（项目 CRUD + 默认控制权限 + 项目审批规则；nil 时返回 unavailable）
	Projects *service.ProjectService
	// Workspaces 工作空间域（执行面实体 CRUD + 在线/宿主派生字段；nil 时返回 unavailable）
	Workspaces *service.WorkspaceService
	// SOP 核心 SOP（agent-core 出厂内置 + 运行时覆盖；nil 时返回 unavailable）
	SOP *service.SOPService
	// FSRoots 允许浏览的目录范围（工作区宿主目录列举，L0 服务端宿主）：
	// 由 cmd 注入（默认为整机文件系统根；配置了 workspace.fs_roots / HARNESS_FS_ROOTS
	// 时即为受限范围，均已 Abs + Clean）。
	// ⚠️ 为空只表示「配置的根全部无效」→ 明确拒绝列举，绝不静默放行全盘。
	// docs/工作区宿主与目录选择对接约定.md §4
	FSRoots []string
	// Hub 设备在线判定（L1 客户端宿主目录列举用；nil 表示设备域未启用）。
	Hub interface{ Online(deviceID string) bool }
	// PathQuery 客户端宿主目录列举 RPC（nil 时 device:<id> 明确报错，不回落本地）。
	PathQuery *device.PathQuery
	// DeviceCapabilities 查询设备已申报能力（nil 时跳过能力协商，靠派发超时兜底）。
	DeviceCapabilities func(ctx context.Context, deviceID string) ([]model.Capability, error)
	// DeviceWS 设备长连接网关（阶段 C-3；nil 时 /devices/ws 返回 503 device.disabled）
	DeviceWS http.Handler
	// DeviceState 设备状态广播总线（nil 时 /devices/events 返回 503 device.disabled）。
	// 由 cmd 装配：把 Hub 的 OnOnline/OnOffline 与 StateBus.MarkOnline/MarkOffline 组合。
	DeviceState *device.StateBus
	// DeviceTask 单次设备任务派发（调试/联调用；nil 时 /devices/tasks 返回 503 device.disabled）。
	//
	// 为什么用接口而不是直接持有 *device.Dispatcher：与 Devices / DeviceState 口径一致 ——
	// api 层只依赖「能力」，具体实现由 cmd 装配点注入，测试可注入假实现。
	// 与产品侧的区别见 device_tasks_handler.go 头注释（无 Run、无会话、审批同步判定）。
	DeviceTask DeviceTaskDispatcher
	// ToolRisk 查询工具风险级（nil 时一律按 danger 处理 —— 保守拒绝）。
	//
	// 注意：本端口为 nil **不**返回 503（与 DeviceTask/ApprovalGate 不同）：
	// 前者是「装配缺失」（设备域整个没接上，无从派发），后者是「能力缺失」
	// （工具注册表没注入，仍可派发，只是无法分辨风险 → 保守按最高风险判定并走审批）。
	// 把能力缺失也当成装配缺失会掩盖真实问题，故只降级为保守拒绝。
	ToolRisk func(toolName string) (model.Risk, bool)
	// SessionDevice 解析「会话的执行端设备 ID」（D-UI 快照占用查询用；nil 时该端点报装配缺失）。
	//
	// 为什么用函数而不是注入 *service.SessionDeviceResolver：
	// 与 ToolRisk 同口径 —— api 层只依赖"能力"，实现由 cmd 装配点决定，
	// 测试可注入一个返回固定值的假实现（不必造整个主库）。
	//
	// 返回 ("", nil) 表示该会话应走服务端本地（未绑工作空间 / 服务端空间 / 未绑设备）；
	// 返回 error 表示无法确定执行端，调用方必须 fail-closed，绝不猜测。
	SessionDevice func(ctx context.Context, sessionID string) (string, error)
	// ApprovalGate 审批闸门（nil 时 /devices/tasks 返回 503 device.disabled）。
	// 与产品侧工具执行复用同一闸门实例，只用其 Evaluate 做同步判定，绝不 Register/Await。
	ApprovalGate *approval.Gate
	// SessionEvents 会话列表变更总线（nil 时 /sessions/events 返回 unavailable）。
	//
	// 为什么需要它：各端此前只能刷新「打开中的会话内内容」，对话列表与每会话状态
	// （运行中/标题自动生成/归档/删除）只在页面挂载时拉一次，跨端协同时另一端静默。
	// 该总线把会话写入事件转成 SSE 推送给所有已连接端。
	//
	// 埋点约定：写路径**必须在 DB 事务提交之后**调用 Publish*，否则客户端回查读到旧值。
	SessionEvents *sessionbus.Bus
	// BrowserSessions 浏览器调试会话注册中心（nil 时 /browser/sessions* 返回 503）。
	//
	// 与 DeviceTask / DeviceState 同口径：api 层只依赖"能力"，装配由 cmd 决定。
	// 它承载「浏览器从一次性工具升级为长驻可附着会话」这件事，
	// 面板的实时画面 / 调试详情 / 点击接管全部挂在这里（详见 browser_handler.go 头注释）。
	BrowserSessions BrowserSessions
	// BrowserStreams 浏览器会话事件流汇聚（nil 时 /stream 返回 503）。
	// 为什么与 BrowserSessions 分成两个字段：注册中心管「会话是否存在」，
	// Hub 管「事件怎么广播给多端」，二者生命周期不同（Hub 随会话创建/销毁）。
	BrowserStreams BrowserStreams
	Bus           *events.Bus
	Auth          *auth.Service
	AuthConfig    AuthConfig
	VerifyToken   TokenVerifier
}

type handlers struct {
	d   Deps
	web *assets
	// webviewTickets WebView 免登一次性 ticket 内存表（协议 §6.2）。
	// 不落库：重启即失效可接受；无独立 GC 协程，签发时顺手清理过期项。
	webviewTickets *webviewTicketStore
	// capsCache 设备能力协商的 TTL 缓存（见 capability_cache.go）。
	// 只加速对齐，**不承担安全判定**：能否列目录最终由端侧 Policy 白名单决定。
	capsCache capabilityCache
}

// ============ 会话 ============

type createSessionReq struct {
	Title    string `json:"title"`
	ModelRef string `json:"model_ref"`
	// ProjectDir 是**项目目录**（磁盘落盘路径），不是工作空间！
	// 原名 WorkspacePath（术语治理 0013 更名）；与 WorkspaceID（执行面归属）完全无关。
	// 术语定义见 docs/术语表-工作空间与项目目录.md。
	//
	// ⚠️ 设备空间（workspace.kind != server）下本字段**不生效**：设备端的沙箱根由
	// 端侧应用经 reload_policy 本地下发，服务端的 project_dir 传不到端侧，也不参与
	// 执行根解析（internal/service/execution_root.go::ResolveExecutionRoot 对设备空间
	// 直接返回空根，不 stat、不报错）。设备空间的项目目录选择见
	// docs/工具执行面与跨端能力分层决策.md §D3-C，完整语义见
	// docs/D1-D3-执行面归属与项目目录实施方案.md §2。
	//
	// 🚨 本接口层对 project_dir **不做任何校验**（不 stat、不查 fs_roots 白名单），
	// 这是设计要求而非遗漏（D3-C / F3.2）：
	//   - 设备空间的形态校验（绝对路径形态 / 无 .. 段 / 无 NUL 字节）在
	//     internal/service/session_service.go::Create 里做，因为**最终归属只有到那里
	//     才确定**（workspace_id 可从 project_id 继承，缺省还是 ws-server）；
	//   - 服务端空间的一切文件系统校验在 execution_root.go，绝不在此重复。
	ProjectDir string `json:"project_dir"`
	// ProjectID 归属项目；非空且未显式传 access_mode 时，服务端按项目默认控制权限快照继承。
	ProjectID string `json:"project_id"`
	// WorkspaceID 会话所属**工作空间**（执行面，协议 §3.3）：空 = 纯对话（不允许工具）。
	// 留空且 ProjectID 非空时，从项目的 workspace_id 继承。
	// 规划：将改为必填（纯对话亦须绑定，缺省绑服务端内置空间）。
	WorkspaceID string `json:"workspace_id"`
	// AccessMode 可选显式覆盖（confirm|full）；留空 = 走项目默认权限继承。
	AccessMode string `json:"access_mode"`
}

func (h *handlers) listSessions(w http.ResponseWriter, r *http.Request) {
	limit := intParam(r, "limit", 50)
	offset := intParam(r, "offset", 0)
	list, err := h.d.Sessions.List(r.Context(), limit, offset)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": list, "limit": limit, "offset": offset})
}

func (h *handlers) createSession(w http.ResponseWriter, r *http.Request) {
	var req createSessionReq
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	// 能力天花板前置约束（协议 §4.1）：移动端 WebView 会话不得创建带执行面的会话。
	//
	// 用令牌 kind 判定，不用请求体自报（自报可伪造）。webview 会话能做的只有对话：
	// 强制清空 project_id / project_dir，并锁 access_mode=confirm，双保险防提权。
	//
	// 🚨 注意：这里清空的 project_dir 是**项目目录**（磁盘落盘路径），
	// **不是** WorkspaceID（工作空间/执行面归属）——req.WorkspaceID 不在此处被清空。
	// 二者语义完全无关，历史上前者名为 workspace_path 曾导致误判，
	// 详见 docs/术语表-工作空间与项目目录.md。
	//
	// 注：这是「端侧自律 + 服务端兜底」的组合。真正不可绕过的是 run_service.resolveToolPolicy
	// ——即便有人绕过此处建了 mobile 工作空间的会话，能力判定仍会按 kind=mobile 拒绝工具。
	if h.currentTokenKind(r) == tokenKindWebview {
		req.ProjectID = ""
		req.ProjectDir = ""
		req.AccessMode = "confirm"
	}
	sess, err := h.d.Sessions.Create(r.Context(), service.CreateSessionInput{
		Title:       req.Title,
		ModelRef:    req.ModelRef,
		ProjectDir:  req.ProjectDir,
		ProjectID:   req.ProjectID,
		WorkspaceID: req.WorkspaceID,
		AccessMode:  req.AccessMode,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	// 会话列表实时推送：新建会话必须立刻出现在其他端的列表里。
	// 走立即广播而非合并窗口：新建是低频显式操作，且用户期待「另一端马上就有」。
	h.publishSessionCreated(sess.ID)
	writeJSON(w, http.StatusCreated, sess)
}

// publishSessionCreated 广播新建会话（总线未装配时静默降级）。
//
// 与 publishSessionUpdated 分开的理由：新建要求低延迟（立即帧），
// 更新会走 1s 合并窗口以吸收 token 累加产生的高频变更。
func (h *handlers) publishSessionCreated(sessionID string) {
	if h.d.SessionEvents == nil || sessionID == "" {
		return
	}
	h.d.SessionEvents.PublishImmediate(sessionID, sessionbus.EventUpdated)
}

func (h *handlers) getSession(w http.ResponseWriter, r *http.Request) {
	sess, err := h.d.Sessions.Get(r.Context(), r.PathValue("sid"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

// updateSessionReq PATCH /api/v1/sessions/{sid} 入参（均可选）：
// title 非空时重命名；model_ref 用指针区分「未传」与「显式清空（未选择模型）」；
// access_mode 非空时更新访问模式（confirm/full，切换即时生效）；
// project_id 用指针区分「未传」与「显式移出项目（空串）」。
type updateSessionReq struct {
	Title      string  `json:"title"`
	ModelRef   *string `json:"model_ref"`
	AccessMode string  `json:"access_mode"`
	ProjectID  *string `json:"project_id"`
}

func (h *handlers) renameSession(w http.ResponseWriter, r *http.Request) {
	var req updateSessionReq
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	if req.Title != "" {
		if err := h.d.Sessions.Rename(r.Context(), r.PathValue("sid"), req.Title); err != nil {
			writeError(w, r, err)
			return
		}
	}
	if req.ModelRef != nil {
		if err := h.d.Sessions.UpdateModel(r.Context(), r.PathValue("sid"), *req.ModelRef); err != nil {
			writeError(w, r, err)
			return
		}
	}
	if strings.TrimSpace(req.AccessMode) != "" {
		if err := h.d.Sessions.SetAccessMode(r.Context(), r.PathValue("sid"), req.AccessMode); err != nil {
			writeError(w, r, err)
			return
		}
	}
	if req.ProjectID != nil {
		if err := h.d.Sessions.SetProject(r.Context(), r.PathValue("sid"), *req.ProjectID); err != nil {
			writeError(w, r, err)
			return
		}
	}
	// 会话列表实时推送：PATCH 可能改标题/模型/权限/归属，全部落在同一行上，
	// 故只推一次「该会话变了」，由 handler 回查 DB 拿最终值（无需区分改了什么）。
	h.publishSessionUpdated(r.PathValue("sid"))
	w.WriteHeader(http.StatusNoContent)
}

// publishSessionUpdated 广播「某会话可能变化了」（列表级 SSE）。
//
// 统一出口的意义：所有会话写路径只调这一个方法 → 埋点口径不可能漂移，
// 且总线为 nil（测试 env / 裁剪部署）时静默降级，绝不会 panic。
//
// 🚨 铁律：**必须在 DB 写入成功之后**调用。先广播再写库会让客户端回查读到旧值。
func (h *handlers) publishSessionUpdated(sessionID string) {
	if h.d.SessionEvents == nil || sessionID == "" {
		return
	}
	h.d.SessionEvents.PublishUpdated(sessionID)
}

// publishProjectsChanged 广播「项目列表变了」（纯信号，前端收到后整表重拉）。
//
// 统一出口的意义与 publishSessionUpdated 相同：埋点口径集中一处，不会漂移；
// 总线未装配时静默降级（测试 env / 裁剪部署不会 panic）。
func (h *handlers) publishProjectsChanged() {
	if h.d.SessionEvents == nil {
		return
	}
	h.d.SessionEvents.PublishDomain(sessionbus.EventProjectsChanged)
}

// publishWorkspacesChanged 广播「工作空间列表变了」（纯信号，前端收到后整表重拉）。
func (h *handlers) publishWorkspacesChanged() {
	if h.d.SessionEvents == nil {
		return
	}
	h.d.SessionEvents.PublishDomain(sessionbus.EventWorkspacesChanged)
}

func (h *handlers) deleteSession(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	if err := h.d.Sessions.Delete(r.Context(), sid); err != nil {
		writeError(w, r, err)
		return
	}
	// 删除是终态：立即广播（不走合并窗口），否则其他端要多等 1 秒才让会话消失，
	// 观感上像「删除没生效」。
	if h.d.SessionEvents != nil {
		h.d.SessionEvents.PublishRemoved(sid)
	}
	w.WriteHeader(http.StatusNoContent)
}

// archiveSession 归档会话：POST /api/v1/sessions/{sid}/archive（204；幂等）。
//
// 状态落主库 sessions.archived_at（0007 迁移），对齐桌面端「归档中心」：
// 侧栏默认列表不再显示，归档中心可查看/取消归档，删除语义不变。
func (h *handlers) archiveSession(w http.ResponseWriter, r *http.Request) {
	if err := h.d.Sessions.Archive(r.Context(), r.PathValue("sid")); err != nil {
		writeError(w, r, err)
		return
	}
	// 归档走 updated 而非 removed：归档会话在归档中心仍可见，
	// 「从活跃列表移出」是前端的列表分区规则，服务端只如实报 archived_at。
	h.publishSessionUpdated(r.PathValue("sid"))
	w.WriteHeader(http.StatusNoContent)
}

// unarchiveSession 取消归档：POST /api/v1/sessions/{sid}/unarchive（204；幂等）。
func (h *handlers) unarchiveSession(w http.ResponseWriter, r *http.Request) {
	if err := h.d.Sessions.Unarchive(r.Context(), r.PathValue("sid")); err != nil {
		writeError(w, r, err)
		return
	}
	h.publishSessionUpdated(r.PathValue("sid"))
	w.WriteHeader(http.StatusNoContent)
}

// markSessionRead 上报会话已读：POST /api/v1/sessions/{sid}/read（204；幂等）。
//
// 语义：把已读游标推进到当前最后消息时间 → 侧栏的未读红点消失。
// 前端在「打开会话」与「会话内收到新消息且窗口可见」时调用。
//
// 为什么要服务端广播：已读是**跨端**状态。A 端读完，B 端的侧栏红点也该消失
// （同一账号同一份数据）。走 sessionbus 的 updated 通道即可，无需新事件类型。
func (h *handlers) markSessionRead(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	if err := h.d.Sessions.MarkRead(r.Context(), sid); err != nil {
		writeError(w, r, err)
		return
	}
	// 已读是用户主动操作，且只改一行派生值 → 用合并通道即可（不必抢低延迟）。
	h.publishSessionUpdated(sid)
	w.WriteHeader(http.StatusNoContent)
}

// listMessages 读取会话消息（增量分页）。
//
// 🚨 必须返回 `has_more`（2026-11 修复「对话完成后结果不显示」）：
// 旧实现只回 `items`，前端不知道后面还有多少条，长会话（事故会话 258 条）
// 首屏只拿到前 100 条且没有任何加载更多入口 → **最终结论永远不可见**。
//
// 判定方式为「多取一条」：向存储层请求 limit+1 条，多出来那条只用来置位。
// 这样无需新增 count 查询，也不会因为「恰好剩 limit 条」而出现边界误判。
// ⚠️ 因此上限取 499 而不是 500：存储层有 `limit > 500 → 100` 的防洪闸
// （store.MessageRepo.List），若这里给 500 则 limit+1=501 会被静默改写成 100，
// has_more 立刻变成假阴性 —— 这个坑必须在同一处显式写清楚。
func (h *handlers) listMessages(w http.ResponseWriter, r *http.Request) {
	const (
		defaultLimit = 100
		maxLimit     = 499 // ≤ 存储层上限 500 - 1（多取的那一条）
	)
	afterSeq := int64(intParam(r, "after_seq", 0))
	limit := intParam(r, "limit", defaultLimit)
	if limit <= 0 || limit > maxLimit {
		limit = defaultLimit
	}
	msgs, err := h.d.Sessions.Messages(r.Context(), r.PathValue("sid"), afterSeq, limit+1)
	if err != nil {
		writeError(w, r, err)
		return
	}
	hasMore := len(msgs) > limit
	if hasMore {
		msgs = msgs[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":     msgs,
		"after_seq": afterSeq,
		"limit":     limit,
		"has_more":  hasMore,
	})
}

// ============ Run ============

type createRunReq struct {
	Input    string `json:"input"`
	ModelRef string `json:"model_ref"`
	// DeviceID 执行端设备（阶段 C-6，可选）：非空表示该 Run 以该设备为会话租约持有者，
	// 抢占旧端 epoch+1 并推送 lease.revoked；缺省/空串 = 服务端本地执行面。
	DeviceID string `json:"device_id,omitempty"`
	// Attachments 本轮附件（对话框粘贴的截图/文件）。
	//
	// 前端**必须先调 POST /api/v1/attachments 拿到 hash**，再把它放进这里；
	// 服务端会做存在性校验（fail-closed 400），绝不把死链写进消息记录。
	// 缺省/空数组 = 纯文本消息，行为与本字段引入前完全一致。
	Attachments []model.MessageAttachment `json:"attachments,omitempty"`
}

func (h *handlers) createRun(w http.ResponseWriter, r *http.Request) {
	var req createRunReq
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	run, err := h.d.Runs.CreateRunAsWithAttachments(
		r.Context(), r.PathValue("sid"), req.Input, req.ModelRef, req.DeviceID, req.Attachments)
	if err != nil {
		writeError(w, r, err)
		return
	}
	// 202：Run 已受理但仍在执行，客户端应订阅 events 获取流式输出
	writeJSON(w, http.StatusAccepted, map[string]any{
		"run_id": run.ID,
		"status": string(run.Status),
	})
}

func (h *handlers) getRun(w http.ResponseWriter, r *http.Request) {
	run, err := h.d.Runs.GetRun(r.Context(), r.PathValue("sid"), r.PathValue("rid"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// activeRun 查询会话当前进行中的 Run：GET /api/v1/sessions/{sid}/active-run
//
// 前端刷新（F5）后本地流式态归零，靠本端点重建 SSE 订阅与「进行中」UI。
// 语义铁律：**无进行中 Run 不是 404** —— 返回 200 + run_id:""，前端无需分支处理。
// 刻意不放在 /runs/ 下，避免与 GET /runs/{rid} 的 ServeMux 模式优先级产生歧义
// （"active-run" 会被 {rid} 通配吃掉）。
func (h *handlers) activeRun(w http.ResponseWriter, r *http.Request) {
	run, err := h.d.Runs.ActiveRun(r.Context(), r.PathValue("sid"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	resp := map[string]any{"run_id": "", "status": ""}
	if run != nil {
		resp["run_id"] = run.ID
		resp["status"] = string(run.Status)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handlers) stopRun(w http.ResponseWriter, r *http.Request) {
	// sid 必须传给服务层：停止不只是取消 ctx，还要把 Run / tool_events / 主库投影
	// 一并收口（见 RunService.StopRun 注释），收口需要会话库句柄。
	if err := h.d.Runs.StopRun(r.Context(), r.PathValue("sid"), r.PathValue("rid")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// guidanceReq 运行中引导入参。
type guidanceReq struct {
	Input string `json:"input"`
}

// guideRun 运行中引导：POST /api/v1/sessions/{sid}/runs/{rid}/guidance
//
// 用户消息立即落库（响应返回该消息，前端就地追加），引擎在轮次边界回灌上下文——
// 当前流结束后模型即看到该引导。Run 不在运行中 → 409。
func (h *handlers) guideRun(w http.ResponseWriter, r *http.Request) {
	var req guidanceReq
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	msg, err := h.d.Runs.Guidance(r.Context(), r.PathValue("sid"), r.PathValue("rid"), req.Input)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, msg)
}

// sessionUsage 会话用量汇总：GET /api/v1/sessions/{sid}/usage
//
// 数据源为会话库 runs 表的**累加账单**列（input/output/cached tokens）。返回形状：
//
//	{"tokens_in":0,"tokens_out":0,"cached_tokens":0,"runs":0}
//
// 🚨 口径铁律：tokens_in 是整会话（全部 Run、全部轮次）累计输入，不是单次请求量；
// 缓存命中率请按 cached_tokens/tokens_in 计算。
// 空会话返回全 0 + 200（**不是 404**）：刷新后用量该显示 0 而非报错。
func (h *handlers) sessionUsage(w http.ResponseWriter, r *http.Request) {
	tokensIn, tokensOut, cachedTokens, runs, err := h.d.Runs.UsageSummary(r.Context(), r.PathValue("sid"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tokens_in":     tokensIn,
		"tokens_out":    tokensOut,
		"cached_tokens": cachedTokens,
		"runs":          runs,
	})
}

func (h *handlers) listToolEvents(w http.ResponseWriter, r *http.Request) {
	evs, err := h.d.Runs.ToolEvents(r.Context(), r.PathValue("sid"), r.PathValue("rid"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": evs})
}

// runEvents SSE 端点：支持 Last-Event-ID 断线续传。
func (h *handlers) runEvents(w http.ResponseWriter, r *http.Request) {
	sid, rid := r.PathValue("sid"), r.PathValue("rid")

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, r, apperr.New(apperr.CodeInternal, "当前连接不支持流式响应"))
		return
	}

	var fromSeq int64
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			fromSeq = n
		}
	} else if v := r.URL.Query().Get("last_event_id"); v != "" {
		// EventSource 无法自定义请求头，浏览器侧续传走 query（见 web/src/lib/sse.ts）
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			fromSeq = n
		}
	}

	sub, err := h.d.Bus.Subscribe(rid, fromSeq)
	if err != nil {
		writeError(w, r, apperr.Wrap(err, apperr.CodeInvalidArgument, "订阅事件失败"))
		return
	}
	defer h.d.Bus.Unsubscribe(sub)

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // 反代禁用缓冲
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case ev, open := <-sub.C():
			if !open {
				// Run 终态或慢消费者：发 resync 让客户端对齐后退出
				h.writeResync(w, r, sid, rid, sub.CloseReason())
				flusher.Flush()
				return
			}
			if err := writeSSEFrame(w, ev); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if err := writeSSEComment(w, "ping"); err != nil {
				return
			}
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// writeResync 发送对齐事件（含 Run 终态与最后 seq），客户端据此决定是否重拉消息快照。
func (h *handlers) writeResync(w io.Writer, r *http.Request, sid, rid string, reason events.CloseReason) {
	lastSeq := h.d.Bus.LastSeq(rid)
	payload := map[string]any{
		"last_seq":     lastSeq,
		"close_reason": string(reason),
	}
	if run, err := h.d.Runs.GetRun(r.Context(), sid, rid); err == nil {
		payload["run_status"] = string(run.Status)
	}
	ev, err := events.NewEvent(rid, lastSeq, events.TypeResync, payload)
	if err != nil {
		return
	}
	_ = writeSSEFrame(w, ev)
}

// ============ 运维 ============

func (h *handlers) maintenance(w http.ResponseWriter, r *http.Request) {
	stats, err := h.d.Maintenance.Stats(r.Context())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

// ============ 辅助 ============

// decodeJSON 解析请求体（拒绝未知字段，避免前后端字段漂移被静默忽略）。
func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return apperr.Wrap(err, apperr.CodeInvalidArgument, "请求体格式错误")
	}
	return nil
}

func intParam(r *http.Request, key string, def int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
