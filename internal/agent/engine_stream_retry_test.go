package agent

// 流读取失败的可观测性与可恢复性（2026-12 实测事故回归）。
//
// ## 事故形态（会话 d9763577 收尾轮）
//
// 全部 11 次工具调用成功（含 4 次 write_file），最后一条 SSE 读到一半断开：
//
//	RUN d677f14c status=failed error_code=network error_message=读取流失败
//
// 两个缺陷同时暴露：
//  1. **真实原因丢失**：`scanner.Err()` 的 cause 被 `WrapError` 存进了 `Error.cause`，
//     但调用链只取 `Message`，于是 `unexpected EOF` / `token too long` /
//     `connection reset by peer` 三种完全不同的处置方式被压成同一句话。
//  2. **可重试性空转**：`ErrKindNetwork.Retryable()` 返回 true，但 `doWithRetry`
//     只包住建连阶段；流一经返回 200，`Recv()` 的任何中断都直接判 Run failed，
//     没有任何代码消费这个「可重试」。

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"harness-go/internal/events"
	"harness-go/internal/llm"
	"harness-go/internal/model"
)

// ============ 可注入错误的流 ============

// flakyStream 按预设脚本吐 chunk，并在指定位置返回错误。
//
// 与 `fakeStream` 的区别：`fakeStream` 只会正常读完（末尾 io.EOF），
// 无法表达「读到一半断开」，而后者正是本次事故的形态。
type flakyStream struct {
	chunks []llm.Chunk
	errAt  int   // 吐满 errAt 个 chunk 后返回 err；<0 表示不报错
	err    error // 中断原因
	i      int
	closed bool
}

func (s *flakyStream) Recv() (llm.Chunk, error) {
	if s.errAt >= 0 && s.i >= s.errAt {
		return llm.Chunk{}, s.err
	}
	if s.i >= len(s.chunks) {
		return llm.Chunk{}, io.EOF
	}
	c := s.chunks[s.i]
	s.i++
	return c, nil
}

func (s *flakyStream) Close() error {
	s.closed = true
	return nil
}

// flakyProvider 每次建连都返回一个独立的 flakyStream，并记录建连次数。
type flakyProvider struct {
	mu       sync.Mutex
	attempts int
	make     func(attempt int) *flakyStream
}

func (p *flakyProvider) Name() string { return "flaky" }

func (p *flakyProvider) ChatStream(context.Context, llm.ChatRequest) (llm.Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.attempts
	p.attempts++
	return p.make(n), nil
}

func (p *flakyProvider) connections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts
}

// fastRetryBackoff 把重试退避压到几乎为零，仅测试用。
//
// 生产退避是 800ms，三个重试用例串行会白等 2.4s。退避时长本身不是被测语义
// （被测的是「是否重试」与「重试几次」），故在测试里缩短它。
func fastRetryBackoff(t *testing.T) {
	t.Helper()
	old := streamRetryBackoff
	streamRetryBackoff = time.Millisecond
	t.Cleanup(func() { streamRetryBackoff = old })
}

// countMessageStarts 统计某 Run 已发布的事件里 message_start 的条数。
//
// 用 fromSeq=0 订阅可补发全部历史事件（订阅晚于 Run 完成也能拿全）。
// 🚨 必须判 `ok`：Run 关闭后 channel 会被 close，此时 `<-ch` 立刻返回零值，
// 不判 ok 就会永远命中 default 之外的分支 → 死循环。
func countMessageStarts(t *testing.T, bus *events.Bus) int {
	t.Helper()
	sub, err := bus.Subscribe("run-1", 0)
	if err != nil {
		t.Fatalf("订阅事件失败: %v", err)
	}
	n := 0
	for {
		select {
		case ev, ok := <-sub.C():
			if !ok {
				return n
			}
			if ev.Type == events.TypeMessageStart {
				n++
			}
		default:
			return n
		}
	}
}

// ============ 缺陷 1：真实原因必须透出 ============

// 流中断时 runs.error_message 必须带上底层原因，而不只是「读取流失败」。
//
// 修复前：error_message == "读取流失败"（cause 被丢弃，无法区分断连/超限/被掐断）。
// 修复后：保留稳定人话前缀 + 真实 cause。
//
// 🚨 必须用 `llm.WrapError(...)` 构造，与生产路径（openai_compat.go 的
// `WrapError(err, ErrKindNetwork, 0, "读取流失败")`）逐字一致。若改用裸 `errors.New`，
// `llm.AsError` 会走「未分类」兜底文案「模型调用失败」，测的就不是事故形态了。
func TestStreamReadFailureExposesUnderlyingCause(t *testing.T) {
	// errAt=1：先吐一个 chunk 让 TTFT 落地，再断 —— 此时已产出内容故不可重试，
	// 这条用例只考察「文案是否透出 cause」。
	provider := &flakyProvider{make: func(int) *flakyStream {
		return &flakyStream{
			chunks: []llm.Chunk{{Delta: "半截"}},
			errAt:  1,
			err:    llm.WrapError(io.ErrUnexpectedEOF, llm.ErrKindNetwork, 0, "读取流失败"),
		}
	}}
	eng, sdb, _, _ := newTestEngine(t, provider)

	_ = eng.Execute(context.Background(), baseRunRequest())

	if sdb.run.Status != model.RunFailed {
		t.Fatalf("期望 failed，得到 %s", sdb.run.Status)
	}
	if sdb.run.ErrorCode != "network" {
		t.Fatalf("期望 error_code=network，得到 %q", sdb.run.ErrorCode)
	}
	if !strings.Contains(sdb.run.ErrorMessage, "读取流失败") {
		t.Fatalf("应保留稳定人话前缀『读取流失败』，实际 %q", sdb.run.ErrorMessage)
	}
	if !strings.Contains(sdb.run.ErrorMessage, io.ErrUnexpectedEOF.Error()) {
		t.Fatalf("必须透出底层原因 %q，实际 %q —— "+
			"不带 cause 就分不清断连/单行超限/被中间设备掐断",
			io.ErrUnexpectedEOF.Error(), sdb.run.ErrorMessage)
	}
}

// 已收到增量后再中断：直接失败，**不得**重连。
//
// 理由：前端已看到 delta，重连会让用户看到重复文本，且可能让工具被调用两次。
func TestStreamReadFailureAfterDeltaDoesNotRetry(t *testing.T) {
	provider := &flakyProvider{make: func(int) *flakyStream {
		return &flakyStream{
			chunks: []llm.Chunk{{Delta: "第一段"}, {Delta: "第二段"}},
			errAt:  2,
			err:    errors.New("connection reset by peer"),
		}
	}}
	eng, sdb, _, _ := newTestEngine(t, provider)

	_ = eng.Execute(context.Background(), baseRunRequest())

	if got := provider.connections(); got != 1 {
		t.Fatalf("已产出增量后不得重试，期望 1 次建连，实际 %d 次", got)
	}
	if sdb.run.Status != model.RunFailed {
		t.Fatalf("期望 failed，得到 %s", sdb.run.Status)
	}
}

// ============ 缺陷 2：未产出增量时应重试一次 ============

// 第一条连接立刻断开（零 chunk）→ 必须重连一次，第二次成功则整体成功。
//
// 这正是事故里可恢复的形态：断在拿到任何内容之前，重发没有副作用。
func TestStreamReadFailureBeforeAnyDeltaRetriesAndSucceeds(t *testing.T) {
	fastRetryBackoff(t)
	provider := &flakyProvider{make: func(attempt int) *flakyStream {
		if attempt == 0 {
			return &flakyStream{errAt: 0, err: errors.New("unexpected EOF")}
		}
		return &flakyStream{chunks: []llm.Chunk{{Delta: "恢复"}}, errAt: -1}
	}}
	eng, sdb, _, _ := newTestEngine(t, provider)

	_ = eng.Execute(context.Background(), baseRunRequest())

	if got := provider.connections(); got != 2 {
		t.Fatalf("零增量中断应重试一次，期望 2 次建连，实际 %d 次", got)
	}
	if sdb.run.Status != model.RunCompleted {
		t.Fatalf("重试后应完成，期望 completed，实际 %s（err=%q）",
			sdb.run.Status, sdb.run.ErrorMessage)
	}
}

// 连续两次都断（重试额度耗尽）→ 最终仍失败，且错误信息带 cause。
func TestStreamReadFailureRetryExhaustedStillFails(t *testing.T) {
	fastRetryBackoff(t)
	provider := &flakyProvider{make: func(int) *flakyStream {
		return &flakyStream{errAt: 0, err: errors.New("unexpected EOF")}
	}}
	eng, sdb, _, _ := newTestEngine(t, provider)

	_ = eng.Execute(context.Background(), baseRunRequest())

	// streamMaxRetries=1 → 首次 + 1 次重试 = 2 次建连，不会无限重试。
	if got := provider.connections(); got != streamMaxRetries+1 {
		t.Fatalf("期望恰好 %d 次建连，实际 %d 次", streamMaxRetries+1, got)
	}
	if sdb.run.Status != model.RunFailed {
		t.Fatalf("期望 failed，得到 %s", sdb.run.Status)
	}
	if !strings.Contains(sdb.run.ErrorMessage, "unexpected EOF") {
		t.Fatalf("重试耗尽后仍须透出 cause，实际 %q", sdb.run.ErrorMessage)
	}
}

// 🔴 重试不得让前端看到两条助手消息。
//
// MessageStart 若随每次建连重发，前端会把同一次回复渲染成两条。
func TestStreamRetryPublishesMessageStartOnce(t *testing.T) {
	fastRetryBackoff(t)
	provider := &flakyProvider{make: func(attempt int) *flakyStream {
		if attempt == 0 {
			return &flakyStream{errAt: 0, err: errors.New("unexpected EOF")}
		}
		return &flakyStream{chunks: []llm.Chunk{{Delta: "恢复"}}, errAt: -1}
	}}
	eng, sdb, bus, _ := newTestEngine(t, provider)

	_ = eng.Execute(context.Background(), baseRunRequest())

	if sdb.run.Status != model.RunCompleted {
		t.Fatalf("前提：重试后应完成，实际 %s", sdb.run.Status)
	}
	if got := countMessageStarts(t, bus); got != 1 {
		t.Fatalf("MessageStart 必须只发一次，实际 %d 次（重试会让前端渲染出两条回复）", got)
	}
}

// 不可重试的分类（auth）即使零增量也不得重试。
func TestStreamReadFailureNonRetryableKindDoesNotRetry(t *testing.T) {
	provider := &flakyProvider{make: func(int) *flakyStream {
		return &flakyStream{
			errAt: 0,
			err:   llm.NewError(llm.ErrKindAuth, 401, "未授权"),
		}
	}}
	eng, sdb, _, _ := newTestEngine(t, provider)

	_ = eng.Execute(context.Background(), baseRunRequest())

	if got := provider.connections(); got != 1 {
		t.Fatalf("不可重试分类不得重试，期望 1 次建连，实际 %d 次", got)
	}
	if sdb.run.ErrorCode != "auth" {
		t.Fatalf("期望 error_code=auth，得到 %q", sdb.run.ErrorCode)
	}
}
