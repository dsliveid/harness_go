// Package toolapi 定义工具契约（公开层，零内核依赖）。
//
// 依赖约束（.golangci.yml depguard 强制）：
//   - 本包只依赖标准库，禁止 import harness-go/internal/*；
//   - 第三方插件只依赖本包即可实现工具，无需接触内核。
//
// 契约冻结：形状定义见 docs/protocols.md §1。冻结后只允许**向后兼容地新增字段**，
// 破坏性变更必须走「改 api/openapi.yaml → 重生成类型 → 双端同步」。
package toolapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Tier 工具注入档位（D11 三档）。
//
// 宽进严出：档位只决定「注入深度」，不决定「能否执行」——
// 未注入的已注册工具仍可被显式调用，避免检索漏召回时直接失败。
type Tier string

const (
	// TierCore 基础工具：全量定义（name + description + schema）注入 tools 数组。
	TierCore Tier = "core"
	// TierDeferred 按需工具：仅「名称 + 一行描述」进 system 索引段（约 18 token/条）。
	TierDeferred Tier = "deferred"
	// TierOnDemand 手动工具：零注入，仅 UI 可启用。
	TierOnDemand Tier = "on_demand"
)

// ParseTier 解析档位字符串；空值与未知值一律回落 TierDeferred。
func ParseTier(s string) Tier {
	switch Tier(strings.TrimSpace(strings.ToLower(s))) {
	case TierCore:
		return TierCore
	case TierOnDemand:
		return TierOnDemand
	case TierDeferred:
		return TierDeferred
	default:
		return TierDeferred
	}
}

// Valid 判断档位是否为已知值。
func (t Tier) Valid() bool {
	return t == TierCore || t == TierDeferred || t == TierOnDemand
}

// Executor 执行面归属（多端协同 HALO）。
type Executor string

const (
	// ExecutorServer 服务端执行（默认）。
	ExecutorServer Executor = "server"
	// ExecutorDevice 端侧执行（HALO Runner）。
	ExecutorDevice Executor = "device"
	// ExecutorAny 任一端可执行。
	ExecutorAny Executor = "any"
)

// Risk 工具风险级（取值与 internal/model.Risk 保持一致，便于引擎直接落库）。
type Risk string

const (
	// RiskReadonly 只读：无需审批（访问模式为 readonly / confirm 时自动放行）。
	RiskReadonly Risk = "readonly"
	// RiskWrite 写文件：confirm / full 模式下需审批。
	RiskWrite Risk = "write"
	// RiskCommand 执行命令：默认需审批。
	RiskCommand Risk = "command"
	// RiskDanger 危险操作：任何访问模式下都必须审批。
	RiskDanger Risk = "danger"
)

// ParseRisk 解析风险级；空值与未知值保守回落 RiskWrite。
func ParseRisk(s string) Risk {
	switch Risk(strings.TrimSpace(strings.ToLower(s))) {
	case RiskReadonly:
		return RiskReadonly
	case RiskCommand:
		return RiskCommand
	case RiskDanger:
		return RiskDanger
	default:
		return RiskWrite
	}
}

// 能力标签（router 据此判定本端能否执行）。
const (
	// CapWorkspaceRead 读取工作区文件。
	CapWorkspaceRead = "workspace.read"
	// CapWorkspaceWrite 写入工作区文件。
	CapWorkspaceWrite = "workspace.write"
	// CapWorkspaceList 只读列举目录（fs.list / fs.roots）。
	//
	// 与 CapWorkspaceRead 的区别是**阅界更窄**：只允许 readdir 级元数据，
	// 绝不读文件内容；语义为「工作区宿主目录可视化选择」。
	// 未申报该能力的宿主，服务端必须回 fs.host_unsupported 且**禁止降级**
	// 到服务端本地目录（详见 docs/工作区宿主与目录选择对接约定.md）。
	CapWorkspaceList = "workspace.list"
	// CapProcess 派生子进程。
	CapProcess = "process"
	// CapNetwork 出网访问。
	CapNetwork = "network"
	// CapLLM 调用模型。
	CapLLM = "llm"
	// CapDevice 需要端侧执行面。
	CapDevice = "device"
)

// HealthStatus 健康态（生命周期：registered → validating → available/degraded/unavailable）。
type HealthStatus string

const (
	// HealthAvailable 可用。
	HealthAvailable HealthStatus = "available"
	// HealthDegraded 降级可用（依赖缺失但有兜底）。
	HealthDegraded HealthStatus = "degraded"
	// HealthUnavailable 不可用。
	HealthUnavailable HealthStatus = "unavailable"
)

// Health 健康检查结果。
type Health struct {
	Status    HealthStatus `json:"status"`
	Message   string       `json:"message,omitempty"`
	CheckedAt time.Time    `json:"checked_at"`
}

// Spec 工具规格（唯一的工具描述真源，内置插件 / 市场包 / MCP 转换共用）。
type Spec struct {
	Name         string          `json:"name"`
	Namespace    string          `json:"namespace,omitempty"` // 例：builtin / pkg:<id> / mcp:<server>
	Description  string          `json:"description"`
	SchemaJSON   json.RawMessage `json:"schema_json"`
	Tier         Tier            `json:"tier"`
	Executor     Executor        `json:"executor"`
	Capabilities []string        `json:"capabilities,omitempty"`
	CostTokens   int             `json:"cost_tokens"`
	Risk         Risk            `json:"risk"`
	Requires     []string        `json:"requires,omitempty"` // 运行期依赖（如 chromium、git）
	Version      string          `json:"version,omitempty"`
	// FallbackToServer 端侧未安装该工具时，是否允许回落服务端本地执行（2026-12）。
	//
	// ## 只对 executor ∈ {device, any} 有意义，且默认 false（禁止回落）
	//
	// 默认值必须是 false：`ExecutorAny` 的语义是「任一端可执行」，但对 fs 这类工具
	// **两端执行不等价** —— 端侧跑读的是用户机器，服务端跑读的是服务器磁盘。
	// 无条件允许回落等于让 `read_file` 在设备空间静默读服务器文件，是
	// docs/工具执行面与跨端能力分层决策.md §5.3 明令消灭的失败方向。
	//
	// ## 什么工具可以声明 true
	//
	// 判据是「两端执行**语义等价**，只有资源位置不同」：
	//   - browser 6 个：端侧跑网络出口在用户机器（能访问内网），服务端跑出口在服务器。
	//     抓同样的 URL、返回同样形状的文本/截图，语义等价，只是可达范围不同 ⇒ true。
	//     代价是回落时内网目标可能不可达，故回落结果必须带可归因提示（见 internal/tools）。
	//
	// 反例（绝不可声明 true）：read_file / write_file / glob / grep / run_command ——
	// 它们回落会在**错误的机器**上产生真实的读取或磁盘副作用。
	//
	// ## 与 Requires 的关系
	//
	// 两者正交且同时生效：本字段回答「允许不许回落」，Requires 回答「回落/执行得通吗」。
	// 即声明了 true 但 requires 含端侧独占资源（process）时，仍然不回落
	// （端侧才有子进程，服务端跑不了，回落是无意义的错误执行面）。
	FallbackToServer bool `json:"fallback_to_server,omitempty"`
}

// Normalized 返回补齐默认值后的规格副本（不修改接收者）。
func (s Spec) Normalized() Spec {
	out := s
	out.Name = strings.TrimSpace(out.Name)
	if out.Tier == "" {
		out.Tier = TierDeferred
	}
	if out.Executor == "" {
		out.Executor = ExecutorServer
	}
	if out.Risk == "" {
		out.Risk = RiskWrite
	}
	if out.Namespace == "" {
		out.Namespace = "builtin"
	}
	if out.CostTokens <= 0 {
		out.CostTokens = EstimateCostTokens(out.Name, out.Description, out.SchemaJSON)
	}
	return out
}

// Validate 校验规格（注册期调用，失败即拒绝注册）。
func (s Spec) Validate() error {
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("工具名为空")
	}
	if !s.Tier.Valid() {
		return fmt.Errorf("工具 %s 的 tier 非法: %q", s.Name, s.Tier)
	}
	switch s.Executor {
	case ExecutorServer, ExecutorDevice, ExecutorAny, "":
	default:
		return fmt.Errorf("工具 %s 的 executor 非法: %q", s.Name, s.Executor)
	}
	if len(s.SchemaJSON) > 0 && !json.Valid(s.SchemaJSON) {
		return fmt.Errorf("工具 %s 的 input schema 不是合法 JSON", s.Name)
	}
	return nil
}

// EstimateCostTokens 估算单条工具定义的注入成本（≈ 字符数 / 3，中文偏保守）。
//
// 只用于「成本可见」与软上限告警，不作为计费依据。
func EstimateCostTokens(name, description string, schema json.RawMessage) int {
	n := len([]rune(name)) + len([]rune(description)) + len(schema)/3
	if n <= 0 {
		return 1
	}
	return n/3 + 1
}
