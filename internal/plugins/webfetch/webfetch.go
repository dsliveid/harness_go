package webfetch

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"harness-go/internal/netproxy"
	"harness-go/internal/pluginkit"
	"harness-go/pkg/toolapi"
)

const (
	maxBodyBytes = 1 << 20
	defaultChars = 16000
	fetchTimeout = 30 * time.Second

	maxCharsCeiling = 65536 // 正文上限（钳制）
	maxRedirects    = 5     // 重定向跳数上限
)

// fetchWebPage 抓取 URL 并提取正文文本。
func fetchWebPage(ctx context.Context, host toolapi.Host, call *toolapi.Call) (*toolapi.Result, error) {
	var args struct {
		URL      string `json:"url"`
		MaxChars int    `json:"max_chars"`
	}
	if err := pluginkit.DecodeArgs(call.Args, &args); err != nil {
		return pluginkit.ErrorResult("fetch_web_page: %v", err), nil
	}
	u, err := url.Parse(strings.TrimSpace(args.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return pluginkit.ErrorResult("fetch_web_page: URL 非法（仅 http/https）: %q", args.URL), nil
	}
	if err := guardPrivateHost(u.Hostname()); err != nil {
		return pluginkit.ErrorResult("fetch_web_page: %v", err), nil
	}
	maxChars := clampMaxChars(args.MaxChars)

	client, cErr := newHTTPClient()
	if cErr != nil {
		// 代理配置非法：明确报错，不静默直连（静默直连会泄露真实 IP 且让用户误判）。
		return pluginkit.ErrorResult("fetch_web_page: 网络代理配置无效: %v", cErr), nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return pluginkit.ErrorResult("fetch_web_page: 构造请求失败: %v", err), nil
	}
	req.Header.Set("User-Agent", "harness-go-webfetch/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return pluginkit.ErrorResult("fetch_web_page: 请求失败: %v", err), nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return pluginkit.ErrorResult("fetch_web_page: HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode)), nil
	}
	ct := resp.Header.Get("Content-Type")
	if !isTextType(ct) {
		return pluginkit.ErrorResult("fetch_web_page: 不支持的类型 %q（仅文本/HTML）", ct), nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return pluginkit.ErrorResult("fetch_web_page: 读取失败: %v", err), nil
	}
	return buildResult(string(body), ct, args.URL, resp.StatusCode, maxChars), nil
}

// buildResult 把响应体转换为工具结果：状态码 → 类型 → 体积上限 → 正文提取 → 字符截断。
func buildResult(body, ct, srcURL string, status, maxChars int) *toolapi.Result {
	if status != http.StatusOK {
		return pluginkit.ErrorResult("fetch_web_page: HTTP %d %s", status, http.StatusText(status))
	}
	if !isTextType(ct) {
		return pluginkit.ErrorResult("fetch_web_page: 不支持的类型 %q（仅文本/HTML）", ct)
	}
	if len(body) > maxBodyBytes {
		body = body[:maxBodyBytes]
	}
	text := extractText(body, ct)
	if text == "" {
		return pluginkit.ErrorResult("fetch_web_page: 页面无可提取文本")
	}
	return pluginkit.TextResult("%s\n\n[来源 %s，状态 %d，原文 %d 字节]",
		pluginkit.TruncateRunes(text, maxChars), srcURL, status, len(body))
}

// clampMaxChars 归一化 max_chars（<=0 取默认，超过上限钳制）。
func clampMaxChars(n int) int {
	if n <= 0 {
		return defaultChars
	}
	if n > maxCharsCeiling {
		return maxCharsCeiling
	}
	return n
}

// proxySource 抓取通道使用的代理地址来源（装配期由 service 层注入）。
//
// 为什么用包级变量而不是构造参数：webfetch 是插件，插件实例由注册表统一构造，
// 不持有 SettingsService。用可注入的函数变量既能保持插件无依赖，
// 又避免了「在插件里直接读库」这种破坏分层的做法。
//
// 未注入时返回空串 = 直连：与改造前（Proxy=nil）行为完全一致，
// 保证既有单测与第三方宿主不受影响。
var proxySource = func() string { return "" }

// SetProxySource 装配期注入代理来源（传 nil 恢复直连）。
//
// 每次抓取都会调用它，因此实现方应实时读配置以实现「改完设置立即生效」。
func SetProxySource(fn func() string) {
	if fn == nil {
		proxySource = func() string { return "" }
		return
	}
	proxySource = fn
}

// newHTTPClient 构造抓取客户端（安全参数集中于此，便于单测断言）。
//   - TLS 最低 1.2；
//   - Proxy：按当前网络代理配置（空 = 直连），**但回环地址永远直连**；
//   - CheckRedirect：跳数上限 + 每一跳都重新校验目标网段（防重定向绕过 SSRF 防护）。
//
// ⚠️ 安全顺序（不可调换）：SSRF 私网拦截在**构造请求之前**由 guardPrivateHost 完成，
// 代理只影响「出网路由」，不改变可达性判定。因此开启代理不会让请求更容易打到内网 ——
// 内网目标在进 transport 之前就已被拒。
func newHTTPClient() (*http.Client, error) {
	proxyFn, err := netproxy.ProxyFunc(proxySource())
	if err != nil {
		// 代理配置非法时明确失败，绝不静默降级为直连（否则用户以为走了代理，实际裸连）。
		return nil, err
	}
	return &http.Client{
		Timeout: fetchTimeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
			Proxy:           proxyFn,
		},
		CheckRedirect: checkRedirect,
	}, nil
}

// checkRedirect 重定向策略：限跳 + 每跳重新做 SSRF 网段校验。
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("重定向次数超限")
	}
	// 每一跳都重新校验目标网段（防重定向绕过 SSRF 防护）
	return guardPrivateHost(req.URL.Hostname())
}

// guardPrivateHost 拦截环回/私有/链路本地网段（SSRF 防护）。
func guardPrivateHost(hostname string) error {
	hostname = strings.Trim(hostname, "[]")
	if hostname == "localhost" {
		return fmt.Errorf("目标被拦截：环回地址（SSRF 防护）")
	}
	ip := net.ParseIP(hostname)
	if ip == nil {
		// 域名：允许（解析后的实际连接仍由系统栈完成；DNS 重绑定防护属后续增强，
		// 依赖私网 IP 直连拦截已覆盖绝大多数探测面）
		return nil
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
		return fmt.Errorf("目标被拦截：私有/环回网段 %s（SSRF 防护）", ip)
	}
	return nil
}

func isTextType(ct string) bool {
	ct = strings.ToLower(ct)
	return strings.HasPrefix(ct, "text/") || strings.Contains(ct, "json") ||
		strings.Contains(ct, "xml") || strings.Contains(ct, "html") || ct == ""
}

// extractText 去标签近似提取正文（HTML）；纯文本原样保留。
func extractText(body, ct string) string {
	if !strings.Contains(ct, "html") {
		return body
	}
	var b strings.Builder
	depth := 0
	inScript := false
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '<' {
			if depth == 0 && !inScript {
				b.WriteByte(c)
			}
			continue
		}
		end := strings.IndexByte(body[i:], '>')
		if end < 0 {
			break
		}
		tag := strings.ToLower(body[i+1 : i+end])
		inScript = strings.HasPrefix(tag, "script") || (inScript && !strings.HasPrefix(tag, "/script"))
		if strings.HasPrefix(tag, "br") || strings.HasPrefix(tag, "/p") || strings.HasPrefix(tag, "p ") ||
			strings.HasPrefix(tag, "div") || strings.HasPrefix(tag, "/div") || strings.HasPrefix(tag, "li") ||
			strings.HasPrefix(tag, "/h") || strings.HasPrefix(tag, "h1") || strings.HasPrefix(tag, "tr") {
			b.WriteByte('\n')
		}
		depth = 0 // 简化：不跟踪嵌套，标签间内容保留
		i += end
	}
	// 压缩空白
	var out strings.Builder
	prevSpace := false
	for _, r := range b.String() {
		if r == ' ' || r == '\t' {
			if !prevSpace {
				out.WriteRune(' ')
			}
			prevSpace = true
			continue
		}
		prevSpace = r == '\n'
		out.WriteRune(r)
	}
	return strings.TrimSpace(out.String())
}
