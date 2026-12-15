package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// 网络代理配置的持久化回归测试集。
//
// 背景（真实缺陷，勿回退）：前端「设置 → 网络代理」的草稿字段 proxyEnabled / proxyUrl
// 曾经既不在 settingsWhitelist、也从未被提交链路 PATCH —— 用户点「应用」保存、
// 刷新页面后开关与地址全部回到默认，而界面已经 toast 了「设置已应用」。
// 这里把「服务端必须接受这两个键 + 能原样读回 + 脏地址在入口 400」钉死。

func mustRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	return raw
}

// TestProxySettingsKeysAreWhitelisted 两键必须命中白名单，否则 Patch 直接 400。
func TestProxySettingsKeysAreWhitelisted(t *testing.T) {
	for _, key := range []string{settingsKeyProxyEnabled, settingsKeyProxyURL} {
		if !settingsWhitelist[key] {
			t.Fatalf("%s 未加入 settingsWhitelist（Patch 会 400，界面表现为保存不上）", key)
		}
		if _, ok := settingsValidators[key]; !ok {
			t.Fatalf("%s 缺少值域校验器（脏值会静默入库）", key)
		}
	}
}

// TestProxySettingsRoundTrip 写入后必须能原样读回（模拟「保存 → 刷新页面重读」）。
func TestProxySettingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	main := newTestMainStore(t)
	svc := NewSettingsService(main)

	const targetURL = "http://127.0.0.1:7890"
	if _, err := svc.Patch(ctx, map[string]json.RawMessage{
		settingsKeyProxyEnabled: mustRaw(t, true),
		settingsKeyProxyURL:     mustRaw(t, targetURL),
	}); err != nil {
		t.Fatalf("Patch 代理配置失败: %v", err)
	}

	// 走 Get：前端刷新后正是读这个白名单快照来回填草稿。
	items, err := svc.Get(ctx)
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	var enabled bool
	if err := json.Unmarshal(items[settingsKeyProxyEnabled], &enabled); err != nil || !enabled {
		t.Fatalf("读回的开关应为 true，得到 raw=%s err=%v", items[settingsKeyProxyEnabled], err)
	}
	var gotURL string
	if err := json.Unmarshal(items[settingsKeyProxyURL], &gotURL); err != nil || gotURL != targetURL {
		t.Fatalf("读回的地址应为 %q，得到 raw=%s err=%v", targetURL, items[settingsKeyProxyURL], err)
	}

	// 便捷读取器与落库真值必须一致（两套实现漂移会再次造成「保存了但没生效」）。
	enabled2, url2 := svc.ProxyConfig(ctx)
	if !enabled2 || url2 != targetURL {
		t.Fatalf("ProxyConfig 与落库不一致: enabled=%v url=%q", enabled2, url2)
	}
}

// TestProxySettingsDefaultsWhenUnset 未写过时必须回落「关闭 + 空地址」，不得 panic。
func TestProxySettingsDefaultsWhenUnset(t *testing.T) {
	ctx := context.Background()
	svc := NewSettingsService(newTestMainStore(t))

	enabled, url := svc.ProxyConfig(ctx)
	if enabled || url != "" {
		t.Fatalf("未配置时应回落 (false, \"\")，得到 (%v, %q)", enabled, url)
	}
	// 主库未注入（nil 服务）同样必须诚实回落。
	nilSvc := NewSettingsService(nil)
	if e, u := nilSvc.ProxyConfig(ctx); e || u != "" {
		t.Fatalf("nil 服务应回落默认值，得到 (%v, %q)", e, u)
	}
}

// TestProxyURLValidation 脏地址必须在入口 400，绝不能静默入库等到发请求才炸。
//
// 注意语义边界（对齐老版本 harness_mini 的 normalize_proxy_url）：
// 「缺协议头」不算脏值 —— `127.0.0.1:7890` 会自动补成 `http://127.0.0.1:7890`，
// 因为这是用户照抄 Clash 面板时最高频的输入形态，拒掉它等于逼用户猜格式。
// 真正要拒的是「规整之后仍然不可用」的地址。
func TestProxyURLValidation(t *testing.T) {
	ctx := context.Background()
	svc := NewSettingsService(newTestMainStore(t))

	bad := []string{
		"http://",             // 缺主机
		"ftp://127.0.0.1:21",  // 协议不支持
		"://127.0.0.1:7890",   // 只有 scheme 分隔符
		"http:///nohost:8080", // Host 为空
	}
	for _, raw := range bad {
		if _, err := svc.Patch(ctx, map[string]json.RawMessage{
			settingsKeyProxyURL: mustRaw(t, raw),
		}); err == nil {
			t.Fatalf("非法代理地址 %q 应被拒绝", raw)
		} else if !strings.Contains(err.Error(), settingsKeyProxyURL) {
			t.Fatalf("错误文案应点明键名 %s，得到: %v", settingsKeyProxyURL, err)
		}
	}

	// 合法值：空串（显式清空）+ 三种协议 + 缺协议头（自动补 http://）。
	good := []string{
		"", "http://127.0.0.1:7890", "https://proxy.example.com:8443",
		"socks5://127.0.0.1:1080", "127.0.0.1:7890",
	}
	for _, raw := range good {
		if _, err := svc.Patch(ctx, map[string]json.RawMessage{
			settingsKeyProxyURL: mustRaw(t, raw),
		}); err != nil {
			t.Fatalf("合法代理地址 %q 不该被拒: %v", raw, err)
		}
	}

	// 开关必须是布尔值。json.Unmarshal 对 "yes" 字符串会失败 —— 正是我们要的失败。
	if _, err := svc.Patch(ctx, map[string]json.RawMessage{
		settingsKeyProxyEnabled: mustRaw(t, "yes"),
	}); err == nil {
		t.Fatal("非布尔的代理开关应被拒绝")
	}
}
