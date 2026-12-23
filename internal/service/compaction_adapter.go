package service

// 上下文压缩的装配层（把 compact 包接到 agent.Compactor 端口上）。
//
// # 为什么需要这层适配
//
//   - compact 包刻意不依赖 agent（否则 agent → compact → agent 循环依赖）；
//   - agent 也刻意不依赖 compact（它是内核，只认端口）。
//
// 因此由 service 层做双向适配：这是唯一同时可见两侧类型的地方。
// 这与 BudgetGate 放在 service 的理由完全一致（缺口清单 §2 缺口 1 的落位方案）。
//
// # 为什么按会话动态构造 Service
//
// 本项目存储是「每会话一个独立 SQLite 库」，压缩表也在会话库内。
// 但 compact.Service 被设计为**无状态**（好并发、好测试）。
// 二者结合的解法：CompactionAdapter 持有会话库与摘要器，每次调用按
// SessionID 现场组装一个绑定该会话的 compact.Service。
//
// 这样既保持了 compact 包与存储布局无关，又天然实现了会话隔离。

import (
	"context"
	"fmt"
	"io"
	"strings"

	"harness-go/internal/agent"
	"harness-go/internal/compact"
	"harness-go/internal/llm"
	"harness-go/internal/model"
	"harness-go/internal/store"
)

// CompactionAdapter 把 compact 包适配为 agent.Compactor。
type CompactionAdapter struct {
	// Sessions 会话库（按 sessionID 定位压缩表所在库）。
	Sessions *store.SessionStore
	// SummarizerFor 返回摘要器。入参为会话 ID 与会话绑定的 model_ref（均由引擎提供）。
	//
	// 会话 ID 必传：摘要请求同样要带服务会话 ID 做网关路由/缓存亲和，
	// 否则同一会话的正文轮与摘要轮会落到不同路由桶（缓存命中率被人为砍掉一半）。
	SummarizerFor func(ctx context.Context, sessionID, modelRef string) compact.Summarizer
	// Now 时钟注入（测试用）；nil 时用 time.Now。
	Now func() int64
}

// 编译期断言：适配器必须满足 agent 端口。
var _ agent.Compactor = (*CompactionAdapter)(nil)

// NeedsCompaction 实现 agent.Compactor：委托 compact.Evaluate。
//
// 复用 compact.Evaluate 而不是在这里重写一遍阈值判断，是刻意为之：
// 水位的唯一真源必须在 compact 包（那里有单测锁定 80% 边界）。
// 若两处各写一份，将来调阈值必然漂移——这正是"同一规则两个实现"的经典腐化点。
func (a *CompactionAdapter) NeedsCompaction(used, limit int) bool {
	return compact.Evaluate(used, limit).NeedsCompaction
}

// service 为指定会话构造一个绑定其存储的压缩服务。
func (a *CompactionAdapter) service(ctx context.Context, sessionID, modelRef string) (*compact.Service, error) {
	if a.Sessions == nil {
		return nil, fmt.Errorf("service: 压缩适配器缺少会话库")
	}
	st := newSessionCompactionStore(a.Sessions, sessionID)
	sm := a.SummarizerFor(ctx, sessionID, modelRef)
	if sm == nil {
		return nil, fmt.Errorf("service: 无可用摘要器")
	}
	return compact.New(compact.Options{
		Store:      st,
		Summarizer: sm,
		Now:        a.Now,
	})
}

// Compact 实现 agent.Compactor。
func (a *CompactionAdapter) Compact(ctx context.Context, req agent.CompactRequest) (agent.CompactResult, error) {
	svc, err := a.service(ctx, req.SessionID, req.ModelRef)
	if err != nil {
		// 装配失败不是致命错误：压缩是优化项，退回原样继续跑。
		// 但仍要如实报告"没压"的原因（没摘要器/没会话库属于配置问题）。
		return agent.CompactResult{Skipped: true, SkipReason: compact.SkipReasonNotConfigured}, nil
	}
	res, cerr := svc.CompactIfNeeded(ctx, req.Used, req.Limit, req.Messages, req.Running)
	// ErrSummaryTooLong 是「本次不值得压」，对引擎而言等同于未压缩，
	// 不应作为错误上报——否则引擎会记录一条无意义的告警。
	if cerr != nil && !isNoopCompactionError(cerr) {
		return agent.CompactResult{
			Skipped:    true,
			SkipReason: compact.SkipReasonSummaryFailed,
		}, cerr
	}
	if !res.Compacted {
		// 原因码透传：这是「为什么长会话没压缩」的唯一可观测答案。
		return agent.CompactResult{
			Skipped:    true,
			SkipReason: res.SkipReason,
		}, nil
	}
	return agent.CompactResult{
		Compacted:        true,
		StartSeq:         res.Record.StartSeq,
		EndSeq:           res.Record.EndSeq,
		ReplacedMessages: res.Record.ReplacedMessages,
		SavedTokens:      res.Record.ReplacedTokens,
		Summary:          res.Record.SummaryMarkdown,
	}, nil
}

// History 实现 agent.Compactor：返回叠加摘要后的历史。
func (a *CompactionAdapter) History(ctx context.Context, sessionID string, msgs []model.Message) ([]llm.Message, error) {
	svc, err := a.service(ctx, sessionID, "")
	if err != nil {
		// 无法构造服务时退回未压缩历史：宁可多花 token，也不能让会话卡死。
		return compact.History(msgs, nil), nil
	}
	return svc.LoadHistory(ctx, msgs)
}

// isNoopCompactionError 判断「压缩没做成但不能算失败」的错误。
func isNoopCompactionError(err error) bool {
	// 用 Error() 比较而非 errors.Is：compact 包不应把内部哨兵错误
	// 暴露成跨包契约（那会让两个包的演进互相牵制）。
	return strings.Contains(err.Error(), "摘要未短于原区间")
}

// LLMSummarizer 用当前会话的模型实现 compact.Summarizer。
type LLMSummarizer struct {
	Provider llm.Provider
	Model    string
	// SessionID 服务会话 ID：摘要请求与正文请求共用同一路由桶（网关缓存亲和）。
	SessionID string
	// MaxTokens 摘要输出上限（摘要本身就该短，硬限避免模型长篇大论）。
	MaxTokens int
}

// 编译期断言：必须满足 compact.Summarizer。
var _ compact.Summarizer = (*LLMSummarizer)(nil)

// Summarize 实现 compact.Summarizer。
//
// 只取正文增量，忽略 reasoning：思考过程对摘要没有价值，却会占满输出预算。
//
// # 为什么必须记录 reasoning 与 finish_reason（2026-12 缺陷修复）
//
// 旧实现把 reasoning 完全丢弃、也不看 finish_reason，于是「正文为空」只有一种
// 解释——「模型没输出」。实际上它至少有三类成因，且处置方式完全不同：
//   - 思考过程吃光了输出预算：content 恒空、reasoning 长篇、finish_reason=length；
//   - 模型只思考不落笔（部分 reasoning 模型在指令含「结构化输出」时的已知行为）；
//   - provider 真的返回空。
//
// 无法区分它们，压缩就会反复以同一个笼统原因 `summary_empty` 失败且无从下手。
// 因此这里把「有无 reasoning / 结束原因」编码进**错误文案**，由 compact 层
// 按文案前缀映射为细分原因码（沿用该包既有的「按 Error() 文本比较」约定，
// 不引入跨包哨兵错误类型）。
func (s *LLMSummarizer) Summarize(ctx context.Context, prompt string) (string, error) {
	if s.Provider == nil {
		return "", fmt.Errorf("service: 摘要器缺少 provider")
	}
	maxTokens := s.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultSummaryMaxTokens
	}
	stream, err := s.Provider.ChatStream(ctx, llm.ChatRequest{
		Model:     s.Model,
		SessionID: s.SessionID,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: prompt},
		},
		MaxTokens: maxTokens,
	})
	if err != nil {
		return "", fmt.Errorf("service: 摘要请求失败: %w", err)
	}
	defer stream.Close()

	var b strings.Builder
	// reasoning 单独累积：既不混入正文（会污染摘要），也不直接丢弃
	// （空正文时它是判断「思考吃光预算」的唯一证据）。
	var reasoning strings.Builder
	finishReason := ""
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			// 已有部分内容时返回已有内容：残摘要仍可能有用，
			// 且总比让整次压缩失败要好（压缩是优化项）。
			if b.Len() > 0 {
				return b.String(), nil
			}
			return "", fmt.Errorf("service: 摘要流读取失败: %w", err)
		}
		if chunk.Delta != "" {
			b.WriteString(chunk.Delta)
		}
		if chunk.Reasoning != "" {
			reasoning.WriteString(chunk.Reasoning)
		}
		if chunk.FinishReason != "" {
			finishReason = chunk.FinishReason
		}
	}
	if b.Len() == 0 {
		// 空正文必须**带证据**返回错误，而不是返回 ("", nil) 让上层猜。
		// 标记取自 compact 包常量（单一真源，见 compact.SummaryErrMarker*），
		// 避免两个包各写一份字符串后悄悄漂移。
		switch {
		case reasoning.Len() > 0:
			return "", fmt.Errorf("service: 摘要未落正文（%s）仅产生思考内容，finish_reason=%s，思考 %d 字符",
				compact.SummaryErrMarkerReasoningOnly, orNone(finishReason), reasoning.Len())
		case finishReason == "length":
			return "", fmt.Errorf("service: 摘要输出被截断（%s）finish_reason=length，max_tokens=%d",
				compact.SummaryErrMarkerTruncated, maxTokens)
		default:
			return "", fmt.Errorf("service: 摘要正文为空（%s）finish_reason=%s",
				compact.SummaryErrMarkerEmpty, orNone(finishReason))
		}
	}
	return b.String(), nil
}

// defaultSummaryMaxTokens 摘要输出上限默认值。
//
// 为什么是 4096 而不是 2048（2026-12 缺陷修复）：
// 摘要 prompt 只要求 ≤800 字，看似 2048 足够；但 reasoning 系模型会**先花
// 输出预算思考**，2048 极易被思考吃光后正文为空 —— 这正是
// `agent.compaction_skipped / summary_empty` 的真实成因之一。
// 摘要本身是廉价调用，把上限抬到 4096 换来「思考留够空间」，性价比极高。
const defaultSummaryMaxTokens = 4096

// orNone 空值展示为 none，避免错误文案里出现空洞的 "finish_reason="。
func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
