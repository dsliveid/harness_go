package tools

import (
	"context"
	"errors"
	"testing"

	"harness-go/internal/agent"
)

// ============ 会话工作区根下发（阶段 C，2026-12）============
//
// 本文件锁死「端侧派发时会带上去哪兜底扫描的根」这件事：
//   - 有根 → DeviceTask.WorkspaceRoot 被填上（端侧据此做 glob/grep 默认基准）；
//   - 未注入解析器 → 空串，且**不影响派发**（旧部署形态行为逐字不变）；
//   - 解析出错 → 空串，但**绝不阻断工具调用**（失败即关闭，不等于失败即报错）。

// fakeWorkspaceRootResolver 可控返回的 WorkspaceRootResolver 假实现。
type fakeWorkspaceRootResolver struct {
	root string
	err  error
	// calls 记录被查询的 sessionID，用于验证「sessionID 空则不查」。
	calls []string
}

func (f *fakeWorkspaceRootResolver) ResolveWorkspaceRoot(_ context.Context, sessionID string) (string, error) {
	f.calls = append(f.calls, sessionID)
	return f.root, f.err
}

// ① 有会话根 → DeviceTask.WorkspaceRoot 原样注入（端侧才有默认扫描基准）。
func TestTryDeviceInjectsWorkspaceRoot(t *testing.T) {
	exec := &recordingExecutor{online: 1}
	r := &Runner{}
	r.SetDeviceExecutor(exec)
	r.WithWorkspaceRoots(&fakeWorkspaceRootResolver{root: `D:\WorkSpace\Other\harness_go`})

	if _, ok := r.tryDevice(context.Background(), deviceSpec(), agent.ToolRunRequest{
		SessionID: "s-1", RunID: "run-1", ToolEventID: "ev-wr-1", ToolName: "write_file", ArgsJSON: `{}`,
	}); !ok {
		t.Fatal("端侧在线时应派发成功")
	}
	if len(exec.tasks) != 1 {
		t.Fatalf("应派发 1 次，实际 %d", len(exec.tasks))
	}
	if got := exec.tasks[0].WorkspaceRoot; got != `D:\WorkSpace\Other\harness_go` {
		t.Fatalf("WorkspaceRoot 应被注入 %q，得到 %q", `D:\WorkSpace\Other\harness_go`, got)
	}
}

// ② 未注入解析器 → 空串且派发照常发生（纯增量，不影响既有行为）。
func TestTryDeviceWithoutWorkspaceRootResolverStillDispatches(t *testing.T) {
	exec := &recordingExecutor{online: 1}
	r := &Runner{}
	r.SetDeviceExecutor(exec)

	if _, ok := r.tryDevice(context.Background(), deviceSpec(), agent.ToolRunRequest{
		SessionID: "s-1", RunID: "run-1", ToolEventID: "ev-wr-2", ToolName: "write_file", ArgsJSON: `{}`,
	}); !ok {
		t.Fatal("未注入解析器不应影响派发")
	}
	if len(exec.tasks) != 1 || exec.tasks[0].WorkspaceRoot != "" {
		t.Fatalf("未注入时应下发空 WorkspaceRoot，实际 %+v", exec.tasks)
	}
}

// ③ 解析出错 → 空串不下发，但工具调用成功返回（绝不阻断）。
func TestTryDeviceWorkspaceRootErrorDoesNotBlock(t *testing.T) {
	exec := &recordingExecutor{online: 1}
	r := &Runner{}
	r.SetDeviceExecutor(exec)
	r.WithWorkspaceRoots(&fakeWorkspaceRootResolver{err: errors.New("形状不合法")})

	if _, ok := r.tryDevice(context.Background(), deviceSpec(), agent.ToolRunRequest{
		SessionID: "s-1", RunID: "run-1", ToolEventID: "ev-wr-3", ToolName: "write_file", ArgsJSON: `{}`,
	}); !ok {
		t.Fatal("解析失败不得阻断派发")
	}
	if got := exec.tasks[0].WorkspaceRoot; got != "" {
		t.Fatalf("解析失败时应下发空串（失败即关闭），得到 %q", got)
	}
}

// ④ sessionID 为空 → 不查解析器（省一次库查询，且无会话就无根）。
func TestSessionWorkspaceRootSkipsEmptySessionID(t *testing.T) {
	f := &fakeWorkspaceRootResolver{root: "/tmp/x"}
	r := &Runner{}
	r.WithWorkspaceRoots(f)
	if got := r.sessionWorkspaceRoot(context.Background(), "   "); got != "" {
		t.Fatalf("空 sessionID 应返回空串，得到 %q", got)
	}
	if len(f.calls) != 0 {
		t.Fatalf("空 sessionID 不应触发解析调用，实际调用 %d 次", len(f.calls))
	}
}

// ⑤ 无在线设备时**不解析**（Online() 闸先挡住，避免无谓查询）。
func TestTryDeviceSkipsWorkspaceRootResolveWhenNoDevice(t *testing.T) {
	exec := &recordingExecutor{online: 0}
	f := &fakeWorkspaceRootResolver{root: "/tmp/x"}
	r := &Runner{}
	r.SetDeviceExecutor(exec)
	r.WithWorkspaceRoots(f)

	if _, ok := r.tryDevice(context.Background(), deviceSpec(), agent.ToolRunRequest{
		SessionID: "s-1", RunID: "run-1", ToolEventID: "ev-wr-4", ToolName: "write_file", ArgsJSON: `{}`,
	}); ok {
		t.Fatal("无在线设备时应降级（ok=false）")
	}
	if len(f.calls) != 0 {
		t.Fatalf("无在线设备时不应解析工作区根，实际调用 %d 次", len(f.calls))
	}
}

// ⑥ runOnDevice（显式设备路径）同样注入，且不可用时不降级（D7 铁律不变）。
func TestRunOnDeviceInjectsWorkspaceRoot(t *testing.T) {
	exec := &recordingExecutor{res: DeviceTaskResult{Status: "ok", DeviceID: "dev-a"}}
	r := &Runner{}
	r.SetDeviceExecutor(exec)
	r.WithWorkspaceRoots(&fakeWorkspaceRootResolver{root: "/home/bob/proj"})

	if _, ok := r.runOnDevice(context.Background(), deviceSpec(), agent.ToolRunRequest{
		SessionID: "s-1", RunID: "run-1", ToolEventID: "ev-wr-5", ToolName: "write_file", ArgsJSON: `{}`,
	}, "dev-a"); !ok {
		t.Fatal("显式设备路径必须返回 ok=true")
	}
	if got := exec.tasks[0].WorkspaceRoot; got != "/home/bob/proj" {
		t.Fatalf("runOnDevice 应注入 WorkspaceRoot，得到 %q", got)
	}
	if exec.tasks[0].DeviceID != "dev-a" {
		t.Fatalf("D7：DeviceID 必须原样透传，得到 %q", exec.tasks[0].DeviceID)
	}
}
