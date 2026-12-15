package webfetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"harness-go/internal/netproxy"
	"harness-go/pkg/toolapi"
)

// 代理接线后的安全回归测试。
//
// 核心命题（不可退让）：**开启代理不得削弱 SSRF 防护**。
// 旧代码用 `Proxy: nil` 来"防代理侧绕过私网拦截"，但那只是把风险藏起来的做法 ——
// 真正的防护来自「请求发出前就判定目标网段」这一前置检查。
// 代理只应改变出网路由，绝不能改变可达性判定。

// withProxySource 临时注入代理来源，测试结束自动恢复（避免污染其它用例）。
func withProxySource(t *testing.T, url string) {
	t.Helper()
	SetProxySource(func() string { return url })
	t.Cleanup(func() { SetProxySource(nil) })
}

// TestProxyEnabledStillBlocksPrivateTarget 代理开启时，私网/环回目标必须仍被拒绝。
//
// 若此断言失败，意味着「开了代理就能探测内网」——这是最严重的安全退化。
// 注意判定发生在构造请求之前，因此即使代理可用也不会发出任何请求。
func TestProxyEnabledStillBlocksPrivateTarget(t *testing.T) {
	withProxySource(t, "http://127.0.0.1:7890")

	private := []string{
		"http://127.0.0.1:8080/admin",
		"http://localhost:11434/api/tags",
		"http://192.168.1.1/",
		"http://10.0.0.5/",
		"http://[::1]:9000/",
	}
	for _, target := range private {
		res, err := fetchWebPage(context.Background(), nil, &toolapi.Call{
			Args: mustArgs(t, target),
		})
		if err != nil {
			t.Fatalf("目标 %s 不应返回 Go error（应为工具错误结果）: %v", target, err)
		}
		if !res.IsError {
			t.Fatalf("目标 %s 必须被 SSRF 防护拦截，实际放行了", target)
		}
		if !strings.Contains(res.Content, "SSRF 防护") {
			t.Fatalf("目标 %s 的错误文案应点明 SSRF 防护，得到: %s", target, res.Content)
		}
	}
}

// TestProxyInjectedIntoTransport 注入代理后 Transport.Proxy 必须非 nil。
//
// 这是「配置真的被消费了」的最小证据：若 Proxy 仍为 nil，
// 用户在设置里开关代理对抓取工具毫无影响 —— 正是改造前的问题。
func TestProxyInjectedIntoTransport(t *testing.T) {
	withProxySource(t, "127.0.0.1:7890") // 故意不给协议头，验证规整在链路上生效
	c := mustClient(t)
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("Transport 类型异常: %T", c.Transport)
	}
	if tr.Proxy == nil {
		t.Fatal("注入代理来源后 Proxy 必须非 nil（否则抓取工具完全不理会代理设置）")
	}
	// 回环目标仍应直连（防本地服务被绕进代理）。
	req, _ := http.NewRequest(http.MethodGet, "http://localhost:11434/", nil)
	if p, err := tr.Proxy(req); err != nil || p != nil {
		t.Fatalf("回环目标应直连，得到 proxy=%v err=%v", p, err)
	}
	// 外网目标应走代理。
	req2, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	if p, err := tr.Proxy(req2); err != nil || p == nil {
		t.Fatalf("外网目标应走代理，得到 proxy=%v err=%v", p, err)
	}
}

// TestIllegalProxySourceFailsLoudly 代理地址非法时必须明确失败，不得静默直连。
//
// 静默直连是最危险的一类降级：用户以为流量走了代理（真实 IP 已隐藏），
// 实际裸连目标并暴露来源地址。
func TestIllegalProxySourceFailsLoudly(t *testing.T) {
	withProxySource(t, "ftp://127.0.0.1:21")
	_, err := newHTTPClient()
	if err == nil {
		t.Fatal("非法代理地址必须让构造失败，而不是静默直连")
	}
}

// TestProxyTargetUsesRealProxy 端到端验证：请求确实经由代理发出。
//
// 用本地 httptest 服务器冒充「代理」，通过它收到的请求行确认流量经过代理，
// 而不是直接连到目标域名（这里用可解析但不存在的域名，直连必然失败）。
func TestProxyTargetUsesRealProxy(t *testing.T) {
	var seen string
	var mu = make(chan struct{}, 1)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// HTTP 代理收到的是绝对 URI（http://host/path），据此判定确实走了代理。
		select {
		case mu <- struct{}{}:
			seen = r.RequestURI
		default:
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied"))
	}))
	defer proxySrv.Close()

	withProxySource(t, proxySrv.URL)

	// 直接用 newHTTPClient 发一个目标为外网的请求；由于代理是该本地服务器，
	// 请求会被它响应（无需真实外网可达）。
	req, _ := http.NewRequest(http.MethodGet, "http://example-not-resolvable.invalid/page", nil)
	resp, err := mustClient(t).Do(req)
	if err != nil {
		t.Fatalf("经代理请求失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if !strings.Contains(seen, "example-not-resolvable.invalid") {
		t.Fatalf("代理未收到目标请求（说明请求没走代理），实际 RequestURI=%q", seen)
	}
}

// mustArgs 构造 fetch_web_page 的工具参数。
func mustArgs(t *testing.T, url string) []byte {
	t.Helper()
	return []byte(`{"url":"` + url + `"}`)
}

// 编译期断言：netproxy 的回环判定与本包 SSRF 判定口径一致性由测试保证，
// 此处仅确保依赖方向正确（插件 → netproxy，而非反向）。
var _ = netproxy.IsLoopbackHost
