package service

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"harness-go/internal/netproxy"
)

// ProxyProbeResult 代理连通性探测结果。
type ProxyProbeResult struct {
	// OK 探测是否成功（失败时 LatencyMS 无意义，为 0）。
	OK bool `json:"ok"`
	// LatencyMS 往返耗时（毫秒）。
	LatencyMS int64 `json:"latency_ms"`
	// Endpoint 实际探测成功的端点（失败时为空）。
	Endpoint string `json:"endpoint,omitempty"`
	// Error 失败原因（成功时为空）。前端应原样展示，不要吞掉。
	Error string `json:"error,omitempty"`
}

// proxyProbeTargets 探测端点（按顺序尝试，第一个成功即返回）。
//
// 选型理由：
//   - 用 204 极简端点而非首页：只验证「能否经代理出网 + TLS 握手」，
//     不下载正文，不受页面体积与地区重定向影响；
//   - 两个端点分属不同网络（Google / Cloudflare），单一服务被墙也能区分
//     「代理坏了」与「某个站点不可达」——这正是用户最需要区分的两类失败。
var proxyProbeTargets = []string{
	"https://www.gstatic.com/generate_204",
	"https://1.1.1.1/",
}

// proxyProbeTimeout 单端点探测超时。
//
// 6 秒的取法：家宽经代理到境外正常在 1~3s；超过 6s 基本可判定代理不通，
// 继续等只会让用户对着「测试中…」干等。两个端点合计上限约 12s。
const proxyProbeTimeout = 6 * time.Second

// ProbeProxy 用给定代理地址实测连通性（设置面板「测试连接」的服务端实现）。
//
// 传入空 url 时使用当前已保存的配置（前端「保存后测试」不必重复传参）。
//
// 语义边界（必须如实向前端传达）：
//   - 这里探测的是**代理本身的可用性**，不是「某个具体厂商能不能通」；
//   - 探测失败不等于代理配置写错了（可能是代理进程没起、节点失效、被墙）。
func (s *SettingsService) ProbeProxy(ctx context.Context, rawURL string) ProxyProbeResult {
	raw := rawURL
	if raw == "" {
		_, raw = s.ProxyConfig(ctx)
	}
	norm, err := netproxy.Normalize(raw)
	if err != nil {
		return ProxyProbeResult{Error: err.Error()}
	}
	if norm == "" {
		// 未填地址：不猜默认值去探测。用户没填就是没填，伪造「成功」是最坏的降级。
		return ProxyProbeResult{Error: "未配置代理地址（请填写如 http://127.0.0.1:7890 后再测试）"}
	}

	// 注意：这里**故意**允许探测地址本身是回环（127.0.0.1:7890 是本地代理的常态）。
	// netproxy 的回环直连规则作用于**目标**，不作用于代理端点本身。
	client, cErr := netproxy.Client(norm, proxyProbeTimeout)
	if cErr != nil {
		return ProxyProbeResult{Error: cErr.Error()}
	}

	var lastErr error
	for _, target := range proxyProbeTargets {
		start := time.Now()
		req, rErr := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
		if rErr != nil {
			lastErr = rErr
			continue
		}
		resp, dErr := client.Do(req)
		latency := time.Since(start).Milliseconds()
		if dErr != nil {
			lastErr = dErr
			continue
		}
		_ = resp.Body.Close()
		// 只要能收到响应（任意状态码）就说明链路通：代理本身可用。
		// 不接受 4xx/5xx 之外的严格判定，是因为部分公共端点会对 HEAD 返回 405。
		return ProxyProbeResult{OK: true, LatencyMS: latency, Endpoint: target}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("所有探测端点均无响应")
	}
	return ProxyProbeResult{Error: lastErr.Error()}
}
