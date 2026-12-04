// Package tools 汇聚工具内核侧能力：注册表执行适配（agent.ToolRunner）与注入视图转换。
//
// 依赖方向：internal/tools → pkg/toolapi / internal/{agent,model,prompt}；
// **反向禁止**：agent 只依赖自己定义的 ToolRunner 端口，不 import 本包（depguard 校验）。
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"harness-go/internal/agent"
	"harness-go/internal/model"
	"harness-go/internal/prompt"
	"harness-go/internal/resultfmt"
	"harness-go/internal/tools/loader"
	"harness-go/internal/tools/registry"
	"harness-go/internal/tools/router"
	"harness-go/pkg/toolapi"
)

// Runner 实现 agent.ToolRunner：解析工具 → 执行面判定 → 调用 → 结果翻译。
//
// 落库与事件由引擎既有路径负责（tool_events 只在引擎里写），Runner 不碰存储。
type Runner struct {
	reg     *registry.Registry
	router  *router.Router
	limits  loader.Limits
	devices DeviceExecutor // 可为 nil（未接设备域 = 只用本地执行）
	roots   ExecutionRootResolver
}

// ExecutionRootResolver 解析「该会话的工具执行根」（2026-11 目录选择放开）。
//
// 返回 ("", nil) 表示该会话没有可用执行根（纯对话/老数据），载体应回落进程根 —
// 这不是错误，是正常状态，绝不可因此让工具调用失败。
//
// 返回 error 表示**越界或读取失败**：调用方必须回落进程根并告警，
// 绝不能把未经验证的目录当成执行根（那等于绕过白名单）。
type ExecutionRootResolver interface {
	ResolveExecutionRoot(ctx context.Context, sessionID string) (string, error)
}

// NewRunner 创建执行适配器。
func NewRunner(reg *registry.Registry, rtr *router.Router, limits loader.Limits) *Runner {
	return &Runner{reg: reg, router: rtr, limits: limits}
}

// WithExecutionRoots 注入会话执行根解析器（可选；未注入时全部回落进程根）。
//
// 之所以用可选注入而非改构造函数：调用点较多（cmd 装配 / 集成测试），
// 且未注入时应保持改造前行为（进程根），属渐进增强。
func (r *Runner) WithExecutionRoots(res ExecutionRootResolver) *Runner {
	r.roots = res
	return r
}

// sessionRoot 解析本次调用的会话执行根（失败即关闭：出错时不注入，回落进程根）。
func (r *Runner) sessionRoot(ctx context.Context, sessionID string) string {
	if r.roots == nil || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	root, err := r.roots.ResolveExecutionRoot(ctx, sessionID)
	if err != nil {
		// 越界/读取失败一律不注入：宁可用进程根（保守），也不放行未校验目录。
		return ""
	}
	return root
}

// 编译期断言：Runner 必须满足引擎端口。
var (
	_ agent.ToolRunner  = (*Runner)(nil)
	_ agent.ToolCatalog = (*Runner)(nil)
)

// Run 实现 agent.ToolRunner。
//
// 执行面路由（C-5 多端协同 HALO + L3 宿主硬闸门，2026-12）：
//  1. req.DeviceID 非空（会话绑定了具体设备的执行面）→ **只可能**走端侧；
//     端侧不可用/工具不支持端侧 ⇒ 显式失败，**结构上禁止**触达本地执行路径
//  2. req.DeviceID 为空 + spec.Executor ∈ {device, any} 且有在线设备 → 端侧派发（untrusted）
//  3. 端侧不可用（无设备/断连/写帧失败）→ 静默降级本地执行（不变量 5，用户无感）
//  4. 端侧真实执行过（含失败/超时）→ 直接采用端侧终态，**不重跑**（避免二次副作用）
//  5. spec.Executor == server（或降级后）→ 本地执行（结果 trusted）
//
// 失败一律通过 Status/Error 表达（不返回 error），保证引擎只落一次 tool_events。
func (r *Runner) Run(ctx context.Context, req agent.ToolRunRequest) (agent.ToolRunResult, error) {
	tool, spec, err := r.reg.Resolve(req.ToolName)
	if err != nil {
		return failure(model.ToolError, "工具未注册: "+req.ToolName), nil
	}
	// 🚨 宿主硬闸门（L3）：先判执行面归属，再决定是否允许触达本地执行。
	//
	// 这里用**控制流结构**而非注释保证「req.DeviceID 非空 ⇒ 任何路径都进不了 runLocal」：
	// 绑定设备的分支两条出口都是 return，物理上到不了下面的 runLocal 调用。
	// 历史缺陷（勿回退）：tryDevice 曾把 `!wantsDevice(spec)` 判在 DeviceID 之前，
	// 使「会话绑定 device:X + 工具未声明端侧」静默降级到服务端本地执行——
	// 用户在桌面端工作空间里让 Agent 探查项目，工具却在服务端进程 CWD 下跑。
	if strings.TrimSpace(req.DeviceID) != "" {
		res, ok := r.tryDevice(ctx, spec, req)
		if !ok {
			// 兜底（正常情况下 tryDevice 在 DeviceID 非空时永不返回 ok=false）：
			// 万一未来有人改动 tryDevice 的判定顺序，这道闸门仍然拦住本地执行。
			return deviceFailure(strings.TrimSpace(req.DeviceID),
				"该工具未在设备 "+strings.TrimSpace(req.DeviceID)+" 上执行（执行面路由拒绝本地回退）"), nil
		}
		return res, nil
	}
	// ① 未绑定设备：端侧可自动挑选（executor ∈ {device, any}）；不可用则 ok=false 继续走本地
	if res, ok := r.tryDevice(ctx, spec, req); ok {
		return res, nil
	}
	// ② 本地执行面（仅 req.DeviceID 为空时可达）
	return r.runLocal(ctx, tool, spec, req), nil
}

// runLocal 在**服务端本地**执行工具（结果 executor=server / trusted）。
//
// 🚨 仅供 Run 在「未绑定执行面设备」的分支调用：req.DeviceID 非空时绝不可进入本方法
// （那会把执行面归属静默失真）。独立成方法是为了让 Run 的控制流能一眼看出
// 「本地执行只有一个入口」，而不是散落在主干分支里。
func (r *Runner) runLocal(ctx context.Context, tool toolapi.Tool, spec toolapi.Spec,
	req agent.ToolRunRequest,
) agent.ToolRunResult {
	// 本地执行面判定（端侧降级也须过本端能力/依赖校验，不绕开宽进严出）
	if runErr := r.router.CanRun(spec); runErr != nil {
		return failure(model.ToolError, runErr.Error())
	}

	// G：把调用锚点（session/run/tool_event）注入 ctx——快照存储据此把
	// before/after 快照与工具事件关联，回滚服务才能按消息/轮次/工具级定位。
	callCtx := toolapi.WithCallInfo(ctx, toolapi.CallInfo{
		SessionID:   req.SessionID,
		RunID:       req.RunID,
		ToolEventID: req.ToolEventID,
	})
	// 会话执行根：让「用户选的项目目录」真正成为工具沙箱基准（2026-11 目录选择放开）。
	// 解析失败/无根时为空串 → WithWorkspaceRoot 不落值 → 载体自动回落进程根。
	callCtx = toolapi.WithWorkspaceRoot(callCtx, r.sessionRoot(ctx, req.SessionID))

	res, invokeErr := tool.Invoke(callCtx, &toolapi.Call{
		CallID:      req.ToolName + ":" + req.ToolEventID,
		RunID:       req.RunID,
		SessionID:   req.SessionID,
		ToolEventID: req.ToolEventID,
		Name:        req.ToolName,
		Args:        []byte(req.ArgsJSON),
		AccessMode:  req.AccessMode,
	})
	if invokeErr != nil {
		status := model.ToolError
		if errors.Is(invokeErr, toolapi.ErrDenied) {
			status = model.ToolDenied
		}
		if errors.Is(invokeErr, context.DeadlineExceeded) {
			status = model.ToolTimeout
		}
		return failure(status, invokeErr.Error())
	}
	if res == nil {
		return failure(model.ToolError, "工具返回了空结果")
	}
	if res.IsError {
		return failure(model.ToolError, res.Content)
	}
	// 工具输出统一封装成**合法 JSON**：model.ToolEvent.ResultJSON 是 json.RawMessage，
	// 直接塞纯文本会让事件序列化失败（曾导致 /tool-events 返回空响应体）。
	//
	// 入库定型（resultfmt）：这里是**全仓唯一的工具结果汇聚点**（服务端执行、
	// 端侧派发、MCP、内置插件全部经过本函数），因此也是唯一正确的定型位置。
	// 铁律：只在此处定型一次——入库后的消息内容终生不可变，否则历史消息会
	// 每轮都变，破坏缓存命中与可复现性。
	//
	// 为什么必须在入库前收敛：工具消息会被每一轮请求全量重发给模型，
	// 一条失控输出不是一次性成本，而是随轮次线性累加的复发性成本。
	payload := map[string]any{"content": resultfmt.Format(req.ToolName, res.Content)}
	if len(res.Meta) > 0 {
		payload["meta"] = res.Meta
	}
	if res.CostTokens > 0 {
		payload["cost_tokens"] = res.CostTokens
	}
	raw, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		return failure(model.ToolError, "工具结果序列化失败: "+marshalErr.Error())
	}
	return agent.ToolRunResult{
		Status:      model.ToolOK,
		ResultJSON:  string(raw),
		ResultBlob:  res.BlobRef,
		Executor:    model.ExecutorServer,
		SourceTrust: model.TrustTrusted,
	}
}

// PromptRefs 返回注入用的工具引用（tier 由 prompt 自行分层处理）。
//
// 使用 InjectedSpecs：health 不可用/熔断的插件（如 MCP Server 故障隔离）整体
// 移出注入集合，下一个 Run 生效；已注册工具仍可被显式调用（宽进严出）。
func (r *Runner) PromptRefs() []prompt.ToolRef {
	specs := r.reg.InjectedSpecs()
	out := make([]prompt.ToolRef, 0, len(specs))
	for _, s := range specs {
		out = append(out, prompt.ToolRef{
			Name:        s.Name,
			Description: s.Description,
			InputSchema: s.SchemaJSON,
			Tier:        toPromptTier(s.Tier),
		})
	}
	return out
}

// Injection 返回本轮注入视图与预算明细（供端点与启动日志）。
func (r *Runner) Injection() loader.Injection {
	return loader.Build(r.reg.InjectedSpecs(), r.limits)
}

// Specs 返回全部工具规格（tier 已应用覆盖）。
func (r *Runner) Specs() []toolapi.Spec { return r.reg.Specs() }

// SetOverrides 更新全局 tier 覆盖（持久化由 service 层负责）。
func (r *Runner) SetOverrides(over map[string]toolapi.Tier) { r.reg.SetOverrides(over) }

// SetDisabled 更新「已停用工具」集合（持久化由 service 层负责）。
//
// 停用会同时从注入集合移除并在 Resolve 直接失败，即「模型看不到也调不动」。
func (r *Runner) SetDisabled(names []string) { r.reg.SetDisabled(names) }

// Disabled 返回当前已停用工具名（升序）。
func (r *Runner) Disabled() []string { return r.reg.Disabled() }

// Risk 实现 agent.ToolCatalog：把契约风险级翻译为引擎的 model.Risk（取值一致）。
func (r *Runner) Risk(toolName string) (model.Risk, bool) {
	rk, ok := r.reg.Risk(toolName)
	if !ok {
		return "", false
	}
	return model.Risk(rk), true
}

// RiskFor 按参数升级风险级（引擎 Deps.RiskOverride 的实现）：
// run_command 命中高危命令特征表 → danger（full 模式仍逐次审批，见 danger.go）。
// 其余工具维持契约静态风险级；argsJSON 解析失败按原级返回（宽进严出，不因参数畸形放行更高风险）。
func (r *Runner) RiskFor(toolName string, argsJSON []byte, base model.Risk) model.Risk {
	if toolName != "run_command" {
		return base
	}
	var args struct {
		Cmd  string   `json:"cmd"`
		Args []string `json:"args"`
	}
	if json.Unmarshal(argsJSON, &args) != nil {
		return base
	}
	cmdline := strings.TrimSpace(args.Cmd + " " + strings.Join(args.Args, " "))
	if IsDangerCommand(cmdline) {
		return model.RiskDanger
	}
	return base
}

// Snapshot 返回注册表快照。
func (r *Runner) Snapshot() registry.Snapshot { return r.reg.Snapshot() }

// Router 返回执行面路由器。
func (r *Runner) Router() *router.Router { return r.router }

// toPromptTier 单点映射：toolapi.Tier → prompt.Tier（避免两份常量漂移）。
func toPromptTier(t toolapi.Tier) prompt.Tier {
	switch t {
	case toolapi.TierCore:
		return prompt.TierCore
	case toolapi.TierOnDemand:
		return prompt.TierOnDemand
	default:
		return prompt.TierDeferred
	}
}

// failure 构造失败结果（本地执行面的失败，故 server + trusted）。
func failure(status model.ToolEventStatus, msg string) agent.ToolRunResult {
	return agent.ToolRunResult{
		Status:      status,
		Error:       msg,
		Executor:    model.ExecutorServer,
		SourceTrust: model.TrustTrusted,
	}
}
