package main

// ============ 派发通道：优先 HTTP，旧服务端降级进程内 ============
//
// 权威依据：docs/Agent自驱动联调CLI实施计划.md §3.8。
//
// 背景（2026-12 起，旧注释「服务端没有派发端点」已作废）：服务端已有调试派发端点
// `POST /api/v1/devices/tasks`（internal/api/device_tasks_handler.go），因此 [6] 步不再
// 必须进程内直连 Dispatcher：
//   - 自包含模式：同样走 HTTP（顺带把「鉴权中间件 + 请求/响应契约序列化」也覆盖上），
//     进程内派发器退居为**降级通道**；
//   - 外部模式：终于能跑派发段（此前因「无 HTTP 端点」只能 SKIP）。
//
// 只有两种情况才降级到进程内 Dispatch：
//  1. 服务端是旧版本（无该端点 → HTTP 404/501）**且**本进程有进程内派发器（自包含模式）；
//  2. 显式 `-force-inproc`（对照 / 自检降级路径）。
//
// 命中降级时步骤结论记 DEGRADED —— 不算失败，但必须在汇总里单列，
// 绝不把「没走 HTTP」伪装成全 PASS（那会让「端点是否真的通了」这件事永远查不出来）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/device"
	"harness-go/internal/model"
)

// deviceTasksPath 调试派发端点的线上路径（与 internal/api/router.go 注册的一字不差）。
const deviceTasksPath = "/api/v1/devices/tasks"

// errNoDeviceTaskEndpoint 哨兵：服务端不提供调试派发端点（旧版本）。
//
// 为什么用哨兵而不是在调用处比对状态码：降级决策是**通道选择**的一部分，
// 让 chooseDispatchChannel 独占「端点是否存在」的判定，上层就不必散落 404 判断。
var errNoDeviceTaskEndpoint = errors.New("服务端无调试派发端点（HTTP 404/501）")

// e2eToolRisk 联调脚本自己的最小工具风险表（供调试端点的审批判定使用）。
//
// 为什么不复用产品侧 `tools.Runner.Risk`：那会把整个工具插件子系统（注册表 +
// 插件加载 + Host 能力注入）拽进联调脚本，代价远超收益。调试端点的审批只有一件事
// 需要确定 —— 「本脚本会派发的工具是不是只读」。
//
// 未列出的工具返回 ok=false → 端点保守按 danger 处理并拒绝（fail-closed），
// 所以漏列只会「更严格」，不会放宽安全边界。
func e2eToolRisk(toolName string) (model.Risk, bool) {
	switch toolName {
	case "fs.list", "fs.read", "list_dir", "read_file":
		return model.RiskReadonly, true
	default:
		return "", false
	}
}

// dispatchChannel 一次联调运行选定的派发通道。
type dispatchChannel struct {
	// Kind "http" 或 "inproc"。
	Kind string
	// StepName 汇总/结论行里显示的步骤名（含通道标识）。
	StepName string
	// Label 段标题里显示的通道说明（人读）。
	Label string
	// Note 降级/强制对照的原因（非 HTTP 通道时非空，打印在步骤结论里）。
	Note string
	// Degraded 本通道是否属于“未覆盖 HTTP 派发”（汇总里单列 DEGRADED）。
	Degraded bool
	// Dispatch 发起一次派发并阻塞到终态（与 device.Dispatcher.Dispatch 同签名）。
	Dispatch func(ctx context.Context, req device.TaskRequest) (device.TaskResult, error)
}

// chooseDispatchChannel 选定派发通道。
//
// 返回 (nil, nil) 表示「外部模式 + 旧服务端」：既无 HTTP 端点也无进程内派发器，
// 上层应记为 SKIP（而不是 FAIL —— 那是环境/版本问题，不是本仓库缺陷，
// 否则 clean checkout 连旧服务端跑 CI 必红）。
func chooseDispatchChannel(ctx context.Context, cli *http.Client, baseURL, userToken string,
	harness *harnessServer, forceInproc bool) (*dispatchChannel, error) {

	httpCh := &dispatchChannel{
		Kind:     "http",
		StepName: "派发（HTTP）",
		Label:    "HTTP POST " + deviceTasksPath,
		Dispatch: func(ctx context.Context, req device.TaskRequest) (device.TaskResult, error) {
			return httpDispatch(ctx, cli, baseURL, userToken, req)
		},
	}

	// 进程内通道（仅自包含模式有派发器）。
	if harness != nil && harness.Dispatch != nil {
		inproc := harness.Dispatch
		inprocCh := &dispatchChannel{
			Kind:     "inproc",
			StepName: "派发（降级：进程内 Dispatch）",
			Label:    "进程内 Dispatcher.Dispatch（降级通道）",
			Degraded: true,
			Dispatch: func(ctx context.Context, req device.TaskRequest) (device.TaskResult, error) {
				return inproc.Dispatch(ctx, req)
			},
		}
		if forceInproc {
			inprocCh.Note = "按 -force-inproc 强制走进程内 Dispatch（对照 / 自检降级路径），本次**未**覆盖 HTTP 派发"
			return inprocCh, nil
		}
		err := probeDeviceTaskEndpoint(ctx, cli, baseURL, userToken)
		switch {
		case err == nil:
			return httpCh, nil
		case errors.Is(err, errNoDeviceTaskEndpoint):
			inprocCh.Note = "服务端返回 HTTP 404/501：无调试派发端点（旧版本），已降级为进程内 Dispatch"
			return inprocCh, nil
		default:
			return nil, err
		}
	}

	// 外部模式：没有进程内派发器可降级。
	if forceInproc {
		return nil, fmt.Errorf(
			"-force-inproc 需要进程内派发器，但外部模式（-external）拿不到 —— 请去掉 -external，或去掉本 flag")
	}
	err := probeDeviceTaskEndpoint(ctx, cli, baseURL, userToken)
	switch {
	case err == nil:
		return httpCh, nil
	case errors.Is(err, errNoDeviceTaskEndpoint):
		return nil, nil
	default:
		return nil, err
	}
}

// probeDeviceTaskEndpoint 探测调试派发端点是否存在。
//
// 为什么发「空 body 的探测 POST」而不是 HEAD：mux 对已注册路径的其它方法会回 405，
// 但一旦中间件或 404 处理改动，405 语义就可能漂移；而「tool_name 为空」必然走到
// 端点内部的参数校验并返回 400 invalid_argument —— 400 是端点存在的**直接证据**，
// 且该请求零副作用（不会派发、不落库、不进审批）。
//
// 顺带把 503 device.disabled 当作明确失败上抛：那是「端点存在但端口没装配」，
// 属于真实配置缺陷，绝不能被降级路径掩盖。
func probeDeviceTaskEndpoint(ctx context.Context, cli *http.Client, baseURL, userToken string) error {
	err := doJSON(ctx, cli, http.MethodPost, baseURL+deviceTasksPath, userToken, map[string]any{}, nil)
	if err == nil {
		return nil // 理论上不该发生（tool_name 必空），但真回 2xx 也足以证明端点存在
	}
	ae := &apiError{}
	if !asAPIError(err, ae) {
		return err
	}
	switch ae.StatusCode {
	case http.StatusBadRequest:
		return nil
	case http.StatusNotFound, http.StatusNotImplemented:
		return errNoDeviceTaskEndpoint
	default:
		return err
	}
}

// httpDispatch 走 HTTP 派发一次任务并阻塞到终态。
//
// Duration 语义说明：这里是**端到端往返**（含服务端等待端侧回执），
// 与进程内 Dispatch 返回的「端侧实际耗时」口径不同，仅供联调参考，不参与任何断言。
func httpDispatch(ctx context.Context, cli *http.Client, baseURL, userToken string,
	req device.TaskRequest) (device.TaskResult, error) {

	timeoutS := int(req.Timeout / time.Second)
	if timeoutS <= 0 {
		timeoutS = 15
	}
	body := map[string]any{
		"tool_name": req.ToolName,
		"task_id":   req.TaskID,
		"timeout_s": timeoutS,
	}
	if req.DeviceID != "" {
		body["device_id"] = req.DeviceID
	}
	if req.RunID != "" {
		body["run_id"] = req.RunID
	}
	if len(req.Args) > 0 {
		body["args"] = json.RawMessage(req.Args)
	}

	var out deviceTaskAPIResp
	start := time.Now()
	if err := doJSON(ctx, cli, http.MethodPost, baseURL+deviceTasksPath, userToken, body, &out); err != nil {
		return device.TaskResult{}, err
	}
	return device.TaskResult{
		TaskID:      out.TaskID,
		DeviceID:    out.DeviceID,
		Status:      out.Status,
		Result:      out.Result,
		Error:       out.Error,
		SourceTrust: out.SourceTrust,
		Degraded:    out.Degraded,
		Duration:    time.Since(start),
	}, nil
}

// deviceTaskAPIResp 对应 internal/api/device_tasks_handler.go 的 deviceTaskResp（200 终态）。
//
// 字段必须与服务端一字不差：这是跨进程契约，写错一个 tag 就会静默拿到零值
// （source_trust 空串会被断言判 FAIL，属于「能被发现」的失败，故不做额外宽松处理）。
type deviceTaskAPIResp struct {
	TaskID      string                `json:"task_id"`
	DeviceID    string                `json:"device_id"`
	Status      model.ToolEventStatus `json:"status"`
	Result      json.RawMessage       `json:"result"`
	Error       string                `json:"error"`
	SourceTrust model.TrustLevel      `json:"source_trust"`
	Degraded    bool                  `json:"degraded"`
}

// explainDispatchErr 把「派发请求自身失败」翻译成人话。
//
// 与 explainHTTP 的分工：这里额外覆盖调试端点的专属错误码，并且
// 403 device.approval_required **必须判为异常** —— fs.list 是只读工具，
// 被闸门拦下说明风险分级或闸门装配有问题，不是「正常拒绝」。
func explainDispatchErr(err error, toolName string) string {
	ae := &apiError{}
	if !asAPIError(err, ae) {
		return err.Error()
	}
	switch ae.Code {
	case string(apperr.CodeDeviceApprovalRequired):
		return fmt.Sprintf("被审批闸门拒绝（403 device.approval_required）：%s → %s 是只读工具，"+
			"被拒说明风险分级或闸门装配异常（调试端点固定 ModeConfirm，只放行只读工具）",
			ae.Message, toolName)
	case string(apperr.CodeDeviceNoOnlineDevice):
		return "当前没有可用的在线执行设备（device.no_online_device）：端侧 WS 是否已断？" +
			"也可能是端侧不可用时服务端显式降级失败（调试端点刻意不静默降级）"
	case string(apperr.CodeDeviceTaskInFlight):
		return "同一 task_id 正在执行中（device.task_in_flight）：等待终态或更换 task_id（重复回执不影响终态）"
	case string(apperr.CodeDeviceDispatchFailed):
		return fmt.Sprintf("设备任务派发失败（%s）：%s", ae.Code, ae.Message)
	case string(apperr.CodeDeviceDisabled):
		return "调试派发端点不可用（503 device.disabled）：服务端未装配 DeviceTask / ApprovalGate 端口，" +
			"或 devices.enabled 为 false"
	default:
		return explainHTTP(err)
	}
}
