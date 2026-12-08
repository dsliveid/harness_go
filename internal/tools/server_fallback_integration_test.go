package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-go/internal/agent"
	"harness-go/internal/model"
	"harness-go/internal/tools/hostimpl"
	"harness-go/internal/tools/loader"
	"harness-go/internal/tools/registry"
	"harness-go/internal/tools/router"
	"harness-go/pkg/toolapi"
)

// ============ D1 回落的端到端集成测试（F2.5，2026-12）============
//
// 与既有文件的分工：
//   - device_runner_pinning_test.go：直接调 tryDevice，钉 L3 铁律（**零改动**）；
//   - server_fallback_matrix_test.go：纯判据矩阵（不装配 registry）；
//   - 本文件：走 **Run 的完整编排**（registry.Resolve → tryDevice → runLocal），
//     证明 D1 回落真的能穿过 Run 的分支进入本地执行，且不会把 L3 铁律改坏。
//
// 为什么必须走 Run 而不是只测 tryDevice：
// Run 里有一道 if req.DeviceID != "" 的宿主硬闸门，它的兜底分支曾经**物理封死**
// 了回落通道（tryDevice 返回 ok=false 时一律 deviceFailure）。只测 tryDevice
// 会得到假阳性——函数返回 ok=false「看起来对了」，实际用户侧永远拿不到结果。

// fallbackProxyStub 记录代理写入的能力代理桩（只在本文件使用，避免跨文件重名）。
type fallbackProxyStub struct {
	writes []string
}

func (p *fallbackProxyStub) ReadFile(context.Context, string) ([]byte, error) {
	return nil, os.ErrNotExist
}
func (p *fallbackProxyStub) WriteFile(_ context.Context, rel string, _ []byte) error {
	p.writes = append(p.writes, rel)
	return nil
}
func (p *fallbackProxyStub) List(context.Context, string) ([]string, error) { return nil, nil }

// fallbackProxyFactory 固定返回同一个桩代理，并记录被调用次数。
type fallbackProxyFactory struct {
	proxy *fallbackProxyStub
	calls int
}

func (f *fallbackProxyFactory) ProxyFor(context.Context, string, string) hostimpl.CapabilityProxy {
	f.calls++
	return f.proxy
}

// routerForFallbackTest 构造一个「服务端执行面 + 无依赖探测」的路由器。
//
// HasRequire 留 nil 是有意的：本文件断言的是**执行面归属**，不是依赖探测。
// 依赖探测（requires 缺失 → 不可用）由 router 自己的单测覆盖。
func routerForFallbackTest() *router.Router {
	return router.New(router.Options{Executor: toolapi.ExecutorServer})
}

// newFallbackRunner 装配一个可注入设备域与工具实现的 Runner（走 Run 的完整路径）。
func newFallbackRunner(t *testing.T, devices DeviceExecutor, tools ...toolapi.Tool) *Runner {
	t.Helper()
	reg := registry.New(registry.Options{})
	for _, tl := range tools {
		if err := reg.RegisterTool(tl, "fallback-test"); err != nil {
			t.Fatalf("注册测试工具失败: %v", err)
		}
	}
	rtr := routerForFallbackTest()
	r := NewRunner(reg, rtr, loader.Limits{CoreSoft: 8, DeferredSoft: 60})
	r.SetDeviceExecutor(devices)
	return r
}

// TestServerToolFallsBackWhenDeviceBound 断言 D1 主路径：
// 设备空间（device:X）+ 纯服务端状态类工具 → **真的**在服务端本地执行（executor=server）。
func TestServerToolFallsBackWhenDeviceBound(t *testing.T) {
	// 设备在线且可用：证明回落不是因为「设备挂了」才发生的巧合，
	// 而是判据主动选择在服务端跑。
	dev := &recordingExecutor{online: 1, res: DeviceTaskResult{Status: model.ToolOK}}

	var invoked int
	tool := toolapi.ToolFunc{
		S: toolapi.Spec{Name: "create_plan", Executor: toolapi.ExecutorServer, Risk: toolapi.RiskWrite},
		InvokeF: func(context.Context, *toolapi.Call) (*toolapi.Result, error) {
			invoked++
			return &toolapi.Result{Content: `{"ok":true}`}, nil
		},
	}
	r := newFallbackRunner(t, dev, tool)

	res, err := r.Run(context.Background(), agent.ToolRunRequest{
		RunID: "run-1", SessionID: "s-1", ToolEventID: "ev-1",
		ToolName: "create_plan", ArgsJSON: `{}`, DeviceID: "dev-x",
	})
	if err != nil {
		t.Fatalf("Run 不应返回 Go error（失败必须走 Status）: %v", err)
	}
	if res.Status != model.ToolOK {
		t.Fatalf("回落工具应在服务端成功执行，得到 status=%q error=%q", res.Status, res.Error)
	}
	// 🔴 核心断言：执行面归属必须是 server（用户与审计都要能看出「跑在服务端」）。
	if res.Executor != model.ExecutorServer {
		t.Fatalf("回落执行的结果必须标 executor=server，实际 %q", res.Executor)
	}
	if invoked != 1 {
		t.Fatalf("工具应被本地执行恰好 1 次，实际 %d 次", invoked)
	}
	// 回落路径绝不能产生端侧派发（否则等于越权改派到设备）。
	if len(dev.tasks) != 0 {
		t.Fatalf("回落路径不应派发端侧，实际派发 %d 次", len(dev.tasks))
	}
}

// TestDeviceToolNeverFallsBackWhenDeviceBound 守住 L3 铁律：
// 设备空间 + any 类工具 + 设备离线 → **显式失败**，绝不回落服务端本地。
//
// 这是「D1 没有把 L3 改坏」的直接证据。
func TestDeviceToolNeverFallsBackWhenDeviceBound(t *testing.T) {
	// 设备离线：Execute 返回 degraded（模拟设备不可用）。
	dev := &recordingExecutor{
		online: 0,
		res:    DeviceTaskResult{Degraded: true, Error: "device_offline"},
	}

	var invoked int
	tool := toolapi.ToolFunc{
		S: toolapi.Spec{Name: "list_dir", Executor: toolapi.ExecutorAny, Risk: toolapi.RiskReadonly},
		InvokeF: func(context.Context, *toolapi.Call) (*toolapi.Result, error) {
			invoked++
			return &toolapi.Result{Content: "服务端目录内容"}, nil
		},
	}
	r := newFallbackRunner(t, dev, tool)

	res, err := r.Run(context.Background(), agent.ToolRunRequest{
		RunID: "run-1", SessionID: "s-1", ToolEventID: "ev-1",
		ToolName: "list_dir", ArgsJSON: `{}`, DeviceID: "dev-x",
	})
	if err != nil {
		t.Fatalf("Run 不应返回 Go error: %v", err)
	}
	if res.Status != model.ToolError {
		t.Fatalf("设备离线时 any 类工具必须显式失败，得到 status=%q", res.Status)
	}
	if invoked != 0 {
		t.Fatalf("🚨 any 类工具绝不能回落服务端本地执行（L3 铁律），实际本地执行 %d 次", invoked)
	}
	if res.Executor == model.ExecutorServer {
		t.Fatal("失败结果的执行面不得标 server（那会掩盖执行面归属失败）")
	}
	if !strings.Contains(res.Error, "未在服务端本地执行") {
		t.Fatalf("失败文案应明确「未在服务端本地执行」，实际 %q", res.Error)
	}
}

// TestFallbackRespectsProcessRequires 守住 D1 的第二道硬边界：
// server + requires=process → 既不回落本地（端侧才有进程），也不改派端侧 → 显式失败。
func TestFallbackRespectsProcessRequires(t *testing.T) {
	// 设备在线：证明拒绝的原因是 requires 判据，而不是「设备不可用」。
	dev := &recordingExecutor{online: 1, res: DeviceTaskResult{Status: model.ToolOK}}

	var invoked int
	tool := toolapi.ToolFunc{
		S: toolapi.Spec{
			Name: "needs_process", Executor: toolapi.ExecutorServer,
			Risk: toolapi.RiskCommand, Requires: []string{"process"},
		},
		InvokeF: func(context.Context, *toolapi.Call) (*toolapi.Result, error) {
			invoked++
			return &toolapi.Result{Content: "不该跑到这里"}, nil
		},
	}
	r := newFallbackRunner(t, dev, tool)

	res, err := r.Run(context.Background(), agent.ToolRunRequest{
		RunID: "run-1", SessionID: "s-1", ToolEventID: "ev-1",
		ToolName: "needs_process", ArgsJSON: `{}`, DeviceID: "dev-x",
	})
	if err != nil {
		t.Fatalf("Run 不应返回 Go error: %v", err)
	}
	if res.Status != model.ToolError {
		t.Fatalf("requires=process 的 server 工具必须显式失败，得到 status=%q", res.Status)
	}
	if invoked != 0 {
		t.Fatal("🚨 需要端侧进程的工具绝不能回落服务端本地执行")
	}
	if len(dev.tasks) != 0 {
		t.Fatal("🚨 也不能悄悄改派端侧（越权执行）")
	}
	if !strings.Contains(res.Error, "本地资源") {
		t.Fatalf("失败文案应说明「需要设备本地资源」，实际 %q", res.Error)
	}
}

// TestFallbackWithCapabilityProxyWritesToDevice 是**跨阶段联动**的关键断言：
//
//	回落决定「逻辑在哪台机器跑」→ 服务端
//	能力代理决定「文件落在哪台机器」→ 设备
//
// 两条机制正交且互补。若只有回落没有代理，`.harness/` 会被写进服务器硬盘
// （docs/工具执行面与跨端能力分层决策.md §5.3 要消灭的失败方向）。
func TestFallbackWithCapabilityProxyWritesToDevice(t *testing.T) {
	dir := t.TempDir()
	host := hostimpl.New(hostimpl.Options{WorkDir: dir})

	// 工具的真实写盘路径：与 memory 插件一致（.harness/memory/<layer>/<file>.md）。
	tool := toolapi.ToolFunc{
		S: toolapi.Spec{Name: "record_memory", Executor: toolapi.ExecutorServer, Risk: toolapi.RiskWrite},
		InvokeF: func(ctx context.Context, _ *toolapi.Call) (*toolapi.Result, error) {
			if err := host.Workspace().WriteFile(ctx, ".harness/memory/notes/fb.md",
				[]byte("---\ntitle: 回落+代理联动\n---\n正文"), 0o644); err != nil {
				return &toolapi.Result{Content: "写入失败: " + err.Error(), IsError: true}, nil
			}
			return &toolapi.Result{Content: "已记录 .harness/memory/notes/fb.md"}, nil
		},
	}

	dev := &recordingExecutor{online: 0, res: DeviceTaskResult{Degraded: true}}
	proxy := &fallbackProxyStub{}
	factory := &fallbackProxyFactory{proxy: proxy}

	r := newFallbackRunner(t, dev, tool).
		WithCapabilityProxy(&stubDeviceResolver{deviceID: "dev-x"}, factory)

	res, err := r.Run(context.Background(), agent.ToolRunRequest{
		RunID: "run-1", SessionID: "s-1", ToolEventID: "ev-1",
		ToolName: "record_memory", ArgsJSON: `{}`, DeviceID: "dev-x",
	})
	if err != nil {
		t.Fatalf("Run 不应返回 Go error: %v", err)
	}
	if res.Status != model.ToolOK {
		t.Fatalf("回落 + 代理应成功执行，得到 status=%q error=%q", res.Status, res.Error)
	}

	// ① 逻辑跑在服务端（回落生效）。
	if res.Executor != model.ExecutorServer {
		t.Fatalf("结果应标 executor=server，实际 %q", res.Executor)
	}
	// ② 代理被真实调用（工厂 1 次 + 写入至少 1 次）。
	if factory.calls != 1 {
		t.Fatalf("代理工厂应被调用 1 次，实际 %d 次", factory.calls)
	}
	if len(proxy.writes) < 1 {
		t.Fatalf("代理应至少收到 1 次写入，实际 %d 次", len(proxy.writes))
	}
	if !strings.HasPrefix(filepath.ToSlash(proxy.writes[0]), ".harness/memory/") {
		t.Fatalf("代理收到的相对路径应落在 .harness/memory/ 下，实际 %q", proxy.writes[0])
	}
	// ③ 🔴 服务端临时目录**没有** .harness（这是本用例的灵魂断言）。
	if _, statErr := os.Stat(filepath.Join(dir, ".harness")); !os.IsNotExist(statErr) {
		t.Fatalf("服务端本地不该产生 .harness 目录（statErr=%v，代理写入=%v）", statErr, proxy.writes)
	}
}
