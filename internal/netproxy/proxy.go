// Package netproxy 统一网络代理基础设施（协议规整 + 回环直连 + Transport/Client 工厂 + 子进程 env）。
//
// # 为什么要有这个包
//
// 「模型请求要走代理」「网页抓取要走代理」「终端命令要走代理」本质是同一件事：
// 复用同一个正向代理底座。若每个消费方各写一套 transport，会出现三种典型漂移：
//   - 一处补了 `http://` 前缀，另一处没补（`127.0.0.1:7890` 在 http.ProxyURL 下直接炸）；
//   - 一处记得回环直连，另一处忘了（本地 Ollama / 健康检查被绕进代理，失联或死循环）；
//   - 代理切换后只重建了部分客户端（改完设置要重启才生效）。
//
// 因此协议规整、回环白名单、客户端构造、env 变量生成全部收敛到本包。
//
// # 硬约束
//
//  1. 回环地址（localhost / 127.0.0.0/8 / ::1）**永不进代理**：否则本地模型服务与
//     内部健康检查会被送去远端代理，表现为「开了代理就连不上本地」或无限回环。
//  2. 代理配置为空 ⇒ 等价于直连（返回 nil Proxy），不产生任何副作用。
//  3. 代理不可用时**不做静默回退直连**：这是有意的。静默回退会让用户以为流量走了代理，
//     实际却裸连目标并暴露真实 IP —— 属于最危险的一类「看起来成功」。
package netproxy

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 支持的代理协议。socks5h 与 socks5 的区别只在「域名解析在哪一侧」，
// Go 标准库对两者的处理等价（均由代理侧解析），此处一并接受，避免用户按
// curl 习惯写 socks5h:// 却被拒。
const (
	SchemeHTTP    = "http"
	SchemeHTTPS   = "https"
	SchemeSOCKS5  = "socks5"
	SchemeSOCKS5H = "socks5h"
)

// noProxyHosts 强制直连的主机集合（回环白名单）。
//
// 用 map + 后缀判断而非正则：单次请求都要求值，够快且零分配。
var noProxyHosts = map[string]bool{
	"localhost": true,
	"127.0.0.1": true,
	"::1":       true,
	"[::1]":     true,
}

// EnvNoProxy NO_PROXY / no_proxy 的取值：与 noProxyHosts 保持同一口径。
// 面向 curl/git/npm/pip 等子进程工具，它们普遍只认这套逗号分隔格式，
// 因此必须显式下发，不能依赖「Go 侧判过了就没人会走代理」。
const EnvNoProxy = "localhost,127.0.0.1,::1"

// Normalize 规整用户输入的代理地址。
//
// 行为：
//   - 空串（含纯空白）⇒ 返回 ("", nil)，语义是「不使用代理」；
//   - 缺协议头（`127.0.0.1:7890`）⇒ 自动补 `http://`；
//   - 协议必须是 http / https / socks5 / socks5h，且必须有主机名；
//   - 其余一律返回错误（宁可入口失败，也不要存进库等发请求时才炸）。
//
// 口径必须与 service 层的 settingsValidators 完全一致，否则会出现
// 「能保存但跑不起来」或反之 —— 两边都调用本函数来保证单一真源。
func Normalize(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	// `127.0.0.1:7890` 这类缺协议头的输入：url.Parse 会把它当成
	// scheme=127.0.0.1 的怪东西，故先探测再补。
	if !strings.Contains(s, "://") {
		// 形如 `localhost:7890` / `127.0.0.1:7890` / `user:pass@host:port`
		// 都按 http 处理（与老版本 harness_mini 的 normalize_proxy_url 一致）。
		s = SchemeHTTP + "://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("代理地址不是合法 URL: %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case SchemeHTTP, SchemeHTTPS, SchemeSOCKS5, SchemeSOCKS5H:
	default:
		return "", fmt.Errorf("代理协议不支持: %q（合法协议: http|https|socks5）", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("代理地址缺少主机名: %q（应形如 http://127.0.0.1:7890）", raw)
	}
	// 统一小写 scheme，避免下游比较时再各自 ToLower。
	u.Scheme = strings.ToLower(u.Scheme)
	return u.String(), nil
}

// IsLoopbackHost 判定主机是否属于回环（需强制直连）。
//
// 处理三种形态：`localhost`、IP 字面量、带方括号的 IPv6。
// 域名一律返回 false —— DNS 重绑定属另一层议题，此处不做过度承诺。
func IsLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "" {
		return false
	}
	// 去掉端口（`127.0.0.1:8484`）；注意 IPv6 字面量形如 `[::1]:8484`，
	// 先按方括号剥壳再拆端口，否则 SplitHostPort 会因多个冒号报错。
	if strings.HasPrefix(h, "[") {
		if end := strings.Index(h, "]"); end > 0 {
			h = h[1:end]
		}
	} else if i := strings.LastIndex(h, ":"); i > 0 && strings.Count(h, ":") == 1 {
		h = h[:i]
	}
	if noProxyHosts[h] {
		return true
	}
	// 127.0.0.0/8 整段都算回环（不只 127.0.0.1）。
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// ProxyFunc 返回 http.Transport.Proxy 所需的回调。
//
// 回环目标返回 (nil, nil) 表示「本次请求不走代理」；其余返回代理 URL。
// 代理地址为空时直接返回 nil（= 使用 Go 默认策略：不用代理）。
func ProxyFunc(raw string) (func(*http.Request) (*url.URL, error), error) {
	norm, err := Normalize(raw)
	if err != nil {
		return nil, err
	}
	if norm == "" {
		return nil, nil
	}
	u, err := url.Parse(norm)
	if err != nil {
		return nil, fmt.Errorf("代理地址解析失败: %w", err)
	}
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return nil, nil
		}
		if IsLoopbackHost(req.URL.Hostname()) {
			return nil, nil // 回环强制直连
		}
		return u, nil
	}, nil
}

// TransportOptions 构造 Transport 的可选参数。
type TransportOptions struct {
	// MinTLSVersion 最低 TLS 版本；0 表示使用 Go 默认（TLS 1.2）。
	// 保留为字段是为了让 webfetch 这类有既有安全基线的调用方显式声明。
	MinTLSVersion uint16
	// DisableKeepAlives 关闭长连接（大批量短请求的抓取场景可选）。
	DisableKeepAlives bool
}

// Transport 按代理配置构造 http.Transport。
//
// 代理为空时返回一个**不含 Proxy 设置**的 transport（即 Go 默认的直连行为），
// 与既有「Proxy: nil」的客户端语义一致，不引入行为变化。
func Transport(raw string, opts TransportOptions) (*http.Transport, error) {
	proxyFn, err := ProxyFunc(raw)
	if err != nil {
		return nil, err
	}
	t := &http.Transport{
		Proxy:             proxyFn,
		DisableKeepAlives: opts.DisableKeepAlives,
		// 连接池参数与 Go 默认保持一致，仅显式写出便于将来调节。
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if opts.MinTLSVersion != 0 {
		t.TLSClientConfig = tlsConfig(opts.MinTLSVersion)
	}
	return t, nil
}

// Client 按代理配置构造 http.Client。timeout<=0 表示不设整体超时（由 ctx 控制）。
//
// 每次调用都新建 client：代理切换的热生效靠**调用方重新调用本函数**实现，
// 而不是在包内维护全局缓存 —— 全局缓存会带来「谁负责失效」的耦合，
// 且服务端是多会话并发，共享一个可变缓存的收益小于其风险。
func Client(raw string, timeout time.Duration) (*http.Client, error) {
	t, err := Transport(raw, TransportOptions{MinTLSVersion: tls12})
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: t, Timeout: timeout}, nil
}

// EnvVars 生成子进程应继承的代理环境变量。
//
// 返回 nil 表示「不注入任何变量」（代理未启用或地址为空），调用方直接跳过即可。
//
// 大小写六组都下发的原因：curl / git / wget 认小写，Java / 部分 Go 旧版本认大写，
// Python requests 两者都认。只写一组必然有工具漏网 —— 用户会得到
// 「curl 能通、npm 超时」这类极难归因的现象。
func EnvVars(raw string) (map[string]string, error) {
	norm, err := Normalize(raw)
	if err != nil {
		return nil, err
	}
	if norm == "" {
		return nil, nil
	}
	return map[string]string{
		"HTTP_PROXY":  norm,
		"HTTPS_PROXY": norm,
		"ALL_PROXY":   norm,
		"http_proxy":  norm,
		"https_proxy": norm,
		"all_proxy":   norm,
		"NO_PROXY":    EnvNoProxy,
		"no_proxy":    EnvNoProxy,
	}, nil
}
