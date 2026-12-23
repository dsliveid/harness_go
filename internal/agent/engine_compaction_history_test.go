package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"harness-go/internal/llm"
	"harness-go/internal/model"
)

// ============================================================================
// 压缩在读取侧生效的契约测试（2026-12 缺陷修复）
//
// 🚨 锁死的是这个真实缺陷：loadHistory 从不调用 Compactor.History，
// 于是「压缩」只在 tryCompact 成功的那一瞬对当次 Run 有效，
// 下一个 Run 重新加载历史时又拿回全量原始消息 → 水位回弹 → 反复重新摘要。
// 用户侧表现就是「触发了压缩但看不到任何实际效果」。
//
// 这几条测试是这个缺陷的回归闸门，任何让 loadHistory 绕过 Compactor.History
// 的改动都会在此处炸掉。
// ============================================================================

// TestLoadHistoryAppliesCompaction 压缩记录必须在 loadHistory 中被应用。
//
// 这是整个缺陷的正面断言：桩返回的「折叠后历史」必须原样成为 loadHistory 的结果。
// 若有人把 loadHistory 改回「只 ListMessagesTail + dropOrphan」，
// 本测试会拿到原始 4 条消息而不是折叠后的 1 条摘要，立刻失败。
func TestLoadHistoryAppliesCompaction(t *testing.T) {
	folded := []llm.Message{{Role: llm.RoleUser, Content: "[此前对话摘要] 已折叠"}}
	comp := &fakeCompactor{historyOverride: folded}

	f := &fakeSessionDB{}
	f.messages = []*model.Message{
		{Seq: 1, Role: model.RoleUser, Content: "很早的问题"},
		{Seq: 2, Role: model.RoleAssistant, Content: "很早的回答"},
		{Seq: 3, Role: model.RoleUser, Content: "最近的问题"},
		{Seq: 4, Role: model.RoleAssistant, Content: "最近的回答"},
	}
	e := &Engine{deps: Deps{Compactor: comp}}

	got, err := e.loadHistory(context.Background(), "s1", f)
	if err != nil {
		t.Fatalf("loadHistory 失败: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("必须返回折叠后的历史（1 条摘要），得到 %d 条: %+v", len(got), got)
	}
	if !strings.Contains(got[0].Content, "[此前对话摘要]") {
		t.Errorf("折叠历史的正文应含摘要标记，得到 %q", got[0].Content)
	}
}

// TestLoadHistoryPassesRawMessagesWithSeq 传给 Compactor 的必须是带 Seq 的原始消息。
//
// History 靠 Seq 做区间匹配（把 [StartSeq, EndSeq] 替换成摘要）。
// 若引擎传的是已转换、已过滤的 llm.Message（丢了 Seq），区间匹配全部失效，
// 压缩记录存在但永远不会命中 —— 这是同一缺陷的另一种写法。
func TestLoadHistoryPassesRawMessagesWithSeq(t *testing.T) {
	var gotMsgs []model.Message
	comp := &recordingCompactor{onHistory: func(_ string, msgs []model.Message) {
		gotMsgs = msgs
	}}

	f := &fakeSessionDB{}
	f.messages = []*model.Message{
		{Seq: 10, Role: model.RoleUser, Content: "a"},
		{Seq: 11, Role: model.RoleAssistant, Content: "b"},
	}
	e := &Engine{deps: Deps{Compactor: comp}}

	if _, err := e.loadHistory(context.Background(), "s1", f); err != nil {
		t.Fatalf("loadHistory 失败: %v", err)
	}
	if len(gotMsgs) != 2 {
		t.Fatalf("应传 2 条原始消息，得到 %d", len(gotMsgs))
	}
	// Seq 是区间匹配的唯一依据，必须原样透传。
	if gotMsgs[0].Seq != 10 || gotMsgs[1].Seq != 11 {
		t.Errorf("Seq 必须原样透传（区间匹配依赖它），得到 %d/%d",
			gotMsgs[0].Seq, gotMsgs[1].Seq)
	}
}

// TestLoadHistoryPassesSessionID 会话 ID 必须透传。
//
// 压缩记录是**按会话库隔离**的（每会话一个独立 SQLite）。
// 若传空 sessionID，适配器定位不到会话库 → 读不到压缩记录 → 静默退化为未压缩。
// 这种失效完全无声（不报错、不影响运行），只有上下文占用不下降这一条线索。
func TestLoadHistoryPassesSessionID(t *testing.T) {
	var gotSessionID string
	comp := &recordingCompactor{onHistory: func(sid string, _ []model.Message) {
		gotSessionID = sid
	}}
	f := &fakeSessionDB{}
	f.messages = []*model.Message{{Seq: 1, Role: model.RoleUser, Content: "a"}}
	e := &Engine{deps: Deps{Compactor: comp}}

	if _, err := e.loadHistory(context.Background(), "sess-abc", f); err != nil {
		t.Fatalf("loadHistory 失败: %v", err)
	}
	if gotSessionID != "sess-abc" {
		t.Errorf("会话 ID 必须透传给 Compactor.History，得到 %q", gotSessionID)
	}
}

// TestLoadHistoryFallsBackOnCompactorError 压缩读取失败必须退回原始历史。
//
// 契约（ports.go Compactor 第 1 条）：压缩永不致命。
// 读压缩记录失败（库损坏、锁冲突）时若把错误抛出去，整个会话将永久无法继续——
// 那比「多花 token」严重得多。宁可退化也绝不让会话打不开。
func TestLoadHistoryFallsBackOnCompactorError(t *testing.T) {
	comp := &fakeCompactor{historyErr: errors.New("db locked")}
	f := &fakeSessionDB{}
	f.messages = []*model.Message{
		{Seq: 1, Role: model.RoleUser, Content: "保留我"},
		{Seq: 2, Role: model.RoleAssistant, Content: "也保留我"},
	}
	e := &Engine{deps: Deps{Compactor: comp}}

	got, err := e.loadHistory(context.Background(), "s1", f)
	if err != nil {
		t.Fatalf("压缩读取失败绝不能向上抛错: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应退回原始历史（2 条），得到 %d 条", len(got))
	}
}

// TestLoadHistoryWithoutCompactorUnchanged 未装配压缩器时行为与改造前一致。
//
// 回归保护：Deps.Compactor == nil（压缩未启用/窗口未知）时，
// loadHistory 必须仍然返回全部原始消息，不得因新增分支而少返回或 panic。
func TestLoadHistoryWithoutCompactorUnchanged(t *testing.T) {
	f := &fakeSessionDB{}
	f.messages = []*model.Message{
		{Seq: 1, Role: model.RoleUser, Content: "一"},
		{Seq: 2, Role: model.RoleAssistant, Content: "二"},
		{Seq: 3, Role: model.RoleUser, Content: "三"},
	}
	e := &Engine{deps: Deps{}}

	got, err := e.loadHistory(context.Background(), "s1", f)
	if err != nil {
		t.Fatalf("loadHistory 失败: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("未装配压缩器时应返回全部 3 条，得到 %d 条", len(got))
	}
}

// recordingCompactor 只记录 History 入参，返回空折叠历史（用于断言透传）。
type recordingCompactor struct {
	onHistory func(sessionID string, msgs []model.Message)
}

func (r *recordingCompactor) NeedsCompaction(int, int) bool { return false }

func (r *recordingCompactor) Compact(context.Context, CompactRequest) (CompactResult, error) {
	return CompactResult{}, nil
}

func (r *recordingCompactor) History(_ context.Context, sessionID string, msgs []model.Message) ([]llm.Message, error) {
	if r.onHistory != nil {
		r.onHistory(sessionID, msgs)
	}
	return nil, nil
}
