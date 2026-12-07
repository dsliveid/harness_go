package plan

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

// ============ 插件级能力代理集成测试（plan 侧） ============
//
// 与 memory 侧同名结构的第二个代表：防止「只有 memory 能吃代理」的假阳性。
// 走真实装配链路 Factory().New → Tools() → tool.Invoke，host 为 hostimpl 的真实
// Host（workspace 带 ctx 代理分支），代理经 hostimpl.WithCapabilityProxy 注入。
//
// 不使用 plugintest.Host 的原因同 memory 侧：它直连临时目录、无代理分支，
// 用它验证代理只能得到假阳性。

// planProxyStub plan 侧私有桩（不与 memory 包共享，避免跨包/重复声明冲突）。
type planProxyStub struct {
	files  map[string][]byte
	order  []string
	err    error
	listed []string
}

func newPlanProxyStub(err error) *planProxyStub {
	return &planProxyStub{files: map[string][]byte{}, err: err}
}

func (p *planProxyStub) ReadFile(_ context.Context, rel string) ([]byte, error) {
	p.order = append(p.order, "read:"+filepath.ToSlash(rel))
	if p.err != nil {
		return nil, p.err
	}
	data, ok := p.files[filepath.ToSlash(rel)]
	if !ok {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func (p *planProxyStub) WriteFile(_ context.Context, rel string, data []byte) error {
	p.order = append(p.order, "write:"+filepath.ToSlash(rel))
	if p.err != nil {
		return p.err
	}
	p.files[filepath.ToSlash(rel)] = append([]byte(nil), data...)
	return nil
}

func (p *planProxyStub) List(_ context.Context, rel string) ([]string, error) {
	p.listed = append(p.listed, rel)
	if p.err != nil {
		return nil, p.err
	}
	return nil, nil
}

// planTool 取出真实装配路径下的指定工具。
func planTool(t *testing.T, host toolapi.Host, name string) toolapi.Tool {
	t.Helper()
	plugin, err := Factory().New(host, nil)
	if err != nil {
		t.Fatalf("装配 plan 插件失败: %v", err)
	}
	for _, tl := range plugin.Tools() {
		if tl.Spec().Name == name {
			return tl
		}
	}
	t.Fatalf("插件未暴露工具 %q", name)
	return nil
}

// TestCreatePlanWriteGoesThroughCapabilityProxy 断言 create_plan 的落盘走代理：
//
//	a) 服务端本地工作区不产生 .harness 目录；
//	b) 代理收到 WriteFile，路径恰为 .harness/plan.json，内容含计划标题与步骤。
func TestCreatePlanWriteGoesThroughCapabilityProxy(t *testing.T) {
	dir := t.TempDir()
	host := hostimpl.New(hostimpl.Options{WorkDir: dir})
	tool := planTool(t, host, "create_plan")

	proxy := newPlanProxyStub(nil)
	ctx := hostimpl.WithCapabilityProxy(context.Background(), proxy)
	res, err := tool.Invoke(ctx, &toolapi.Call{Args: []byte(
		`{"title":"阶段C代理验证计划","steps":[{"title":"写测试"},{"title":"跑门禁"}]}`)})
	if err != nil {
		t.Fatalf("Invoke 返回错误: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("create_plan 应成功，实际: %+v", res)
	}

	// (a) 服务端硬盘保持干净。
	if _, statErr := os.Stat(filepath.Join(dir, ".harness")); !os.IsNotExist(statErr) {
		t.Fatalf("服务端本地不应产生 .harness 目录（statErr=%v，代理写入=%v）", statErr, proxy.files)
	}

	// (b) 代理收到唯一一次写入，且正是计划文件的相对路径。
	if len(proxy.files) != 1 {
		t.Fatalf("代理应恰好收到 1 次写入，实际 %d（order=%v）", len(proxy.files), proxy.order)
	}
	data, ok := proxy.files[filepath.ToSlash(StorePath)]
	if !ok {
		t.Fatalf("代理写入路径应恰为 %q，实际键=%v", StorePath, proxy.files)
	}
	if !strings.Contains(string(data), "阶段C代理验证计划") || !strings.Contains(string(data), "跑门禁") {
		t.Fatalf("代理收到的计划内容不完整: %q", string(data))
	}
	// 回执渲染也应包含标题（模型需据此核对落点）。
	if !strings.Contains(res.Content, "阶段C代理验证计划") {
		t.Fatalf("回执应包含计划标题，实际 %q", res.Content)
	}
}

// TestCreatePlanProxyErrorIsNotSilentlySwallowed 代理失败必须 IsError，绝不静默成功。
func TestCreatePlanProxyErrorIsNotSilentlySwallowed(t *testing.T) {
	dir := t.TempDir()
	host := hostimpl.New(hostimpl.Options{WorkDir: dir})
	tool := planTool(t, host, "create_plan")

	proxy := newPlanProxyStub(errors.New("端侧写盘被拒: 路径不在允许根内"))
	ctx := hostimpl.WithCapabilityProxy(context.Background(), proxy)
	res, err := tool.Invoke(ctx, &toolapi.Call{Args: []byte(
		`{"title":"失败计划","steps":[{"title":"唯一步骤"}]}`)})
	if err != nil {
		t.Fatalf("插件应把代理错误收敛为 IsError 结果而非 Go error: %v", err)
	}
	if res == nil || !res.IsError {
		t.Fatalf("代理报错时 create_plan 必须返回 IsError=true，实际: %+v", res)
	}
	if !strings.Contains(res.Content, "路径不在允许根内") {
		t.Fatalf("失败信息应透传代理原因，实际 %q", res.Content)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".harness")); !os.IsNotExist(statErr) {
		t.Fatalf("代理失败后本地仍不得产生 .harness（statErr=%v）", statErr)
	}
}

// TestUpdatePlanReadAndWriteBothGoThroughProxy update_plan 既要读也要写，
// 两个方向都必须走代理（只覆盖 create_plan 会漏掉 ReadFile 分支）。
func TestUpdatePlanReadAndWriteBothGoThroughProxy(t *testing.T) {
	dir := t.TempDir()
	host := hostimpl.New(hostimpl.Options{WorkDir: dir})
	tool := planTool(t, host, "update_plan")

	proxy := newPlanProxyStub(nil)
	// 预置一份"端侧已有"的计划文件，模拟设备空间的真实状态。
	proxy.files[filepath.ToSlash(StorePath)] = []byte(`{"title":"端侧计划","steps":[{"title":"第一步","done":false}]}`)

	ctx := hostimpl.WithCapabilityProxy(context.Background(), proxy)
	res, err := tool.Invoke(ctx, &toolapi.Call{Args: []byte(`{"step_index":1,"status":"completed"}`)})
	if err != nil {
		t.Fatalf("Invoke 返回错误: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("update_plan 应成功（读改写全走代理），实际: %+v", res)
	}

	// 读走代理：若 ReadFile 没走代理，load 会拿到本地不存在 → 报「请先 create_plan」。
	if !strings.Contains(strings.Join(proxy.order, ","), "read:"+filepath.ToSlash(StorePath)) {
		t.Fatalf("update_plan 必须经代理读取计划文件，实际调用序=%v", proxy.order)
	}
	// 写走代理且落的是更新后的内容。
	if !strings.Contains(string(proxy.files[filepath.ToSlash(StorePath)]), `"done": true`) {
		t.Fatalf("代理侧计划文件应被更新为已完成，实际 %q", string(proxy.files[filepath.ToSlash(StorePath)]))
	}
	if !strings.Contains(res.Content, "●") {
		t.Fatalf("回执应显示第 1 步已完成（●），实际 %q", res.Content)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".harness")); !os.IsNotExist(statErr) {
		t.Fatalf("读改写全程走代理，本地不得产生 .harness（statErr=%v）", statErr)
	}
}

// TestCreatePlanWithoutProxyWritesLocally 反向哨兵：未注入代理时落服务端硬盘，
// 保证「代理生效」没有把服务端空间语义改坏。
func TestCreatePlanWithoutProxyWritesLocally(t *testing.T) {
	dir := t.TempDir()
	host := hostimpl.New(hostimpl.Options{WorkDir: dir})
	tool := planTool(t, host, "create_plan")

	res, err := tool.Invoke(context.Background(), &toolapi.Call{Args: []byte(
		`{"title":"本地计划哨兵","steps":[{"title":"唯一"}]}`)})
	if err != nil {
		t.Fatalf("Invoke 返回错误: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("未注入代理时应正常落本地盘，实际: %+v", res)
	}
	if _, statErr := os.Stat(filepath.Join(dir, filepath.FromSlash(StorePath))); statErr != nil {
		t.Fatalf("本地应存在 %s（err=%v）", StorePath, statErr)
	}
}
