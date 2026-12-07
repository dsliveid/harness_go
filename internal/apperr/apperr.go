// Package apperr 定义统一错误模型：错误码 + 可读消息 + trace_id + HTTP 状态映射。
//
// 设计约束（见 docs/架构设计文档.md §10.1）：
//   - 对外只暴露稳定的字符串错误码（前端与外部接入方据此分支），不暴露内部错误链
//   - 内部原因通过 Unwrap 保留，仅供日志与排障
//   - 所有 HTTP 错误响应体统一为 {"error":{code,message,trace_id,details}}
package apperr

import (
	"errors"
	"fmt"
	"net/http"
)

// Code 稳定错误码（对外契约的一部分，禁止随意改名）。
type Code string

// 通用
const (
	CodeInternal        Code = "internal"
	CodeInvalidArgument Code = "invalid_argument"
	CodeNotFound        Code = "not_found"
	CodeConflict        Code = "conflict"
	CodeRateLimited     Code = "rate_limited"
	CodeUnauthorized    Code = "unauthorized"
	CodeForbidden       Code = "forbidden"
	CodeUnavailable     Code = "unavailable"
)

// 认证与免登（docs/开发实施计划.md 附录 A）
const (
	CodeAuthInvalidCredentials Code = "auth.invalid_credentials"
	CodeAuthSSODisabled        Code = "auth.sso.disabled"
	CodeAuthRateLimited        Code = "auth.rate_limited"
	CodeAuthSignExpired        Code = "auth.sign_expired"
	CodeAuthSessionExpired     Code = "auth.session_expired"
	CodeAuthPasswordPolicy     Code = "auth.password_policy"
)

// 存储（docs/数据存储方案.md）
const (
	CodeStorageBlobTooLarge      Code = "storage.blob_too_large"
	CodeStorageCrossDevice       Code = "storage.cross_device"
	CodeStorageMigrationFailed   Code = "storage.migration_failed"
	CodeStorageIntegrityFailed   Code = "storage.integrity_failed"
	CodeStorageSessionPoolClosed Code = "storage.session_pool_closed"
)

// 会话与运行
const (
	CodeSessionNotFound    Code = "session.not_found"
	CodeRunNotFound        Code = "run.not_found"
	CodeRunStateConflict   Code = "run.state_conflict"
	CodeRunInterrupted     Code = "run.interrupted"
	CodeRunConcurrencyFull Code = "run.concurrency_full"
	// CodeRunSessionMismatch 引导的 Run 不属于 URL 指定的会话（客户端串台）。
	//
	// 为什么必须拒绝而不是静默写库：前端 useChat 的 currentRunId 是模块级单例，
	// 切会话不重置 —— 「A 会话 Run 进行中 → 新建 B 会话发消息」会把引导 POST 到
	// /sessions/{B}/runs/{A的run}/guidance。旧实现放行后会用 B 的会话库 Append 这条
	// user 消息：B 库里出现一条 run_id 属于 A 的孤儿消息（runs 表为空、永无回复），
	// 同时该内容被 A 的引擎回灌进历史尾部污染前缀缓存。故此处**必须在 Append 之前拦下**。
	// 注意：字面量沿用交接书指定的 agent.run_session_mismatch（与相邻 run.* 族
	// 略有出入，但三端契约以此串为准，不可自行改名）。
	CodeRunSessionMismatch Code = "agent.run_session_mismatch"
)

// 工具与插件
const (
	CodeToolNotFound    Code = "tool.not_found"
	CodeToolDenied      Code = "tool.denied"
	CodeToolTimeout     Code = "tool.timeout"
	CodeToolBadArgs     Code = "tool.bad_args"
	CodeToolUnavailable Code = "tool.unavailable"
	CodePluginDegraded  Code = "plugin.degraded"
)

// 审批（B-3：审批决策端点 / C-7：跨端仲裁）
const (
	CodeApprovalNotFound      Code = "approval.not_found"
	CodeApprovalAlreadyDecide Code = "approval.already_decided"
	// CodeApprovalDeviceMismatch 审批绑定了执行端设备，决策方不是该设备（strict 模式）
	CodeApprovalDeviceMismatch Code = "approval.device_mismatch"
)

// 文件系统（工作区宿主目录列举，docs/工作区宿主与目录选择对接约定.md）
//
// 语义约定：这些端点**只读列举目录**，绝不读文件内容；host 决定由谁列举
// （server = 服务端本地，device:<id> = 经由设备通道转发）。
const (
	// CodeFSPathDenied 路径越界或非法（穿越防护 / 不在根白名单内）
	CodeFSPathDenied Code = "fs.path_denied"
	// CodeFSPathNotFound 路径不存在，或存在但不是目录
	CodeFSPathNotFound Code = "fs.path_not_found"
	// CodeFSHostOffline 目标宿主不在线（仅在显式指定 host 时出现，绝不静默换机）
	CodeFSHostOffline Code = "fs.host_offline"
	// CodeFSHostUnsupported 宿主不具备目录列举能力（未申报 workspace.list）
	CodeFSHostUnsupported Code = "fs.host_unsupported"
	// CodeFSHostTimeout 端侧列举超时
	CodeFSHostTimeout Code = "fs.host_timeout"
	// CodeFSInvokeCancelled 工作区能力调用被主动中断（用户取消 / 设备离线自动中断）。
	//
	// 🚨 必须与 CodeFSHostTimeout 严格区分，二者语义相反：
	//   - fs.host_timeout：设备**太慢**，稍后重试可能成功 → 前端给出「重试一次」；
	//   - fs.invoke_cancelled：这次调用**已确定不做**（对话被取消、设备已离线，
	//     或 R3 设备离线自动中断），重试必然再次失败 → **绝不能**给重试入口。
	//
	// 历史缺陷（2026-12 实测，勿回退）：WorkspaceProxy 的 `<-ctx.Done()` 分支曾把二者
	// 都归到 CodeFSHostTimeout，于是设备掉线时 `todo` 报「fs.host_timeout: 请稍后重试」，
	// 前端据此渲染重试按钮，诱导用户对着一个必然失败的请求反复点击。
	CodeFSInvokeCancelled Code = "fs.invoke_cancelled"
)

// 设备与多端协同（阶段 C / 多端协同 HALO M5）
const (
	// CodeDevicePairCodeInvalid 配对码不存在 / 已消费 / 已过期（三者统一，防枚举）
	CodeDevicePairCodeInvalid Code = "device.pair_code_invalid"
	// CodeDeviceNotFound 设备不存在
	CodeDeviceNotFound Code = "device.not_found"
	// CodeDeviceRevoked 设备已吊销（令牌立即失效）
	CodeDeviceRevoked Code = "device.revoked"
	// CodeDeviceProtocolMismatch 端侧协议版本不兼容（支持 N / N-1）
	CodeDeviceProtocolMismatch Code = "device.protocol_mismatch"
	// CodeDeviceDisabled 设备域被配置关闭
	CodeDeviceDisabled Code = "device.disabled"
	// CodeDeviceOwnerUnknown 设备归属账号未知（0011 迁移之前配对的历史设备）。
	//
	// 语义：设备本身有效（令牌没过期、没被吊销），但服务端不知道它属于哪个账号，
	// 因此**无法**为它签发用户会话。端侧正确处理是引导用户重新配对，
	// 而不是让他去登录页输密码 —— 密码登进来的是"人"，而这里缺的是"机器属于谁"。
	//
	// 刻意与 CodeDeviceNotFound / CodeDeviceRevoked 区分：那两者要用户解绑重来，
	// 这一条只需重新配对（设备令牌还在，但归属要重新授权）。
	CodeDeviceOwnerUnknown Code = "device.owner_unknown"
	// CodeDeviceOffline 归属设备离线，无法发起对话（R2 对话准入物理拦截）。
	//
	// 语义：会话绑定的工作空间所归属的设备此刻不在线（WS 无有效连接）。
	// 与 fs.host_offline 的区别：那条是「列举目录时宿主离线」的读操作错误，
	// 本条是「发起 Run 被拒」的写操作错误——前者降级为明确报错，后者**整个对话不可发起**。
	//
	// 前端应据此提示「设备已离线，请先让设备上线」，而非笼统的通用错误。
	// 对照：服务端内置空间（ws-server）恒在线，永不返回本错误。
	CodeDeviceOffline Code = "device.offline"

	// —— 调试/联调派发端点（POST /api/v1/devices/tasks；docs/Agent自驱动联调CLI实施计划.md §3）——

	// CodeDeviceApprovalRequired 该工具在当前模式下必须人工审批，调试端点无法同步等待。
	//
	// 语义：调试端点固定使用 approval.ModeConfirm 做**同步**判定，只放行只读工具；
	// 写类/命令类/高危类一律 403 且**绝不登记待决审批、绝不阻塞**（否则调试 CLI 会挂 5 分钟）。
	// 需要写能力时走产品侧会话（有审批通道），不走本端点。
	CodeDeviceApprovalRequired Code = "device.approval_required"
	// CodeDeviceNoOnlineDevice 无可用在线执行设备（派发器 ErrDeviceUnavailable 或降级）。
	//
	// ⚠️ 调试端点专用语义：产品侧「端侧不可用静默降级 executor=server 不报错」是正确设计，
	// 但调试端点必须让 Agent 看见「端侧根本没连上」这一事实，故显式 503 而非 200。
	CodeDeviceNoOnlineDevice Code = "device.no_online_device"
	// CodeDeviceDispatchFailed 派发链路失败（端侧返回畸形终态 / 通道写失败等非预期错误）。
	CodeDeviceDispatchFailed Code = "device.dispatch_failed"
	// CodeDeviceTaskInFlight 同一 task_id 正在执行中（派发器幂等保护）。
	CodeDeviceTaskInFlight Code = "device.task_in_flight"
)

// Error 统一错误类型。
type Error struct {
	Code    Code
	Message string
	TraceID string
	Details map[string]any
	status  int
	cause   error
}

// Error 实现 error 接口，输出便于日志阅读的形式。
func (e *Error) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap 保留内部原因，仅供日志与 errors.Is/As 使用。
func (e *Error) Unwrap() error { return e.cause }

// New 构造一个错误。
func New(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), status: StatusFor(code)}
}

// Wrap 在保留内部原因的前提下构造错误。
func Wrap(cause error, code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), status: StatusFor(code), cause: cause}
}

// WithTrace 附加 trace_id（由中间件在写出响应前统一注入）。
func (e *Error) WithTrace(traceID string) *Error {
	e.TraceID = traceID
	return e
}

// WithDetails 附加结构化细节（仅放对用户有用的信息，禁放内部堆栈）。
func (e *Error) WithDetails(kv map[string]any) *Error {
	if e.Details == nil {
		e.Details = make(map[string]any, len(kv))
	}
	for k, v := range kv {
		e.Details[k] = v
	}
	return e
}

// WithStatus 覆盖默认 HTTP 状态码（少数场景需要，如 202 Accepted 语义）。
func (e *Error) WithStatus(status int) *Error {
	e.status = status
	return e
}

// Status 返回应使用的 HTTP 状态码。
func (e *Error) Status() int {
	if e.status != 0 {
		return e.status
	}
	return StatusFor(e.Code)
}

// Info 是响应体中 error 字段的结构。
type Info struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	TraceID string         `json:"trace_id,omitempty"`
	Details map[string]any `json:"details,omitempty"`
}

// Body 是统一错误响应体。
type Body struct {
	Error Info `json:"error"`
}

// Body 生成对外响应体（剥离内部原因）。
func (e *Error) Body() Body {
	return Body{Error: Info{Code: string(e.Code), Message: e.Message, TraceID: e.TraceID, Details: e.Details}}
}

// From 把任意 error 归一为 *Error。
// 未知错误统一归为 internal，且消息固定为通用文案（避免泄露内部细节）。
func From(err error) *Error {
	if err == nil {
		return nil
	}
	var ae *Error
	if errors.As(err, &ae) {
		return ae
	}
	return &Error{
		Code:    CodeInternal,
		Message: "服务内部错误，请携带 trace_id 反馈",
		status:  http.StatusInternalServerError,
		cause:   err,
	}
}

// StatusFor 错误码 → HTTP 状态码的默认映射。
func StatusFor(code Code) int {
	switch code {
	case CodeInvalidArgument, CodeToolBadArgs, CodeAuthPasswordPolicy, CodeFSPathDenied:
		return http.StatusBadRequest
	case CodeUnauthorized, CodeAuthInvalidCredentials, CodeAuthSignExpired,
		CodeAuthSessionExpired, CodeDevicePairCodeInvalid, CodeDeviceRevoked:
		return http.StatusUnauthorized
	case CodeForbidden, CodeAuthSSODisabled, CodeToolDenied, CodeApprovalDeviceMismatch,
		// 调试派发端点：需审批的工具在同步判定下无法放行（只读工具才允许走该端点）。
		CodeDeviceApprovalRequired:
		return http.StatusForbidden
	case CodeNotFound, CodeSessionNotFound, CodeRunNotFound, CodeToolNotFound,
		CodeApprovalNotFound, CodeDeviceNotFound, CodeFSPathNotFound:
		return http.StatusNotFound
	case CodeConflict, CodeRunStateConflict, CodeApprovalAlreadyDecide,
		CodeDeviceProtocolMismatch, CodeFSHostOffline, CodeFSHostUnsupported,
		// 调用被中断（取消/设备离线自动中断）：属「当前状态不满足」而非「设备太慢」，
		// 因此归 409 而**不是** 504 —— 504 会让前端按可重试处理（见 CodeFSInvokeCancelled 注释）。
		CodeFSInvokeCancelled,
		// 同一 task_id 在途：幂等冲突，调用方应换 ID 或等终态（409）。
		CodeDeviceTaskInFlight,
		// 设备离线拒发起对话：属「当前状态不满足」而非「没权限」，409 让前端提示用户恢复设备。
		CodeDeviceOffline,
		// 归属未知是"状态需要修正"而非"没权限"：端侧要据此提示重新配对。
		CodeDeviceOwnerUnknown,
		// Run 不属于该会话：客户端串台，必须拒绝而非静默写错库（409 由端侧触发
		// 「重置本地 Run 态 + 重新拉取会话」的自愈流程）。
		CodeRunSessionMismatch:
		return http.StatusConflict
	case CodeRateLimited, CodeAuthRateLimited:
		return http.StatusTooManyRequests
	case CodeFSHostTimeout:
		return http.StatusGatewayTimeout
	case CodeStorageBlobTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeUnavailable, CodeToolUnavailable, CodePluginDegraded,
		CodeStorageSessionPoolClosed, CodeRunConcurrencyFull, CodeDeviceDisabled,
		// 调试派发端点：无在线设备 / 降级（I-3：必须 5xx，绝不 200）。
		CodeDeviceNoOnlineDevice:
		return http.StatusServiceUnavailable
	// 调试派发端点：派发链路失败（端侧畸形终态 / 通道写失败）→ 502 Bad Gateway
	// （服务端本身正常，是它代理的下游执行端出了问题）。
	case CodeDeviceDispatchFailed:
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}
