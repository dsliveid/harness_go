package api

import (
	"net/http"

	"harness-go/internal/observ"
)

// 免鉴权路径（登录与 SSO 必须在鉴权之前可达，否则无法登录）。
var publicPaths = []string{
	"/api/v1/auth/login",
	"/api/v1/auth/sso",
	// 端侧配对：端侧尚无用户令牌，配对码本身即凭据（一次性 + TTL 120s + 失败限流）
	"/api/v1/devices/pair",
	// 设备长连接：端侧无用户账号，由**设备令牌**在升级前独立鉴权（C-3）
	"/api/v1/devices/ws",
	// 设备自续会话：user_token 过期后，端侧只剩 device_token，而它通不过用户令牌
	// 中间件。本端点故免全局鉴权，但**不是**免鉴权：handler 内只认
	// `Authorization: Bearer <device_token>` 并自行校验（拒 Cookie，防用 WebView
	// 的用户会话绕开设备身份）。详见 device_handler.go 的 deviceSession 注释。
	"/api/v1/devices/session",
	// 端侧自我解约：同上，端侧解绑时手里只有 device_token（user_token 可能已过期），
	// 而 DELETE /devices/{did} 走用户令牌中间件 → 端侧结构上不可达。
	// handler 内只认 Bearer 设备令牌，且目标由令牌反查（无法指定别人的设备）。
	"/api/v1/devices/unpair",
	// WebView ticket 兑换：WebView 首屏尚无任何 Cookie，凭 ticket 本身即凭据。
	// ticket 为 32 字节随机值 + TTL 60s + **一次性消费**（已用/过期/不存在统一 401），
	// 强度与配对码同级；兑换成功后写入 hg_sess 降级会话（scope=webview）。
	"/api/v1/auth/webview-exchange",
}

// NewRouter 构建路由（标准库 ServeMux，Go 1.22+ 路径参数）。
//
// 中间件顺序（外 → 内）：Recover → TraceID → AccessLog → Auth → RateLimit → Handler
func NewRouter(d Deps) http.Handler {
	h := &handlers{d: d, web: newAssets(d.Log), webviewTickets: newWebviewTicketStore()}
	mux := http.NewServeMux()

	// SPA 入口（同时承担 SSO 免登拦截）
	mux.HandleFunc("GET /{$}", h.root)
	// 前端静态资源（//go:embed web/dist）：带 hash 的产物 + PWA 资源
	mux.HandleFunc("GET /assets/", h.serveWebAsset)
	mux.HandleFunc("GET /icons/", h.serveWebAsset)
	mux.HandleFunc("GET /manifest.webmanifest", h.serveWebAsset)
	mux.HandleFunc("GET /sw.js", h.serveWebAsset)
	// SPA 路由（B-1 只有登录页与主页面两条，前端自行渲染）
	mux.HandleFunc("GET /login", h.serveLogin)

	// 健康检查（免鉴权，供容器/负载均衡探活）
	mux.Handle("GET /healthz", observ.Healthz(d.Version))

	// 认证
	mux.HandleFunc("POST /api/v1/auth/login", h.login)
	mux.HandleFunc("POST /api/v1/auth/sso", h.ssoLogin)
	mux.HandleFunc("GET /api/v1/auth/me", h.me)
	mux.HandleFunc("POST /api/v1/auth/logout", h.logout)
	mux.HandleFunc("POST /api/v1/auth/password", h.changePassword)
	// WebView 免登（协议 §6.2 / 移动端架构 §4.2）：
	//   签发需用户会话；兑换免鉴权（凭 ticket 本身），理由见 publicPaths 注释。
	mux.HandleFunc("POST /api/v1/auth/webview-ticket", h.issueWebviewTicket)
	mux.HandleFunc("POST /api/v1/auth/webview-exchange", h.exchangeWebviewTicket)

	// 会话
	mux.HandleFunc("GET /api/v1/sessions", h.listSessions)
	mux.HandleFunc("POST /api/v1/sessions", h.createSession)
	// 会话列表实时推送（SSE）：L 级实时同步。
	// ⚠️ 必须注册在 `GET /api/v1/sessions/{sid}` **之前**语义上也不冲突：
	// Go 1.22 ServeMux 中字面量段优先于通配符段，故 "events" 不会被当成 sid。
	// 这一优先级由 router_test 显式断言，防止未来有人改成旧式前缀匹配而静默失效。
	mux.HandleFunc("GET /api/v1/sessions/events", h.sessionEvents)
	mux.HandleFunc("GET /api/v1/sessions/{sid}", h.getSession)
	mux.HandleFunc("PATCH /api/v1/sessions/{sid}", h.renameSession)
	mux.HandleFunc("DELETE /api/v1/sessions/{sid}", h.deleteSession)
	mux.HandleFunc("GET /api/v1/sessions/{sid}/messages", h.listMessages)
	// 会话用量汇总（P1-2）：该会话全部 Run 的累加账单 SUM。
	// Go 1.22 ServeMux 中字面量段优先于通配符段，故 "usage" 不会被 /sessions/{sid} 吃掉
	// （同 "events"/"active-run" 的既有约定）。
	mux.HandleFunc("GET /api/v1/sessions/{sid}/usage", h.sessionUsage)
	// 归档（对齐桌面端「归档中心」；状态落主库，刷新/重启不丢）
	mux.HandleFunc("POST /api/v1/sessions/{sid}/archive", h.archiveSession)
	mux.HandleFunc("POST /api/v1/sessions/{sid}/unarchive", h.unarchiveSession)
	// 已读上报（未读红点）：把已读游标推进到当前最后消息时间（幂等）。
	mux.HandleFunc("POST /api/v1/sessions/{sid}/read", h.markSessionRead)
	// 项目域（项目落库为服务端一等实体：默认控制权限 + 项目审批规则）
	mux.HandleFunc("GET /api/v1/projects", h.listProjects)
	mux.HandleFunc("POST /api/v1/projects", h.createProject)
	mux.HandleFunc("GET /api/v1/projects/{pid}", h.getProject)
	mux.HandleFunc("PATCH /api/v1/projects/{pid}", h.updateProject)
	mux.HandleFunc("DELETE /api/v1/projects/{pid}", h.deleteProject)
	mux.HandleFunc("GET /api/v1/projects/{pid}/approval-rules", h.listProjectRules)
	mux.HandleFunc("POST /api/v1/projects/{pid}/approval-rules", h.addProjectRule)
	mux.HandleFunc("DELETE /api/v1/projects/{pid}/approval-rules/{rid}", h.deleteProjectRule)
	// 关联项目（0014 起落库，原先仅前端 localStorage，刷新/换端即丢）
	mux.HandleFunc("GET /api/v1/projects/{pid}/links", h.listProjectLinks)
	mux.HandleFunc("POST /api/v1/projects/{pid}/links", h.addProjectLink)
	mux.HandleFunc("PATCH /api/v1/projects/{pid}/links/{lid}", h.updateProjectLink)
	mux.HandleFunc("DELETE /api/v1/projects/{pid}/links/{lid}", h.deleteProjectLink)
	// 数据权限策略（0014 起落库，原先仅前端内存、刷新即丢）
	mux.HandleFunc("GET /api/v1/projects/{pid}/data-grants", h.listProjectDataGrants)
	mux.HandleFunc("PUT /api/v1/projects/{pid}/data-grants/{scope}", h.setProjectDataGrant)
	// 工作空间域（执行面一等实体：能力天花板依据；kind 创建后不可改）。
	// 注意：必须登录鉴权（不进 publicPaths），与项目域同权限级别。
	mux.HandleFunc("GET /api/v1/workspaces", h.listWorkspaces)
	mux.HandleFunc("POST /api/v1/workspaces", h.createWorkspace)
	mux.HandleFunc("GET /api/v1/workspaces/{wid}", h.getWorkspace)
	mux.HandleFunc("PATCH /api/v1/workspaces/{wid}", h.updateWorkspace)
	mux.HandleFunc("DELETE /api/v1/workspaces/{wid}", h.deleteWorkspace)
	// P1：Webhook 事件订阅管理（需求 §4.4）
	mux.HandleFunc("GET /api/v1/webhooks", h.listWebhooks)
	mux.HandleFunc("POST /api/v1/webhooks", h.createWebhook)
	mux.HandleFunc("DELETE /api/v1/webhooks/{id}", h.deleteWebhook)
	mux.HandleFunc("POST /api/v1/webhooks/{id}/enable", h.setWebhookEnabled(true))
	mux.HandleFunc("POST /api/v1/webhooks/{id}/disable", h.setWebhookEnabled(false))
	mux.HandleFunc("POST /api/v1/webhooks/{id}/test", h.testWebhook)

	// P1：OpenAI 兼容端点（需求 §4.3；Bearer API Token 鉴权沿用全局中间件）
	mux.HandleFunc("GET /v1/models", h.listOpenAIModels)
	mux.HandleFunc("POST /v1/chat/completions", h.createOpenAIChatCompletion)

	// 阶段 G：快照回滚（S10 消息/轮次/工具级 revert & reapply）
	mux.HandleFunc("POST /api/v1/sessions/{sid}/rollback", h.createRollback)
	mux.HandleFunc("GET /api/v1/sessions/{sid}/rollbacks", h.listRollbacks)
	mux.HandleFunc("POST /api/v1/sessions/{sid}/rollbacks/{rid}/reapply", h.reapplyRollback)
	mux.HandleFunc("GET /api/v1/sessions/{sid}/snapshots", h.listSessionSnapshots)
	// 端侧快照占用（D-UI）：数字来自用户机器，服务端现场经设备通道查询。
	// 设备离线时 fail-closed 报错，绝不返回 0（那会让 UI 谎报"没占用"）。
	mux.HandleFunc("GET /api/v1/sessions/{sid}/snapshots/usage", h.getSnapshotUsage)
	// 会话租约（C-6）：跨端写者归属与 epoch，前端用于展示「谁在写」
	mux.HandleFunc("GET /api/v1/sessions/{sid}/lease", h.getSessionLease)

	// Run（嵌套在会话下：分库架构中 Run 必然属于某个会话，避免跨库查找）
	mux.HandleFunc("POST /api/v1/sessions/{sid}/runs", h.createRun)
	// 会话当前进行中的 Run（前端刷新后重建流式态/SSE 订阅的唯一事实来源）。
	// 必须注册在 /runs/{rid} 之前语义上也不冲突：路径段 "active-run" 在 /runs/ 之外。
	mux.HandleFunc("GET /api/v1/sessions/{sid}/active-run", h.activeRun)
	mux.HandleFunc("GET /api/v1/sessions/{sid}/runs/{rid}", h.getRun)
	mux.HandleFunc("POST /api/v1/sessions/{sid}/runs/{rid}/stop", h.stopRun)
	// 运行中引导（需求 §4.2）：消息立即落库，引擎轮次边界回灌上下文
	mux.HandleFunc("POST /api/v1/sessions/{sid}/runs/{rid}/guidance", h.guideRun)
	mux.HandleFunc("GET /api/v1/sessions/{sid}/runs/{rid}/events", h.runEvents)
	mux.HandleFunc("GET /api/v1/sessions/{sid}/runs/{rid}/tool-events", h.listToolEvents)
	// 审批决策（B-3）：aid = 等待中的审批 ID（= 工具事件 ID）
	mux.HandleFunc("POST /api/v1/sessions/{sid}/runs/{rid}/approvals/{aid}/decide", h.decideApproval)

	// 对话附件（对话框粘贴截图 / 选择文件）：先上传拿 hash，再随 Run 提交。
	// 与 /artifacts/{id} 的分界：制品是「已产出的快照二进制」（只读、内容寻址于快照 CAS），
	// 附件是「用户本轮上传的内容」，两者存储与生命周期完全不同，不可混用同一路径。
	mux.HandleFunc("POST /api/v1/attachments", h.uploadAttachment)
	mux.HandleFunc("GET /api/v1/attachments/{hash}", h.downloadAttachment)

	// 运维
	mux.HandleFunc("GET /api/v1/settings/maintenance", h.maintenance)

	// 厂商与配置（B-4）
	mux.HandleFunc("GET /api/v1/providers", h.listProviders)
	mux.HandleFunc("POST /api/v1/providers", h.createProvider)
	mux.HandleFunc("PATCH /api/v1/providers/{pid}", h.updateProvider)
	mux.HandleFunc("DELETE /api/v1/providers/{pid}", h.deleteProvider)
	mux.HandleFunc("POST /api/v1/providers/{pid}/test", h.testProvider)
	// 上游真实模型清单 + 密钥明文（眼睛图标显示/复制；handler 内加 no-store）
	// POST 以支持草稿覆盖（厂商未保存时传 base_url/api_key 也能拉取）
	mux.HandleFunc("POST /api/v1/providers/{pid}/models", h.listProviderModels)
	mux.HandleFunc("GET /api/v1/providers/{pid}/secret", h.revealProviderKey)
	mux.HandleFunc("GET /api/v1/settings", h.getSettings)
	mux.HandleFunc("PATCH /api/v1/settings", h.patchSettings)
	// 网络代理连通性实测（设置 → 网络代理「测试连接」）：真实发起一次经代理的请求。
	mux.HandleFunc("POST /api/v1/settings/proxy/test", h.testProxy)
	mux.HandleFunc("GET /api/v1/stats", h.stats)
	mux.HandleFunc("GET /api/v1/logs", h.logs)
	// 日志与审计查询（admin scope：日志含他人会话内容、IP、错误堆栈）
	mux.HandleFunc("GET /api/v1/logs/config", h.getLogConfig)
	mux.HandleFunc("PATCH /api/v1/logs/config", h.patchLogConfig)
	mux.HandleFunc("GET /api/v1/audit/tool-events", h.auditToolEvents)
	// LLM 调用流水：全局查询（session_id 可选）+ 旧单会话路径作为兼容别名，
	// 两者指向同一 handler，避免「工具审计全局、报文查询绑死单会话」的双轨割裂。
	mux.HandleFunc("GET /api/v1/audit/llm-calls", h.auditLLMCalls)
	mux.HandleFunc("GET /api/v1/stats/tokens", h.tokenStats)
	mux.HandleFunc("GET /api/v1/sessions/{sid}/llm-trace", h.auditLLMCalls)

	// 工具（A-10 协议层可观测与注入配置）
	mux.HandleFunc("GET /api/v1/tools", h.listTools)
	mux.HandleFunc("GET /api/v1/tools/injection", h.toolsInjection)
	mux.HandleFunc("PATCH /api/v1/tools/tiers", h.patchToolTiers)
	// 内置工具启停（服务端自身能力开关：内置工具不可安装/卸载，只能启停）
	mux.HandleFunc("POST /api/v1/tools/{name}/enable", h.enableTool)
	mux.HandleFunc("POST /api/v1/tools/{name}/disable", h.disableTool)

	// 核心 SOP（agent-core）：出厂内置（embed）+ 运行时覆盖（data/sop）。
	// 改完下一轮对话即生效，无需重启；重置 = 删除覆盖层回落出厂。
	mux.HandleFunc("GET /api/v1/sop/core", h.getSOPCore)
	mux.HandleFunc("PUT /api/v1/sop/core", h.putSOPCore)
	mux.HandleFunc("DELETE /api/v1/sop/core", h.deleteSOPCore)
	mux.HandleFunc("GET /api/v1/sop/effective", h.getSOPEffective)
	// 原生 SOP 目录：工程作业程序清单（单一真源）+ 逐条启停（下一轮对话即生效）。
	// 规则文案随二进制升级，开关随用户配置落 settings 表。
	mux.HandleFunc("GET /api/v1/sop/catalog", h.getSOPCatalog)
	mux.HandleFunc("PUT /api/v1/sop/catalog", h.putSOPCatalog)

	// 阶段 E：外部插件与工具市场
	mux.HandleFunc("GET /api/v1/mcp/servers", h.listMCPServers)
	mux.HandleFunc("POST /api/v1/mcp/servers", h.createMCPServer)
	mux.HandleFunc("POST /api/v1/mcp/test", h.testMCPServer)
	mux.HandleFunc("GET /api/v1/mcp/servers/{id}", h.getMCPServer)
	mux.HandleFunc("PUT /api/v1/mcp/servers/{id}", h.updateMCPServer)
	mux.HandleFunc("DELETE /api/v1/mcp/servers/{id}", h.deleteMCPServer)
	mux.HandleFunc("POST /api/v1/mcp/servers/{id}/reload", h.reloadMCPServer)
	mux.HandleFunc("POST /api/v1/mcp/servers/{id}/enable", h.enableMCPServer)
	mux.HandleFunc("POST /api/v1/mcp/servers/{id}/disable", h.disableMCPServer)
	mux.HandleFunc("GET /api/v1/mcp/servers/{id}/health", h.mcpServerHealth)

	mux.HandleFunc("GET /api/v1/packages", h.listPackages)
	mux.HandleFunc("POST /api/v1/packages/install", h.installPackage)
	mux.HandleFunc("DELETE /api/v1/packages/{id}", h.uninstallPackage)
	mux.HandleFunc("POST /api/v1/packages/{id}/rollback", h.rollbackPackage)
	mux.HandleFunc("POST /api/v1/packages/{id}/enable", h.enablePackage)
	mux.HandleFunc("POST /api/v1/packages/{id}/disable", h.disablePackage)

	// 技能库（.harness/skills 唯一真源的服务端通道）：
	// 与 Agent 侧 skill_list / skill_read / skill_save 共用同一份文件，不是第二份数据。
	mux.HandleFunc("GET /api/v1/skills", h.listSkills)
	mux.HandleFunc("GET /api/v1/skills/{name}", h.getSkill)
	mux.HandleFunc("POST /api/v1/skills", h.saveSkill)
	mux.HandleFunc("DELETE /api/v1/skills/{name}", h.deleteSkill)

	// 外部市场（远端 registry）：与 /packages（本地 zip）是两条独立链路。
	// GET 永远先回 status（configured/disabled/unconfigured/error）+ reason，
	// 未配置时界面据 reason 明示原因，绝不显示空列表冒充「市场为空」。
	mux.HandleFunc("GET /api/v1/market/registry", h.getMarketRegistry)
	mux.HandleFunc("POST /api/v1/market/install", h.installMarketItem)

	// 设备（阶段 C：多端协同 HALO M5）——配对 / 列表 / 吊销 / 长连接
	mux.HandleFunc("POST /api/v1/devices/pair-codes", h.createPairCode)
	// 配对码状态查询（管理端轮询）：码被兑换后即时反映「已被使用」，
	// 避免控制台只靠本地倒计时、端侧已配对却仍显示可用。
	//
	// 用 `?code=` 而不是 `/pair-codes/{code}`：后者与既有的
	// `GET /devices/{did}/plugins` 形成交叉重叠（第三段 通配 vs 字面量），
	// ServeMux 判定为冲突模式并 panic（实测）。同路径不同方法最无歧义。
	mux.HandleFunc("GET /api/v1/devices/pair-codes", h.pairCodeStatus)
	mux.HandleFunc("POST /api/v1/devices/pair", h.pairDevice)
	mux.HandleFunc("GET /api/v1/devices", h.listDevices)
	mux.HandleFunc("DELETE /api/v1/devices/{did}", h.revokeDevice)
	// 客户端插件安装清单（插件市场「已安装」真源）：走用户令牌中间件，
	// 因为安装动作由**用户**在 Web/桌面端管理界面发起，设备令牌只用于端侧自证。
	mux.HandleFunc("GET /api/v1/devices/{did}/plugins", h.listDevicePlugins)
	mux.HandleFunc("PUT /api/v1/devices/{did}/plugins", h.setDevicePlugins)
	// 设备长连接（C-3 WS 网关）：设备令牌在升级前独立鉴权，不走用户令牌中间件
	mux.HandleFunc("GET /api/v1/devices/ws", h.deviceWS)
	// 设备自续用户会话：凭 device_token 换新 user_token（设备与账号持久绑定的续期入口）。
	// 免全局鉴权但 handler 内自鉴权，理由见 publicPaths 注释。
	mux.HandleFunc("POST /api/v1/devices/session", h.deviceSession)
	// 端侧自我解约：凭 device_token 吊销自己（免全局鉴权，handler 内自鉴权）。
	// 与 DELETE /api/v1/devices/{did} 的分工：后者是管理端按 ID 吊销（需用户令牌），
	// 本端点由端侧主动调用（只需设备令牌）→ 双向解绑的另一个方向。
	mux.HandleFunc("POST /api/v1/devices/unpair", h.unpairDevice)
	// 设备状态实时推送（SSE）：走用户令牌中间件（**不进** publicPaths）。
	// 语义：首帧全量快照 + 增量上下线事件；不做 Last-Event-ID 续传
	// （设备状态是「当前态」，重连重拿快照即可 —— 详见 device_events_handler.go 头注释）。
	mux.HandleFunc("GET /api/v1/devices/events", h.deviceEvents)

	// 浏览器调试会话（方案 C：宿主可路由 + 服务端统一会话注册与流汇聚）。
	//
	// 为什么单独一族端点而不是挂到 sessions 下：
	// 浏览器会话是「可被多端同时观测的资源」，与对话会话（sessions）不是同一概念 ——
	// 同一个对话会话可以开出多个浏览器会话，也可能一个都没有。
	// 全部落在 /api/** 下由全局 Auth 中间件强制令牌。
	//
	// 只读语义（移动端）：调用端带 `X-Browser-View: readonly` 头时，
	// /input、创建、关闭一律 403 —— **服务端强制**，不依赖前端隐藏按钮。
	mux.HandleFunc("GET /api/v1/browser/sessions", h.browserSessions)
	mux.HandleFunc("POST /api/v1/browser/sessions", h.createBrowserSession)
	mux.HandleFunc("GET /api/v1/browser/sessions/{sid}", h.getBrowserSession)
	mux.HandleFunc("DELETE /api/v1/browser/sessions/{sid}", h.closeBrowserSession)
	// SSE 事件流：首帧补最近画面（避免重连黑屏），随后帧 + console/network/journal 增量。
	mux.HandleFunc("GET /api/v1/browser/sessions/{sid}/stream", h.browserStream)
	// 上行输入（点击/输入/按键/滚动）：普通 POST 足够 —— 输入对往返延迟不敏感。
	mux.HandleFunc("POST /api/v1/browser/sessions/{sid}/input", h.browserInput)
	// 即时快照：面板切分页（elements/console/network/journal）时按需拉一次。
	mux.HandleFunc("GET /api/v1/browser/sessions/{sid}/snapshot", h.browserSnapshot)
	// 调试/联调派发端点（docs/Agent自驱动联调CLI实施计划.md §3）
	// 与产品侧工具执行的区别：无 Run、无会话、无审批等待 —— 审批同步判定，
	// 非只读工具直接 403。详见 device_tasks_handler.go 头注释。
	mux.HandleFunc("POST /api/v1/devices/tasks", h.deviceTasks)

	// 工作区宿主目录列举（L0 服务端宿主；docs/工作区宿主与目录选择对接约定.md）
	// —— 只读、只列目录；落在 /api/** 下由全局 Auth 中间件强制令牌。
	// host=device:<id> 本期返回 409 fs.host_unsupported（L1 待客户端就绪），绝不降级为服务端本地列举。
	mux.HandleFunc("GET /api/v1/fs/roots", h.listFSRoots)
	mux.HandleFunc("GET /api/v1/fs/dirs", h.listFSDirs)

	// 制品下载 / 数据导出备份（R2 / R4，docs/基础功能边界与插件化可行性评估.md）
	// —— 均落在 /api/** 前缀下，由全局 Auth 中间件强制令牌。
	mux.HandleFunc("GET /api/v1/artifacts/{id}", h.downloadArtifact)
	// 可发布制品目录与二进制下载（工具分发 P1 发布侧，迁移 0016）：
	// 列表带可选 device_id → 按该设备已装投影标注差量动作（install/upgrade/skip/blocked）；
	// download 直接返回 <dataDir>/artifacts/<kind>/<name>/<version>/pkg.zip 的字节流
	// （application/zip，支持 Range）。差量口径复用 artifact_plan.PlanInstall。
	// ⚠️ 注册顺序无关（Go 1.22 mux 按模式特异性匹配，"{id}/download" 优先于 "{id}"），
	// 但刻意紧邻 CAS 下载写在一起，提醒后来者二者语义不同。
	mux.HandleFunc("GET /api/v1/artifacts", h.listArtifacts)
	mux.HandleFunc("GET /api/v1/artifacts/{id}/download", h.downloadArtifactURL)
	// R2 会话导出（含消息、tool_events、快照引用；application/zip 流）
	mux.HandleFunc("GET /api/v1/sessions/{sid}/export", h.exportSession)
	// R2 全量备份 / 恢复（owner 专用：handler 内校验 users.role）
	mux.HandleFunc("GET /api/v1/data/backup", h.backupData)
	mux.HandleFunc("POST /api/v1/data/restore", h.restoreData)

	return Chain(mux,
		Recover(d.Log),
		TraceID(),
		AccessLog(d.Log),
		Auth(d.VerifyToken, publicPaths...),
		RateLimit(20, 40),
	)
}
