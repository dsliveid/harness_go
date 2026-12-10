// Package prompt 负责上下文组装与 token 预算。
//
// 命名说明：不叫 context，避免与标准库冲突（docs/架构设计文档.md §4.2）。
//
// 组装顺序（前缀稳定，保护 provider 前缀缓存）：
//
//	[基础系统提示] → [SOP 全量] → [项目摘要] → [deferred 工具索引]
//	→ [历史消息] → [动态段 + 本轮输入]（动态内容必须置尾）
//
// 工具分层（docs/插件体系设计.md §3.3）：
//   - core      → 全量定义进 tools 数组
//   - deferred  → 只把「名称 + 一行描述」放进 system 索引段
//   - on_demand → 完全不注入（模型不可自主发现）
package prompt

import (
	"encoding/json"
	"fmt"
	"strings"

	"harness-go/internal/llm"
	"harness-go/internal/tokenizer"
)

// Tier 工具注入档位。
type Tier string

const (
	// TierCore 基础工具：全量定义注入
	TierCore Tier = "core"
	// TierDeferred 按需工具：仅名称 + 一行描述进索引
	TierDeferred Tier = "deferred"
	// TierOnDemand 手动工具：零注入
	TierOnDemand Tier = "on_demand"
)

// ToolRef 组装期使用的工具引用（与 pkg/toolapi 解耦，A-10 负责适配）。
type ToolRef struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	Tier        Tier
}

// Input 一次上下文组装的输入。
type Input struct {
	Model string
	// SessionID 服务会话 ID（会话路由 ID）：随本次请求发往上游，
	// 供网关做缓存亲和/路由分桶（与桌面端 llm.rs 一致）。
	SessionID      string
	SystemBase     string        // 基础系统提示（角色、规则）
	SOP            []string      // SOP 全量注入（建议 ≤6 条，超限由上层拒绝写入）
	ProjectSummary string        // 项目约束摘要（3 行内）
	History        []llm.Message // 历史消息（不含本轮输入）
	Tools          []ToolRef     // 全部候选工具（由调用方按白名单/风险过滤）
	// ActiveTools 本轮经动态检索命中、需要「注入全量定义」的 deferred 工具名（D-2）。
	// 铁律：这只是「注入深度」的提升，不改变工具能否被调用 ——
	// 未列出的 deferred 工具仍可执行（宽进严出），只是模型看不到其 schema。
	ActiveTools []string
	// MemoryCore 记忆常驻块（D-3：L0 核心约束 + L1 项目三行摘要）。
	// 随会话稳定 → 进 system **稳定前缀**（在 deferred 索引段之前），可被前缀缓存。
	// 预算降级第①级**不省略**它（L0 是硬约束，省略会改变模型行为边界）。
	MemoryCore string
	// MemoryTail 记忆动态块（D-3：L2 情景 digest + L3 档案命中）。
	// 每轮随查询变化 → **必须置尾**（与 DynamicTail 同级），是预算降级第①级的省略对象。
	MemoryTail  string
	DynamicTail string // 动态内容（检索结果/运行时锚注），**必须置尾**
	UserInput   string // 本轮用户输入
	// UserParts 本轮 user 消息的多模态片段（图片等）。
	//
	// 为什么需要：OpenAI 兼容协议里图片只能以 content 数组的 image_url 片段传入，
	// 纯文本 Content 永远承载不了图片字节 —— 这是「用户发了图，模型看不见」的根因。
	// 为空时（文本对话、多模态未启用）行为与改造前逐字节一致，不影响前缀缓存。
	UserParts []llm.ContentPart
}

// Breakdown token 四段明细（UI 与日志都要可见）。
type Breakdown struct {
	System  int `json:"system"`
	History int `json:"history"`
	Tools   int `json:"tools"`
	Input   int `json:"input"`
	Total   int `json:"total"`
}

// BuildResult 组装结果。
type BuildResult struct {
	Request         llm.ChatRequest
	Breakdown       Breakdown
	InjectedCore    []string // 全量注入的工具名（core 档 + 检索命中的 deferred）
	IndexedDeferred []string // 只进索引的工具名
	SkippedOnDemand []string // 完全未注入的工具名
	// PromotedTools 本轮由动态检索「提升为全量注入」的 deferred 工具名（D-2）。
	// 与 InjectedCore 的差集即为命中项，便于 /tools/injection 展示命中来源。
	PromotedTools  []string
	Estimated      bool // 计数是否为估算（UI 需标注 ≈）
	OverBudget     bool // 超出总预算（上层决定压缩或明确报错，禁止静默截断）
	DroppedHistory int  // 因预算裁剪掉的历史消息数
	// Degrade 预算降级动作记录（D-4）：空 = 本轮未降级；
	// 非空时逐档记录实际动作（可观测铁律：每一级降级都必须可见）。
	Degrade []DegradeAction
	// SOPOverflow 因条数上限被**丢弃**的 SOP 条数（D10 可观测铁律）。
	//
	// 改造前这里是 `sop = sop[:MaxSOP]` 的静默截断：写入侧「超限拒绝不截断」，
	// 读取侧却悄悄丢弃，同一系统两套矛盾策略且丢弃不可见。现在一律留下痕迹：
	// >0 时上层应记录告警，前端 /sop/effective 也会显示 truncated。
	SOPOverflow int
	// DeferredOverflow 因索引条数上限被丢弃的 deferred 工具条数。
	//
	// 与 SOPOverflow 同口径（绝不静默丢弃）。>0 说明索引段没列全，
	// 模型对这部分工具"连名字都看不到"——但它们仍可经 lookup_tool 查到
	// （宽进严出：只影响注入深度，不影响可调用性）。
	DeferredOverflow int
}

// Limits 预算与注入限制。
type Limits struct {
	MaxTotal         int // 总 token 预算，0 = 不限
	MaxHistory       int // 历史段上限，0 = 不限
	MaxDeferredIndex int // deferred 索引条数上限，默认 60
	MaxSOP           int // SOP 条数上限（硬约束在写入侧，这里做二次校验）
}

// DefaultLimits 返回默认限制（软上限，仅告警不阻断）。
func DefaultLimits() Limits {
	return Limits{MaxDeferredIndex: 60, MaxSOP: 6}
}

// Builder 上下文组装器。
type Builder struct {
	counter tokenizer.Counter
	limits  Limits
}

// NewBuilder 创建组装器。
func NewBuilder(counter tokenizer.Counter, limits Limits) *Builder {
	if counter == nil {
		counter = tokenizer.NewHeuristic()
	}
	if limits.MaxDeferredIndex <= 0 {
		limits.MaxDeferredIndex = 60
	}
	if limits.MaxSOP <= 0 {
		limits.MaxSOP = 6
	}
	return &Builder{counter: counter, limits: limits}
}

// CounterName 返回当前计数器名（可观测性）。
func (b *Builder) CounterName() string { return b.counter.Name() }

// Build 组装请求。
func (b *Builder) Build(in Input) BuildResult {
	core, deferred, onDemand := splitTools(in.Tools)

	// D-2：把动态检索命中的 deferred 工具提升为「全量定义注入」。
	// 这是 Token 治理的主收益点：deferred 档平时只占 ~18 token/条的索引成本，
	// 命中后才付出全量 schema 成本，避免 50 个工具每轮都全量注入（≈16k token）。
	//
	// 铁律（宽进严出）：未命中的 deferred 工具**仍然可执行**，只是模型看不到其 schema；
	// 本函数只影响「注入深度」，绝不影响「能否调用」。
	//
	// 🚨 缓存红线（2026-11，勿回退）：promote 的结果**只影响 Request.Tools 与
	// IndexedDeferred 报告**，绝不影响 system 里的「## 可按需调用的工具」索引段。
	//
	// 历史缺陷：旧实现把命中项从 deferred 里抠掉再传给 buildSystem，于是**同一次 Run
	// 内相邻两步的 system 字节不同**（A 步命中 read_file，B 步命中 edit_file）。
	// system 一变，它后面的整段 messages 缓存全部击穿 —— 而 system + history 恰恰是
	// 上下文里最长的前缀。老版本 harness_mini 的 messages[0] 是**纯静态** System Prompt
	// （message_stream.rs:28 不可变前缀五准则之一），本项目必须对齐。
	//
	// 索引段多列几个名字的成本是每步约 18 token/条，而击穿一次前缀缓存的代价是
	// 整段 system+history 重新计费 —— 这笔账只在一个方向上划算。
	indexSource := deferred // system 索引段数据源：promote 之前全量
	rest, promoted := promoteActive(deferred, in.ActiveTools)
	deferred = rest

	// deferred 索引截断（超出上限只保留前 N 条，并计入结果便于告警）。
	//
	// 铁律：绝不静默丢弃 —— 与下面 SOP 截断同口径。
	// 改造前这里是 `deferred = deferred[:Max]`，被丢掉多少完全不可见，
	// 而相邻的 SOP 截断却专门维护了 SOPOverflow 字段。同一函数内两套相反
	// 策略，属自相矛盾：一处丢弃留痕、一处丢弃无声。
	deferredOverflow := 0
	if len(deferred) > b.limits.MaxDeferredIndex {
		deferredOverflow = len(deferred) - b.limits.MaxDeferredIndex
		deferred = deferred[:b.limits.MaxDeferredIndex]
	}
	// SOP 条数上限二次校验（防调用方绕过写入侧校验）。
	// 铁律：绝不静默丢弃 —— 被丢弃的条数必须留在 SOPOverflow 中可见。
	sop := in.SOP
	sopOverflow := 0
	if len(sop) > b.limits.MaxSOP {
		sopOverflow = len(sop) - b.limits.MaxSOP
		sop = sop[:b.limits.MaxSOP]
	}

	system := b.buildSystem(in, sop, indexSource)

	history := in.History
	dropped := 0
	if b.limits.MaxHistory > 0 {
		history, dropped = b.trimHistory(history, b.limits.MaxHistory)
	}

	// 动态段必须置尾：记忆块（L2/L3）与运行时动态内容按序拼接在本轮 user 消息正文前，
	// 绝不进 system（否则前缀缓存全废）。
	tail := joinTails(in.MemoryTail, in.DynamicTail)
	userContent := in.UserInput
	if tail != "" {
		userContent = tail + "\n\n" + in.UserInput
	}

	msgs := make([]llm.Message, 0, len(history)+1)
	msgs = append(msgs, history...)
	// 本轮无用户输入（如工具回灌后的续轮）时不追加空 user 消息
	// 🚨 判据必须包含 UserParts：只有图片、正文为空的轮次（粘贴截图直接发送）若只看
	// userContent 就会整轮丢掉图片 —— 这正是「图发出去了，模型说没收到」的另一种形态。
	if userContent != "" || len(in.UserParts) > 0 {
		msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: userContent, Parts: in.UserParts})
	}

	toolSpecs := make([]llm.ToolSpec, 0, len(core)+len(promoted))
	coreNames := make([]string, 0, len(core)+len(promoted))
	for _, t := range core {
		toolSpecs = append(toolSpecs, llm.ToolSpec{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
		})
		coreNames = append(coreNames, t.Name)
	}
	// 命中提升的工具与 core 一样注入全量定义（模型才能正确构造参数）。
	for _, t := range promoted {
		toolSpecs = append(toolSpecs, llm.ToolSpec{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
		})
		coreNames = append(coreNames, t.Name)
	}
	deferredNames := make([]string, 0, len(deferred))
	for _, t := range deferred {
		deferredNames = append(deferredNames, t.Name)
	}
	onDemandNames := make([]string, 0, len(onDemand))
	for _, t := range onDemand {
		onDemandNames = append(onDemandNames, t.Name)
	}

	bd := b.computeBreakdown(system, history, toolSpecs, userContent)
	overBudget := b.limits.MaxTotal > 0 && bd.Total > b.limits.MaxTotal

	return BuildResult{
		Request: llm.ChatRequest{
			Model:     in.Model,
			SessionID: in.SessionID,
			System:    system,
			Messages:  msgs,
			Tools:     toolSpecs,
			Stream:    true,
		},
		Breakdown:        bd,
		InjectedCore:     coreNames,
		IndexedDeferred:  deferredNames,
		SkippedOnDemand:  onDemandNames,
		PromotedTools:    promotedNames(promoted),
		Estimated:        b.counter.Estimated(),
		OverBudget:       overBudget,
		DroppedHistory:   dropped,
		SOPOverflow:      sopOverflow,
		DeferredOverflow: deferredOverflow,
	}
}

// buildSystem 构建系统提示（顺序固定，前缀稳定）。
func (b *Builder) buildSystem(in Input, sop []string, deferred []ToolRef) string {
	var sb strings.Builder
	sb.WriteString(strings.TrimSpace(in.SystemBase))

	if len(sop) > 0 {
		sb.WriteString("\n\n## 项目规范（SOP）\n")
		for i, s := range sop {
			sb.WriteString(fmt.Sprintf("%d. %s\n", i+1, strings.TrimSpace(s)))
		}
	}
	if in.ProjectSummary != "" {
		sb.WriteString("\n## 项目约束\n")
		sb.WriteString(strings.TrimSpace(in.ProjectSummary))
		sb.WriteString("\n")
	}
	if in.MemoryCore != "" {
		// 记忆常驻块放 deferred 索引段**之前**：索引段随检索命中变化，
		// 记忆块随会话稳定，越靠前可缓存前缀越长。
		sb.WriteString("\n## 核心记忆\n")
		sb.WriteString(strings.TrimSpace(in.MemoryCore))
		sb.WriteString("\n")
	}
	if len(deferred) > 0 {
		// 只放名称 + 一行描述：约 18 token/条，模型可据此判断是否需要按需加载。
		//
		// 文案必须点明「用 lookup_tool 取完整规范」：改造前这里写的是
		// 「需要时请显式加载」，但全仓并不存在任何"显式加载"的工具 ——
		// 那句话是空头承诺，模型只能盲猜参数。现在 lookup_tool 补上了这一环，
		// 文案必须同步指明入口，否则模型仍然不知道该怎么加载。
		sb.WriteString("\n## 可按需调用的工具\n")
		sb.WriteString("以下工具未注入完整参数规范。需要调用时，先用 `lookup_tool` 传其 name 取到 Schema 再调用。\n")
		for _, t := range deferred {
			sb.WriteString(fmt.Sprintf("- %s — %s\n", t.Name, firstLine(t.Description)))
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// trimHistory 按预算裁剪历史（**轮次级原子裁切**，对齐老版本 message_stream.rs:268-328）。
//
// # 为什么不能逐条丢（历史缺陷，2026-11 修复）
//
// 旧实现从最旧开始「每轮丢 1/4 条」，切点落在任意位置 —— 极可能把
// assistant(tool_calls) 与它配对的 tool 结果切开。后果有两层：
//
//	① 协议层：孤儿 tool 消息让上游 400（bad_request），整段历史再也跑不通；
//	② 缓存层：切点位置随预算波动，同一次 Run 内相邻两步的 history 前缀
//	   起始消息不同 → 前缀缓存全废（而 system + history 是最长的那段前缀）。
//
// # 正确口径（老版本 five 准则之五）
//
// 「仅在极端 token 压力下才对远期历史实施**轮次级**原子裁切」：
//   - 切点必须是**用户消息**（轮的起点），整轮丢弃，绝不切半轮；
//   - 保留段必须以 user 开头，孤立的 tool / assistant 一律跟着它的轮一起丢；
//   - 丢弃量必须留痕（DroppedHistory），让 UI 与排障能解释"模型为什么忘了前文"。
func (b *Builder) trimHistory(history []llm.Message, maxTokens int) ([]llm.Message, int) {
	if len(history) == 0 {
		return history, 0
	}
	if b.counter.CountMessages(toCountMessages(history)) <= maxTokens {
		return history, 0
	}

	// 轮起点索引：role == user 的位置（第 0 条若为 user 也算）。
	turnStarts := make([]int, 0, len(history)/2+1)
	for i, m := range history {
		if m.Role == llm.RoleUser {
			turnStarts = append(turnStarts, i)
		}
	}
	// 无 user 消息（如全 tool 的历史）时退化为「整段丢弃直到达标」，
	// 这是唯一无法按轮裁切的形态，且此时保留任一段都缺少对话前提。
	if len(turnStarts) == 0 {
		return nil, len(history)
	}

	// 从最早的轮开始整轮丢弃，直到达标（二分定位，避免 O(n²) 估算）。
	lo, hi := 0, len(turnStarts)
	// best 记录「最小可行丢弃轮数」对应的保留起点。
	best := -1
	for lo < hi {
		mid := (lo + hi) / 2
		start := turnStarts[mid]
		candidate := history[start:]
		if b.counter.CountMessages(toCountMessages(candidate)) <= maxTokens {
			best = start
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if best >= 0 {
		return history[best:], best
	}
	// 🚨 连「只保留最后一轮」都超预算时，仍然保留最后一轮（丢弃前 N-1 轮），
	// 把超预算这件事交给预算闸门/压缩去处理。
	//
	// 为什么不能返回 nil：那会让模型在**最需要它的时刻**（历史最长、任务最复杂）
	// 完全失去对话前提 —— 它会对着一个没有任何上下文的请求"从头开始猜"。
	// 老版本对齐口径：`while est > token_limit && user_indices.len() > 1`，
	// 即循环条件里就有「至少保留一轮」，永不把历史清空。
	best = turnStarts[len(turnStarts)-1]
	return history[best:], best
}

func (b *Builder) computeBreakdown(system string, history []llm.Message, tools []llm.ToolSpec, userContent string) Breakdown {
	sysTokens := b.counter.CountText(system)
	histTokens := b.counter.CountMessages(toCountMessages(history))
	toolTokens := b.counter.CountTools(toCountToolDefs(tools))
	inputTokens := b.counter.CountMessages([]tokenizer.Message{{Role: "user", Content: userContent}})
	return Breakdown{
		System:  sysTokens,
		History: histTokens,
		Tools:   toolTokens,
		Input:   inputTokens,
		Total:   sysTokens + histTokens + toolTokens + inputTokens,
	}
}

// promoteActive 把动态检索命中的 deferred 工具从「索引档」提升为「全量注入档」。
//
// 返回 (剩余仍只进索引的 deferred, 被提升的工具)。
// 匹配用工具名精确相等（大小写敏感，与 registry 的键一致）。
// ActiveTools 中的未知名字被静默忽略 —— 检索结果可能来自过期索引，
// 不能因为索引里有而注册表里没有就报错（宽进严出的另一半：宁可少注入不可失败）。
func promoteActive(deferred []ToolRef, active []string) (rest, promoted []ToolRef) {
	if len(deferred) == 0 || len(active) == 0 {
		return deferred, nil
	}
	want := make(map[string]struct{}, len(active))
	for _, n := range active {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = struct{}{}
		}
	}
	if len(want) == 0 {
		return deferred, nil
	}
	rest = make([]ToolRef, 0, len(deferred))
	for _, t := range deferred {
		if _, ok := want[t.Name]; ok {
			promoted = append(promoted, t)
			continue
		}
		rest = append(rest, t)
	}
	return rest, promoted
}

// promotedNames 提取提升工具名（保序）。
func promotedNames(tools []ToolRef) []string {
	if len(tools) == 0 {
		return nil
	}
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name)
	}
	return out
}

func splitTools(tools []ToolRef) (core, deferred, onDemand []ToolRef) {
	for _, t := range tools {
		switch t.Tier {
		case TierCore:
			core = append(core, t)
		case TierOnDemand:
			onDemand = append(onDemand, t)
		default: // 空值与其他值一律按 deferred（保守：只进索引，不占全量成本）
			deferred = append(deferred, t)
		}
	}
	return core, deferred, onDemand
}

func toCountMessages(msgs []llm.Message) []tokenizer.Message {
	out := make([]tokenizer.Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, tokenizer.Message{
			Role:       string(m.Role),
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			HasTools:   len(m.ToolCalls) > 0,
		})
	}
	return out
}

func toCountToolDefs(tools []llm.ToolSpec) []tokenizer.ToolDef {
	out := make([]tokenizer.ToolDef, 0, len(tools))
	for _, t := range tools {
		out = append(out, tokenizer.ToolDef{
			Name:        t.Name,
			Description: t.Description,
			SchemaJSON:  string(t.InputSchema),
		})
	}
	return out
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	// 索引条目要短：单条描述截断到 60 字，避免索引本身吃掉预算
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

// joinTails 拼接动态尾段（跳过空段，保序）。动态内容之间以空行分隔。
func joinTails(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n\n")
}

// maxInt 两整数取大（保留：预算与阈值计算中仍可能用到）。
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
