package device

import (
	"context"
	"testing"

	"harness-go/internal/apperr"
)

// ============ 「调用被中断」与「设备超时」必须分档（2026-12 实测缺陷回归）============
//
// 缺陷形态：设备掉线 → main.go 调 runSvc.CancelByDevice → Run 的 ctx 被 cancel
// → WorkspaceProxy.Invoke 命中 `<-ctx.Done()` 分支。旧实现把该分支一律归为
// apperr.CodeFSHostTimeout，于是 `todo` 报「fs.host_timeout: 请稍后重试」。
//
// 后果：前端 isRetryableFsError 只认 fs.host_timeout 为可重试，于是渲染
// 「重试一次」按钮 —— 诱导用户对一个**已确定失败**的请求反复点击。
//
// 正确语义：DeadlineExceeded 才是超时（可重试）；Canceled 是「已中断」（不可重试）。

// TestWorkspaceProxyInvokeCtxCanceledIsNotTimeout 断言 ctx 取消**不得**被报成超时。
func TestWorkspaceProxyInvokeCtxCanceledIsNotTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// hub 为 nil 时 Invoke 会提前返回 host_unsupported，无法覆盖 ctx 分支。
	// 因此这里直接断言分档规则（与 Invoke 内部调用同一个 invokeCtxFailure）。
	code := invokeCtxFailureCode(ctx)
	if code == apperr.CodeFSHostTimeout {
		t.Fatalf("ctx 取消被误报为超时（原缺陷复发），实际 %s", code)
	}
	if code != apperr.CodeFSInvokeCancelled {
		t.Fatalf("ctx 取消应映射为 %s，得到 %s", apperr.CodeFSInvokeCancelled, code)
	}
}

// TestWorkspaceProxyInvokeCtxDeadlineIsTimeout 断言真超时仍保留可重试语义。
func TestWorkspaceProxyInvokeCtxDeadlineIsTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	<-ctx.Done() // 等 deadline 真正触发

	if got := invokeCtxFailureCode(ctx); got != apperr.CodeFSHostTimeout {
		t.Fatalf("deadline 应映射为 %s，得到 %s", apperr.CodeFSHostTimeout, got)
	}
}

// TestFSInvokeCancelledHTTPStatusIs409 错误码的 HTTP 映射必须落在 409 档，
// **绝不能**是 504 —— 504 会让前端按可重试处理，语义又绕回缺陷原状。
func TestFSInvokeCancelledHTTPStatusIs409(t *testing.T) {
	got := apperr.New(apperr.CodeFSInvokeCancelled, "x").Status()
	if got != 409 {
		t.Fatalf("fs.invoke_cancelled 的 HTTP 状态应为 409（不可重试语义），实际 %d", got)
	}
}
