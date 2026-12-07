package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-go/internal/tools/hostimpl"
	"harness-go/pkg/toolapi"
)

// ============ 插件级能力代理集成测试 ============
//
// 与 internal/tools/fallback_proxy_integration_test.go 的分工：
//   - 那边验证的是**执行面**（回落决定逻辑在哪台机器跑）；
//   - 这边验证的是**真实插件 Invoke 路径**（代理决定文件落在哪台机器）。
//
// 走完整链路：Factory().New(host, nil) → Tools() → tool.Invoke(opCtx, call)，
// 其中 host 是 hostimpl 的真实 Host（workspace 实现里带 ctx 代理分支），
// opCtx 通过 hostimpl.WithCapabilityProxy 注入桩代理。
//
// 之所以不用 plugintest.Host：它直连临时目录、**没有**代理分支，
// 用它验证「代理生效」只能得到假阳性。

// memProxyStub 记录代理调用并可注入错误的桩（本包内私有，避免跨包重名）。
type memProxyStub struct {
	writes map[string][]byte // rel → 内容
	order  []string          // 调用顺序，便于断言「只走了代理」
	lists  []string
	reads  []string
	err    error
}

func newMemProxyStub(err error) *memProxyStub {
	return &memProxyStub{writes: map[string][]byte{}, err: err}
}

func (p *memProxyStub) ReadFile(_ context.Context, rel string) ([]byte, error) {
	p.reads = append(p.reads, rel)
	if p.err != nil {
		return nil, p.err
	}
	return p.writes[filepath.ToSlash(rel)], nil
}

func (p *memProxyStub) WriteFile(_ context.Context, rel string, data []byte) error {
	p.order = append(p.order, "write:"+filepath.ToSlash(rel))
	if p.err != nil {
		return p.err
	}
	p.writes[filepath.ToSlash(rel)] = append([]byte(nil), data...)
	return nil
}

func (p *memProxyStub) List(_ context.Context, rel string) ([]string, error) {
	p.lists = append(p.lists, rel)
	if p.err != nil {
		return nil, p.err
	}
	return nil, nil
}

// memTool 取出插件里指定名字的工具（走真实 Factory 装配路径）。
func memTool(t *testing.T, host toolapi.Host, name string) toolapi.Tool {
	t.Helper()
	plugin, err := Factory().New(host, nil)
	if err != nil {
		t.Fatalf("装配 memory 插件失败: %v", err)
	}
	for _, tl := range plugin.Tools() {
		if tl.Spec().Name == name {
			return tl
		}
	}
	t.Fatalf("插件未暴露工具 %q", name)
	return nil
}

// TestRecordMemoryWriteGoesThroughCapabilityProxy 断言 record_memory 的落盘走代理：
//
//	a) 服务端本地工作区**不产生** .harness 目录（连目录都不建）；
//	b) 桩代理收到 WriteFile，路径以 .harness/memory 开头，内容含标题；
//	c) 工具返回成功回执（代理成功 ≠ 静默成功，需回执可核对）。
func TestRecordMemoryWriteGoesThroughCapabilityProxy(t *testing.T) {
	dir := t.TempDir()
	host := hostimpl.New(hostimpl.Options{WorkDir: dir})
	tool := memTool(t, host, "record_memory")

	proxy := newMemProxyStub(nil)
	ctx := hostimpl.WithCapabilityProxy(context.Background(), proxy)
	res, err := tool.Invoke(ctx, &toolapi.Call{Args: []byte(
		`{"layer":"notes","title":"代理落盘验证","body":"内容应落到端侧而非服务器硬盘","importance":0.9}`)})
	if err != nil {
		t.Fatalf("Invoke 返回错误: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("record_memory 应成功，实际: %+v", res)
	}

	// (a) 服务端磁盘必须干净：代理分支不得回落本地，连 MkdirAll 都不该跑。
	if _, statErr := os.Stat(filepath.Join(dir, ".harness")); !os.IsNotExist(statErr) {
		t.Fatalf("服务端本地不应产生 .harness 目录（statErr=%v，写入记录=%v）", statErr, proxy.writes)
	}

	// (b) 代理收到写入，路径前缀与内容都要对。
	if len(proxy.writes) != 1 {
		t.Fatalf("代理应恰好收到 1 次写入，实际 %d 次（order=%v）", len(proxy.writes), proxy.order)
	}
	for rel, data := range proxy.writes {
		if !strings.HasPrefix(filepath.ToSlash(rel), MemoryDir+"/") {
			t.Fatalf("代理写入路径必须以 %s/ 开头（filepath.ToSlash 归一后判断），实际 %q", MemoryDir, rel)
		}
		if !strings.Contains(string(data), "代理落盘验证") {
			t.Fatalf("代理收到的内容应包含标题，实际 %q", string(data))
		}
		if !strings.Contains(string(data), "内容应落到端侧而非服务器硬盘") {
			t.Fatalf("代理收到的内容应包含正文，实际 %q", string(data))
		}
	}

	// (c) 回执里应带上写入的相对路径（模型据此可核对落点）。
	for rel := range proxy.writes {
		base := rel[strings.LastIndex(rel, "/")+1:]
		if !strings.Contains(res.Content, base) {
			t.Fatalf("回执应包含写入文件名 %q，实际 %q", base, res.Content)
		}
	}
}

// TestRecordMemoryProxyErrorIsNotSilentlySwallowed 代理失败必须显式失败。
//
// 这是能力代理三条规则里的第 ② 条：注入了就绝不回落本地。
// 若此处返回 IsError=false，用户会以为「文件在自己机器上」而其实什么都没写。
func TestRecordMemoryProxyErrorIsNotSilentlySwallowed(t *testing.T) {
	dir := t.TempDir()
	host := hostimpl.New(hostimpl.Options{WorkDir: dir})
	tool := memTool(t, host, "record_memory")

	boom := errors.New("端侧写入失败: 设备离线")
	proxy := newMemProxyStub(boom)
	ctx := hostimpl.WithCapabilityProxy(context.Background(), proxy)
	res, err := tool.Invoke(ctx, &toolapi.Call{Args: []byte(
		`{"layer":"core","title":"失败用例","body":"代理报错时不得静默成功"}`)})
	if err != nil {
		t.Fatalf("插件应把代理错误收敛为 IsError 结果而非返回 Go error: %v", err)
	}
	if res == nil || !res.IsError {
		t.Fatalf("代理报错时工具必须返回 IsError=true，实际: %+v", res)
	}
	if !strings.Contains(res.Content, "设备离线") {
		t.Fatalf("失败信息应透传代理原因，实际 %q", res.Content)
	}
	// 失败路径同样不得回落本地落盘。
	if _, statErr := os.Stat(filepath.Join(dir, ".harness")); !os.IsNotExist(statErr) {
		t.Fatalf("代理失败后服务端本地仍不得产生 .harness 目录（statErr=%v）", statErr)
	}
}

// TestRecordMemoryWithoutProxyWritesLocally 反向哨兵：未注入代理时行为与改造前逐字一致。
//
// 没有这条，「代理生效」可能被实现成「永远走代理」，反而破坏服务端空间语义。
func TestRecordMemoryWithoutProxyWritesLocally(t *testing.T) {
	dir := t.TempDir()
	host := hostimpl.New(hostimpl.Options{WorkDir: dir})
	tool := memTool(t, host, "record_memory")

	res, err := tool.Invoke(context.Background(), &toolapi.Call{Args: []byte(
		`{"layer":"notes","title":"本地落盘哨兵","body":"无代理时写服务端硬盘"}`)})
	if err != nil {
		t.Fatalf("Invoke 返回错误: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("未注入代理时应正常落本地盘，实际: %+v", res)
	}
	entries, err := os.ReadDir(filepath.Join(dir, MemoryDir, LayerNotes))
	if err != nil || len(entries) != 1 {
		t.Fatalf("本地应产生 1 个记忆文件（err=%v, n=%d）", err, len(entries))
	}
}
