// Command harness-go 是 harness_go 的单二进制服务端入口。
//
// 组装顺序（docs/架构设计文档.md §9.3）：
//
//	config → data 目录可写 → store(主库迁移) → 清理 blob 临时文件
//	→ events 总线 → tokenizer → prompt builder → LLM provider
//	→ agent 引擎 → 各 service → HTTP 路由 → 监听
//
// 全部依赖**显式构造器注入**（无 DI 框架，ADR-008）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"harness-go/internal/agent"
	"harness-go/internal/api"
	"harness-go/internal/browser"
	"harness-go/internal/browser/host"
	"harness-go/internal/apperr"
	"harness-go/internal/approval"
	"harness-go/internal/artifacts"
	"harness-go/internal/auth"
	"harness-go/internal/config"
	"harness-go/internal/device"
	"harness-go/internal/events"
	"harness-go/internal/llm"
	"harness-go/internal/logvault"
	"harness-go/internal/market"
	"harness-go/internal/mcp"
	"harness-go/internal/memory"
	"harness-go/internal/model"
	"harness-go/internal/observ"
	"harness-go/internal/prompt"
	"harness-go/internal/retrieval"
	"harness-go/internal/secret"
	"harness-go/internal/service"
	"harness-go/internal/sessionbus"
	"harness-go/internal/snapshot"
	"harness-go/internal/sop"
	"harness-go/internal/store"
	"harness-go/internal/tokenizer"
	"harness-go/internal/tools"
	"harness-go/internal/tools/hostimpl"
	"harness-go/internal/tools/loader"
	"harness-go/internal/tools/registry"
	"harness-go/internal/tools/router"
	"harness-go/pkg/toolapi"
)

// 由构建时 ldflags 注入，见 Makefile。
var (
	version   = "0.0.0-dev"
	commit    = "none"
	buildTime = "unknown"
)

// proxyProvider 网络代理配置来源（装配期由 run() 注入 SettingsService）。
//
// 为什么用包级可变函数而不是层层传参：run_command 执行器与 webfetch 插件
// 分别处在 hostimpl / plugins 两棵子树，它们都不知道 SettingsService 的存在。
// 用一个装配期注入的取值函数，比为了传一个字符串而改动整条构造链更克制。
//
// 未注入时返回空串（= 直连），保证既有测试与第三方宿主行为不变。
var proxyProvider func() string

// proxyForCommand run_command 子进程的代理地址来源（未启用 / 未注入 = 空串 = 直连）。
func proxyForCommand() string {
	if proxyProvider == nil {
		return ""
	}
	return proxyProvider()
}

// defaultSystemBase 默认系统提示兜底。
//
// # 为什么这里不再内联一份文本
//
// 改造前本文件有一份与 internal/sop/builtin/agent-core.md **逐字重复**的
// 常量副本，靠人工保持一致。后果是典型的双真源漂移：改一处漏一处，
// 两条路径行为分叉，而且**没有任何测试能发现**（文本没有编译器守护）。
//
// 现在直接引用 sop.BuiltinCoreText()：出厂正文只有 embed 那一个真源，
// 本常量退化为"给调用方一个语义明确的名字"，不再持有内容。
//
// 运行期顺序不变：SOPService.CoreText() 优先（可被 data/sop/agent-core.md
// 覆盖并热生效），仅在 SOP 服务未装配的测试/降级路径才落到本兜底。
var defaultSystemBase = sop.BuiltinCoreText()

func main() {
	// 离线救命通道：reset-password 子命令必须在 run() 之前分流。
	//
	// 理由：run() 会启动 HTTP 服务、拉起 store/agent 全套依赖；而「忘记口令」的场景
	// 恰恰可能发生在服务无法正常启动时（配置错、端口冲突），此时仍必须能重置口令。
	if isResetPasswordCmd(os.Args[1:]) {
		if err := runResetPassword(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "harness-go reset-password: %v\n", err)
			os.Exit(1)
		}
		return
	}
	// 离线轮转 API 令牌：同理必须在 run() 之前分流（服务起不来时也要能换令牌）。
	if isRotateAPITokenCmd(os.Args[1:]) {
		if err := runRotateAPIToken(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "harness-go rotate-api-token: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "harness-go: %v\n", err)
		os.Exit(1)
	}
}

// isLoopbackOnly 报告监听地址是否只绑定回环网卡（即局域网内其它设备无法访问）。
//
// 判定口径（与 net.Listen 的实际行为对齐）：
//   - 空 host（`":5611"`）→ 绑定全部网卡，**不是**仅回环；
//   - 0.0.0.0 / [::] / 具体网卡 IP → **不是**仅回环；
//   - 127.0.0.1 / ::1 / localhost → 仅回环。
//
// 地址非法时保守返回 true（宁可多提示一次，也不让用户以为已经对外开放）。
func isLoopbackOnly(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// 允许只写端口（如 "5611"）：此时 net.Listen 等同 ":5611"，绑全部网卡。
		// ⚠️ 必须先判空：net.LookupPort("tcp", "") 会返回 0, nil（视作合法服务名），
		// 不加这层判断会把空地址误判成「已对外开放」——单测 TestIsLoopbackOnlyGarbage 守这条线。
		if strings.TrimSpace(addr) != "" {
			if _, pErr := net.LookupPort("tcp", addr); pErr == nil {
				return false
			}
		}
		return true
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false // ":5611" 绑定所有网卡
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return true // 主机名：无法静态判定，保守按仅回环提示
	}
	return ip.IsLoopback()
}

func run() error {
	cfg, err := config.Load(config.Options{Args: os.Args[1:]})
	if err != nil {
		return err
	}

	dataDir, err := cfg.EnsureDataDir()
	if err != nil {
		return err
	}

	// 日志双写：stdout + data/app.log（`GET /api/v1/logs` 读取该文件族）。
	//
	// 轮转：按大小切分 app.log → app.log.1 .. app.log.N。
	// 为什么必须轮转：日志无上限增长会让「读尾行」退化为扫整个大文件的线性 IO，
	// 且最终写满磁盘；20MB/天 × 30 天 = 600MB 单文件时单次查询就要秒级。
	// 打开失败不阻断启动（只退化为 stdout），但必须打印告警。
	logWriter := io.Writer(os.Stdout)
	if rot, rErr := observ.NewRotationWriter(observ.RotationOptions{
		Path:    filepath.Join(dataDir, "app.log"),
		MaxMB:   cfg.Log.RotationMB,
		MaxKeep: cfg.Log.RotationKeep,
	}); rErr == nil {
		logWriter = io.MultiWriter(os.Stdout, rot)
		defer func() { _ = rot.Close() }()
	} else {
		fmt.Fprintf(os.Stderr, "harness-go: 无法打开 data/app.log（日志面板将为空）: %v\n", rErr)
	}

	// 日志级别用 slog.LevelVar 承载，支持运行期热调（PATCH /api/v1/logs/config）。
	//
	// 关键：控制台（os.Stdout）与 data/app.log 共用同一个 MultiWriter、同一个 logger，
	// 所以一次 SetLevel 同时作用于两者 —— 这正是「界面与控制台显示同一套」的实现基础，
	// 也是不能把两者拆成不同 handler 级别的原因（拆开会导致界面看到的与终端看到的不一致）。
	logger, logLevelVar := observ.NewLoggerWithLevel(cfg.Log.Level, cfg.Log.Format, logWriter)
	slog.SetDefault(logger)
	logger.Info("日志系统就绪",
		"level", cfg.Log.Level,
		"format", cfg.Log.Format,
		"file", filepath.Join(dataDir, "app.log"),
		"note", "级别可在「设置 → 日志查询」热调，控制台与日志文件同步生效")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// ① 清理上次异常退出残留的 blob 临时文件
	if n, cErr := store.CleanupTmp(filepath.Join(dataDir, "tmp")); cErr == nil && n > 0 {
		logger.Info("已清理残留 blob 临时文件", "count", n)
	}

	// ② 主库（启动时必须迁移成功，否则拒绝启动）
	mainStore, err := store.OpenMain(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = mainStore.Close() }()

	// ③ 会话库管理器（不做全量扫描，惰性建库/迁移）
	sessionStore, err := store.OpenSessionStore(store.SessionStoreOptions{
		DataDir:   dataDir,
		MaxOpen:   cfg.Storage.MaxOpenSessions,
		IdleEvict: time.Duration(cfg.Storage.IdleEvictMin) * time.Minute,
	})
	if err != nil {
		return err
	}
	defer func() { _ = sessionStore.Close() }()

	// ④ 事件总线（per-Run 环形缓冲 500 + 订阅缓冲 256）
	bus := events.NewBus(500, 256)
	defer bus.Close()

	// ⑤ 上下文组装
	// D-4 预算：max_total>0 时历史段按 history_ratio 预裁（正常裁剪，有计数），
	// 剩余超限部分由 BudgetGate 五级降级处理（降级用尽即明确报错）。
	maxHistory := 0
	if cfg.Budget.MaxTotal > 0 {
		maxHistory = int(float64(cfg.Budget.MaxTotal) * cfg.Budget.HistoryRatio)
	}
	tokenizers := tokenizer.NewRegistry()
	builder := prompt.NewBuilder(tokenizers.For(""), prompt.Limits{
		MaxTotal:         cfg.Budget.MaxTotal,
		MaxHistory:       maxHistory,
		MaxDeferredIndex: cfg.Tools.DeferredSoftLimit,
		MaxSOP:           6,
	})
	// D-4 预算闸门：包装组装器串五级降级。max_total=0 时直通零开销（行为不变）。
	gatedBuilder := service.NewBudgetGate(builder, cfg.Budget.MaxTotal, cfg.Tools.DynamicMinTopK)

	// ⑥ 模型 provider（未配置真实端点时回退 fake，便于端到端验证）
	provider, providerDesc := buildProvider(logger)

	// ⑥' 厂商密钥 + 运行时模型解析：providers 表（B-4 界面配置）优先，未命中回退 env/fake
	secretCipher, cErr := secret.LoadOrCreate(filepath.Join(dataDir, "secret.key"))
	if cErr != nil {
		return cErr
	}
	modelResolver := service.NewProviderResolver(mainStore, secretCipher, logger, provider, providerDesc)

	// ⑦ 审批闸门（5min 超时视为拒绝）
	gate := approval.NewGate(approval.DefaultTimeout)

	// ⑦' 工具子系统（A-10 协议层）：注册表 → 插件装配 → 执行面路由 → 执行适配
	toolReg := registry.New(registry.Options{
		CoreSoftLimit:     cfg.Tools.CoreSoftLimit,
		DeferredSoftLimit: cfg.Tools.DeferredSoftLimit,
		Logger:            logger,
	})
	workDir, wErr := os.Getwd()
	if wErr != nil {
		return fmt.Errorf("获取工作区根目录失败: %w", wErr)
	}
	// Host 受控能力注入（F）：命令执行 / 模型调用 / 事件 / 嵌套 Run。
	// ChildRunner 依赖引擎（引擎又依赖工具注册表），构造后经 SetChildRunner 后置注入。
	toolHost := hostimpl.New(hostimpl.Options{WorkDir: workDir})
	// lookup_tool 的 schema 真源：**惰性读注册表**，不拷贝快照。
	//
	// 为什么用闭包而不是当场取一份切片：
	//   - 插件是逐个注册的，注册期间取快照会拿到"只注册了一半"的集合；
	//   - 用户在前端改 tier / 启停工具后，注册表会变，快照不会。
	// 惰性求值让 lookup_tool 永远看到**当前**真实注册表，天然随改随生效。
	toolHost.SetToolSpecs(toolReg.Specs)
	pluginOK, pluginFail := registerBuiltins(ctx, toolReg, toolHost, nil, logger)
	toolRouter := router.New(router.Options{
		Executor: toolapi.ExecutorServer,
		Capabilities: map[string]bool{
			toolapi.CapWorkspaceRead:  true,
			toolapi.CapWorkspaceWrite: true,
			toolapi.CapProcess:        true,
			toolapi.CapNetwork:        true,
			toolapi.CapLLM:            true,
		},
	})
	toolLimits := loader.Limits{CoreSoft: cfg.Tools.CoreSoftLimit, DeferredSoft: cfg.Tools.DeferredSoftLimit}
	toolRunner := tools.NewRunner(toolReg, toolRouter, toolLimits)
	injection := toolRunner.Injection()
	logger.Info("工具注入预算",
		"plugins_ok", pluginOK,
		"plugins_failed", pluginFail,
		"core", len(injection.Core),
		"deferred", len(injection.DeferredIndex),
		"on_demand", len(injection.OnDemand),
		"cost_core", injection.CostCore,
		"cost_index", injection.CostIndex,
		"cost_total", injection.CostTotal,
		"core_soft_limit", injection.Limits.CoreSoft,
	)
	for _, warn := range toolReg.Warnings() {
		logger.Warn("工具注入软上限告警（不阻断启动）", "detail", warn)
	}

	// ⑦''' E：外部插件子系统（MCP 三传输 + 本地工具包，mcp.enabled 总开关）。
	//
	// 失败隔离：单个 Server/包 连接失败只记日志并标 failed（状态机在 manager 内），
	// 绝不阻断启动与对话主链路（docs/MCP接入设计.md M2）。安全边界：
	// cloud 形态 stdio 硬拒（Validate）；未签名包默认拒绝安装（出口标准）。
	var mcpSvc *service.MCPService
	var pkgSvc *service.PackageService
	if cfg.MCP.Enabled {
		trustedKeys, kErr := market.ParsePublicKeys(cfg.MCP.TrustedKeys)
		if kErr != nil {
			return kErr
		}
		mcpMgr := mcp.NewManager(mcp.Options{
			ClientName:    "harness-go",
			ClientVersion: version,
			Logger:        logger,
		}, mcp.DeploymentPolicy{Mode: string(cfg.Deployment.Mode), AllowStdio: cfg.MCP.AllowStdio})
		mcpSvc = service.NewMCPService(service.MCPServiceOptions{
			Main:     mainStore,
			Manager:  mcpMgr,
			Registry: toolReg,
			Cipher:   secretCipher,
			Dep:      mcp.DeploymentPolicy{Mode: string(cfg.Deployment.Mode), AllowStdio: cfg.MCP.AllowStdio},
			Logger:   logger,
		})
		pkgSvc = service.NewPackageService(service.PackageServiceOptions{
			Main:          mainStore,
			Manager:       mcpMgr,
			Registry:      toolReg,
			DataDir:       dataDir,
			TrustedKeys:   trustedKeys,
			AllowUnsigned: cfg.MCP.AllowUnsigned,
			Logger:        logger,
		})
		mcpSvc.StartAll(ctx)
		pkgSvc.RestoreAll(ctx)
		defer mcpMgr.StopAll()
	}

	// ⑦''' 技能库服务：与技能插件共用**同一个** workspace 实例（保证单一真源 + 同一套沙箱防护）。
	// 之所以无条件装配（不受 cfg.MCP.Enabled 影响）：技能是 Agent 内建工具
	// （skill_list/read/save），不依赖外部插件开关；关掉 MCP 不该让界面看不到技能。
	skillSvc := service.NewSkillService(service.SkillServiceOptions{Workspace: toolHost.Workspace()})

	// ⑦'''' 外部市场服务（远端 registry）：**复用** PackageService / SkillService 的安装内核，
	// 不重复实现验签与目录规则。它只有在 MCP 子系统启用时才可能装工具包
	// （工具包就是 MCP stdio 插件），故 InstallPackage 在未启用时为 nil。
	marketSvc := service.NewMarketService(service.MarketServiceOptions{
		Enabled:       cfg.Market.Enabled,
		RegistryURL:   cfg.Market.RegistryURL,
		AllowUnsigned: cfg.Market.AllowUnsigned,
		CacheTTL:      time.Duration(cfg.Market.CacheTTLSec) * time.Second,
		Timeout:       time.Duration(cfg.Market.TimeoutSec) * time.Second,
		DataDir:       dataDir,
		InstallPackage: func(ctx context.Context, zipPath string) (string, error) {
			if pkgSvc == nil {
				return "", apperr.New(apperr.CodeUnavailable, "工具包子系统未启用（mcp.enabled=false），无法安装工具包制品")
			}
			res, err := pkgSvc.Install(ctx, zipPath)
			if err != nil {
				return "", err
			}
			return res.View.ID, nil
		},
		InstallSkill: func(ctx context.Context, name, description, body string) error {
			_, err := skillSvc.Save(ctx, service.SaveInput{Name: name, Description: description, Body: body})
			return err
		},
		HasSkill: func(ctx context.Context, name string) bool { return skillSvc.Has(ctx, name) },
		Logger:   logger,
	})

	// ⑦'' C-6：会话租约管理器（跨端单写者）。
	//
	// 必须在引擎之前构造（引擎 Execute 需要它），而推送 lease.revoked 依赖 WS 网关的
	// 在线连接表 → 用 SetHub 后置注入，打破「引擎 → 租约 → 网关 → 服务 → 引擎」的
	// 构造期循环。设备域关闭时保持 nil：引擎只走本地 mutex，行为与 C 阶段前一致。
	var deviceLeases *device.LeaseManager
	var leasePort agent.LeaseManager
	if cfg.Devices.Enabled {
		deviceLeases = service.NewLeaseAdapter(mainStore, nil)
		leasePort = deviceLeases
	}

	// ⑧ 引擎
	// 审批规则合并器（会话级「本会话允许」+ 项目级声明规则）：合并/去重/降级策略唯一实现，
	// 引擎只消费结果，不感知「项目」概念。失败一律降级为更保守的逐次审批，绝不阻断 Run。
	approvalPolicy := service.NewApprovalPolicy(mainStore, sessionStore)
	// 上下文压缩（compaction）：把「降级用尽 → budget_exhausted 失败」这条死路
	// 变成「折叠已完成轮次 → 继续跑」的活路。
	//
	// 装配要点：
	//   - 存储用会话级 Compactions()（每个会话独立库，天然隔离）；
	//   - 摘要器复用当前 provider（MVP 阶段先要正确机制，后续换便宜模型只需
	//     替换 compact.Options.Summarizer，调用点不变）；
	//   - 未启用或窗口未知时不装配 Compactor（引擎自动退回旧行为）。
	compactor := buildCompactor(cfg, sessionStore, modelResolver)
	// 会话列表变更总线（供 /api/v1/sessions/events SSE 实时刷新各端对话列表）。
	//
	// 必须在 engine 之前构造：引擎的 SummaryWriter 要把「会话摘要已变化」这件事
	// 推给它，否则各端的列表永远停在上次页面刷新的状态。
	// 与 events.Bus / device.StateBus 是三套独立总线，语义各不相同（见各自包注释）。
	sessionEvents := sessionbus.New(sessionbus.Options{})
	// 引擎侧只认 service.SessionChangePublisher 窄接口，适配器在 api 包，
	// 装配点在这里把它们接起来（避免 service 反向依赖传输层广播包）。
	engine, err := agent.New(agent.Deps{
		Sessions:      service.NewSessionProvider(sessionStore),
		Summary:       service.NewSummaryWriterWithChanges(mainStore, api.NewSessionBusPublisher(sessionEvents)),
		Events:        bus,
		Models:        modelResolver,
		Builder:       gatedBuilder,
		Tools:         toolRunner,
		Catalog:       toolRunner,
		RiskOverride:  toolRunner.RiskFor,
		Gate:          gate,
		Leases:        leasePort,
		MaxConcurrent: 8,
		MaxSteps:      cfg.Agent.MaxSteps,
		// 每 N 步向模型注入「当前步数 X/总步数 N」进度提示（0 = 关闭）。
		StepNoticeEvery: cfg.Agent.StepNoticeEvery,
		// 单次工具执行的外层超时（与 run_command 的 timeout_s 取 max 对齐，见 engine.execTool）。
		ToolTimeout: time.Duration(cfg.Agent.ToolTimeoutS) * time.Second,
		// 上下文压缩（nil = 未启用，行为与改造前一致）。
		Compactor:        compactor,
		MaxContextTokens: cfg.Compaction.MaxContextTokens,
		// 访问模式切换即时生效（对齐桌面端）：每次审批决策前实时重读会话行；
		// 读取失败回落 Run 启动快照（引擎内空值回落 confirm，与 normalizeAccessMode 同口径）。
		AccessModeProvider: func(ctx context.Context, sessionID string) (approval.AccessMode, error) {
			sess, err := mainStore.Sessions().Get(ctx, sessionID)
			if err != nil {
				return "", err
			}
			if sess.AccessMode == "" {
				return approval.ModeConfirm, nil
			}
			return approval.AccessMode(sess.AccessMode), nil
		},
		Rules: approvalPolicy,
		// 端侧快照元数据入库（阶段 A，2026-12）。
		// 端侧每次写盘都在本机落快照但服务端无从知晓，这里把元数据写成主库
		// snapshots 的一行（device_id 非空、hash 为空），UI 才能列出并可回滚。
		DeviceSnapshots: service.NewDeviceSnapshotRecorder(mainStore, logger),
	})
	if err != nil {
		return err
	}

	// ⑧' F：Host 能力接线（命令执行 / LLM / 事件 / 嵌套 Run）+ 记忆文件同步。
	// 核心 SOP（agent-core）：出厂内置（embed）+ 运行时覆盖（data/sop）。
	// 每 Run 动态读取 → 界面改完下一轮即生效，无需重启/重编译。
	sopSvc := service.NewSOPService(dataDir, cfg.SOP.CoreMaxTokens)
	// ⑦'' 工具视图（需求 2）：按会话归属设备投影工具清单的唯一入口。
	//
	// 为什么在这里构造：它必须被**父子 Run 共用同一实例**（子 Run 若另建一份，
	// 父子看到的工具集就可能漂移），且必须晚于 toolRunner（基线提供者）与 mainStore。
	//
	// serverOnly 判据：toolapi.Spec.Executor == ExecutorServer（即「服务端专属」，
	// 端侧没有对应实现，如 spawn_subagent / generate_image / browser 等）。
	// 用注入闭包而非让 service 直接依赖 tools 包，避免循环依赖。
	serverOnlyTool := func(name string) bool {
		for _, sp := range toolRunner.Specs() {
			if sp.Name == name {
				return sp.Normalized().Executor == toolapi.ExecutorServer
			}
		}
		return false
	}
	toolView := service.NewToolView(service.ToolViewOptions{
		Main:       mainStore,
		BaseRefs:   toolRunner.PromptRefs,
		ServerOnly: serverOnlyTool,
	})
	// lookup_tool 名录必须按会话可见集投影（2026-12 事故修复）。
	//
	// 事故：模型通过名录看到 run_command（全局注册表里的 core 档）就直接调用，
	// 而该设备 capabilities 未申报 run_command → 端侧硬闸 device_tool_not_installed
	// 拒绝（不可重试）。根因是名录读全量注册表，与真正注入的投影集脱节。
	//
	// 这里注入的是**与 RunService 同一实例**的 ToolView：投影规则只有一份
	// （RefsForSession），名录与注入永不漂移。schema 仍取自注册表注册项（唯一真源），
	// 但候选集合被可见集裁剪。
	//
	// 🚨 fail-closed：会话查不到 / 归属设备解析失败一律返回 ok=false，
	// lookup_tool 会明确说"无法判定"，绝不由本闭包回落全量。
	toolHost.SetToolSpecsForSession(func(ctx context.Context) ([]toolapi.Spec, bool) {
		sessionID := strings.TrimSpace(toolapi.CallInfoFrom(ctx).SessionID)
		if sessionID == "" {
			return nil, false
		}
		sess, sErr := mainStore.Sessions().Get(ctx, sessionID)
		if sErr != nil || sess == nil {
			return nil, false
		}
		refs, vErr := toolView.RefsForSession(ctx, sess)
		if vErr != nil {
			return nil, false
		}
		visible := make(map[string]struct{}, len(refs))
		for _, r := range refs {
			visible[r.Name] = struct{}{}
		}
		all := toolRunner.Specs()
		out := make([]toolapi.Spec, 0, len(all))
		for _, sp := range all {
			if _, ok := visible[sp.Name]; ok {
				out = append(out, sp)
			}
		}
		return out, true
	})
	childRunner := service.NewChildRunner(service.ChildRunnerOptions{
		Sessions:   sessionStore,
		Engine:     engine,
		Main:       mainStore,
		ToolRefs:   toolRunner.PromptRefs,
		ToolView:   toolView,
		SystemBase: defaultSystemBase,
		WorkDir:    workDir,
		// G：项目级 SOP 动态源，按**会话工作区**读取（每轮重读 → 改完即生效）。
		SOPFunc: sopBodies,
		// 核心 SOP（agent-core）动态源：子 Run 与父 Run 同口径（体感一致）。
		CoreSOPFunc: sopSvc.BindCore(),
		// 原生 SOP 规则段：同一真源，作用域由 IsSub 自动切换（子会话见子规则）。
		RulesFunc: sopSvc.BindRules(),
	})
	toolHost.SetChildRunner(childRunner)
	// 网络代理（终端通道）：ProxySource 每命令现取，实现「改完设置立即生效」。
	// 注意作用域——本注入只覆盖**服务端本地执行**的 run_command；设备端（桌面/移动）
	// 执行的命令由端侧 runner 自行决定是否注入，服务端 env 不过网。
	toolHost.SetCommandRunner(hostimpl.NewCommandRunner(hostimpl.CommandOptions{
		Root:         workDir,
		EnvWhitelist: commandEnvWhitelist,
		ProxySource:  proxyForCommand,
	}))
	toolHost.SetLLM(&llmAdapter{resolver: modelResolver})
	toolHost.SetEvents(&eventsAdapter{bus: bus})
	// D：图像能力（generate_image / recognize_image）。
	//
	// 这里注入的是**运行时解析器**（每次调用动态读 providers 表 + 槽位设置），
	// 而不是启动期固化的环境变量快照：用户在「设置 → 模型」里配好图像/视觉模型后
	// 下一次工具调用即生效，不需要重启进程。
	//
	// 无条件注入：即使 env 兜底为 nil 也要注入 —— 解析器会据此返回诚实的
	// 「图像能力未启用」错误（而不是像旧代码那样保持 nil 让插件报同一句话却毫无线索）。
	//
	// 网络代理：settings 在更晚阶段才装配，故此处先构造解析器，代理来源通过
	// imageResolver.SetSettings(settingsSvc) 后置注入（与 ProviderResolver 同一手法）。
	imageResolver := service.NewImageProviderResolver(
		mainStore, secretCipher, logger, buildImageProviderFromEnv(logger))
	toolHost.SetImages(imageResolver)
	// 记忆文件 → 检索索引：启动期全量同步一次。
	//
	// ⚠️ 这只是"兜底对齐"，不是唯一同步时机 —— 写后同步（record_memory 成功
	// 即同步该条）才是保证"刚记的下一轮就能召回"的关键路径。启动期同步负责
	// 覆盖"用户手工编辑/删除过记忆文件"这类索引手工修复场景。
	memSyncer := &MemorySyncer{WorkDir: workDir, Store: mainStore, Log: func(msg string, args ...any) {
		logger.Info(msg, args...)
	}}
	memSyncer.SyncAll(ctx)
	// 写后同步接线：record_memory 落盘成功后立刻推进索引（只同步索引，不触发注入）。
	toolHost.SetMemoryIndexer(func(ctx context.Context, layer, fileName string) (bool, string) {
		if memSyncer.SyncFile(ctx, layer, fileName) {
			return true, "已进索引"
		}
		return false, "索引未变更（内容与索引一致）"
	})

	// ⑨ 认证：账号引导 + 令牌（明文仅出现一次）
	authSvc := auth.NewService(auth.Options{
		Main:       mainStore,
		SessionTTL: time.Duration(cfg.Auth.SessionTTLH) * time.Hour,
	})
	if pwd, created, aErr := authSvc.EnsureBootstrapUser(ctx, cfg.Auth.InitialUser, cfg.Auth.InitialPwd); aErr != nil {
		return aErr
	} else if created {
		if pwd != "" {
			// 随机口令写入文件（0600），**不打印到日志**（日志会进 app.log）
			pwdFile := filepath.Join(dataDir, "initial_password")
			content := cfg.Auth.InitialUser + "\n" + pwd + "\n"
			if wErr := os.WriteFile(pwdFile, []byte(content), 0o600); wErr != nil {
				logger.Error("写入初始口令文件失败，请手动重置口令", "err", wErr)
			} else {
				logger.Warn("已创建初始账号，口令写入 data/initial_password（权限 0600）",
					"user", cfg.Auth.InitialUser, "password_file", pwdFile)
			}
		} else {
			logger.Info("已按配置创建初始账号", "user", cfg.Auth.InitialUser)
		}
	}
	if plain, created, tErr := authSvc.EnsureBootstrapToken(ctx); tErr != nil {
		return tErr
	} else if created {
		// ⚠️ 铁律：令牌明文**绝不进 logger**。
		//
		// 历史事故：这里曾写成 logger.Warn(..., "token", plain)，而 logger 是
		// io.MultiWriter(os.Stdout, data/app.log) —— 令牌明文直接落进 app.log，
		// 且 GET /api/v1/logs（admin scope）能在界面上原样回读，轮转后还有 app.log.1..N 多份。
		// 「仅显示一次」的语义在日志文件面前完全不成立。
		//
		// 与口令完全同口径处理：只写 0600 文件，日志里只出现文件路径。
		tokenFile, wErr := persistBootstrapToken(dataDir, plain)
		if wErr != nil {
			// 写入失败绝不能退化成打印明文兜底（那等于恢复了本 bug）。
			logger.Error("写入初始 API 令牌文件失败：本次令牌将对调用方不可见，请用 rotate-api-token 重新签发",
				"err", wErr, "token_file", tokenFile)
		} else {
			logger.Warn("已生成初始 API 令牌，明文写入 data/initial_token（权限 0600），日志中不再出现",
				"token_file", tokenFile)
		}
	}

	// ⑩ 用例层
	sessionSvc := service.NewSessionService(mainStore, sessionStore)
	// D-3 记忆四层：四层全部落主库检索表（kind = memory_l0/l1/l2/l3），
	// 复用 retrieval_docs / retrieval_vectors 与 FTS5 触发器，零新增迁移。
	// embedding 未配置时向量通道自动停用（诚实降级：召回走关键词 + 衰减 + 重要性）。
	memoryStore := memory.New(memory.Options{Repo: mainStore.Retrieval()})
	// 对话附件存储（对话框粘贴截图/选择文件）：<dataDir>/attachments/<sha256 前两位>/<sha256>。
	// 内容寻址 + 同盘 tmp → rename，重复粘贴同一张图只占一份空间。
	// 初始化失败不阻断启动：端点会返回 503，文本对话完全不受影响。
	attachmentSvc := service.NewAttachmentService(service.AttachmentServiceOptions{DataDir: dataDir})
	runSvc := service.NewRunService(service.RunServiceOptions{
		Main:       mainStore,
		Sessions:   sessionStore,
		Engine:     engine,
		SystemBase: defaultSystemBase,
		WorkDir:    workDir,
		// 未选择模型时的终态事件发布（该轮不进引擎，无引擎替它收口）
		Events: bus,
		// 核心 SOP（agent-core）动态源：每 Run 读取，界面改完下一轮即生效。
		CoreSOPFunc: sopSvc.BindCore(),
		// 原生 SOP 规则段（工程作业程序）：同一真源，主会话作用域。
		RulesFunc: sopSvc.BindRules(),
		// 每轮重新取工具定义：PATCH /tools/tiers 改档后下一轮对话即生效
		ToolRefs: toolRunner.PromptRefs,
		// 🔴 工具视图（需求 2）：与子 Run **共用同一实例**，按会话归属设备投影。
		// RunService 在 CreateRunWithSystem 内以 sess 调用 RefsForSession →
		// 客户端空间的对话只看到该设备实际已装的工具 + 服务端专属工具。
		ToolView: toolView,
		// B-3：审批决策端点需经同一闸门提交（引擎在此登记待决项）
		Gate: gate,
		// D-2：动态工具检索 —— deferred 档平时只进索引（~18 token/条），
		// 本轮命中者才注入全量定义。检索通道失败时自动降级为「核心集 + 最近使用」，
		// 绝不让索引问题阻断对话（宽进严出：未注入的工具仍可执行）。
		ToolSelector: &service.RetrievalToolSelector{
			Repo:    mainStore.Retrieval(),
			Kind:    retrieval.KindTool,
			TopK:    cfg.Tools.DynamicTopK,
			MinTopK: cfg.Tools.DynamicMinTopK,
		},
		// D-3：记忆召回（L0/L1 稳定前缀 + L2/L3 检索置尾）
		Memory: memoryStore,
		// 对话附件（对话框粘贴截图/选择文件）：数据目录固定为 <dataDir>/attachments。
		// 创建 Run 时由 RunService 校验 hash 存在性并把附件清单注入模型输入。
		Attachments: attachmentSvc,
		// G：SOP 动态源（sop 插件唯一真源 <ws>/.harness/sop/*.md，全量注入）
		SOPFunc: sopBodies,
		// C-7：高风险审批是否仅限执行端设备确认（默认 false = 只审计不阻断）
		StrictApprovalDevice: cfg.Devices.StrictApprovalDevice,
		// 能力天花板过滤工具注入：toolRunner 同时实现 agent.ToolCatalog（Risk），
		// 与引擎侧用的风险源完全一致，避免两处判定漂移（协议 §4.1）。
		Catalog: toolRunner,
		// 会话列表级实时推送：Run 创建时把 last_run_status 投影成 pending 之后广播，
		// 让各端的「运行中」脉冲点立刻出现（本文件的投影是直调 store 的，
		// 绕过了 agent.SummaryWriter，故必须在此单独注入）。
		SessionChanges: api.NewSessionBusPublisher(sessionEvents),
	})
	if n, rErr := runSvc.RecoverInterrupted(ctx); rErr == nil && n > 0 {
		logger.Warn("已将未完成 Run 置为 interrupted（不做断点续跑）", "count", n)
	}

	// ⑩'' G：S10 快照回滚 + 长任务状态机 + 会话导出包（Host 能力注入）。
	//   - 快照：全局 CAS（data/snapshots/blobs）+ 主库锚点行；fs 插件写入前/后
	//     经 Host.Snapshots 登记 before/after，回滚服务物理写回（与写事务一致）。
	//   - 长任务：会话库 tasks/task_checkpoints；检查点 = Run + 快照引用原子登记。
	//   - 导出包：data/sessions/<sid>/bundle/；导入恢复为新会话（沙箱内路径）。
	snapStore, sErr := snapshot.New(snapshot.Options{
		Main:          mainStore,
		DataDir:       dataDir,
		WorkspaceRoot: workDir,
	})
	if sErr != nil {
		return fmt.Errorf("初始化快照存储失败: %w", sErr)
	}
	sessionSvc.SetDeletedHook(func(hctx context.Context, sid string) {
		if _, fErr := snapStore.ForgetSession(hctx, sid); fErr != nil {
			logger.Warn("清理会话快照行失败", "session", sid, "err", fErr)
			return
		}
		if n, gErr := snapStore.GC(hctx); gErr == nil && n > 0 {
			logger.Info("已回收零引用快照内容", "blobs", n)
		}
	})
	taskMgr := service.NewTaskManager(service.TaskManagerOptions{
		Sessions:  sessionStore,
		Snapshots: snapStore,
		RunStop: func(hctx context.Context, sid, runID string) error {
			return runSvc.StopRun(hctx, sid, runID)
		},
	})
	bundleSvc := service.NewBundleService(service.BundleServiceOptions{
		Main:          mainStore,
		Sessions:      sessionStore,
		DataDir:       dataDir,
		WorkspaceRoot: workDir,
	})
	rollbackSvc := service.NewRollbackService(service.RollbackServiceOptions{
		Main:      mainStore,
		Sessions:  sessionStore,
		Snapshots: snapStore,
	})

	// ⑩''' P1：Webhook 事件订阅（HMAC 签名 + 白名单 + 重试退避）+ OpenAI 兼容端点。
	webhookSvc := service.NewWebhookService(service.WebhookServiceOptions{
		Main:   mainStore,
		Cipher: secretCipher,
		Bus:    bus,
		Logger: logger,
	})
	webhookSvc.Start(ctx)
	defer webhookSvc.Stop()
	openaiSvc := service.NewOpenAICompatService(service.OpenAICompatServiceOptions{
		Main:     mainStore,
		Sessions: sessionStore,
		Runs:     runSvc,
		Bus:      bus,
	})

	toolHost.SetSnapshots(snapStore)
	toolHost.SetTasks(taskMgr)
	toolHost.SetBundles(bundleSvc)
	// 会话视觉资产中台（2026-12）：browser_screenshot 等**中间产物**的落点。
	//
	// 为什么必须接线：不接的话 browser_screenshot 只能靠模型显式传 path，
	// 于是截图又回到「散落进用户项目目录」的老问题。
	//
	// 存储根是 dataDir（不是工作区）：`<data>/sessions/<sid>/artifacts/`。
	// 落在工作区内的后果是 Agent 自己的 glob/grep 会把它当项目文件扫出来。
	artifactStore, artErr := artifacts.New(artifacts.Options{DataDir: dataDir, Log: logger})
	if artErr != nil {
		// 资产化失败不该阻止启动：browser_screenshot 会退回「必须显式 path」的诚实降级。
		logger.Warn("会话视觉资产中台初始化失败（截图将要求显式 path）",
			"event", "artifacts_init_failed", "err", artErr)
	} else {
		toolHost.SetArtifacts(artifactStore)
	}
	logger.Info("阶段 G 能力已接线", "snapshots", "global-cas", "long_task", "state-machine", "bundles", "zip")

	maintenanceSvc := service.NewMaintenanceService(mainStore, sessionStore, runSvc, gate.PendingCount)
	toolSvc := service.NewToolService(toolRunner, mainStore)
	toolSvc.LoadOverrides(ctx)
	// 内置工具停用清单必须在此加载：此时插件已全部注册，
	// Registry.SetDisabled 才不会把「尚未注册」的名字当未知项丢弃。
	toolSvc.LoadDisabled(ctx)

	// ⑩' B-4：厂商（api_key 密文落库）+ 配置 + 日志尾行
	providerSvc := service.NewProviderService(service.ProviderServiceOptions{
		Main:   mainStore,
		Cipher: secretCipher,
	})
	settingsSvc := service.NewSettingsService(mainStore)
	// 网络代理接线（LLM 通道）：ProviderResolver 每轮解析时实时读代理配置，
	// 并按代理指纹重建 client —— 改完设置立即生效，无需重启。
	modelResolver.SetSettings(settingsSvc)
	// 网络代理接线（图像/视觉通道）：同一份代理配置。
	imageResolver.SetSettings(settingsSvc)
	// 网络代理接线（厂商「测试连接」通道）：用户验证代理可用性的第一现场。
	providerSvc.SetSettings(settingsSvc)

	// 网络代理：向 run_command 与 webfetch 注入「代理地址来源」。
	//
	// 两处都是**函数式注入**而非值注入：每次执行都现取配置，
	// 才能做到「改完设置下一次调用即生效」，不需要重启进程。
	proxyProvider = func() string {
		if enabled, url := settingsSvc.ProxyConfig(ctx); enabled {
			return url
		}
		return ""
	}
	setPluginProxySource(proxyProvider)
	// 原生 SOP 的「逐条启停」与「规划模式」来源：settings 表（每 Run 重读 → 改完即生效）。
	// 后置注入而非构造注入：SOPService 早于 SettingsService 装配（打破循环依赖）。
	sopSvc.SetDisabledProvider(settingsSvc.DisabledSOPs)
	sopSvc.SetPlanModeProvider(settingsSvc.PlanMode)
	// ⑩' B-4：厂商（api_key 密文落库）+ 配置 + 日志尾行、审计日志库族
	logSvc := service.NewLogService(filepath.Join(dataDir, "app.log"), 500)

	// ⑩'' 审计日志天分片库族（与业务库物理隔离；可丢弃，有保留期）
	//
	// 布局：data/logs/logs-YYYYMMDD.db + blob/<day>/<xx>/<sha256>
	// 铁律：写入走有界队列 + 批量事务，绝不进入 Run 关键路径。
	logRoot := cfg.Log.Dir
	if logRoot == "" {
		logRoot = filepath.Join(dataDir, "logs")
	}
	logShard, sErr := logvault.NewShard(logRoot)
	if sErr != nil {
		return sErr
	}
	defer func() { _ = logShard.Close() }()
	logBlobs := logvault.NewBlobStore(logShard)
	if n := logBlobs.CleanupTmp(); n > 0 {
		logger.Info("已清理残留日志正文临时文件", "count", n)
	}
	// 抓取档位：settings 表优先，未配置时用 config 兜底（界面可运行时切换）
	logModes := logvault.NewModeProvider(cfg.Log.SnapshotMode)
	logRetention := logvault.NewRetention(logvault.RetentionOptions{
		Shard:           logShard,
		RetentionDays:   cfg.Log.RetentionDays,
		ColdArchiveDays: cfg.Log.ColdArchiveDays,
		MaxTotalBytes:   int64(cfg.Log.MaxTotalGB) << 30,
		Logger:          logger,
	})
	logCfgSvc := service.NewLogConfigService(service.LogConfigOptions{
		Settings:             settingsSvc,
		Modes:                logModes,
		Retention:            logRetention,
		DefaultMode:          cfg.Log.SnapshotMode,
		DefaultRetentionDays: cfg.Log.RetentionDays,
		DefaultLevel:         cfg.Log.Level,
		LevelVar:             logLevelVar,
	})
	// 用 settings 中的值刷新一次（把界面上次设置的档位带进本轮启动）
	logModes.Refresh(logCfgSvc.SnapshotMode(ctx))
	// 日志级别同理：界面上次保存的级别要覆盖本轮启动默认值，否则重启会「回到 config」。
	// ApplyStoredLevel 只读库并改进程内 LevelVar，不重复写库。
	if applied := logCfgSvc.ApplyStoredLevel(ctx); applied != cfg.Log.Level {
		logger.Info("日志级别已按上次设置恢复", "level", applied, "config_default", cfg.Log.Level)
	}

	logWriterPipe := logvault.NewWriter(logvault.WriterOptions{
		Shard:     logShard,
		Blobs:     logBlobs,
		Modes:     logModes,
		Logger:    logger,
		QueueCap:  cfg.Log.QueueCap,
		BatchSize: cfg.Log.BatchSize,
		FlushMs:   cfg.Log.FlushMS,
	})
	defer func() {
		// 优雅关闭：排空队列，避免丢失尾部日志
		if cErr := logWriterPipe.Close(); cErr != nil {
			logger.Warn("关闭日志写入管道异常", "err", cErr)
		}
	}()
	// 保留期清理器在档位服务之前已构造，这里复用它执行一次启动清理
	// 启动即清理一次（把上次运行期间过期的天库回收），之后每小时检查一次
	// （用 1h 而非 24h：跨零点后用户期望尽快看到「最早可查日期」前移）
	retentionRep := logRetention.Sweep(ctx)
	logRetention.Start(ctx, time.Hour)
	logger.Info("审计日志库族已就绪",
		"root", logShard.Root(),
		"snapshot_mode", logCfgSvc.SnapshotMode(ctx),
		"retention_days", cfg.Log.RetentionDays,
		"earliest_day", retentionRep.EarliestDay,
		"latest_day", retentionRep.LatestDay,
		"total_mb", retentionRep.TotalAfterBytes>>20)
	logvaultQuery := logvault.NewQuerier(logShard, logBlobs)
	// 把审计端口注入引擎（nil 时不记日志，行为与之前完全一致）
	runSvc.SetTraceSink(service.NewTraceSink(logWriterPipe))

	// ⑩'' C-2：设备域（配对 / 列表 / 吊销）。配置来自 config.Devices 段。
	// C-6：deviceLeases 已在引擎构造前建立（⑦''），这里注入到用例层。
	deviceSvc := service.NewDeviceService(service.DeviceServiceOptions{
		Main:           mainStore,
		Enabled:        cfg.Devices.Enabled,
		PairTTL:        time.Duration(cfg.Devices.PairTTLS) * time.Second,
		Heartbeat:      time.Duration(cfg.Devices.HeartbeatS) * time.Second,
		OfflineAfter:   time.Duration(cfg.Devices.OfflineAfterS) * time.Second,
		TaskTTL:        time.Duration(cfg.Devices.TaskTTLS) * time.Second,
		StrictApproval: cfg.Devices.StrictApprovalDevice,
		Leases:         deviceLeases,
	})
	if cfg.Devices.Enabled {
		logger.Info("设备域已启用",
			"pair_ttl_s", cfg.Devices.PairTTLS,
			"heartbeat_s", cfg.Devices.HeartbeatS,
			"offline_after_s", cfg.Devices.OfflineAfterS,
			"task_ttl_s", cfg.Devices.TaskTTLS)
	}

	// ⑩''' C-3：WS 网关（在线注册表 + 心跳超时判定 + 升级/读写循环）。
	// 在线状态落库通过 Hub 回调交给 deviceSvc（同主库、单条 UPDATE，无跨库事务）。
	//
	// C-4：OnOffline 组合回调——先落库 offline，再让派发器**立即**收敛该设备的在途任务
	// （离线立即降级，绝不等到 deadline）。dispatcher 在 hub 之后构造，故用闭包前置引用。
	var deviceDispatcher *device.Dispatcher
	// L1：客户端宿主目录列举 RPC（nil = 设备域未启用，device:<id> 会诚实报错）
	var devicePathQuery *device.PathQuery
	// 能力代理 RPC（nil = 设备域未启用 ⇒ 工具读写一律走服务端本地，行为与改造前一致）
	var deviceWorkspaceProxy *device.WorkspaceProxy
	// 浏览器会话桥接（nil = 设备域未启用 ⇒ 桌面端宿主不可用，设备会话 fail-closed）
	var deviceBrowserRelay *device.BrowserRelay
	// 会话 → 执行端设备解析器（快照 D-UI 与能力代理共用同一实例）。
	//
	// 只建一次而不是每次现建：它本身无状态但没有必要反复分配；
	// 更重要的是「会话归属哪台设备」的判定只应有一处真源 ——
	// 两套实现（能力代理一套、占用查询一套）必然漂移，这是本项目踩过的坑。
	var sessionDeviceResolver *service.SessionDeviceResolver
	// 设备状态广播总线（供 /api/v1/devices/events SSE 实时推送上下线）。
	// 与 events.Bus 是**两套**总线：后者是 per-Run 序号流，设备状态是「当前态」。
	deviceState := device.NewStateBus(device.StateBusOptions{})

	// 浏览器调试会话的**会话注册中心 / 流汇聚**（方案 C）。
	//
	// ⚠️ 这里刻意先建，且**设备宿主传 nil**：
	// DeviceHost → Relay → Manager → DeviceHost 构成一个依赖环
	// （见 browser.Manager.SetDeviceHost 的注释），必须分两步：
	//   ① 先建 Manager（设备宿主 nil，此时设备会话 fail-closed 而非降级本地）；
	//   ② 在设备网关装配段建 Relay + DeviceHost，再回注给 Manager。
	browserExec := ""
	if toolHost != nil {
		if c := toolHost.Config(); c != nil {
			browserExec = c.String("browser.executable", "")
		}
	}
	browserManager := browser.NewManager(browserExec, nil)
	// 把会话控制器注入工具 Host：browser_open/attach/close 才能取到它。
	toolHost.SetBrowserSessions(browserManager)
	// 空闲会话回收：Chromium 常驻内存可达数百 MB，用户关掉面板不等于要立刻关会话，
	// 但也不能永远留着。默认 30 分钟无活动即回收（Registry.DefaultIdle）。
	browserReaperCtx, browserReaperStop := context.WithCancel(context.Background())
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-browserReaperCtx.Done():
				return
			case <-ticker.C:
				if reaped := browserManager.Reap(browserReaperCtx); len(reaped) > 0 {
					logger.Info("浏览器空闲会话已回收", "count", len(reaped), "ids", reaped)
				}
			}
		}
	}()
	defer func() {
		browserReaperStop()
		// 退出时关闭全部会话：绝不留下孤儿 Chromium 进程。
		browserManager.CloseAll(context.Background())
	}()
	deviceHub := device.NewHub(device.HubOptions{
		Log:          logger,
		OfflineAfter: time.Duration(cfg.Devices.OfflineAfterS) * time.Second,
		OnOnline: func(octx context.Context, deviceID string) {
			deviceSvc.MarkOnline(octx, deviceID)
			// 广播上线：name/kind/user_id 从设备档案取（失败也不影响上线事实，
			// 只少了展示字段 —— 绝不能让一次查询失败把上线事件吞掉）。
			info := device.DeviceState{}
			if d, err := deviceSvc.Get(octx, deviceID); err == nil && d != nil {
				info.Name = d.Name
				info.Kind = string(d.Kind)
				// 归属账号：观察侧据此按账号划分设备视图。
				// 为空（历史设备）时保持空串，由前端展示为"未绑定账号"。
				info.UserID = d.UserID
			}
			deviceState.MarkOnline(deviceID, info)
		},
		OnHeartbeat: func(octx context.Context, deviceID string, at int64, load json.RawMessage, capsHash string, proto int) {
			deviceSvc.RecordHeartbeat(octx, deviceID, at, load, capsHash, proto)
			// 心跳只刷新 last_seen，**不广播**（否则每 15s 刷屏一次无意义事件）。
			deviceState.Touch(deviceID)
		},
		// 端侧 hello 上报的**全量**已装清单 → 整份覆盖工具投影（P0 投影修复）。
		// 之前 hello 的 capabilities 被整份丢弃，运行期安装变化无法同步到服务端。
		OnCapabilities: func(octx context.Context, deviceID string, caps []model.Capability) {
			deviceSvc.ReplaceCapabilitiesFromHello(octx, deviceID, caps)
		},
		OnOffline: func(octx context.Context, deviceID string) {
			deviceSvc.MarkOffline(octx, deviceID)
			deviceState.MarkOffline(deviceID)
			if deviceDispatcher != nil {
				if n := deviceDispatcher.FailDevice(deviceID, device.TaskErrorOffline); n > 0 {
					logger.Warn("设备离线，在途端侧任务已降级", "device_id", deviceID, "tasks", n)
				}
			}
			// R3：设备离线 → 自动中断该设备上所有进行中的 Run。
			//
			// 为什么必须中断而不是放任继续：设备离线后本会话已无法在其上执行任何
			// 端侧操作，Run 原地空等只会让用户看到一串工具失败。直接取消让 Run
			// 迁移到 cancelled 终态，语义与「设备离线即停止对话」一致。
			//
			// 服务端内置空间的 Run 不进反向索引（ExecutionDeviceID 为空），
			// 故 ws-server 会话永不受任何设备离线事件波及（R5）。
			if runSvc != nil {
				if n := runSvc.CancelByDevice(deviceID); n > 0 {
					logger.Warn("设备离线，进行中的对话已中断", "device_id", deviceID, "runs", n)
				}
			}
		},
	})
	var deviceGateway *device.Gateway
	// 能力天花板需要「设备此刻是否在线」这一运行时事实：注入 Hub 后，
	// 离线/未绑定/已删除的设备空间才会被判定为 tool_policy=none（D3/D4）。
	// 注入前若已有 Run 在跑，那些 Run 会因 hub==nil 按离线处理（fail-closed，安全方向）。
	runSvc.SetHub(deviceHub)
	if cfg.Devices.Enabled {
		deviceHub.Start(ctx)
		// 吊销设备时断开其长连接（后置注入，打破构造期循环依赖）
		deviceSvc.SetDisconnector(deviceHub)
		// 解绑双向收敛：吊销（管理端 DELETE 或端侧自我解约）后从观察面移除并广播
		// device.revoked，让 Web 端列表**无需手动刷新**即消失。
		// 不挂这个钩子的话，SSE 只能等下一次重连的快照才收敛。
		deviceSvc.SetRevokedHook(func(hctx context.Context, deviceID string) {
			deviceState.Remove(deviceID)
		})
		// C-6：租约管理器接入在线连接表 → 抢占时向旧端推送 lease.revoked
		if deviceLeases != nil {
			deviceLeases.SetHub(deviceHub)
		}
		// C-4：任务派发器（task.dispatch / progress / result）
		deviceDispatcher = device.NewDispatcher(device.DispatcherOptions{
			Log:     logger,
			Hub:     deviceHub,
			TaskTTL: deviceSvc.TaskTTL(),
			// P3-3 派发闸门：把「该设备装了哪些工具」注入派发器，让候选集按已装工具过滤。
			//
			// 数据源就是 DeviceService.PluginKeys（与工具注入侧 service.ToolView 同源，
			// 都读 capabilities 表里 plugin:* 投影），保证「模型看到的工具清单」与
			// 「派发器允许派的工具清单」是同一份事实，不会出现互相矛盾的缝隙。
			//
			// 为什么不注入就退回不过滤：DeviceTools==nil 是既有测试/device-e2e 的默认
			// 形态（那套脚手架不起 DB），保持「只看在线」的老语义才不会大面积回归。
			DeviceTools: func(dctx context.Context, deviceID string) ([]string, error) {
				return deviceSvc.PluginKeys(dctx, deviceID)
			},
		})
		// L1：客户端宿主目录列举 RPC（独立于任务派发链路，不落 tool_event）
		devicePathQuery = device.NewPathQuery(deviceHub, logger)
		// 能力代理（2026-12）：把 `.harness/` 的读写下沉到用户机器上的对应设备。
		// 与 PathQuery 并列（同为非任务帧 RPC），但承载的是文件读写原语。
		deviceWorkspaceProxy = device.NewWorkspaceProxy(deviceHub, logger)
		// 浏览器会话桥接（方案 C 桌面端宿主，2026-12）：
		// 上行：端侧 browser.stream → 按 session_id 路由到会话 Hub（多端广播）；
		// 下行：会话控制 / 输入注入 → 复用信封 ID 配对（与 fs.list 同构）。
		deviceBrowserRelay = device.NewBrowserRelay(deviceHub, browserManager, logger)
		// 把 Relay 作为 Transport 注入设备宿主，再回注给 Manager 完成依赖环闭合。
		//
		// 此时三段链路才真正接通：
		//   browser_open{host_device_id} → Registry 路由到 DeviceHost → Relay 下发 browser.session
		//   → 桌面端拉起 Chromium → 端侧推 browser.stream → Relay 按 session_id 找 Hub → 多端可见
		browserManager.SetDeviceHost(host.NewDeviceHost(deviceBrowserRelay))
		// 会话 → 设备解析器：能力代理、快照占用查询共用同一实例（单一真源）。
		sessionDeviceResolver = service.NewSessionDeviceResolver(mainStore, logger)
		deviceGateway = device.NewGateway(device.GatewayOptions{
			Log:            logger,
			Hub:            deviceHub,
			Authenticate:   deviceSvc.Authenticate,
			Heartbeat:      deviceSvc.Heartbeat(),
			OfflineAfter:   deviceSvc.OfflineAfter(),
			Handler:        deviceDispatcher.HandleFrame,
			PathQuery:      devicePathQuery,
			WorkspaceProxy: deviceWorkspaceProxy,
			BrowserRelay:   deviceBrowserRelay,
			PendingCount:   deviceDispatcher.PendingCount,
		})
		// C-5：执行面路由接线——device 优先，不可用则静默降级本地（不变量 5）。
		// 仅在设备域启用时注入；未启用时 toolRunner 的 devices 为 nil，行为与 C 之前完全一致。
		toolRunner.SetDeviceExecutor(newDeviceTaskExecutor(
			deviceHub, deviceDispatcher, publishDeviceProgress(bus)))
		// 能力代理接线：会话绑定设备时，工具内部的 Workspace 读写走端侧。
		//
		// 这是「起来 B 试点」的关键一跳（docs/工具执行面与跨端能力分层决策.md §6.5）：
		// record_memory 的 Go 逻辑留在服务端（能更新检索索引），
		// 但它写 `.harness/memory/*.md` 的那一步落到用户机器上。
		//
		// 未启用设备域时整段不执行 ⇒ toolRunner 的两个字段都是 nil ⇒ 代理关闭
		// ⇒ 行为与改造前逐字一致。
		toolRunner.WithCapabilityProxy(
			sessionDeviceResolver,
			device.NewProxyFactory(deviceWorkspaceProxy),
		)
		logger.Info("工作区能力代理已接线（会话绑定设备时 .harness 读写下沉到用户机器）")
		logger.Info("执行面路由已接线（端侧优先，缺失静默降级）",
			"ws_path", service.DeviceWSPath, "task_ttl_s", cfg.Devices.TaskTTLS)
		logger.Info("设备长连接网关已就绪",
			"ws_path", service.DeviceWSPath, "task_ttl_s", cfg.Devices.TaskTTLS)
	}

	// ⑪ 路由
	// 工作区宿主目录列举的范围（L0）：**默认放开整台服务器**（Windows 各盘符 / POSIX "/"）；
	// 只有在 config.yaml 的 workspace.fs_roots 或 HARNESS_FS_ROOTS（分号分隔）显式配置了
	// 根之后，可浏览范围才收敛为该配置范围内（显式限制）。
	// 配置了但全部无效 = 前端目录选择器不可用（失败即关闭，不静默放开）。
	fsRoots, fsRestricted := resolveFSRoots(dataDir, cfg.Workspace.FSRoots)
	if len(fsRoots) > 0 {
		if fsRestricted {
			logger.Info("工作区目录选择已启用（受限模式：仅限配置的根）",
				"roots", fsRoots, "enforce", cfg.Workspace.EnforceFSRoots)
		} else {
			logger.Info("工作区目录选择已启用（默认整机：未配置 workspace.fs_roots，可浏览服务器全部目录）",
				"roots", fsRoots, "enforce", cfg.Workspace.EnforceFSRoots)
			logger.Warn("目录选择范围为**整台服务器**：任何登录用户都可把项目目录指向主机任意位置" +
				"（项目目录同时是文件读写与命令 cwd 的执行根）。如需限制，" +
				"请配置 workspace.fs_roots 或 HARNESS_FS_ROOTS")
		}
	} else {
		logger.Error("workspace.fs_roots 中没有任何有效目录，前端目录选择将不可用（请检查配置路径是否存在）")
	}

	// 会话执行根：让「用户在目录选择器里选的 project_dir」真正成为工具沙箱基准。
	// 未注入时工具一律回落进程根（= 改造前行为），故这里是纯增量。
	execRootResolver := service.NewExecutionRootResolver(
		mainStore, fsRoots, cfg.Workspace.EnforceFSRoots, logger)
	toolRunner.WithExecutionRoots(execRootResolver)
	// 会话工作区根（端侧默认扫描基准）：同一个解析器实例即可——两个方法都在它上面。
	// 🚨 与上面那行语义相反、不可合并：执行根在设备空间为空，工作区根恰恰才有值。
	// 未注入时不下发 workspace_root，端侧行为与改造前完全一致（纯增量）。
	toolRunner.WithWorkspaceRoots(execRootResolver)

	// 快照阶段 B：端侧快照恢复通道（回滚 service 经它让设备写回本地文件）。
	//
	// 放在这里而不是设备域初始化处的理由：需要 `execRootResolver`（下一段才定义）
	// 解析会话工作区根，端侧据此把相对路径归一成绝对路径，再与快照 meta 比对后才写盘。
	// 未启用设备域时 `deviceWorkspaceProxy` 为 nil ⇒ NewSnapshotRestorer 返回 nil
	// ⇒ 端侧回滚明确报「未装配恢复通道」，绝不静默失败。
	if deviceWorkspaceProxy != nil {
		rollbackSvc.SetDeviceSnapshots(device.NewSnapshotRestorer(
			deviceWorkspaceProxy,
			func(rctx context.Context, sid string) string {
				root, rErr := execRootResolver.ResolveWorkspaceRoot(rctx, sid)
				if rErr != nil {
					return ""
				}
				return root
			},
		))
		logger.Info("端侧快照恢复通道已接线（回滚 device-local 快照时经设备通道写回）")

		// 快照 D-UI：端侧快照占用查询通道（前端展示"设备上快照占了多少磁盘"）。
		//
		// 与恢复通道同一 proxy、同一份 workspaceRoots 注入：两者都是"问设备要快照相关
		// 信息"，只是一个是写盘（有副作用）、一个是只读统计。
		// 未启用设备域时 proxy 为 nil ⇒ probe 为 nil ⇒ handler 明确报「未接线」，
		// 绝不返回 0（那会让 UI 谎报"没占用"，正是 D-UI 要解决的问题本身）。
		rollbackSvc.SetDeviceSnapshotUsage(device.NewSnapshotUsageProbe(
			deviceWorkspaceProxy,
			func(rctx context.Context, sid string) string {
				root, rErr := execRootResolver.ResolveWorkspaceRoot(rctx, sid)
				if rErr != nil {
					return ""
				}
				return root
			},
		))
		logger.Info("端侧快照占用查询通道已接线（前端可展示设备快照占用）")
	}
	if !cfg.Workspace.EnforceFSRoots {
		// 显式降级必须高亮：这意味着任何登录用户都能把项目目录指向主机任意位置。
		logger.Warn("已关闭目录白名单强制（workspace.enforce_fs_roots=false）：" +
			"会话项目目录可指向服务端主机任意位置，文件读写与命令执行面已放开，请确认部署形态为单机自用")
	}

	// 调试/联调派发端点（POST /api/v1/devices/tasks）的派发端口。
	//
	// 必须显式判空后再转接口：*device.Dispatcher 为 nil 时若直接赋给接口，
	// 会得到「非 nil 接口持有 nil 指针」，handler 的 fail-closed 检查会失效并在调用时 panic。
	var deviceTaskPort api.DeviceTaskDispatcher
	if deviceDispatcher != nil {
		deviceTaskPort = deviceDispatcher
	}

	// 制品二进制存储（P1 发布侧 B1）：<dataDir>/artifacts/<kind>/<name>/<version>/pkg.zip。
	// 路径拼接与穿越校验的唯一实现在 service.ArtifactStorage，下载端点与启动登记共用同一套规则。
	artifactStorage := service.NewArtifactStorage(dataDir)
	artifactCatalog := service.NewArtifactCatalogService(mainStore)
	// 启动期自动登记器（B2）：把磁盘上已发布的 pkg.zip 幂等登记进 artifacts 表。
	artifactRegistry := service.NewArtifactRegistry(service.ArtifactRegistryOptions{
		Catalog: artifactCatalog,
		Storage: artifactStorage,
		Log:     logger,
	})

	httpHandler := api.NewRouter(api.Deps{
		Version:     version,
		Log:         logger,
		Sessions:    sessionSvc,
		Runs:        runSvc,
		Maintenance: maintenanceSvc,
		Tools:       toolSvc,
		Providers:   providerSvc,
		Settings:    settingsSvc,
		Logs:        logSvc,
		LogConfig:   logCfgSvc,
		Vault:       logvaultQuery,
		LogWriter:   logWriterPipe,
		Shard:       logShard,
		Devices:     deviceSvc,
		MCP:         mcpSvc,
		Packages:    pkgSvc,
		Skills:      skillSvc,
		Market:      marketSvc,
		Rollback:    rollbackSvc,
		Artifacts:   service.NewArtifactService(service.ArtifactServiceOptions{DataDir: dataDir}),
		// 制品目录（P1 发布侧）：可下发清单真源，与上面的 CAS 制品下载是两件事。
		ArtifactCatalog: artifactCatalog,
		// 制品二进制存储（<dataDir>/artifacts/.../pkg.zip）：下载端点从这里取真实字节流。
		ArtifactStorage: artifactStorage,
		// 对话附件（上传/下载端点；<dataDir>/attachments/<xx>/<sha256>）。
		// 与制品存储的分界：制品是「已产出的快照二进制」，附件是「用户本轮上传的内容」。
		Attachments: attachmentSvc,
		Bundles:     bundleSvc,
		Backups:     service.NewBackupService(service.BackupServiceOptions{DataDir: dataDir}),
		Webhooks:    webhookSvc,
		OpenAI:      openaiSvc,
		Projects:    service.NewProjectService(mainStore),
		Workspaces:  service.NewWorkspaceService(mainStore, deviceHub).WithSessionStore(sessionStore),
		SOP:         sopSvc,
		FSRoots:     fsRoots,
		// L1 客户端宿主目录列举：Hub 判在线、PathQuery 派发、能力协商拦住未升级客户端。
		Hub:       deviceHub,
		PathQuery: devicePathQuery,
		DeviceCapabilities: func(ctx context.Context, deviceID string) ([]model.Capability, error) {
			return mainStore.Capabilities().ListByDevice(ctx, deviceID)
		},
		DeviceWS:    deviceWSHandler(deviceGateway),
		DeviceState: deviceState,
		// 调试/联调派发端点：派发端口 + 风险查询 + 审批闸门（复用产品侧同一 Gate 实例，
		// 只用 Evaluate 同步判定，绝不 Register/Await）。
		// 三者任一为 nil 时端点的行为见 internal/api/device_tasks_handler.go 头注释。
		DeviceTask:   deviceTaskPort,
		ToolRisk:     toolRunner.Risk,
		ApprovalGate: gate,
		// 会话执行端设备解析（快照 D-UI：查询设备占用时要先知道是哪台机器）。
		//
		// 🚨 必须先判空再取方法值：`*service.SessionDeviceResolver` 为 nil 时
		// 直接取 `nil.ResolveSessionDevice` 会得到「非 nil 函数持有 nil 接收者」，
		// handler 的 fail-closed 检查会失效并在调用时 panic
		// （本项目在 DeviceTask 端口上已踩过同一坑，见上方 deviceTaskPort）。
		//
		// nil ⇒ handler 明确报「未接线」，绝不返回 0（那会让 UI 谎报"没占用"）。
		SessionDevice: sessionDevicePort(sessionDeviceResolver),
		// 会话列表级 SSE 总线（各端对话列表与状态实时刷新）。
		SessionEvents: sessionEvents,
		// 浏览器调试会话（多端可见的承载者）：注册中心 + 事件流汇聚。
		// 二者由同一个 browser.Manager 实现，生命周期严格对齐（见 internal/browser/manager.go）。
		BrowserSessions: browserManager,
		BrowserStreams:  browserManager,
		Bus:           bus,
		Auth:          authSvc,
		AuthConfig: api.AuthConfig{
			SSOEnabled:   cfg.Auth.SSOEnabled,
			SSOMode:      string(cfg.Auth.SSOMode),
			SSOSecret:    cfg.Auth.SSOSecret,
			SessionTTL:   time.Duration(cfg.Auth.SessionTTLH) * time.Hour,
			SecureCookie: false, // 本地 http 部署；https 反代时置 true
			SSOLimiter:   auth.NewLimiter(5, time.Minute),
		},
		VerifyToken: authSvc.VerifyToken,
	})

	server := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           httpHandler,
		ReadHeaderTimeout: 10 * time.Second,
		// WriteTimeout 保持 0：SSE 长连接需要
		//
		// 🚨 ErrorLog 必须显式接入 slog（2026-12 补强，勿删）：
		// 标准库 http.Server 默认把 accept 失败、读超时、TLS 握手错误等**底层网络错误**
		// 写到 stderr 的 log.Logger，而本项目日志走 slog（写文件 + stdout）。
		// 不接线时这些错误**完全丢失**：2026-12 排查「端侧报连不上 127.0.0.1:5611，
		// 但同一时刻服务端仍能接受 WS 连接」这一矛盾时，无法判断服务端是否曾短暂
		// 无法 accept（backlog 拥塞 / 长时间 GC / 单核占满）—— 因为一条证据都没有。
		// 接线后 app.log 里会出现以 `http: ` 开头的记录，可直接 grep 定位。
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	// 制品目录启动自动登记（B2）：异步执行，不阻塞 HTTP 启动。
	//
	// 为什么异步：制品包可能是几十 MB 的 zip，逐条算 sha256 + 落库在冷盘上可达秒级，
	// 让它的耗时计入「服务端起不来」是不可接受的。为什么不用后台定时器：
	// 发布流程是「拷包 → 重启/手动登记」，启动这一遍足够；重复启动天然幂等。
	// 失败只记日志，绝不中断启动（缺产物目录是常态）。
	go func() {
		scanStart := time.Now()
		res, sErr := artifactRegistry.Scan(ctx)
		if sErr != nil {
			logger.Warn("制品目录自动登记未完成", "err", sErr,
				"scanned", res.Scanned, "registered", res.Registered,
				"skipped", res.Skipped, "failed", res.Failed,
				"metadata_rejected", res.MetadataRejected)
			return
		}
		if res.Scanned == 0 && res.Missing == 0 {
			logger.Debug("制品目录自动登记：未发现可发布制品", "root", artifactStorage.Root())
			return
		}
		logger.Info("制品目录自动登记完成",
			"root", artifactStorage.Root(),
			"scanned", res.Scanned,
			"registered", res.Registered,
			"skipped", res.Skipped,
			"failed", res.Failed,
			// 缺 risk / 缺签名 / 元数据损坏而拒绝登记的条件数（⊆ failed）。
			// 独立曝光是因为处置动作不同：要发布方补元数据重打包，而不是查数据库。
			"metadata_rejected", res.MetadataRejected,
			"missing_pkg", res.Missing,
			"elapsed_ms", time.Since(scanStart).Milliseconds())
	}()

	// ⑫ 启动
	// 监听口径（2026-11 起）：默认 0.0.0.0:5611（局域网开箱可访问，用户明确要求）。
	// 检测到「仅回环绑定」时反而是用户显式收窄了范围（-addr 127.0.0.1:N 等），
	// 此时打一条 Info 级说明——不是告警，只是让局域网访问需求者知道为什么别的设备连不上。
	// （历史口径曾是默认仅回环 + Warn 提示如何开放；方向已随产品决策翻转。）
	if isLoopbackOnly(cfg.Server.Addr) {
		logger.Info("当前仅本机可访问（监听回环地址）；局域网/其它设备访问请用 -addr 0.0.0.0:5611 启动（或设置 HARNESS_SERVER_ADDR）",
			"addr", cfg.Server.Addr)
	}
	// 🚨 先显式 Listen 再打「已启动」（2026-12 修正，勿回退）：
	// 原实现把「已启动」打在 ListenAndServe 之前，端口若被占用（或绑定失败），
	// 日志照样报「已启动」而实际根本不可连 —— 方向正好相反，排障时会被彻底误导。
	// 显式 Listen 成功后，日志里的「已启动」才等价于「端口确实可连」。
	ln, lnErr := net.Listen("tcp", cfg.Server.Addr)
	if lnErr != nil {
		return fmt.Errorf("HTTP 监听失败（%s）: %w", cfg.Server.Addr, lnErr)
	}
	startedAt := time.Now()
	errCh := make(chan error, 1)
	go func() {
		logger.Info("harness-go 已启动",
			"version", version,
			"commit", commit,
			"built", buildTime,
			"go", runtime.Version(),
			"addr", cfg.Server.Addr,
			// 实际监听地址（端口写 0 时可看出内核分配的端口，与 cfg 值可能不同）。
			"listen_addr", ln.Addr().String(),
			// pid 用于与服务端进程列表对账：日志里出现两条不同 pid 的「已启动」
			// 就证明进程重启过，不必再靠推测。
			"pid", os.Getpid(),
			"mode", string(cfg.Deployment.Mode),
			"data_dir", dataDir,
			"provider", providerDesc,
			"protocol_version", observ.ProtocolVersion,
			"max_open_sessions", cfg.Storage.MaxOpenSessions,
		)
		if sErr := server.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			errCh <- sErr
		}
	}()

	select {
	case lErr := <-errCh:
		return fmt.Errorf("HTTP 服务启动失败: %w", lErr)
	case <-ctx.Done():
		logger.Info("收到退出信号，开始优雅关闭（最长 30s）",
			"pid", os.Getpid(),
			"uptime", time.Since(startedAt).Round(time.Second).String())
	}

	// ⑬ 优雅关闭：停止接收 → 等待在途请求 → 断开设备长连接 → 停止插件 → 关闭存储
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if sErr := server.Shutdown(shutdownCtx); sErr != nil {
		logger.Error("HTTP 优雅关闭失败", "err", sErr)
	}
	// 先关 WS（长连接不会被 Shutdown 等待），再停插件与存储
	deviceHub.CloseAll("服务端关闭")
	if deviceDispatcher != nil {
		// 在途端侧任务全部收敛为降级（等不到端侧结果了），避免 Run 悬空
		deviceDispatcher.Close(device.FrameCodeServerClosing)
	}
	toolReg.Stop(shutdownCtx)
	logger.Info("已退出")
	return nil
}

// resolveFSRoots 计算「允许浏览与执行」的目录根范围（工作区宿主目录列举，L0）。
//
// 口径（2026-11 变更，用户明确要求）：
//   - **默认不限制**：extra（config.yaml 的 workspace.fs_roots / HARNESS_FS_ROOTS）为空时，
//     放开整台服务器的文件系统根（Windows 各逻辑盘符，POSIX "/"），
//     目录选择器可浏览整机任意目录；
//   - **显式配置即限制**：extra 非空时，范围严格收敛为 extra 里的根及其子树，
//     其余目录一律 fs.path_denied（这就是「只有设置了限制才控制范围」）；
//   - extra 里的项若全部无效（不存在/非目录）→ 返回空切片，上层明确报错
//     （失败即关闭，**不静默降级为整机**，否则一次拼写错误就把限制悄悄放开了）。
//
// 返回值 restricted 仅用于启动日志与审计：true = 受限模式，false = 默认整机。
//
// 🚨 安全提示：restricted=false 意味着任何登录用户都能把项目目录指向主机任意位置
// （项目目录同时是文件读写与命令 cwd 的执行根）。这是用户显式选择的单机自用口径，
// main 必须在启动日志里打印该状态与实际根列表，便于事后审计。
func resolveFSRoots(dataDir string, extra []string) (roots []string, restricted bool) {
	candidates := make([]string, 0, len(extra)+1)
	if len(extra) > 0 {
		candidates = append(candidates, extra...)
		restricted = true
	} else {
		// 默认整机：枚举平台文件系统根；枚举失败（受限环境）时降级为数据目录父级，
		// 保证「默认路径」不会退化成完全不可选。
		candidates = append(candidates, filesystemRoots()...)
		if len(candidates) == 0 {
			if parent := filepath.Dir(filepath.Clean(dataDir)); parent != "" && parent != "." {
				candidates = append(candidates, parent)
			} else {
				candidates = append(candidates, dataDir)
			}
		}
	}

	out := make([]string, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		// 只保留真实存在的目录，避免把拼错的路径塞进白名单
		if st, sErr := os.Stat(abs); sErr != nil || !st.IsDir() {
			continue
		}
		key := abs
		if runtime.GOOS == "windows" {
			key = strings.ToLower(abs)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, abs)
	}
	return out, restricted
}

// sessionDevicePort 把可能为 nil 的解析器转成 api.Deps 的函数类型。
//
// 🚨 为什么不能在 Deps 里直接写 `resolver.ResolveSessionDevice`：
// Go 的方法值在接收者为 nil 时**仍然是有效（非 nil）的函数值**，
// 调用它会在解引用接收者时 panic。handler 里的 `h.d.SessionDevice == nil`
// fail-closed 检查会因此失效 —— 设备域未启用时不是"明确报未接线"，而是崩溃。
//
// 返回 nil 表示「该能力未装配」，handler 据此明确报错。
func sessionDevicePort(r *service.SessionDeviceResolver) func(context.Context, string) (string, error) {
	if r == nil {
		return nil
	}
	return r.ResolveSessionDevice
}

// deviceWSHandler 把网关包装为可 nil 的 http.Handler（未启用设备域时返回 nil，
// 由 api 层 handler 直接回 503 device.disabled，避免路由指向空指针）。
func deviceWSHandler(g *device.Gateway) http.Handler {
	if g == nil {
		return nil
	}
	return g
}

// buildProvider 按环境变量构造 provider；未配置则回退 fake（便于端到端验证）。
//
//	HARNESS_LLM_BASE_URL  例：https://api.openai.com/v1
//	HARNESS_LLM_API_KEY
func buildProvider(logger *slog.Logger) (llm.Provider, string) {
	baseURL := os.Getenv("HARNESS_LLM_BASE_URL")
	apiKey := os.Getenv("HARNESS_LLM_API_KEY")
	if baseURL != "" {
		p, err := llm.NewOpenAICompat(llm.OpenAICompatConfig{
			Name:    "openai-compat",
			BaseURL: baseURL,
			APIKey:  apiKey,
		})
		if err == nil {
			return p, "openai-compat(" + baseURL + ")"
		}
		logger.Error("初始化 OpenAI 兼容 provider 失败，回退 fake", "err", err)
	}
	fake := llm.NewFakeProvider()
	return fake, fake.Describe()
}

// buildImageProviderFromEnv 按环境变量构造 OpenAI 兼容图像能力；未配置返回 nil。
//
// 它现在只作为 service.ImageProviderResolver 的**兜底**：正常情况下图像能力由
// providers 表 + 「设置 → 模型」槽位（agent.image_model / agent.vision_model）解析，
// 改动即时生效；只有槽位未配置/厂商不可用时才落到这里的 env 快照。
//
//	HARNESS_IMAGE_BASE_URL   例：https://api.openai.com/v1（缺省回退 HARNESS_LLM_BASE_URL）
//	HARNESS_IMAGE_API_KEY    缺省回退 HARNESS_LLM_API_KEY
//	HARNESS_IMAGE_MODEL      生成模型，缺省 gpt-image-1
//	HARNESS_IMAGE_VISION_MODEL 理解模型，缺省 gpt-4o-mini
//
// 返回 nil 表示连兜底端点也没有：解析器会把「图像能力未启用」如实报给用户。
func buildImageProviderFromEnv(logger *slog.Logger) toolapi.ImageProvider {
	baseURL := strings.TrimSpace(os.Getenv("HARNESS_IMAGE_BASE_URL"))
	apiKey := strings.TrimSpace(os.Getenv("HARNESS_IMAGE_API_KEY"))
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("HARNESS_LLM_BASE_URL"))
		if apiKey == "" {
			apiKey = strings.TrimSpace(os.Getenv("HARNESS_LLM_API_KEY"))
		}
	}
	if baseURL == "" {
		// ⚠️ 必须是 Warn 而不是 Info：本行打印在「日志级别已按上次设置恢复」之前，
		// 默认级别是 warn —— 用 Info 会被静默吞掉，data/app.log 里搜「图像」零命中，
		// 排查「recognize_image 永远报未启用」时毫无线索。
		logger.Warn("未配置图像端点（HARNESS_IMAGE_BASE_URL），且「设置 → 模型」未指定图像/视觉模型；generate_image/recognize_image 将报「图像能力未启用」")
		return nil
	}
	p, err := llm.NewOpenAIImages(llm.OpenAIImagesConfig{
		Name:        "openai-images",
		BaseURL:     baseURL,
		APIKey:      apiKey,
		Model:       strings.TrimSpace(os.Getenv("HARNESS_IMAGE_MODEL")),
		VisionModel: strings.TrimSpace(os.Getenv("HARNESS_IMAGE_VISION_MODEL")),
	})
	if err != nil {
		logger.Error("初始化图像能力失败，图像工具将报「图像能力未启用」", "err", err)
		return nil
	}
	logger.Info("图像能力已启用", "base_url", baseURL)
	return p
}

// staticResolver 单 provider 解析器（A 阶段占位，B 阶段已由 service.ProviderResolver 取代）。
//
// 保留为**测试/降级用**：当需要强制单 provider（不查 providers 表）时可显式使用。
type staticResolver struct{ provider llm.Provider }

// Resolve 固定返回注入的 provider（不做模型路由）。
func (r *staticResolver) Resolve(_ context.Context, modelRef string) (llm.Provider, string, error) {
	if r.provider == nil {
		return nil, "", errors.New("未配置模型 provider")
	}
	if modelRef == "" {
		modelRef = "default"
	}
	return r.provider, modelRef, nil
}
