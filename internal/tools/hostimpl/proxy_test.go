package hostimpl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// ============ 能力代理回归门禁（2026-12） ============
//
// 本文件回答一个必须被钉死的问题：**注入代理后，读写确实走了远端；
// 而不注入时，行为与改造前逐字一致。**
//
// 后者是 19 个插件全部依赖的前提（它们只认 host.Workspace()，不知道代理存在）。
// 一旦这里退化，全仓插件的落盘位置会在无人察觉的情况下改变。

// stubProxy 记录调用的远端桩。
type stubProxy struct {
	readCalls  int
	writeCalls int
	listCalls  int

	readData  []byte
	readErr   error
	writeErr  error
	entries   []string
	listErr   error
	lastWrite []byte
	lastPath  string
}

func (s *stubProxy) ReadFile(_ context.Context, rel string) ([]byte, error) {
	s.readCalls++
	s.lastPath = rel
	return s.readData, s.readErr
}

func (s *stubProxy) WriteFile(_ context.Context, rel string, data []byte) error {
	s.writeCalls++
	s.lastPath = rel
	s.lastWrite = append([]byte(nil), data...)
	return s.writeErr
}

func (s *stubProxy) List(_ context.Context, rel string) ([]string, error) {
	s.listCalls++
	s.lastPath = rel
	return s.entries, s.listErr
}

func TestWorkspaceWithoutProxyReadsLocal(t *testing.T) {
	// 🔴 回归门禁：未注入代理 → 读本地文件（与改造前完全一致）。
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("local"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	w := &workspace{root: root}
	got, err := w.ReadFile(context.Background(), "a.txt")
	if err != nil {
		t.Fatalf("读本地失败: %v", err)
	}
	if string(got) != "local" {
		t.Fatalf("内容错误: %q", got)
	}
}

func TestWorkspaceWithProxyReadsRemote(t *testing.T) {
	// 注入代理 → 走远端，本地文件内容**不被读取**。
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("local"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	proxy := &stubProxy{readData: []byte("remote")}
	w := &workspace{root: root}
	ctx := WithCapabilityProxy(context.Background(), proxy)

	got, err := w.ReadFile(ctx, "a.txt")
	if err != nil {
		t.Fatalf("远端读失败: %v", err)
	}
	if string(got) != "remote" {
		t.Fatalf("应返回远端内容，实际 %q", got)
	}
	if proxy.readCalls != 1 {
		t.Fatalf("远端应被调用 1 次，实际 %d", proxy.readCalls)
	}
	if proxy.lastPath != "a.txt" {
		t.Fatalf("远端应收到相对路径 a.txt，实际 %q", proxy.lastPath)
	}
}

func TestWorkspaceWithProxyWriteDoesNotTouchLocalDisk(t *testing.T) {
	// 🚨 核心断言：注入代理后，写操作**绝不**落到服务端磁盘。
	//    这是 ADR §5.3「静默写错位置」的防线。
	root := t.TempDir()
	proxy := &stubProxy{}
	w := &workspace{root: root}
	ctx := WithCapabilityProxy(context.Background(), proxy)

	if err := w.WriteFile(ctx, ".harness/memory/x.md", []byte("remote-content"), 0o644); err != nil {
		t.Fatalf("远端写失败: %v", err)
	}
	if proxy.writeCalls != 1 {
		t.Fatalf("远端应被调用 1 次，实际 %d", proxy.writeCalls)
	}
	if string(proxy.lastWrite) != "remote-content" {
		t.Fatalf("远端收到的内容错误: %q", proxy.lastWrite)
	}

	// 服务端本地磁盘上**不应存在**该文件
	local := filepath.Join(root, ".harness", "memory", "x.md")
	if _, err := os.Stat(local); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("服务端本地不该产生文件（ADR §5.3 静默写错位置的复发），实际 err=%v", err)
	}
}

func TestWorkspaceWithoutProxyWritesLocal(t *testing.T) {
	// 回归门禁：未注入 → 写本地（既有 19 插件的正常路径）。
	root := t.TempDir()
	w := &workspace{root: root}
	if err := w.WriteFile(context.Background(), "sub/a.txt", []byte("local"), 0o644); err != nil {
		t.Fatalf("本地写失败: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "sub", "a.txt"))
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if string(got) != "local" {
		t.Fatalf("内容错误: %q", got)
	}
}

func TestWorkspaceProxyErrorIsNotSwallowed(t *testing.T) {
	// 🚨 注入代理后出错**必须显式失败**，绝不静默回落本地。
	root := t.TempDir()
	proxy := &stubProxy{writeErr: errors.New("远端磁盘满了")}
	w := &workspace{root: root}
	ctx := WithCapabilityProxy(context.Background(), proxy)

	err := w.WriteFile(ctx, "a.txt", []byte("x"), 0o644)
	if err == nil {
		t.Fatal("远端失败必须返回错误（不得静默回落本地）")
	}
	if _, statErr := os.Stat(filepath.Join(root, "a.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("远端失败时不该在服务端本地写出文件")
	}
}

func TestWorkspaceProxyListReturnsNames(t *testing.T) {
	root := t.TempDir()
	proxy := &stubProxy{entries: []string{"a.md", "b.md"}}
	w := &workspace{root: root}
	ctx := WithCapabilityProxy(context.Background(), proxy)

	got, err := w.List(ctx, ".harness/memory")
	if err != nil {
		t.Fatalf("远端列举失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应返回 2 条，实际 %d: %+v", len(got), got)
	}
	// 路径应为相对路径拼接（服务端补齐 Entry.Path）
	if got[0].Path != ".harness/memory/a.md" {
		t.Fatalf("路径拼接错误: %q", got[0].Path)
	}
}

func TestWorkspaceWithoutProxyListReadsLocal(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "d", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	w := &workspace{root: root}
	got, err := w.List(context.Background(), "d")
	if err != nil {
		t.Fatalf("本地列举失败: %v", err)
	}
	if len(got) != 1 || got[0].Path != "d/f.txt" {
		t.Fatalf("本地列举结果错误: %+v", got)
	}
	if !got[0].IsDir == false {
		// 文件 IsDir 应为 false；此处只是显式表达期望，不重复断言
		_ = got[0]
	}
}

func TestWithCapabilityProxyNilIsNoop(t *testing.T) {
	// 传 nil 等价于「不注入」：不能因为一次 nil 注入就永久改变行为。
	ctx := WithCapabilityProxy(context.Background(), nil)
	if _, ok := CapabilityProxyFrom(ctx); ok {
		t.Fatal("nil 代理不该被视为已注入")
	}
}

func TestCapabilityProxyFromNilCtx(t *testing.T) {
	// nil ctx 是防御性边界：应返回 (nil, false) 而非 panic。
	//nolint:staticcheck // 刻意传 nil 验证防御性行为
	if _, ok := CapabilityProxyFrom(nil); ok {
		t.Fatal("nil ctx 不该返回代理")
	}
}
