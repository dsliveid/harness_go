package api

// ============ 调试/联调设备任务派发端点（POST /api/v1/devices/tasks） ============
//
// 权威依据：docs/Agent自驱动联调CLI实施计划.md §3（P0）。
//
// 定位：**调试端点**，不是产品侧工具执行通道。与产品侧（agent 引擎 + tools 执行面路由）
// 的四点刻意差异，后来的维护者请勿当作「实现不一致」而"修正"：
//
//	① 无 Run / 无会话：不需要 run_id 指向真实 Run，服务端也不落 tool_event；
//	② 审批**同步**判定：固定 approval.ModeConfirm，只放行只读工具；写类/命令类直接 403。
//	   **绝不** Register/Await —— 调试 CLI 不能因为等人工审批而挂 5 分钟。
//	③ I-3 降级显式失败：TaskResult.Degraded==true 一律 5xx（device.no_online_device），
//	   而产品侧「端侧不可用静默降级 executor=server、不向用户报错」是正确的产品设计。
//	   两者口径并存：调试端点必须让 Agent 看见「端侧根本没连上」这个事实。
//	④ 不提供任何免审批旁路，不提供「完全访问」入口（AccessMode 不从配置读）。
//
// 三条不变量（不信任调用方）：
//
//	I-1 task_id 与 tool_event_id 必须一致：接受任传其一并内部互补；两者都传且不等 → 400，
//	    绝不静默择一（静默择一会让端侧幂等键与服务端认知悄悄错位）。
//	I-2 source_trust 恒为 untrusted：只从 TaskResult.SourceTrust 原样透出，
//	    请求体结构里**根本没有**该字段（decodeJSON 用 DisallowUnknownFields，传入即 400）。
//	I-3 degraded 必须显式 5xx，见上 ③。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"net/http"

	"harness-go/internal/apperr"
	"harness-go/internal/approval"
	"harness-go/internal/device"
	"harness-go/internal/model"
)

// DeviceTaskDispatcher 把单次工具任务派发到指定设备并等待终态。
//
// 为什么用接口而不是直接持有 *device.Dispatcher：见 Deps.DeviceTask 注释。
// 由 *device.Dispatcher 隐式满足（其 Dispatch 方法签名一致）。
type DeviceTaskDispatcher interface {
	Dispatch(ctx context.Context, req device.TaskRequest) (device.TaskResult, error)
}

// maxDeviceTaskTimeoutS 调用方可指定超时的上限（秒）。
// 目的是防止调用方传一个天文数字把连接与在途表长期占住（调试端点无需长任务）。
const maxDeviceTaskTimeoutS = 300

// debugTaskIDPrefix 服务端生成的调试任务 ID 前缀。
//
// 刻意与产品侧 `tx_` 区分：日志/审计里一眼能看出这是调试流量，
// 也避免与既有 tool_event 主键空间撞号。
const debugTaskIDPrefix = "dbg_"

// deviceTaskReq 派发请求体。
//
// ⚠️ 刻意**没有** source_trust 字段（I-2）：调用方无法影响结果可信度标注。
type deviceTaskReq struct {
	ToolName string `json:"tool_name"`
	// Args 原样透传给端侧；缺省或 null 都按「无参数」处理。
	Args json.RawMessage `json:"args"`
	// DeviceID 空 = 由派发器自动挑选在线设备。
	DeviceID string `json:"device_id"`
	// TaskID / ToolEventID 互为兜底，二者必须一致（I-1）。
	TaskID      string `json:"task_id"`
	ToolEventID string `json:"tool_event_id"`
	RunID       string `json:"run_id"`
	// TimeoutS 0 = 用派发器默认 TaskTTL；>maxDeviceTaskTimeoutS 时按上限截断。
	TimeoutS int `json:"timeout_s"`
}

// deviceTaskResp 派发终态响应（200）。
type deviceTaskResp struct {
	TaskID   string                `json:"task_id"`
	DeviceID string                `json:"device_id"`
	Status   model.ToolEventStatus `json:"status"`
	Result   json.RawMessage       `json:"result"`
	Error    string                `json:"error"`
	// SourceTrust 只从 TaskResult.SourceTrust 透出（I-2）。
	SourceTrust model.TrustLevel `json:"source_trust"`
	// Degraded 恒为 false —— 为 true 时不返回 200（I-3）。
	Degraded bool `json:"degraded"`
}

// deviceTasks 单次设备任务派发（调试/联调用）。
func (h *handlers) deviceTasks(w http.ResponseWriter, r *http.Request) {
	// ① fail-closed：装配缺失（设备域整个没接上）→ 503，与 Devices / DeviceState 口径一致。
	//
	// 与 ToolRisk 的 nil 处理刻意不同：那是「能力缺失」（工具注册表没注入，仍可派发，
	// 只是分不清风险 → 保守按 danger 判定），把两者混为一谈会掩盖真实装配问题。
	if h.d.DeviceTask == nil || h.d.ApprovalGate == nil {
		writeError(w, r, apperr.New(apperr.CodeDeviceDisabled, "设备任务派发功能未配置"))
		return
	}

	var req deviceTaskReq
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	if strings.TrimSpace(req.ToolName) == "" {
		writeError(w, r, apperr.New(apperr.CodeInvalidArgument, "tool_name 不能为空"))
		return
	}

	taskID, err := resolveDebugTaskID(req.TaskID, req.ToolEventID)
	if err != nil {
		writeError(w, r, err)
		return
	}

	// ② 审批同步判定（🔴 绝不阻塞）：固定 ModeConfirm = 只放行只读工具。
	//
	// 不读配置里的 access_mode：调试端点不提供「完全访问」入口，这是刻意的安全边界。
	risk, ok := model.RiskDanger, false
	if h.d.ToolRisk != nil {
		risk, ok = h.d.ToolRisk(req.ToolName)
	}
	if !ok {
		// 未知工具（含 ToolRisk 未装配）→ 保守按最高风险，交给闸门拒绝。
		risk = model.RiskDanger
	}
	verdict := h.d.ApprovalGate.Evaluate(approval.Request{
		ToolName:   req.ToolName,
		Risk:       risk,
		ArgsJSON:   string(req.Args),
		AccessMode: approval.ModeConfirm,
		Rules:      nil, // 调试端点不吃会话级「本会话允许」规则：那会把安全边界漂移成隐式放行
		// 服务端本地发起，不属于任何执行端设备（对齐 approval.Request 注释语义）。
		RequestedByDevice: "",
	})
	if verdict.NeedApproval {
		// 🔴 这里**绝不** Register / RegisterWithDevice / Await。
		writeError(w, r, apperr.New(apperr.CodeDeviceApprovalRequired,
			"该工具需要人工审批，调试端点不予派发（仅支持只读工具）；原因：%s", verdict.Reason))
		return
	}

	// ③ 派发。
	res, derr := h.d.DeviceTask.Dispatch(r.Context(), device.TaskRequest{
		TaskID:      taskID,
		RunID:       req.RunID,
		ToolEventID: taskID, // I-1：两者恒等（已在 resolveDebugTaskID 归一）
		ToolName:    req.ToolName,
		Args:        req.Args,
		DeviceID:    req.DeviceID,
		Timeout:     debugTaskTimeout(req.TimeoutS),
	})
	if derr != nil {
		switch {
		case errors.Is(derr, device.ErrTaskInFlight):
			writeError(w, r, apperr.New(apperr.CodeDeviceTaskInFlight,
				"同一 task_id 正在执行中，请等待终态或更换 task_id"))
		case errors.Is(derr, device.ErrDeviceUnavailable):
			writeError(w, r, apperr.New(apperr.CodeDeviceNoOnlineDevice,
				"当前没有可用的在线执行设备"))
		default:
			writeError(w, r, apperr.New(apperr.CodeDeviceDispatchFailed,
				"设备任务派发失败：%v", derr))
		}
		return
	}

	// ④ I-3：降级必须显式 5xx（**绝不** 200）。
	//
	// 这是调试端点专用语义，与产品侧「端侧不可用静默降级 executor=server 不报错」刻意不同：
	// 调试端点若静默返回 200，Agent 会误以为端侧真的执行了，掩盖「端侧根本没连上」的事实。
	if res.Degraded {
		writeError(w, r, apperr.New(apperr.CodeDeviceNoOnlineDevice,
			"端侧不可用，任务已降级未执行（调试端点显式失败，不静默降级）"))
		return
	}

	writeJSON(w, http.StatusOK, deviceTaskResp{
		TaskID:      res.TaskID,
		DeviceID:    res.DeviceID,
		Status:      res.Status,
		Result:      res.Result,
		Error:       res.Error,
		SourceTrust: res.SourceTrust,
		Degraded:    res.Degraded,
	})
}

// resolveDebugTaskID 归一 task_id / tool_event_id（I-1）。
//
// 对齐 device.TaskRequest.normalized() 的互补语义，但**额外**在两者都非空且不等时硬失败：
// 派发器的 normalized 只做兜底，不判断冲突；调试端点必须让调用方知道自己传错了，
// 否则端侧幂等键与服务端认知会悄悄错位（重复执行 / 找不到结果）。
func resolveDebugTaskID(taskID, toolEventID string) (string, error) {
	taskID = strings.TrimSpace(taskID)
	toolEventID = strings.TrimSpace(toolEventID)
	switch {
	case taskID != "" && toolEventID != "":
		if taskID != toolEventID {
			return "", apperr.New(apperr.CodeInvalidArgument,
				"task_id 与 tool_event_id 必须一致（前者=%q，后者=%q）；二者互为兜底，只传其一即可",
				taskID, toolEventID)
		}
		return taskID, nil
	case taskID != "":
		return taskID, nil
	case toolEventID != "":
		return toolEventID, nil
	}
	// 两者都空 → 服务端生成调试前缀 ID，便于在日志中与产品侧 tx_ 流量区分。
	return newDebugTaskID(), nil
}

// newDebugTaskID 生成 dbg_ + 16 字节随机十六进制。
func newDebugTaskID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 随机失败时退化为时间戳（仅用于调试标识，不承担安全语义）。
		return fmt.Sprintf("%s%d", debugTaskIDPrefix, time.Now().UnixNano())
	}
	return debugTaskIDPrefix + hex.EncodeToString(b[:])
}

// debugTaskTimeout 把秒转换为 Duration，并施加上限。
//
// 0 = 交给派发器默认 TaskTTL；负数按 0 处理（不让调用方无意间得到「立即超时」）。
func debugTaskTimeout(sec int) time.Duration {
	if sec <= 0 {
		return 0
	}
	if sec > maxDeviceTaskTimeoutS {
		sec = maxDeviceTaskTimeoutS
	}
	return time.Duration(sec) * time.Second
}
