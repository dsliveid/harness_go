// Package llm 定义模型调用端口（Provider / Stream / Chunk）与错误模型。
//
// 设计约束（docs/架构设计文档.md §2.3）：
//   - 端口在使用方（agent）以窄接口使用，本包只提供通用定义与适配器
//   - 适配器不得感知 Run/会话/审批等业务概念，只做「请求 → 流式增量」的翻译
//   - 所有错误都要能被上层判定「可重试 / 不可重试」
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Role 消息角色（与 provider 协议对齐的最小集合）。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Message 一条对话消息。
type Message struct {
	Role       Role
	Content    string     // 纯文本正文（Parts 为空时即唯一的 content）
	Name       string     // tool 消息对应的工具名（部分协议需要）
	ToolCalls  []ToolCall // assistant 发起的工具调用
	ToolCallID string     // tool 消息对应的调用 ID
	// Parts 多模态内容片段（**可选**，零值 nil 表示纯文本消息）。
	//
	// 为什么必须在这一层加：OpenAI 兼容协议里 `content` 既可以是字符串，也可以是
	// `[{type:"text"},{type:"image_url",image_url:{url:"data:..."}}]` 数组。
	// 改造前 Message 只有 string Content，图片字节永远无法进入模型上下文，
	// 表现为「用户发了截图，模型答非所问」（附件子系统落地但视觉通道断链）。
	//
	// 铁律：Parts 为空时适配器必须输出**与旧实现逐字节一致**的字符串 content，
	// 保证所有既有调用点（纯文本对话/工具回灌）零回归。
	Parts []ContentPart
	// AttachmentIDs 该消息引用到的附件内容寻址 ID（sha256 列表，**纯 ID 语义**）。
	//
	// 为什么放在这里：历史消息的附件元信息落在会话库 attachments_json 列里，
	// 上层（agent）把 model.Message 转成 llm.Message 时会丢失它，导致「跨轮补看
	// 上一轮图片」无处取证。这里只承载 ID，由上层按需把字节转成 Parts；
	// 适配器序列化时**完全不感知**该字段（不属于协议字段）。
	AttachmentIDs []string
}

// ContentPart 多模态内容片段（text / image）。
//
// 设计取舍：这里刻意**不**暴露 data URL 字符串，只带图片原始字节 + MIME，
// 由适配器在序列化时编码成 `data:<mime>;base64,<...>`（协议形态属于适配器职责，
// 上层不需要懂 base64，也不会在上下文里长期持有多份大字符串副本）。
type ContentPart struct {
	// Type 片段类型：ContentPartText | ContentPartImage。
	Type string
	// Text 文本片段正文（Type=ContentPartText 时有效）。
	Text string
	// Image 图片原始字节（Type=ContentPartImage 时有效）。
	Image []byte
	// MIME 图片媒体类型（如 image/png）。空时上层应自行嗅探，适配器不猜。
	MIME string
}

const (
	// ContentPartText 文本片段。
	ContentPartText = "text"
	// ContentPartImage 图片片段（OpenAI 兼容协议里以 image_url + data URL 表达）。
	ContentPartImage = "image"
)

// ToolCall 模型发起的工具调用（完整形态）。
type ToolCall struct {
	ID        string
	Name      string
	Arguments json.RawMessage
}

// ToolSpec 工具定义（仅传 name/description/schema，与 pkg/toolapi.Spec 解耦）。
type ToolSpec struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// ChatRequest 一次模型调用请求。
type ChatRequest struct {
	Model       string
	System      string // 独立 system（适配器负责按协议摆放）
	Messages    []Message
	Tools       []ToolSpec
	Temperature *float64
	MaxTokens   int
	Stream      bool
	// SessionID 服务会话 ID（会话路由 ID，逐请求携带）。
	//
	// 与适配器实例级 SessionID（OpenAICompatConfig.SessionID）的关系：
	//   - 非空 → **以它为准**发出 x-opencode-session / x-session-id；
	//   - 空   → 回落实例级值（适配器构造时随机生成，兼容既有调用方）。
	//
	// 为什么必须是「请求级」：provider 按厂商+模型缓存复用，实例级 ID 会让
	// 同一厂商下的**所有会话共用一个路由键**，据此做缓存亲和/路由的网关
	// （opencode zen 等）就无法把不同会话区分到各自节点，前缀缓存命中率归零。
	// 对齐桌面端 llm.rs：每次 Agent 请求都透传真实会话 ID。
	SessionID string
	// ExtraBody 允许透传厂商特有字段（如 reasoning_effort）
	ExtraBody map[string]any
}

// Usage 用量（真实值来自响应；估算值由上层标记 Estimated）。
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	CachedTokens     int
	Estimated        bool
}

// ToolCallDelta 工具调用的流式增量（arguments 会分多片到达）。
type ToolCallDelta struct {
	Index          int
	ID             string
	Name           string
	ArgumentsDelta string
}

// Chunk 流式增量。
type Chunk struct {
	Delta        string         // 正文增量
	Reasoning    string         // 思考过程增量（部分模型支持）
	ToolCall     *ToolCallDelta // 工具调用增量
	FinishReason string         // 结束时非空：stop | tool_calls | length | content_filter
	Usage        *Usage         // 仅最后一个 chunk（stream_options.include_usage）
}

// Stream 流式读取端口。Recv 返回 io.EOF 表示正常结束。
type Stream interface {
	Recv() (Chunk, error)
	Close() error
}

// Provider 模型厂商端口。
type Provider interface {
	// Name 适配器名（日志与 provider 记录用）
	Name() string
	// ChatStream 发起流式调用。返回错误时保证未产生任何增量。
	ChatStream(ctx context.Context, req ChatRequest) (Stream, error)
}

// ErrKind 错误分类（决定上层是否重试）。
type ErrKind string

const (
	ErrKindRateLimited    ErrKind = "rate_limited" // 429：可重试
	ErrKindServerError    ErrKind = "server_error" // 5xx：可重试
	ErrKindNetwork        ErrKind = "network"      // 连接/读写失败：可重试
	ErrKindAuth           ErrKind = "auth"         // 401/403：不可重试
	ErrKindBadRequest     ErrKind = "bad_request"  // 400：不可重试
	ErrKindTimeout        ErrKind = "timeout"      // 超时：可重试
	ErrKindFirstToken     ErrKind = "first_token_too_slow"
	ErrKindContextCancel  ErrKind = "context_canceled"
	ErrKindInvalidPayload ErrKind = "invalid_payload" // 响应无法解析：不可重试
)

// Error 模型调用错误。
type Error struct {
	Kind       ErrKind
	StatusCode int
	Message    string
	RetryAfter int // 秒（来自 Retry-After 头，0 表示未知）
	// UpstreamBody 上游原始响应报文（已截断，仅用于诊断）。
	//
	// 为什么单独留一个字段而不只拼进 Message：Message 会透传到前端 error_message
	// 与 runs 表投影，必须是稳定的人话；原始报文可能含 HTML 错误页/超长 JSON，
	// 只应进结构化日志与审计副本。字段留空表示上游未返回可读报文。
	UpstreamBody string
	cause        error
}

// Error 实现 error 接口。
func (e *Error) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("llm: %s (status=%d): %s", e.Kind, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("llm: %s: %s", e.Kind, e.Message)
}

// Unwrap 保留底层原因。
func (e *Error) Unwrap() error { return e.cause }

// detailMaxRunes 底层原因在排障文案里的最大长度。
//
// `cause` 来自 `bufio.Scanner` / `net` 层，正常情况下只有几十字节（`unexpected EOF`、
// `connection reset by peer`、`token too long`）。设上限只为防御异常实现塞入超长文本，
// 不是为了裁剪正常原因 —— 裁掉就等于又回到「看不出为什么」。
const detailMaxRunes = 300

// Detail 返回**面向排障**的文案：稳定人话前缀 + 底层原因。
//
// ## 为什么必须单独留一个方法，而不直接改 Message
//
// `Message` 会透传到前端 `error_message` 与 `runs` 表投影，必须是稳定的人话
// （见本结构体 `UpstreamBody` 字段的注释）。但底层原因是网络/解析层的短诊断，
// 与「原始响应报文」性质不同：前者几十字节且高度可读，后者可能是 HTML 错误页。
//
// ## 不带上 cause 的后果（2026-12 实测）
//
// SSE 流中断时 `scanner.Err()` 的真实原因被 `WrapError` 存进 `cause`，而调用链
// 只取 `Message` → 用户与模型都只看到「读取流失败」，无法区分：
//   - 上游断连（`unexpected EOF`）→ 重试即可
//   - 单行超 1MB（`token too long`）→ 要改读取上限，重试无用
//   - 中间设备掐断长静默连接（`connection reset by peer`）→ 要调 keepalive
//
// 无 cause 时退回 Message，保证既有断言与前端文案零变化。
func (e *Error) Detail() string {
	if e == nil {
		return ""
	}
	if e.cause == nil {
		return e.Message
	}
	cause := strings.TrimSpace(e.cause.Error())
	if cause == "" {
		return e.Message
	}
	// 去重：有些底层错误本身就是同一个句子的包装（`... : 读取流失败`），
	// 重复拼接会让文案变成「读取流失败（读取流失败）」。
	if cause == e.Message || strings.Contains(e.Message, cause) {
		return e.Message
	}
	if r := []rune(cause); len(r) > detailMaxRunes {
		cause = string(r[:detailMaxRunes]) + "…"
	}
	if e.Message == "" {
		return cause
	}
	return e.Message + "（" + cause + "）"
}

// Retryable 是否值得重试。
func (e *Error) Retryable() bool {
	switch e.Kind {
	case ErrKindRateLimited, ErrKindServerError, ErrKindNetwork, ErrKindTimeout, ErrKindFirstToken:
		return true
	}
	return false
}

// NewError 构造错误。
func NewError(kind ErrKind, status int, format string, args ...any) *Error {
	return &Error{Kind: kind, StatusCode: status, Message: fmt.Sprintf(format, args...)}
}

// WrapError 构造错误并保留底层原因。
func WrapError(cause error, kind ErrKind, status int, format string, args ...any) *Error {
	return &Error{Kind: kind, StatusCode: status, Message: fmt.Sprintf(format, args...), cause: cause}
}

// AsError 把任意 error 归一为 *Error（未知归为 network，保守可重试）。
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var le *Error
	if errors.As(err, &le) {
		return le
	}
	if errors.Is(err, context.Canceled) {
		return WrapError(err, ErrKindContextCancel, 0, "调用被取消")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return WrapError(err, ErrKindTimeout, 0, "调用超时")
	}
	return WrapError(err, ErrKindNetwork, 0, "模型调用失败")
}

// IsRetryable 便捷判定。
func IsRetryable(err error) bool {
	le := AsError(err)
	return le != nil && le.Retryable()
}

// EOF 便于调用方判断流结束。
var EOF = io.EOF
