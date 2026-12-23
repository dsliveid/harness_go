package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"harness-go/internal/llm"
	"harness-go/internal/prompt"
)

// ============ 尾段通道与语言口径 ============
//
// # 历史（重要，别再走回头路）
//
// 2026-11 曾因「思考过程大量英文」在 DynamicTail 每步注入一句
// 「（系统提示：本轮思考过程请使用简体中文，不要切换成英文。）」。
// 2026-12 复盘后移除，理由：
//  1. 老版本 harness_mini 从未约束思考语言（只约束「与用户交流」），用户对老版本
//     的使用体验是认可的，属于**向既有基线回退**；
//  2. 该句贴在上下文尾部近场（注意力权重最高），每步重复，且为否定式表述
//     （「不要切换成英文」反而激活语言判定）；
//  3. 「（系统提示：…）」是可应答的对话语用，会诱发「收到，我会继续用简体中文」
//     这类纯噪声元话语，挤占思考预算。
//
// 现在只保留一条不变量：
//
//	语言条款只约束**正文**（用户可见的交付物），不得强加于思考通道；
//	且任何语言/进度类提示都**绝不**进 SystemBase（污染稳定前缀 = 击穿 KV 缓存）。

// TestJoinTailSectionsSkipsEmpty 尾段拼接必须跳过空段（否则末轮会多出空行）。
func TestJoinTailSectionsSkipsEmpty(t *testing.T) {
	if got := joinTailSections("", "  ", "A"); got != "A" {
		t.Fatalf("空段应被跳过，得到 %q", got)
	}
	if got := joinTailSections("A", "B"); got != "A\n\nB" {
		t.Fatalf("相邻段应以空行分隔，得到 %q", got)
	}
	if got := joinTailSections(); got != "" {
		t.Fatalf("无段时应返回空串，得到 %q", got)
	}
}

// okBuildResult 构造一个不会触发降级/超预算的组装结果。
//
// 为什么需要：capturingBuilder 返回零值 BuildResult 时 OverBudget=false 恰好可用，
// 但显式给出非零 Total 更贴近真实路径，避免「靠零值偶然通过」。
func okBuildResult() prompt.BuildResult {
	return prompt.BuildResult{Breakdown: prompt.Breakdown{Total: 100}}
}

// TestSystemBasePassesThroughUntouched 端到端验证：引擎不得篡改 SystemBase。
//
// 为什么这条重要：SystemBase 是**稳定前缀**，一旦按步变化，provider 前缀缓存
// （KV cache / prompt cache）每轮全废。历史教训：曾有人图省事把提示塞进 system，
// 导致长会话成本与延迟双双劣化。这里用真实 Builder + 捕获 provider 锁死。
func TestSystemBasePassesThroughUntouched(t *testing.T) {
	var captured llm.ChatRequest
	provider := &capturingProvider{
		rounds: [][]llm.Chunk{{{Delta: "好"}, {Usage: &llm.Usage{TotalTokens: 1}}}},
		onReq:  func(r llm.ChatRequest) { captured = r },
	}
	// 不覆盖 Builder：用 newTestEngine 默认的真实 Builder
	eng, _, _, _ := newTestEngine(t, provider)

	req := baseRunRequest()
	if err := eng.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute 失败: %v", err)
	}

	if captured.System != req.SystemBase {
		t.Fatalf("引擎不得篡改 SystemBase（会击穿前缀缓存）:\n得到: %q\n期望: %q", captured.System, req.SystemBase)
	}
	if len(captured.Messages) == 0 {
		t.Fatal("应至少有一条消息")
	}
	last := captured.Messages[len(captured.Messages)-1]
	if last.Role != llm.RoleUser {
		t.Fatalf("最后一条应为 user，得到 %s", last.Role)
	}
	if !strings.Contains(last.Content, "你好") {
		t.Fatalf("用户输入必须原样送达模型: %q", last.Content)
	}
}

// TestDynamicTailCarriesNoLanguageAnchor 语言约束不得回到 DynamicTail 近场。
//
// 这是本次口径回退的防倒退闸门：DynamicTail 贴着本轮 user 消息，
// 任何放进去的指令都享有最高注意力权重。语言属于**稳定偏好**，
// 应留在稳定前缀（SOP）里，不得每步在近场重复施压。
func TestDynamicTailCarriesNoLanguageAnchor(t *testing.T) {
	b := &capturingBuilder{res: okBuildResult()}
	provider := &fakeProvider{rounds: [][]llm.Chunk{{{Delta: "好"}, {Usage: &llm.Usage{TotalTokens: 1}}}}}
	eng, _, _, _ := newTestEngine(t, provider, func(d *Deps) { d.Builder = b })

	if err := eng.Execute(context.Background(), baseRunRequest()); err != nil {
		t.Fatalf("Execute 失败: %v", err)
	}
	for _, banned := range []string{"中文", "English", "语言", "系统提示"} {
		if strings.Contains(b.last.DynamicTail, banned) {
			t.Fatalf("DynamicTail 不得包含语言类近场指令（命中 %q），实际: %q", banned, b.last.DynamicTail)
		}
	}
}

// TestSessionIDReachesModelRequest 端到端验证：服务会话 ID 真的随每次模型请求发出。
//
// 为什么要锁这条：会话路由 ID 曾只在**适配器构造时**随机生成一次，而 provider 按
// 厂商+模型缓存复用，于是同一厂商下所有会话共用一个路由键——据会话做缓存亲和的
// 网关（opencode zen 等）就无法把不同会话分桶，前缀缓存被白白击穿。
// 这里断言引擎把 RunRequest.SessionID 一路透传到 ChatRequest.SessionID。
func TestSessionIDReachesModelRequest(t *testing.T) {
	var captured llm.ChatRequest
	provider := &capturingProvider{
		rounds: [][]llm.Chunk{{{Delta: "好"}, {Usage: &llm.Usage{TotalTokens: 1}}}},
		onReq:  func(r llm.ChatRequest) { captured = r },
	}
	eng, _, _, _ := newTestEngine(t, provider)

	req := baseRunRequest()
	req.SessionID = "sess-abc123"
	if err := eng.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute 失败: %v", err)
	}
	if captured.SessionID != "sess-abc123" {
		t.Fatalf("会话 ID 必须透传到模型请求，得到 %q", captured.SessionID)
	}
}

// capturingProvider 记录每次实际发给模型的请求（fakeProvider 只回放预设轮次，
// 不暴露请求体，无法验证「模型到底看到了什么」）。
type capturingProvider struct {
	rounds [][]llm.Chunk
	idx    int
	onReq  func(llm.ChatRequest)
	mu     sync.Mutex
}

func (p *capturingProvider) Name() string { return "capturing" }

func (p *capturingProvider) ChatStream(_ context.Context, req llm.ChatRequest) (llm.Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.onReq != nil {
		p.onReq(req)
	}
	if p.idx >= len(p.rounds) {
		return nil, errors.New("capturingProvider: 没有更多预设轮次")
	}
	chunks := p.rounds[p.idx]
	p.idx++
	return &fakeStream{chunks: chunks}, nil
}
