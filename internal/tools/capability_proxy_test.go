package tools

import (
	"context"
	"errors"
	"testing"

	"harness-go/internal/tools/hostimpl"
)

// ============ capabilityProxyFor 的 fail-closed 门禁（2026-12） ============
//
// 这组用例钉死本方案最重要的一条安全语义：
//
//	**只要解析出「本会话有执行端设备」，就绝不回落服务端本地读写。**
//
// 回落会让 `.harness/` 的知识/计划文件在用户毫无察觉的情况下写进服务器硬盘
// （docs/工具执行面与跨端能力分层决策.md §5.3）。而「未绑定设备」是唯一
// 正当的本地执行理由——这两个判定必须被测试区分开。

// stubDeviceResolver 可控的会话执行端解析器。
type stubDeviceResolver struct {
	deviceID string
	err      error
}

func (s *stubDeviceResolver) ResolveSessionDevice(context.Context, string) (string, error) {
	return s.deviceID, s.err
}

// stubProxyFactory 可控的代理工厂。
type stubProxyFactory struct {
	returnNil bool
	calls     int
}

func (s *stubProxyFactory) ProxyFor(context.Context, string, string) hostimpl.CapabilityProxy {
	s.calls++
	if s.returnNil {
		return nil
	}
	return &noopProxy{}
}

type noopProxy struct{}

func (noopProxy) ReadFile(context.Context, string) ([]byte, error)       { return nil, nil }
func (noopProxy) WriteFile(context.Context, string, []byte) error        { return nil }
func (noopProxy) List(context.Context, string) ([]string, error)         { return nil, nil }

func newProxyRunner(res DeviceWorkspaceResolver, fac CapabilityProxyFactory) *Runner {
	r := &Runner{}
	return r.WithCapabilityProxy(res, fac)
}

func TestCapabilityProxyDisabledWhenNotWired(t *testing.T) {
	// 未注入任何依赖 ⇒ 代理关闭 ⇒ 走本地（19 个插件的既有行为）。
	r := &Runner{}
	p, err := r.capabilityProxyFor(context.Background(), "s-1")
	if err != nil {
		t.Fatalf("未注入时不该报错: %v", err)
	}
	if p != nil {
		t.Fatal("未注入时应返回 nil 代理")
	}
}

func TestCapabilityProxyDisabledWhenOnlyOneSideWired(t *testing.T) {
	// 只注入一半（缺工厂/缺解析器）⇒ 必须整体关闭，不能半启用。
	r := &Runner{deviceWorkspace: &stubDeviceResolver{deviceID: "dev-1"}}
	if p, err := r.capabilityProxyFor(context.Background(), "s-1"); err != nil || p != nil {
		t.Fatalf("缺工厂时应关闭代理，实际 p=%v err=%v", p, err)
	}
	r2 := &Runner{proxyFactory: &stubProxyFactory{}}
	if p, err := r2.capabilityProxyFor(context.Background(), "s-1"); err != nil || p != nil {
		t.Fatalf("缺解析器时应关闭代理，实际 p=%v err=%v", p, err)
	}
}

func TestCapabilityProxyNilForEmptySession(t *testing.T) {
	// 空 sessionID ⇒ 无法判定，返回 nil（走本地）。这是装配期防御，非业务路径。
	fac := &stubProxyFactory{}
	r := newProxyRunner(&stubDeviceResolver{deviceID: "dev-1"}, fac)
	p, err := r.capabilityProxyFor(context.Background(), "  ")
	if err != nil || p != nil {
		t.Fatalf("空 sessionID 应返回 nil，实际 p=%v err=%v", p, err)
	}
	if fac.calls != 0 {
		t.Fatal("空 sessionID 不该调用工厂")
	}
}

func TestCapabilityProxyNilWhenNoDeviceBound(t *testing.T) {
	// 🔴 服务端空间/纯对话：解析器返回空串 ⇒ 走本地是正确的执行面。
	fac := &stubProxyFactory{}
	r := newProxyRunner(&stubDeviceResolver{deviceID: ""}, fac)
	p, err := r.capabilityProxyFor(context.Background(), "s-1")
	if err != nil {
		t.Fatalf("未绑定设备不该报错: %v", err)
	}
	if p != nil {
		t.Fatal("未绑定设备应返回 nil 代理（走本地）")
	}
	if fac.calls != 0 {
		t.Fatal("未绑定设备不该调用工厂")
	}
}

func TestCapabilityProxyReturnsProxyWhenDeviceBound(t *testing.T) {
	// 绑定了设备 ⇒ 拿到代理（读写将下沉到端侧）。
	fac := &stubProxyFactory{}
	r := newProxyRunner(&stubDeviceResolver{deviceID: "dev-1"}, fac)
	p, err := r.capabilityProxyFor(context.Background(), "s-1")
	if err != nil {
		t.Fatalf("绑定设备时不该报错: %v", err)
	}
	if p == nil {
		t.Fatal("绑定设备时应返回代理")
	}
	if fac.calls != 1 {
		t.Fatalf("工厂应被调用 1 次，实际 %d", fac.calls)
	}
}

func TestCapabilityProxyFailsClosedOnResolveError(t *testing.T) {
	// 🚨 解析失败 ⇒ **必须报错**，绝不回落本地。
	//    回落会在不确定的机器上产生文件副作用。
	fac := &stubProxyFactory{}
	r := newProxyRunner(&stubDeviceResolver{err: errors.New("主库坏了")}, fac)
	p, err := r.capabilityProxyFor(context.Background(), "s-1")
	if err == nil {
		t.Fatal("解析失败必须返回错误（不得静默回落本地）")
	}
	if p != nil {
		t.Fatal("解析失败不该返回代理")
	}
	if fac.calls != 0 {
		t.Fatal("解析失败不该调用工厂")
	}
}

func TestCapabilityProxyFailsClosedWhenFactoryReturnsNil(t *testing.T) {
	// 🚨 有设备但工厂给不出代理 ⇒ **必须报错**，绝不回落本地。
	fac := &stubProxyFactory{returnNil: true}
	r := newProxyRunner(&stubDeviceResolver{deviceID: "dev-1"}, fac)
	p, err := r.capabilityProxyFor(context.Background(), "s-1")
	if err == nil {
		t.Fatal("工厂返回 nil 必须报错（不得静默回落本地）")
	}
	if p != nil {
		t.Fatal("工厂返回 nil 时不该返回代理")
	}
}
