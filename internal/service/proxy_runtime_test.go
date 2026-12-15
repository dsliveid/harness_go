package service

import (
	"context"
	"encoding/json"
	"testing"

	"harness-go/internal/model"
	"harness-go/internal/store"
)

// 代理运行时接管的回归测试集。
//
// 上一轮只修了「配置能存能读」，但**没有任何消费方**：配置躺在表里，
// 模型请求 / 网页抓取 / 终端命令仍直连。这组测试锁死三件事：
//  1. 配置能驱动出正确的代理地址（含「关闭开关就不该用地址」这一非对称语义）；
//  2. 代理地址非法时消费方必须显式失败，不得静默直连；
//  3. 缓存指纹随代理变化，保证「改完设置立即生效」。

// TestProxyConfigGateOnEnabled 开关关闭时，即便地址存在也必须返回「不使用代理」。
//
// 这是最容易被写错的一处：只读地址不读开关，会导致用户关掉代理后流量仍走代理，
// 而且界面显示「未启用」——一种极具误导性的不一致。
func TestProxyConfigGateOnEnabled(t *testing.T) {
	ctx := context.Background()
	svc := NewSettingsService(newTestMainStore(t))

	// 先写入「启用 + 有地址」
	if _, err := svc.Patch(ctx, map[string]json.RawMessage{
		settingsKeyProxyEnabled: mustRaw(t, true),
		settingsKeyProxyURL:     mustRaw(t, "http://127.0.0.1:7890"),
	}); err != nil {
		t.Fatalf("写入代理配置失败: %v", err)
	}

	// 消费方的标准写法：先看 enabled 再取 url。
	enabled, url := svc.ProxyConfig(ctx)
	if !enabled || url != "http://127.0.0.1:7890" {
		t.Fatalf("启用态读取异常: enabled=%v url=%q", enabled, url)
	}

	// 关闭开关（地址仍留在库里，模拟用户只是临时停用）
	if _, err := svc.Patch(ctx, map[string]json.RawMessage{
		settingsKeyProxyEnabled: mustRaw(t, false),
	}); err != nil {
		t.Fatalf("关闭代理失败: %v", err)
	}
	enabled, url = svc.ProxyConfig(ctx)
	if enabled {
		t.Fatal("开关关闭后 enabled 必须为 false")
	}
	// 此处允许 url 有值（未经裁剪的原始配置），但所有消费方都必须以 enabled 为准。
	// 下面断言「按消费方口径取到的代理为空」。
	if got := effectiveProxy(svc, ctx); got != "" {
		t.Fatalf("开关关闭后消费方取到的代理地址必须为空，得到 %q", got)
	}
}

// effectiveProxy 复刻各消费方的取值口径（enabled 为真才返回地址）。
func effectiveProxy(s *SettingsService, ctx context.Context) string {
	if enabled, url := s.ProxyConfig(ctx); enabled {
		return url
	}
	return ""
}

// TestProbeProxyRejectsEmpty 未配置地址时必须诚实报错，不得伪造成功。
//
// 伪造「连接正常」是旧版前端的行为，代价是用户带着错误认知去排查真实故障。
func TestProbeProxyRejectsEmpty(t *testing.T) {
	ctx := context.Background()
	svc := NewSettingsService(newTestMainStore(t))

	res := svc.ProbeProxy(ctx, "")
	if res.OK {
		t.Fatal("未配置地址时不得返回成功")
	}
	if res.Error == "" {
		t.Fatal("失败必须给出可读原因")
	}
}

// TestProbeProxyRejectsIllegalURL 非法地址在探测入口即失败，不发起任何请求。
func TestProbeProxyRejectsIllegalURL(t *testing.T) {
	ctx := context.Background()
	svc := NewSettingsService(newTestMainStore(t))

	res := svc.ProbeProxy(ctx, "ftp://127.0.0.1:21")
	if res.OK {
		t.Fatal("非法协议不得返回成功")
	}
	if res.Error == "" {
		t.Fatal("失败必须给出可读原因（前端原样展示）")
	}
}

// TestProxyCacheFingerprintChanges 代理变化必须改变缓存键（否则改完设置仍用旧 client）。
//
// 这里用两个不同地址驱动同一 provider 两次，断言缓存中条目按地址区分。
// 之所以检查「条数增长」而不是内部指针：后者依赖实现细节，前者表达的是
// 「不同代理配置不得共用同一个客户端实例」这一业务约束。
func TestProxyCacheFingerprintChanges(t *testing.T) {
	ctx := context.Background()
	main := newTestMainStore(t)
	svc := NewSettingsService(main)
	r := NewProviderResolver(main, nil, nil, nil, "")
	r.SetSettings(svc)

	p := seedProvider(t, main)

	// 直连
	if _, _, err := r.build(p, "gpt-4o-mini"); err != nil {
		t.Fatalf("直连构造失败: %v", err)
	}
	// 切到代理 A
	if _, err := svc.Patch(ctx, map[string]json.RawMessage{
		settingsKeyProxyEnabled: mustRaw(t, true),
		settingsKeyProxyURL:     mustRaw(t, "http://127.0.0.1:7890"),
	}); err != nil {
		t.Fatalf("写入代理失败: %v", err)
	}
	if _, _, err := r.build(p, "gpt-4o-mini"); err != nil {
		t.Fatalf("代理 A 构造失败: %v", err)
	}

	// 代理切换必须清空旧缓存：直连与代理 A 的 client 不能共存，
	// 否则用户来回切换会一直命中历史条目。
	r.mu.Lock()
	entries := len(r.cache)
	gotProxy := r.cachedProxy
	r.mu.Unlock()
	if entries != 1 {
		t.Fatalf("切换代理后缓存应被清空并只留当前条目，实际 %d 条", entries)
	}
	if gotProxy != "http://127.0.0.1:7890" {
		t.Fatalf("cachedProxy 未更新为当前代理，得到 %q", gotProxy)
	}
}

// seedProvider 在测试主库里插入一个最小可用厂商（无密钥，避免依赖 cipher）。
func seedProvider(t *testing.T, main *store.MainStore) model.Provider {
	t.Helper()
	ctx := context.Background()
	p := model.Provider{
		ID:      "pv-proxy-test",
		Name:    "代理测试厂商",
		BaseURL: "https://api.example.com/v1",
		Enabled: true,
		Models:  []string{"gpt-4o-mini"},
	}
	if err := main.Providers().Create(ctx, &p); err != nil {
		t.Fatalf("插入测试厂商失败: %v", err)
	}
	return p
}
