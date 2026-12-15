package netproxy

import (
	"net/http"
	"net/url"
	"testing"
)

// netproxy 是四类消费方（LLM / 网页抓取 / 终端命令）的共同底座，
// 任何一处口径漂移都会表现为「模型能通但 npm 超时」这类极难归因的现象。
// 本测试把协议规整、回环直连、env 变量三条硬约束钉死。

// TestNormalizeAddsSchemeForBareHost 缺协议头必须自动补 http://。
//
// 这是最高频的用户输入形态（照抄 Clash 面板的 `127.0.0.1:7890`）。
// 若直接透传给 http.ProxyURL，会因 scheme 解析异常导致请求全部失败。
func TestNormalizeAddsSchemeForBareHost(t *testing.T) {
	cases := []struct{ in, want string }{
		{"127.0.0.1:7890", "http://127.0.0.1:7890"},
		{"localhost:1080", "http://localhost:1080"},
		{"  http://127.0.0.1:7890  ", "http://127.0.0.1:7890"}, // 首尾空白需 trim
		{"socks5://127.0.0.1:1080", "socks5://127.0.0.1:1080"},
		{"SOCKS5H://127.0.0.1:1080", "socks5h://127.0.0.1:1080"}, // scheme 统一小写
		{"https://proxy.example.com:8443", "https://proxy.example.com:8443"},
	}
	for _, c := range cases {
		got, err := Normalize(c.in)
		if err != nil {
			t.Fatalf("Normalize(%q) 不应报错: %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("Normalize(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestNormalizeEmptyMeansDirect 空串语义必须是「不使用代理」，而不是错误。
//
// 前端允许用户清空地址框保存，此时应当等价于直连；若返回错误，
// 「清空后保存」会被判失败，用户会以为设置坏了。
func TestNormalizeEmptyMeansDirect(t *testing.T) {
	for _, in := range []string{"", "   ", "\t\n"} {
		got, err := Normalize(in)
		if err != nil {
			t.Fatalf("Normalize(%q) 空值不应报错: %v", in, err)
		}
		if got != "" {
			t.Fatalf("Normalize(%q) 应返回空串，得到 %q", in, got)
		}
	}
}

// TestNormalizeRejectsIllegal 非法值必须入口失败，绝不静默入库。
func TestNormalizeRejectsIllegal(t *testing.T) {
	bad := []string{
		"http://",             // 缺主机
		"ftp://127.0.0.1:21",  // 协议不支持
		"://127.0.0.1:7890",   // 只有 scheme 分隔符
		"http:///nohost:8080", // Host 为空
	}
	for _, in := range bad {
		if _, err := Normalize(in); err == nil {
			t.Fatalf("Normalize(%q) 应当报错", in)
		}
	}
}

// TestIsLoopbackHost 回环判定：localhost 与 127.0.0.0/8 全段、::1 都要命中。
//
// 漏判的后果不是「少走一点代理」，而是本地模型服务（Ollama）被送进代理后
// 完全不可用，或健康检查形成死循环。
func TestIsLoopbackHost(t *testing.T) {
	loop := []string{
		"localhost", "LOCALHOST", "127.0.0.1", "127.0.0.5", "127.1.2.3",
		"::1", "[::1]", "127.0.0.1:8484", "[::1]:8484", "localhost:3000",
	}
	for _, h := range loop {
		if !IsLoopbackHost(h) {
			t.Fatalf("%q 应判定为回环（必须直连）", h)
		}
	}
	notLoop := []string{
		"", "example.com", "8.8.8.8", "192.168.1.1", // 私网但非回环：仍应走代理
		"api.openai.com", "10.0.0.1",
	}
	for _, h := range notLoop {
		if IsLoopbackHost(h) {
			t.Fatalf("%q 不该判定为回环", h)
		}
	}
}

// TestProxyFuncLoopbackBypassesProxy 回环请求必须返回 nil（=直连）。
func TestProxyFuncLoopbackBypassesProxy(t *testing.T) {
	fn, err := ProxyFunc("http://127.0.0.1:7890")
	if err != nil {
		t.Fatalf("ProxyFunc 失败: %v", err)
	}
	if fn == nil {
		t.Fatal("配置了代理时 ProxyFunc 不应返回 nil")
	}

	local, _ := url.Parse("http://localhost:11434/api/tags")
	if p, err := fn(&http.Request{URL: local}); err != nil || p != nil {
		t.Fatalf("回环目标应直连（proxy=nil），得到 proxy=%v err=%v", p, err)
	}

	remote, _ := url.Parse("https://api.openai.com/v1/models")
	p, err := fn(&http.Request{URL: remote})
	if err != nil {
		t.Fatalf("外网目标不应报错: %v", err)
	}
	if p == nil || p.Host != "127.0.0.1:7890" {
		t.Fatalf("外网目标应走代理，得到 %v", p)
	}
}

// TestProxyFuncEmptyIsNil 无代理配置时返回 nil 回调（Go 默认直连行为）。
func TestProxyFuncEmptyIsNil(t *testing.T) {
	fn, err := ProxyFunc("")
	if err != nil {
		t.Fatalf("空代理不应报错: %v", err)
	}
	if fn != nil {
		t.Fatal("空代理应返回 nil ProxyFunc（即直连）")
	}
}

// TestTransportRespectsTLSFloor 显式声明 TLS 下限时必须落到 TLSClientConfig。
func TestTransportRespectsTLSFloor(t *testing.T) {
	tr, err := Transport("http://127.0.0.1:7890", TransportOptions{MinTLSVersion: tls12})
	if err != nil {
		t.Fatalf("Transport 失败: %v", err)
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls12 {
		t.Fatalf("TLS 下限未生效: %+v", tr.TLSClientConfig)
	}
	if tr.Proxy == nil {
		t.Fatal("Transport.Proxy 未接线（代理配置会被静默忽略）")
	}
	// 绝不能顺手打开证书跳过校验。
	if tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("不得开启 InsecureSkipVerify")
	}
}

// TestEnvVarsSixCaseAndNoProxy 六组大小写变量 + NO_PROXY 必须齐全。
//
// 只下发一组是经典漏网点：curl 认小写、Java 认大写，
// 用户会得到「curl 通但 npm 超时」的现象。
func TestEnvVarsSixCaseAndNoProxy(t *testing.T) {
	env, err := EnvVars("127.0.0.1:7890") // 故意不给协议头，验证规整生效
	if err != nil {
		t.Fatalf("EnvVars 失败: %v", err)
	}
	const want = "http://127.0.0.1:7890"
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if env[k] != want {
			t.Fatalf("%s = %q，期望 %q", k, env[k], want)
		}
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if env[k] != EnvNoProxy {
			t.Fatalf("%s = %q，期望 %q", k, env[k], EnvNoProxy)
		}
	}
}

// TestEnvVarsEmptyIsNil 未配置代理时不注入任何变量（不改动子进程环境）。
func TestEnvVarsEmptyIsNil(t *testing.T) {
	env, err := EnvVars("")
	if err != nil {
		t.Fatalf("空代理不应报错: %v", err)
	}
	if env != nil {
		t.Fatalf("空代理应返回 nil，得到 %v", env)
	}
}
