// Package config 负责配置加载、默认值与校验。
//
// 优先级（高 → 低，见 docs/架构设计文档.md §9.1）：
//
//	命令行 flag > 环境变量 HARNESS_* > data/config.yaml > 内置默认值
//
// 配置对象一经 Load 返回即为只读，运行期不再修改（热更新走 settings 表，不走本包）。
package config

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// DeploymentMode 部署形态，决定内置工具开关与鉴权强度。
type DeploymentMode string

const (
	ModeLocal  DeploymentMode = "local"  // 本地单机（一等公民）
	ModeServer DeploymentMode = "server" // 内网自托管
	ModeCloud  DeploymentMode = "cloud"  // 云端多租户（预留）
)

// SSOMode 免登入口的凭据校验方式。
type SSOMode string

const (
	SSOPlain  SSOMode = "plain"  // 直接校验 user_name + pwd（local 默认）
	SSOSigned SSOMode = "signed" // HMAC 签名 + ts 防重放（server/cloud 推荐）
	SSOBoth   SSOMode = "both"   // 两者都接受（迁移期）
)

// ServerConfig HTTP 服务参数。
type ServerConfig struct {
	Addr          string `yaml:"addr"`            // 默认 0.0.0.0:5611（局域网可访问；仅本机请写 127.0.0.1:5611）
	ReadTimeoutS  int    `yaml:"read_timeout_s"`  // 秒
	WriteTimeoutS int    `yaml:"write_timeout_s"` // 秒（SSE 需为 0 或足够大）
}

// DeploymentConfig 部署形态。
type DeploymentConfig struct {
	Mode DeploymentMode `yaml:"mode"`
}

// DataConfig 数据目录（主库/会话库/blob 均在其下）。
type DataConfig struct {
	Dir string `yaml:"dir"`
}

// AuthConfig 账号与单点登录。
type AuthConfig struct {
	SSOEnabled  bool    `yaml:"sso_enabled"`
	SSOMode     SSOMode `yaml:"sso_mode"`
	SSOSecret   string  `yaml:"sso_secret"`    // signed 模式的 HMAC 密钥
	SessionTTLH int     `yaml:"session_ttl_h"` // web 会话有效期（小时）
	InitialUser string  `yaml:"initial_user"`  // 首启引导账号（仅无用户时生效）
	InitialPwd  string  `yaml:"initial_pwd"`   // 首启引导口令；空则随机生成
}

// StorageConfig 存储与 CAS。
type StorageConfig struct {
	MaxOpenSessions int `yaml:"max_open_sessions"` // 同时打开的会话库上限（LRU）
	MaxBlobMB       int `yaml:"max_blob_mb"`       // 单 blob 上限
	DataQuotaGB     int `yaml:"data_quota_gb"`     // data 目录配额告警阈值
	IdleEvictMin    int `yaml:"idle_evict_min"`    // 会话库闲置淘汰（分钟）
	BlobGCGraceH    int `yaml:"blob_gc_grace_h"`   // 全局快照 blob GC 宽限期（小时）
}

// ToolsConfig 工具注入（软上限仅告警，不阻断启动）。
//
// 契约（已冻结，后续并行开发以此签名为准）：
//   - CoreSoftLimit / DeferredSoftLimit 是**软上限**，仅告警不阻断启动（D11 修定）。
//   - DynamicTopK 是每轮动态检索注入全量定义的 deferred 工具条数（D11 推荐 4~8）。
//   - DynamicMinTopK 是预算降级（topK 减半）时允许的最小条数，**必须 > 0**：
//     砍到 0 会让按需工具完全不可见，退化成比全量注入更糟的形态。
//
// 两者均在 Validate 中硬校验，非法值直接拒绝加载，不做静默兜底
// （静默兜底会让 `config.yaml` 里写错的值看起来"生效了"，实际却被改写）。
type ToolsConfig struct {
	CoreSoftLimit     int `yaml:"core_soft_limit"`     // 默认 8
	DeferredSoftLimit int `yaml:"deferred_soft_limit"` // 默认 60
	// DynamicTopK 动态检索每轮注入全量定义的 deferred 工具条数（D-2/D11 推荐 4~8）。
	DynamicTopK int `yaml:"dynamic_top_k"` // 默认 6
	// DynamicMinTopK 预算降级（topK 减半）时允许的最小条数。
	// 不得为 0：砍到 0 会让按需工具完全不可见，退化成比全量注入更糟的形态。
	DynamicMinTopK int `yaml:"dynamic_min_top_k"` // 默认 2
}

// WorkspaceConfig 工作区目录访问配置（2026-11 目录选择口径：默认整机）。
//
// 口径（用户明确要求，2026-11 变更）：
//   - **默认不限制**：fs_roots 为空时，目录选择器可浏览**整台服务器**
//     （Windows 各逻辑盘符 / POSIX "/"），无需任何配置；
//   - **配置即限制**：一旦 fs_roots 非空，可浏览范围严格收敛为该范围内，
//     其余目录返回 fs.path_denied（这就是「只有设置了限制才控制范围」）。
//
// 环境变量 HARNESS_FS_ROOTS（分号分隔）仍可覆盖 config.yaml（运维应急口径），
// 优先级：HARNESS_FS_ROOTS > config.yaml workspace.fs_roots > 默认（整机）。
//
// 🚨 安全铁律：这些根同时是**浏览范围**与**会话执行根范围**。
// 默认整机 = 任何登录用户都能把项目目录指向主机任意位置（含文件读写与命令 cwd），
// 仅适用于单机自用形态；多用户/公网部署请显式配置 fs_roots 收窄。
// 启动日志会明确打印当前是「默认整机」还是「受限模式」以及实际根列表，供审计。
type WorkspaceConfig struct {
	// FSRoots 允许浏览与执行（读/写/命令 cwd）的绝对目录根。
	// 空 = 不限制（默认整机）。
	FSRoots []string `yaml:"fs_roots"`
	// EnforceFSRoots 是否强制会话执行根落在 FSRoots 范围内。
	// 默认 true：会话项目目录越界即拒绝作为执行根并回落进程根。
	EnforceFSRoots bool `yaml:"enforce_fs_roots"`
}

// DevicesConfig 多端协同（HALO）设备域参数。
//
// 默认值对齐 docs/开发实施计划.md 阶段 C：配对码 TTL 120s、心跳 15s、
// 45s（3×心跳）无帧判离线、任务派发默认 600s 超时。
type DevicesConfig struct {
	Enabled              bool `yaml:"enabled"`                // 设备域总开关（关闭时端点返回 unavailable）
	PairTTLS             int  `yaml:"pair_ttl_s"`             // 配对码有效期（秒）
	HeartbeatS           int  `yaml:"heartbeat_s"`            // 端侧 ping 间隔（秒）
	OfflineAfterS        int  `yaml:"offline_after_s"`        // 无帧判离线阈值（秒）
	TaskTTLS             int  `yaml:"task_ttl_s"`             // 任务派发超时（秒）
	StrictApprovalDevice bool `yaml:"strict_approval_device"` // 高风险审批是否仅限执行端设备确认
}

// AgentConfig Agent 执行循环参数（步数预算与进度提示）。
//
// 背景（2026-11 实测）：此前 `MaxSteps` 在 cmd/harness-go/main.go 中**硬编码 20**，
// 无任何配置入口，也无提示告知模型剩余步数。后果是复杂任务（如全仓结构勘察）
// 在执行到第 20 步时被硬性截断，runs 表终态为
// `failed / max_steps_exceeded / 超过最大步数 20`，
// 而模型全程不知预算，无法在接近上限时收敛输出、交出阶段性结论。
//
// 契约：
//
//   - MaxSteps：单 Run 最大步数，**默认 100**。<=0 时引擎回落默认值（不在此处兜底）。
//
//   - StepNoticeEvery：每 N 步向模型注入一行「当前步数 X/总步数 N」进度提示，
//     默认 10；0 表示关闭该提示（不再注入）。
//
//   - ToolTimeoutS：**单次工具执行**的超时（秒），默认 180。
//
//     🚨 为什么必须有这一项（2026-11 事故）：引擎里 ToolTimeout 曾硬编码 120s，
//     而 `run_command` 插件允许调用方传 `timeout_s`（模型常给 400）。外层 120s
//     先砍掉内层 400s → 命令返回「context canceled」，模型看到的是"被取消"而不是
//     "超时"，判断依据被污染，进而重试同一条命令。现在两者取 max 对齐：
//     外层超时永远不短于内层请求的超时（详见 engine.execTool）。
//
// 三者均在 Validate 中硬校验，非法值直接拒绝加载，不做静默兜底。
type AgentConfig struct {
	MaxSteps        int `yaml:"max_steps"`         // 单 Run 最大步数，默认 100
	StepNoticeEvery int `yaml:"step_notice_every"` // 步数提示间隔（每 N 步提示一次），默认 10；0 = 关闭
	ToolTimeoutS    int `yaml:"tool_timeout_s"`    // 单次工具执行超时（秒），默认 180
}

// BudgetConfig 预算闸门（阶段 D-4）参数。
//
// 契约：
//   - MaxTotal = 0 表示不限预算，闸门直通（零开销，行为与 D-4 之前完全一致），
//     且衍生的 prompt.Limits.MaxHistory 为 0 ⇒ 历史段**完全不裁切**（会无边界膨胀，
//     2026-11 实测已因此把 prompt 顶到 161035 token，故 0 保留为合法值但不再是默认）；
//   - MaxTotal > 0（**现为默认 131072**）时超出即触发五级降级（省记忆 → topK 减半 →
//     常驻工具降到 4 → 旧工具结果转引用 → 强制压缩），五级用尽仍超则 Run 明确失败
//     （budget_exhausted），**严禁静默截断**；同时恢复历史段的轮次级原子裁切；
//   - HistoryRatio 是历史段占总预算的比例上限（映射 prompt.Limits.MaxHistory），
//     超出部分由 Builder 从最旧开始裁剪（这是预算内的正常裁剪，有 DroppedHistory 计数，
//     与「降级用尽后的明确报错」是两条路径）。
//
// 两者均在 Validate 中硬校验，非法值直接拒绝加载，不做静默兜底。
type BudgetConfig struct {
	MaxTotal     int     `yaml:"max_total"`     // 总 token 预算，0 = 不限；默认 131072
	HistoryRatio float64 `yaml:"history_ratio"` // 历史段占比上限 (0,1]，默认 0.6
}

// CompactionConfig 上下文压缩参数。
//
// 与 BudgetConfig 的分工（刻意分成两段）：
//   - Budget 是**硬边界**：超了就降级，降级用尽就明确失败（budget_exhausted）；
//   - Compaction 是**软续航**：在还有空间时把已完成轮次折叠成摘要，让长会话
//     能继续跑下去。
//
// 二者触发条件与失败语义都不同，合并成一段会导致「调预算意外改了压缩行为」。
//
// ⚠️ MaxContextTokens 必须给真实值。填 0 表示"窗口未知"，压缩会被整体跳过，
// 这会让整套机制退化成「存在但不生效」——正是本次长会话 111 万 token 的
// 制度性根因（budget.max_total 当时默认 0 让五级降级从不触发，第五级又无消费者；
// 该默认值已于 2026-11 改为 131072，见 Default()）。
type CompactionConfig struct {
	// MaxContextTokens 模型上下文窗口上限（token）。压缩水位取它的 80%。
	//
	// 🚨 必须填**当前模型的真实窗口**，否则与前端仪表的百分比永远对不上：
	// Web 端 `DEFAULT_CONTEXT_LIMIT` 兜底分母是 1,000,000（因为 ProviderDTO
	// 只下发模型 id 列表、不含 per-model 窗口），若这里填保守的 65536，
	// 同一时刻会出现「UI 显示 8.8%、服务端判定已到水位」的荒谬并存。
	MaxContextTokens int `yaml:"max_context_tokens"`
	// SummaryMaxTokens 摘要调用的输出上限（token）。<=0 时用实现默认值 4096。
	//
	// 为什么必须是独立可配项（2026-12 缺陷修复）：
	// reasoning 系模型会**先花输出预算思考**。上限太小时思考吃光预算，
	// content 恒空、finish_reason=length，压缩就被反复跳过（summary_empty /
	// summary_reasoning_only）且看起来毫无原因。摘要是个廉价调用，
	// 给它足够的输出空间远比反复失败更划算。
	SummaryMaxTokens int `yaml:"summary_max_tokens"`
	// Enabled 是否启用压缩。默认 true。
	Enabled bool `yaml:"enabled"`
}

// SOPConfig 核心 SOP（agent-core）参数。
//
// 语义澄清：这里的 SOP **不是**项目级 .harness/sop/*.md 那些条目，而是
// 「Agent 内置行为规范」本身 —— 出厂内容 embed 在 internal/sop/builtin/agent-core.md，
// 运行时可被 data/sop/agent-core.md 覆盖（见 internal/sop 包）。
//
// CoreMaxTokens 是**总预算**（不是单条上限）：
//   - 单条 token 上限已按需求取消，改为整篇文本的总量控制；
//   - > 0 时超预算显式拒绝保存（拒绝不截断）；= 0 表示不限。
//
// 默认 800：出厂内容约 90 token，留出充足余量供用户在界面逐步调教细化规则。
type SOPConfig struct {
	CoreMaxTokens int `yaml:"core_max_tokens"` // 核心 SOP 总 token 预算，0 = 不限
}

// MCPConfig 外部插件接入（阶段 E / MCP + 工具市场）参数。
//
// 安全边界（docs/MCP接入设计.md §10）：
//   - cloud 形态恒禁止 stdio（服务端不起子进程，Validate 硬约束）；
//   - server 形态使用 stdio 需显式 AllowStdio；
//   - TrustedKeys 是受信 ed25519 公钥（hex）：安装签名包的信任根，为空时
//     任何签名都无法通过 → 签名包一律硬拒（无法证明来源）；
//   - AllowUnsigned 默认 false：未签名包拒绝安装（出口标准「装未签名包被拒」）。
type MCPConfig struct {
	Enabled       bool     `yaml:"enabled"`        // 外部插件总开关（关闭时相关端点返回 unavailable）
	AllowStdio    bool     `yaml:"allow_stdio"`    // server 形态显式放行 stdio
	TrustedKeys   []string `yaml:"trusted_keys"`   // 受信公钥（64 位 hex ed25519）
	AllowUnsigned bool     `yaml:"allow_unsigned"` // 允许安装未签名包（默认拒绝）
}

// MarketConfig 外部市场（远程 registry）参数。
//
// 与 MCPConfig 的分工（刻意分成两段，语义不同不可合并）：
//   - MCP 段管「连接托管」：MCP Server 建连、stdio 放行、工具包信任根；
//   - Market 段管「制品下载」：从远端 registry 拉索引并下载制品（工具包 / 技能）。
//
// 两者共用同一套 ed25519 信任语义（internal/market），但开关独立：
// 关闭市场不影响已装工具包运行，反之亦然。
//
// 🚨 安全铁律：服务端会**从远端 URL 下载并落盘执行**制品，因此
//   - 必须 sha256 完整性校验（索引里声明的 digest 与实际下载内容比对）；
//   - 必须 ed25519 验签（复用 internal/market.Open，信任根为 TrustedKeys）；
//   - TrustedKeys 为空且 AllowUnsigned=false → 一律拒绝（无法证明来源）；
//   - RegistryURL 为空 → 市场明确标记「未配置」，绝不返回假制品列表。
type MarketConfig struct {
	Enabled       bool     `yaml:"enabled"`        // 外部市场总开关（关闭时相关端点返回 unavailable）
	RegistryURL   string   `yaml:"registry_url"`   // 索引地址（JSON）；空 = 未配置
	TrustedKeys   []string `yaml:"trusted_keys"`   // 受信公钥（64 位 hex ed25519）；空则签名包一律硬拒
	AllowUnsigned bool     `yaml:"allow_unsigned"` // 允许安装未签名制品（默认拒绝）
	CacheTTLSec   int      `yaml:"cache_ttl_sec"`  // 索引缓存秒数（避免每次开弹窗打远端），默认 300
	TimeoutSec    int      `yaml:"timeout_sec"`    // 拉取/下载超时秒数，默认 30
}

// LogConfig 日志（文本运维日志 + 天分片审计日志库族）。
//
// 两套数据分层（见 docs/日志与审计查询方案.md）：
//   - 文本运维日志：data/app.log（轮转），人看 —— 启动、panic、访问日志
//   - 结构化审计日志：data/logs/logs-YYYYMMDD.db（天分片），机器查 —— 报文快照、工具调用
//
// ⚠️ SnapshotMode 在此**仅作初始默认**：本包对象一经 Load 即为只读，
// 运行期抓取档位以 settings 表 `log.snapshot_mode` 为准（界面可切）。
//
// ⚠️ Level 同理：此处只是**初始默认**（默认 warn），运行期以 settings 表 `log.level`
// 为准，可通过 PATCH /api/v1/logs/config 热调（slog.LevelVar，免重启）。
// 因为控制台与 data/app.log 共用同一个 logger，级别调整对两者同时生效。
type LogConfig struct {
	Level  string `yaml:"level"`  // debug | info | warn | error（默认 warn）
	Format string `yaml:"format"` // json | text

	// Dir 审计日志库族根目录（空 = <data.dir>/logs）。
	Dir string `yaml:"dir"`

	// RetentionDays 审计日志在线保留天数（超期整天库物理删除）。默认 30。
	RetentionDays int `yaml:"retention_days"`

	// ColdArchiveDays 冷归档天数：>0 时超期库先 gzip 到 archive/ 再删；
	// 0（默认）= 直接删除，不留归档。
	ColdArchiveDays int `yaml:"cold_archive_days"`

	// MaxTotalGB 审计日志总量上限（GB）。超限时强制删除最早天库。
	// 0 = 不限（仅靠 RetentionDays）。
	MaxTotalGB int `yaml:"max_total_gb"`

	// SnapshotMode 报文抓取档位初始默认：off | preview | full。默认 preview。
	// 运行期以 settings 表 log.snapshot_mode 为准。
	SnapshotMode string `yaml:"snapshot_mode"`

	// 写入管道参数（批量事务，保证不阻塞 Run 关键路径）。
	QueueCap  int `yaml:"queue_cap"`  // 有界队列容量，默认 4096
	BatchSize int `yaml:"batch_size"` // 单事务批量条数，默认 500
	FlushMS   int `yaml:"flush_ms"`   // 批量提交超时（毫秒），默认 200

	// RotationMB 文本日志单文件轮转阈值（MB），默认 32。
	RotationMB int `yaml:"rotation_mb"`
	// RotationKeep 文本日志保留份数（app.log.1 .. app.log.N），默认 5。
	RotationKeep int `yaml:"rotation_keep"`
}

// 报文抓取档位（log.snapshot_mode 的合法取值）。
const (
	// SnapshotOff 只记元数据（model/endpoint/tokens/ttft），不记任何报文。
	SnapshotOff = "off"
	// SnapshotPreview 表内存脱敏预览 + sha256 + 字节数，正文不落盘（默认）。
	SnapshotPreview = "preview"
	// SnapshotFull 正文落 data/logs/blob/<day>/<xx>/<sha256>，可获得原始出入参。
	SnapshotFull = "full"
)

// 日志级别（log.level 的合法取值）。
//
// 默认 LogLevelWarn：控制台只留必要的告警与错误。
// 为什么默认不是 info：控制台与 data/app.log 共用同一个 slog logger（同一 io.MultiWriter），
// info 会让启动流水账与请求访问日志刷满控制台；而运行期可用
// PATCH /api/v1/logs/config {"level":"info"} 热调回来（slog.LevelVar，免重启）。
const (
	LogLevelDebug = "debug"
	LogLevelInfo  = "info"
	LogLevelWarn  = "warn"
	LogLevelError = "error"
)

// DefaultLogLevel 内置默认日志级别（控制台降噪的落点）。
const DefaultLogLevel = LogLevelWarn

// ValidLogLevel 判断日志级别是否合法。
//
// 与 observ.ParseLevel 的分工：本函数用于**写入路径的严格校验**（非法值必须拒绝，
// 不能静默兜底成 info 让人以为设置生效了）；ParseLevel 用于启动期容错解析。
func ValidLogLevel(l string) bool {
	switch l {
	case LogLevelDebug, LogLevelInfo, LogLevelWarn, LogLevelError:
		return true
	}
	return false
}

// ValidSnapshotMode 判断抓取档位是否合法。
func ValidSnapshotMode(m string) bool {
	switch m {
	case SnapshotOff, SnapshotPreview, SnapshotFull:
		return true
	}
	return false
}

// Config 聚合配置。
type Config struct {
	Server     ServerConfig     `yaml:"server"`
	Deployment DeploymentConfig `yaml:"deployment"`
	Data       DataConfig       `yaml:"data"`
	Auth       AuthConfig       `yaml:"auth"`
	Storage    StorageConfig    `yaml:"storage"`
	Tools      ToolsConfig      `yaml:"tools"`
	Workspace  WorkspaceConfig  `yaml:"workspace"`
	Devices    DevicesConfig    `yaml:"devices"`
	Agent      AgentConfig      `yaml:"agent"`
	Budget     BudgetConfig     `yaml:"budget"`
	Compaction CompactionConfig `yaml:"compaction"`
	SOP        SOPConfig        `yaml:"sop"`
	MCP        MCPConfig        `yaml:"mcp"`
	Market     MarketConfig     `yaml:"market"`
	Log        LogConfig        `yaml:"log"`

	// ConfigFile 实际加载的配置文件路径（空 = 未使用文件）
	ConfigFile string `yaml:"-"`
}

// Default 返回内置默认值（local 形态）。
//
// 监听口径（2026-11 调整，用户明确要求）：默认 **0.0.0.0:5611**，局域网开箱可访问。
// 历史口径曾是 127.0.0.1:5611（仅本机，保守安全姿态），但用户实测反馈「服务端只支持
// 本地访问，用 IP 打不开」并明确要求默认开放，故翻转。若需收回仅本机访问，
// 用 -addr 127.0.0.1:5611 / config.yaml server.addr / HARNESS_SERVER_ADDR 任一覆盖。
// 无 TLS 明文暴露的风险由「部署在可信内网」这一产品定位承接（docs 部署口径）。
func Default() Config {
	return Config{
		Server:     ServerConfig{Addr: "0.0.0.0:5611", ReadTimeoutS: 30, WriteTimeoutS: 0},
		Deployment: DeploymentConfig{Mode: ModeLocal},
		Data:       DataConfig{Dir: "./data"},
		Auth: AuthConfig{
			SSOEnabled:  true, // local 默认开启；server/cloud 在 Validate 中强制关闭
			SSOMode:     SSOPlain,
			SessionTTLH: 168, // 7d
			InitialUser: "admin",
		},
		Storage: StorageConfig{
			MaxOpenSessions: 8,
			MaxBlobMB:       64,
			// 64GB：审计日志 30 天在 preview 档约 15GB，8GB 会在十余天即持续告警。
			DataQuotaGB:  64,
			IdleEvictMin: 10,
			BlobGCGraceH: 24,
		},
		Tools: ToolsConfig{
			CoreSoftLimit:     8,
			DeferredSoftLimit: 60,
			DynamicTopK:       6, // D11 推荐 4~8 的中位
			DynamicMinTopK:    2,
		},
		Workspace: WorkspaceConfig{
			// 默认为空 = 不限制目录选择范围（可浏览整台服务器）。
			// 只有显式配置根之后才收敛为受限模式。
			FSRoots: nil,
			// 默认强制执行根范围校验：有配置时越界即回落进程根。
			EnforceFSRoots: true,
		},
		Devices: DevicesConfig{
			Enabled:              true,
			PairTTLS:             120, // 铁律：配对码 TTL 120s
			HeartbeatS:           15,
			OfflineAfterS:        45, // 3 × heartbeat
			TaskTTLS:             600,
			StrictApprovalDevice: false, // 默认只审计不阻断
		},
		Agent: AgentConfig{
			MaxSteps:        100, // 默认 100 步（原硬编码 20，复杂任务易被截断）
			StepNoticeEvery: 10,  // 每 10 步向模型注入一次「当前步数 X/总步数 N」
			ToolTimeoutS:    180, // 单次工具超时（原引擎硬编码 120s，会砍掉 run_command 的 timeout_s=400）
		},
		Budget: BudgetConfig{
			// 131072 = 2 × 65536（compaction.max_context_tokens 默认窗口）。
			//
			// 为什么**不能再默认 0**（2026-11 修复，实测事故）：
			//   max_total=0 ⇒ MaxHistory=0 ⇒ Builder.trimHistory 整段跳过
			//   ⇒ 历史**没有任何上界**。实测会话 122559a3 的 prompt 由 5705
			//   一路涨到 161035 token（258 条消息），单步耗时由 2s 涨到 25s。
			//   这正是「机制存在但常年休眠」的同型缺陷。
			//
			// 为什么取 2 倍窗口而不是等于窗口：
			//   轴 A（窗口容量，compaction.max_context_tokens）与轴 B（预算成本，
			//   budget.max_total）**刻意不相等**（见 internal/agent/engine.go 的
			//   轴注释）：压缩先按窗口 80% 水位把旧轮次折叠成摘要，预算轴再作为
			//   成本上限兜底。取 2 倍窗口 ⇒ 正常 100 步任务（固定开销 <8k +
			//   历史段 ≤ 0.6×131072 = 78643）在压缩水位（52428）触发前不会被
			//   轮次级裁切误伤，只有真正失控的长任务才会被裁 —— 既恢复上界，
			//   又不牺牲正常长任务的前文连续性。
			MaxTotal:     131072, // 总 token 预算（0 = 不限，旧行为；非零 = 恢复历史段轮次级原子裁切）
			HistoryRatio: 0.6,    // 历史段占比上限，仅 MaxTotal>0 时生效 ⇒ MaxHistory=78643
		},
		Compaction: CompactionConfig{
			// 65536：覆盖主流长上下文模型（DeepSeek/Claude 等）的保守下限。
			// 刻意**不设 0**——0 会让压缩整体跳过，重演「机制存在但不生效」。
			MaxContextTokens: 65536,
			// 4096：reasoning 系模型会先花输出预算思考。2048 常被思考吃光后
			// content 恒空（表现为「压缩总是被跳过」），故默认抬到 4096。
			SummaryMaxTokens: 4096,
			Enabled:          true,
		},
		SOP: SOPConfig{
			// 800：出厂内容约 90 token，留足余量供用户在界面逐步调教细化规则。
			CoreMaxTokens: 800,
		},
		MCP: MCPConfig{
			Enabled:       true,  // 外部插件默认启用（未配置 Server/包时零副作用）
			AllowStdio:    false, // server 形态需显式放行 stdio
			TrustedKeys:   nil,   // 受信公钥（空 = 签名包无法安装）
			AllowUnsigned: false, // 出口铁律：未签名包默认被拒
		},
		Log: LogConfig{
			Level:         DefaultLogLevel,
			Format:        "text",
			RetentionDays: 30,
			// ColdArchiveDays=0：用户要求「超 30 天自动清理」，不留归档。
			// 保留该配置项是为了将来合规需要时改一行即可开启，不用重构。
			ColdArchiveDays: 0,
			MaxTotalGB:      0, // 0 = 不限，仅靠 RetentionDays（界面提示实际占用）
			SnapshotMode:    SnapshotPreview,
			QueueCap:        4096,
			BatchSize:       500,
			FlushMS:         200,
			RotationMB:      32,
			RotationKeep:    5,
		},
	}
}

// Options 注入点，便于测试。
type Options struct {
	Args []string            // 命令行参数（不含程序名）
	Env  func(string) string // 环境变量读取（nil 用 os.Getenv）
}

// Load 按优先级加载并校验配置。
func Load(opts Options) (Config, error) {
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}

	cfg := Default()

	// ① 定位配置文件：flag > env > ./data/config.yaml
	explicitPath, err := scanConfigPath(opts.Args, env)
	if err != nil {
		return cfg, err
	}
	path := explicitPath
	if path == "" {
		path = filepath.Join(cfg.Data.Dir, "config.yaml")
	}
	if err := loadFile(path, &cfg); err != nil {
		return cfg, err
	}

	// ② 环境变量覆盖
	if err := applyEnv(&cfg, env); err != nil {
		return cfg, err
	}

	// ③ flag 覆盖（只覆盖显式传入的）
	if err := applyFlags(&cfg, opts.Args); err != nil {
		return cfg, err
	}

	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// scanConfigPath 提前解析 -config / --config / HARNESS_CONFIG。
func scanConfigPath(args []string, env func(string) string) (string, error) {
	for i, a := range args {
		switch {
		case a == "-config" || a == "--config":
			if i+1 >= len(args) {
				return "", errors.New("config: -config 缺少参数值")
			}
			return args[i+1], nil
		case strings.HasPrefix(a, "-config="):
			return strings.TrimPrefix(a, "-config="), nil
		case strings.HasPrefix(a, "--config="):
			return strings.TrimPrefix(a, "--config="), nil
		}
	}
	return env("HARNESS_CONFIG"), nil
}

func loadFile(path string, cfg *Config) error {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // 无配置文件是正常情况
		}
		return fmt.Errorf("config: 读取 %s 失败: %w", path, err)
	}
	if err := yaml.Unmarshal(b, cfg); err != nil {
		return fmt.Errorf("config: 解析 %s 失败: %w", path, err)
	}
	cfg.ConfigFile = path
	return nil
}

// splitRoots 按分号切分目录根列表（Windows 盘符含冒号，故不用冒号/逗号）。
func splitRoots(v string) []string {
	parts := strings.Split(v, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func applyEnv(cfg *Config, env func(string) string) error {
	type binding struct {
		key string
		set func(string) error
	}
	boolVal := func(dst *bool) func(string) error {
		return func(v string) error {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("需要布尔值，得到 %q", v)
			}
			*dst = b
			return nil
		}
	}
	intVal := func(dst *int) func(string) error {
		return func(v string) error {
			n, err := strconv.Atoi(v)
			if err != nil {
				return fmt.Errorf("需要整数，得到 %q", v)
			}
			*dst = n
			return nil
		}
	}
	floatVal := func(dst *float64) func(string) error {
		return func(v string) error {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return fmt.Errorf("需要数值，得到 %q", v)
			}
			*dst = f
			return nil
		}
	}
	strVal := func(dst *string) func(string) error {
		return func(v string) error { *dst = v; return nil }
	}

	bindings := []binding{
		{"HARNESS_SERVER_ADDR", strVal(&cfg.Server.Addr)},
		{"HARNESS_DEPLOYMENT_MODE", func(v string) error { cfg.Deployment.Mode = DeploymentMode(v); return nil }},
		{"HARNESS_DATA_DIR", strVal(&cfg.Data.Dir)},
		{"HARNESS_LOG_LEVEL", strVal(&cfg.Log.Level)},
		{"HARNESS_LOG_FORMAT", strVal(&cfg.Log.Format)},
		{"HARNESS_LOG_DIR", strVal(&cfg.Log.Dir)},
		{"HARNESS_LOG_RETENTION_DAYS", intVal(&cfg.Log.RetentionDays)},
		{"HARNESS_LOG_COLD_ARCHIVE_DAYS", intVal(&cfg.Log.ColdArchiveDays)},
		{"HARNESS_LOG_MAX_TOTAL_GB", intVal(&cfg.Log.MaxTotalGB)},
		{"HARNESS_LOG_SNAPSHOT_MODE", strVal(&cfg.Log.SnapshotMode)},
		{"HARNESS_LOG_QUEUE_CAP", intVal(&cfg.Log.QueueCap)},
		{"HARNESS_LOG_BATCH_SIZE", intVal(&cfg.Log.BatchSize)},
		{"HARNESS_LOG_FLUSH_MS", intVal(&cfg.Log.FlushMS)},
		{"HARNESS_LOG_ROTATION_MB", intVal(&cfg.Log.RotationMB)},
		{"HARNESS_LOG_ROTATION_KEEP", intVal(&cfg.Log.RotationKeep)},
		{"HARNESS_SSO_ENABLED", boolVal(&cfg.Auth.SSOEnabled)},
		{"HARNESS_SSO_MODE", func(v string) error { cfg.Auth.SSOMode = SSOMode(v); return nil }},
		{"HARNESS_SSO_SECRET", strVal(&cfg.Auth.SSOSecret)},
		{"HARNESS_SESSION_TTL_H", intVal(&cfg.Auth.SessionTTLH)},
		{"HARNESS_USER", strVal(&cfg.Auth.InitialUser)},
		{"HARNESS_PWD", strVal(&cfg.Auth.InitialPwd)},
		{"HARNESS_MAX_OPEN_SESSIONS", intVal(&cfg.Storage.MaxOpenSessions)},
		{"HARNESS_MAX_BLOB_MB", intVal(&cfg.Storage.MaxBlobMB)},
		{"HARNESS_DATA_QUOTA_GB", intVal(&cfg.Storage.DataQuotaGB)},
		{"HARNESS_CORE_SOFT_LIMIT", intVal(&cfg.Tools.CoreSoftLimit)},
		{"HARNESS_DEFERRED_SOFT_LIMIT", intVal(&cfg.Tools.DeferredSoftLimit)},
		{"HARNESS_DYNAMIC_TOPK", intVal(&cfg.Tools.DynamicTopK)},
		{"HARNESS_DYNAMIC_MIN_TOPK", intVal(&cfg.Tools.DynamicMinTopK)},
		{"HARNESS_SOP_CORE_MAX_TOKENS", intVal(&cfg.SOP.CoreMaxTokens)},
		{"HARNESS_DEVICES_ENABLED", boolVal(&cfg.Devices.Enabled)},
		{"HARNESS_DEVICES_PAIR_TTL_S", intVal(&cfg.Devices.PairTTLS)},
		{"HARNESS_DEVICES_HEARTBEAT_S", intVal(&cfg.Devices.HeartbeatS)},
		{"HARNESS_DEVICES_OFFLINE_AFTER_S", intVal(&cfg.Devices.OfflineAfterS)},
		{"HARNESS_DEVICES_TASK_TTL_S", intVal(&cfg.Devices.TaskTTLS)},
		{"HARNESS_DEVICES_STRICT_APPROVAL", boolVal(&cfg.Devices.StrictApprovalDevice)},
		// 目录范围：分号分隔（Windows 盘符含冒号，不能用冒号/逗号分隔）。
		// 未设置 = 不限制（默认整机）；设置后 = 仅限该范围。
		// 环境变量在此**覆盖** config.yaml 的同名配置（运维应急口径）。
		{"HARNESS_FS_ROOTS", func(v string) error {
			cfg.Workspace.FSRoots = splitRoots(v)
			return nil
		}},
		{"HARNESS_FS_ENFORCE_ROOTS", boolVal(&cfg.Workspace.EnforceFSRoots)},
		{"HARNESS_AGENT_MAX_STEPS", intVal(&cfg.Agent.MaxSteps)},
		{"HARNESS_AGENT_STEP_NOTICE_EVERY", intVal(&cfg.Agent.StepNoticeEvery)},
		{"HARNESS_BUDGET_MAX_TOTAL", intVal(&cfg.Budget.MaxTotal)},
		{"HARNESS_BUDGET_HISTORY_RATIO", floatVal(&cfg.Budget.HistoryRatio)},
	}
	for _, b := range bindings {
		v := env(b.key)
		if v == "" {
			continue
		}
		if err := b.set(v); err != nil {
			return fmt.Errorf("config: 环境变量 %s 非法: %w", b.key, err)
		}
	}
	return nil
}

func applyFlags(cfg *Config, args []string) error {
	fs := flag.NewFlagSet("harness-go", flag.ContinueOnError)
	addr := fs.String("addr", "", "HTTP 监听地址（覆盖配置文件/环境变量）")
	dataDir := fs.String("data", "", "数据目录")
	mode := fs.String("mode", "", "部署形态 local|server|cloud")
	logLevel := fs.String("log-level", "", "日志级别 debug|info|warn|error")
	maxSteps := fs.Int("agent-max-steps", 0, "单 Run 最大步数（覆盖配置文件/环境变量）")
	stepNoticeEvery := fs.Int("agent-step-notice-every", 0, "步数提示间隔（每 N 步提示一次，0 = 用配置值）")
	_ = fs.String("config", "", "配置文件路径（在 Load 早期已解析）")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("config: 参数解析失败: %w", err)
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "addr":
			cfg.Server.Addr = *addr
		case "data":
			cfg.Data.Dir = *dataDir
		case "mode":
			cfg.Deployment.Mode = DeploymentMode(*mode)
		case "log-level":
			cfg.Log.Level = *logLevel
		case "agent-max-steps":
			cfg.Agent.MaxSteps = *maxSteps
		case "agent-step-notice-every":
			// 显式传 0 表示「关闭提示」，故用 Visit 判「是否设置过」而非判非零值。
			cfg.Agent.StepNoticeEvery = *stepNoticeEvery
		}
	})
	return nil
}

// Validate 校验取值合法性并填充依赖默认值。
func (c *Config) Validate() error {
	switch c.Deployment.Mode {
	case ModeLocal, ModeServer, ModeCloud:
	default:
		return fmt.Errorf("config: deployment.mode 非法: %q（可选 local|server|cloud）", c.Deployment.Mode)
	}

	switch c.Auth.SSOMode {
	case SSOPlain, SSOSigned, SSOBoth:
	default:
		return fmt.Errorf("config: auth.sso_mode 非法: %q（可选 plain|signed|both）", c.Auth.SSOMode)
	}

	// 非本地形态禁止明文密码免登（见 docs/开发实施计划.md 附录 A）
	if c.Deployment.Mode != ModeLocal {
		if c.Auth.SSOMode == SSOPlain {
			c.Auth.SSOMode = SSOSigned
		}
		if c.Auth.SSOEnabled && c.Auth.SSOMode == SSOPlain {
			c.Auth.SSOEnabled = false
		}
	}

	if c.Server.Addr == "" {
		return errors.New("config: server.addr 不能为空")
	}
	if c.Data.Dir == "" {
		return errors.New("config: data.dir 不能为空")
	}
	if c.Storage.MaxOpenSessions <= 0 {
		return errors.New("config: storage.max_open_sessions 必须 > 0")
	}
	if c.Storage.MaxBlobMB <= 0 {
		return errors.New("config: storage.max_blob_mb 必须 > 0")
	}
	if c.Auth.SessionTTLH <= 0 {
		return errors.New("config: auth.session_ttl_h 必须 > 0")
	}
	// Agent 执行循环：步数预算与进度提示。取值非法会让「长任务不被误截断」
	// 与「模型感知剩余预算」两个目标静默失效，故一律硬拒绝而非兜底。
	if c.Agent.MaxSteps <= 0 {
		return errors.New("config: agent.max_steps 必须 > 0（0 会让所有 Run 立即以 max_steps_exceeded 失败）")
	}
	if c.Agent.StepNoticeEvery < 0 {
		return errors.New("config: agent.step_notice_every 不能为负（0 = 关闭步数提示）")
	}
	if c.Agent.StepNoticeEvery > c.Agent.MaxSteps {
		// 间隔大于总步数 = 提示永远不会触发，属自相矛盾配置，直接拒绝。
		return fmt.Errorf("config: agent.step_notice_every(%d) 不能大于 agent.max_steps(%d)（否则步数提示永不触发）",
			c.Agent.StepNoticeEvery, c.Agent.MaxSteps)
	}
	// 工具超时：过小会让长命令一律被外层砍掉（模型误以为是"取消"），
	// 过大则单条命令挂死会拖垮整轮。上限取 900s 覆盖绝大多数构建/测试。
	if c.Agent.ToolTimeoutS < 0 {
		return errors.New("config: agent.tool_timeout_s 不能为负")
	}
	if c.Agent.ToolTimeoutS > 900 {
		return fmt.Errorf("config: agent.tool_timeout_s(%d) 不能超过 900（单条命令挂死会拖垮整轮 Run）", c.Agent.ToolTimeoutS)
	}
	// 阶段 D-2 动态工具注入：两个参数直接决定「模型每轮看得见多少工具」，
	// 取值非法会让 Token 治理静默失效，故一律硬拒绝而非兜底。
	if c.Tools.DynamicTopK <= 0 {
		return errors.New("config: tools.dynamic_top_k 必须 > 0（0 会让按需工具完全不可见）")
	}
	if c.Tools.DynamicMinTopK <= 0 {
		return errors.New("config: tools.dynamic_min_top_k 必须 > 0（降级不得把按需工具砍到 0）")
	}
	if c.Tools.DynamicMinTopK > c.Tools.DynamicTopK {
		// 归一化会把它压成 DynamicTopK，但那是掩盖配置错误：用户写了自相矛盾的值。
		return fmt.Errorf("config: tools.dynamic_min_top_k(%d) 不能大于 tools.dynamic_top_k(%d)",
			c.Tools.DynamicMinTopK, c.Tools.DynamicTopK)
	}
	// 核心 SOP 总预算：负数无意义（0 才是「不限」），直接拒绝而非静默归零。
	if c.SOP.CoreMaxTokens < 0 {
		return errors.New("config: sop.core_max_tokens 不能为负（0 = 不限）")
	}
	if c.Devices.PairTTLS <= 0 {
		return errors.New("config: devices.pair_ttl_s 必须 > 0")
	}
	if c.Devices.HeartbeatS <= 0 {
		return errors.New("config: devices.heartbeat_s 必须 > 0")
	}
	if c.Devices.OfflineAfterS <= 0 {
		return errors.New("config: devices.offline_after_s 必须 > 0")
	}
	// offline_after_s 是「多久没收到帧就判离线」的阈值，heartbeat_s 是端侧主动 ping 的间隔。
	// 若前者不大于后者，端侧在两次心跳的正常间隙里就会被判离线，表现为反复上下线；
	// 推荐值 3×heartbeat（与默认 15s/45s 一致），这里只硬性要求必须留出余量。
	if c.Devices.OfflineAfterS <= c.Devices.HeartbeatS {
		return fmt.Errorf("config: devices.offline_after_s(%d) 必须大于 devices.heartbeat_s(%d)，否则端侧会在两次心跳间被判反复上下线",
			c.Devices.OfflineAfterS, c.Devices.HeartbeatS)
	}
	if c.Devices.TaskTTLS <= 0 {
		return errors.New("config: devices.task_ttl_s 必须 > 0")
	}
	// 阶段 D-4 预算闸门：负预算会让「超限判定」永远不触发，等于配置了假闸门；
	// 比例越界同理（<=0 历史段无上限吃光预算，>1 历史段挤掉系统提示与工具）。
	if c.Budget.MaxTotal < 0 {
		return errors.New("config: budget.max_total 不能为负（0 = 不限预算）")
	}
	if c.Budget.HistoryRatio <= 0 || c.Budget.HistoryRatio > 1 {
		return fmt.Errorf("config: budget.history_ratio 必须在 (0,1] 区间，得到 %v", c.Budget.HistoryRatio)
	}
	// 上下文压缩：负窗口无意义；启用状态下窗口为 0 等于"机制存在但不生效"
	// —— 这正是历史事故（111 万 token 会话）的制度性根因，必须显式拒绝，
	// 而不是默默降级成"能跑但不压缩"。
	if c.Compaction.MaxContextTokens < 0 {
		return errors.New("config: compaction.max_context_tokens 不能为负")
	}
	if c.Compaction.Enabled && c.Compaction.MaxContextTokens == 0 {
		return errors.New("config: compaction 已启用但 max_context_tokens 为 0（窗口未知会导致压缩永不生效）；" +
			"请填模型真实窗口，或设 compaction.enabled: false 明确关闭")
	}
	switch strings.ToLower(c.Log.Level) {
	case "debug", "info", "warn", "error":
		c.Log.Level = strings.ToLower(c.Log.Level)
	default:
		return fmt.Errorf("config: log.level 非法: %q", c.Log.Level)
	}
	switch strings.ToLower(c.Log.Format) {
	case "json", "text":
		c.Log.Format = strings.ToLower(c.Log.Format)
	default:
		return fmt.Errorf("config: log.format 非法: %q", c.Log.Format)
	}

	// 审计日志保留期：非法值会让「自动清理」静默失效（日志永久堆积），故硬校验。
	// 上限 3650 天（10 年）防误配成天文数字导致永不清理。
	if c.Log.RetentionDays <= 0 || c.Log.RetentionDays > 3650 {
		return fmt.Errorf("config: log.retention_days 必须在 (0,3650] 区间，得到 %d", c.Log.RetentionDays)
	}
	if c.Log.ColdArchiveDays < 0 {
		return errors.New("config: log.cold_archive_days 不能为负（0 = 不归档，直接删除）")
	}
	// 冷归档天数必须大于在线保留天数，否则「归档」与「删除」同时触发，归档形同虚设。
	if c.Log.ColdArchiveDays > 0 && c.Log.ColdArchiveDays <= c.Log.RetentionDays {
		return fmt.Errorf("config: log.cold_archive_days(%d) 必须大于 log.retention_days(%d)，否则归档与删除同时触发",
			c.Log.ColdArchiveDays, c.Log.RetentionDays)
	}
	if c.Log.MaxTotalGB < 0 {
		return errors.New("config: log.max_total_gb 不能为负（0 = 不限）")
	}
	if !ValidSnapshotMode(strings.ToLower(c.Log.SnapshotMode)) {
		return fmt.Errorf("config: log.snapshot_mode 非法: %q（可选 off|preview|full）", c.Log.SnapshotMode)
	}
	c.Log.SnapshotMode = strings.ToLower(c.Log.SnapshotMode)
	if c.Log.QueueCap <= 0 {
		return errors.New("config: log.queue_cap 必须 > 0")
	}
	if c.Log.BatchSize <= 0 {
		return errors.New("config: log.batch_size 必须 > 0")
	}
	if c.Log.FlushMS <= 0 {
		return errors.New("config: log.flush_ms 必须 > 0")
	}
	if c.Log.RotationMB <= 0 {
		return errors.New("config: log.rotation_mb 必须 > 0")
	}
	if c.Log.RotationKeep <= 0 {
		return errors.New("config: log.rotation_keep 必须 > 0")
	}
	return nil
}

// DataDir 返回数据目录的绝对路径（不存在则创建）。
func (c *Config) EnsureDataDir() (string, error) {
	abs, err := filepath.Abs(c.Data.Dir)
	if err != nil {
		return "", fmt.Errorf("config: 解析 data.dir 失败: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", fmt.Errorf("config: 创建数据目录 %s 失败: %w", abs, err)
	}
	return abs, nil
}
