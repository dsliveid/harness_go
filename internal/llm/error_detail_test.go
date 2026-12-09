package llm

// `Error.Detail()` 契约（2026-12 实测事故回归）。
//
// ## 背景
//
// SSE 流中断时 errMsg 只有「读取流失败」——因为调用链只取 `Message`，
// 而 `WrapError` 存进 `cause` 的真实原因（`unexpected EOF` / `token too long` /
// `connection reset by peer`）被静默丢弃。这三类的处置方式完全不同：
//
//	unexpected EOF            → 重试即可
//	token too long            → 要改读取上限，重试无用
//	connection reset by peer  → 要调 keepalive / 中间设备
//
// `Detail()` 的职责就是把 cause 补回**排障文案**，同时不污染 `Message`
// （后者会直接投影到前端 error_message 与 runs 表）。

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// 有 cause 时，Detail 必须同时含稳定人话前缀与底层原因。
func TestDetailIncludesCause(t *testing.T) {
	e := WrapError(io.ErrUnexpectedEOF, ErrKindNetwork, 0, "读取流失败")

	if got, want := e.Message, "读取流失败"; got != want {
		t.Fatalf("Message 必须保持纯净人话（会投影到前端），得到 %q，期望 %q", got, want)
	}
	detail := e.Detail()
	if !strings.Contains(detail, "读取流失败") {
		t.Fatalf("Detail 必须保留人话前缀，得到 %q", detail)
	}
	if !strings.Contains(detail, io.ErrUnexpectedEOF.Error()) {
		t.Fatalf("Detail 必须含底层原因 %q，得到 %q", io.ErrUnexpectedEOF.Error(), detail)
	}
	if !strings.Contains(detail, "（") || !strings.Contains(detail, "）") {
		t.Fatalf("底层原因应以全角括号包裹，得到 %q", detail)
	}
}

// 无 cause 时退回 Message，保证既有文案与断言零变化。
func TestDetailFallsBackToMessageWithoutCause(t *testing.T) {
	e := NewError(ErrKindRateLimited, 429, "请求过于频繁")
	if got := e.Detail(); got != "请求过于频繁" {
		t.Fatalf("无 cause 应原样返回 Message，得到 %q", got)
	}
}

// nil 接收者返回空串（调用方可能是 `var e *Error` 的零值路径）。
func TestDetailOnNilReceiver(t *testing.T) {
	var e *Error
	if got := e.Detail(); got != "" {
		t.Fatalf("nil 接收者应返回空串，得到 %q", got)
	}
}

// cause 与 Message 重复时不得拼成「读取流失败（读取流失败）」。
//
// 有些包装层会把同一个句子再包一次，机械拼接会产生明显愚蠢的文案。
func TestDetailDeduplicatesIdenticalCause(t *testing.T) {
	e := WrapError(errors.New("读取流失败"), ErrKindNetwork, 0, "读取流失败")
	if got := e.Detail(); got != "读取流失败" {
		t.Fatalf("重复 cause 应去重，得到 %q", got)
	}
}

// 超长 cause 必须截断（防御异常实现塞入大段文本），但正常长度不得被裁。
func TestDetailTruncatesOverlongCause(t *testing.T) {
	// 正常规模（几十字节）必须完整保留 —— 裁掉就等于又回到「看不出为什么」。
	short := errors.New("connection reset by peer")
	if got := WrapError(short, ErrKindNetwork, 0, "读取流失败").Detail(); !strings.Contains(got, short.Error()) {
		t.Fatalf("正常长度的 cause 必须完整保留，得到 %q", got)
	}

	// 超长（4KB）必须被截断到 detailMaxRunes 附近，且带省略号。
	long := errors.New(strings.Repeat("x", 4096))
	got := WrapError(long, ErrKindNetwork, 0, "读取流失败").Detail()
	if len([]rune(got)) > detailMaxRunes+len("读取流失败（）")+8 {
		t.Fatalf("超长 cause 应被截断，实际长度 %d", len([]rune(got)))
	}
	if !strings.Contains(got, "…") {
		t.Fatalf("截断后应带省略号，得到 %q", got)
	}
}

// Message 为空时应只返回 cause（不产生「（）」这种空壳）。
func TestDetailWithEmptyMessage(t *testing.T) {
	e := WrapError(fmt.Errorf("boom"), ErrKindNetwork, 0, "")
	if got := e.Detail(); got != "boom" {
		t.Fatalf("空 Message 应只返回 cause，得到 %q", got)
	}
}
