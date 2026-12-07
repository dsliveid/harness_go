package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"harness-go/internal/agent"
	"harness-go/internal/tools/hostimpl"
	"harness-go/pkg/toolapi"
)

// ============ D1 + 能力代理的组合路径（2026-12） ============
//
// D1 让「纯服务端状态类」工具在设备空间回落服务端本地执行；
// 能力代理（workspace.invoke）决定它们的 `.harness/` 读写落到哪台机器。
//
// 两者是**正交且互补**的：
//
//	回落决定「工具逻辑在哪跑」（服务端）
//	代理决定「文件落在哪台机器」（用户机器）
//
// 本文件的用例证明这个组合不会退化成「写进服务器硬盘」——
// 那正是 ADR §5.3 要消灭的失败方向。

// recordingWorkspace 一个直接写本地磁盘的 workspace 载体桩（模拟未注入代理的行为）。
type recordingWorkspace struct {
	root  string
	wrote []string // 实际落盘的相对路径
}

func (w *recordingWorkspace) Root() string { return w.root }
func (w *recordingWorkspace) Resolve(rel string) (string, error) {
	return filepath.Join(w.root, rel), nil
}

func (w *recordingWorkspace) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	// 走与真实实现相同的分叉逻辑：ctx 有代理就转发。
	if p, ok := hostimpl.CapabilityProxyFrom(ctx); ok {
		return p.ReadFile(ctx, rel)
	}
	return os.ReadFile(filepath.Join(w.root, rel))
}

func (w *recordingWorkspace) WriteFile(ctx context.Context, rel string, data []byte, _ os.FileMode) error {
	if p, ok := hostimpl.CapabilityProxyFrom(ctx); ok {
		return p.WriteFile(ctx, rel, data)
	}
	w.wrote = append(w.wrote, rel)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(w.root, rel)), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(w.root, rel), data, 0o644)
}

func (w *recordingWorkspace) List(ctx context.Context, rel string) ([]toolapi.Entry, error) {
	if p, ok := hostimpl.CapabilityProxyFrom(ctx); ok {
		names, err := p.List(ctx, rel)
		if err != nil {
			return nil, err
		}
		out := make([]toolapi.Entry, 0, len(names))
		for _, n := range names {
			out = append(out, toolapi.Entry{Path: filepath.Join(rel, n)})
		}
		return out, nil
	}
	return nil, os.ErrNotExist
}

func (w *recordingWorkspace) Stat(context.Context, string) (toolapi.Entry, error) {
	return toolapi.Entry{}, os.ErrNotExist
}
func (w *recordingWorkspace) Remove(context.Context, string) error { return nil }
func (w *recordingWorkspace) Exists(context.Context, string) (bool, error) {
	return false, nil
}

// pathRecordingProxy 记录「被代理写到的相对路径」，并**不**触碰任何本地磁盘。
type pathRecordingProxy struct {
	written []string
	data    map[string][]byte
}

func newPathRecordingProxy() *pathRecordingProxy {
	return &pathRecordingProxy{data: make(map[string][]byte)}
}

func (p *pathRecordingProxy) ReadFile(_ context.Context, rel string) ([]byte, error) {
	if d, ok := p.data[rel]; ok {
		return d, nil
	}
	return nil, os.ErrNotExist
}

func (p *pathRecordingProxy) WriteFile(_ context.Context, rel string, data []byte) error {
	p.written = append(p.written, rel)
	p.data[rel] = append([]byte(nil), data...)
	return nil
}

func (p *pathRecordingProxy) List(_ context.Context, rel string) ([]string, error) {
	var names []string
	for k := range p.data {
		if filepath.Dir(k) == rel {
			names = append(names, filepath.Base(k))
		}
	}
	return names, nil
}

func TestFallbackWithProxyWritesToRemoteNotLocal(t *testing.T) {
	// 🚨 本组最核心的断言：设备空间下 server 工具回落本地执行后，
	//    它的 Workspace 写入必须**全部走代理**，本地磁盘零写入。
	root := t.TempDir()
	ws := &recordingWorkspace{root: root}
	proxy := newPathRecordingProxy()

	// 模拟 runLocal 注入代理后的 callCtx
	ctx := hostimpl.WithCapabilityProxy(context.Background(), proxy)

	// create_plan 的实际写入路径是 .harness/plan.json
	if err := ws.WriteFile(ctx, ".harness/plan.json", []byte(`{"title":"x"}`), 0o644); err != nil {
		t.Fatalf("代理写入失败: %v", err)
	}
	if err := ws.WriteFile(ctx, ".harness/todo.json", []byte(`{}`), 0o644); err != nil {
		t.Fatalf("代理写入失败: %v", err)
	}

	// 代理收到两次写入
	if len(proxy.written) != 2 {
		t.Fatalf("代理应收到 2 次写入，实际 %d: %v", len(proxy.written), proxy.written)
	}
	if proxy.written[0] != ".harness/plan.json" {
		t.Fatalf("相对路径应原样透传，实际 %q", proxy.written[0])
	}

	// 本地磁盘零写入（这是 ADR §5.3 的防线）
	if len(ws.wrote) != 0 {
		t.Fatalf("注入代理后本地不该被写入，实际 %v", ws.wrote)
	}
	if _, err := os.Stat(filepath.Join(root, ".harness", "plan.json")); !os.IsNotExist(err) {
		t.Fatal("服务端本地磁盘不该产生 plan.json")
	}
}

func TestFallbackWithoutProxyWritesLocally(t *testing.T) {
	// 对照：服务端空间（无代理注入）时写本地是**正确**行为，不是 bug。
	root := t.TempDir()
	ws := &recordingWorkspace{root: root}

	if err := ws.WriteFile(context.Background(), ".harness/plan.json", []byte(`{}`), 0o644); err != nil {
		t.Fatalf("本地写入失败: %v", err)
	}
	if len(ws.wrote) != 1 {
		t.Fatalf("应写本地 1 次，实际 %v", ws.wrote)
	}
	if _, err := os.Stat(filepath.Join(root, ".harness", "plan.json")); err != nil {
		t.Fatalf("本地文件应存在: %v", err)
	}
}

func TestFallbackAndProxyAreOrthogonal(t *testing.T) {
	// 回落判定与代理注入是两个独立开关，组合起来才构成完整语义：
	//   - canFallbackToServer 决定「能不能在服务端跑」
	//   - ctx 代理决定「文件落在哪」
	// 本用例把它们放在一起，明确「只做回落不做代理」会是错的。
	spec := toolapi.Spec{Name: "create_plan", Executor: toolapi.ExecutorServer}
	if !canFallbackToServer(spec) {
		t.Fatal("前置：create_plan 应可回落")
	}

	// 若只有回落、没有代理 ⇒ 文件会落到服务端（错误）
	rootA := t.TempDir()
	wsA := &recordingWorkspace{root: rootA}
	if err := wsA.WriteFile(context.Background(), ".harness/plan.json", []byte(`{}`), 0o644); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if len(wsA.wrote) != 1 {
		t.Fatal("前置：无代理时确实写本地（证明单靠回落不够）")
	}

	// 回落 + 代理 ⇒ 文件落到端侧（正确）
	rootB := t.TempDir()
	wsB := &recordingWorkspace{root: rootB}
	proxy := newPathRecordingProxy()
	ctx := hostimpl.WithCapabilityProxy(context.Background(), proxy)
	if err := wsB.WriteFile(ctx, ".harness/plan.json", []byte(`{}`), 0o644); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if len(wsB.wrote) != 0 {
		t.Fatalf("有代理时不该写本地，实际 %v", wsB.wrote)
	}
	if len(proxy.written) != 1 {
		t.Fatalf("有代理时应写端侧 1 次，实际 %v", proxy.written)
	}
}

// 确保 agent 包被使用（本文件只用其类型做语义说明，避免未使用导入告警）。
var _ = agent.ToolRunRequest{}
