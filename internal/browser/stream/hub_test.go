package stream

// 本文件钉死 Hub 的两条核心承诺：
//  ① 帧是「最新值」语义 —— 慢订阅端只拿到最新一帧，且生产者永不阻塞；
//  ② 事件不可静默丢弃 —— 队列满时断开订阅端（可感知），而不是悄悄吞掉日志。

import (
	"sync"
	"testing"
	"time"

	"harness-go/internal/browser/host"
)

// TestHub_FrameIsLatestNotQueue 慢订阅端只应拿到**最新**一帧，旧帧被覆盖。
func TestHub_FrameIsLatestNotQueue(t *testing.T) {
	h := NewHub(10)
	frames, _, done := h.Subscribe()
	defer h.Unsubscribe(frames, nil, done)

	// 连推 5 帧，订阅端一帧不读。
	for i := 0; i < 5; i++ {
		h.Publish(host.Event{Type: host.EventFrame, Data: map[string]any{"n": i}})
	}
	// 槽里只能有 1 帧，且是最后一帧（最新值语义）。
	if got := len(frames); got != 1 {
		t.Fatalf("帧槽应恒为 1（最新值语义），实际积压 %d 帧", got)
	}
	ev := <-frames
	if n := ev.Data["n"].(int); n != 4 {
		t.Fatalf("应保留最新帧 n=4，实际 n=%d", n)
	}
}

// TestHub_FramePublishNeverBlocks 生产者绝不因慢订阅端阻塞。
//
// 用带超时的 goroutine 断言：若 Publish 阻塞，测试会超时失败。
func TestHub_FramePublishNeverBlocks(t *testing.T) {
	h := NewHub(10)
	frames, _, done := h.Subscribe() // 刻意不读
	defer h.Unsubscribe(frames, nil, done)

	finished := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			h.Publish(host.Event{Type: host.EventFrame, Data: map[string]any{"n": i}})
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("帧发布被慢订阅端阻塞（违反最新帧语义）")
	}
}

// TestHub_EventOverflowDisconnects 事件队列满必须**断开**订阅端，而不是静默丢弃。
func TestHub_EventOverflowDisconnects(t *testing.T) {
	h := NewHub(10)
	frames, events, done := h.Subscribe()
	defer h.Unsubscribe(frames, nil, done)

	// 读空 backlog 之外什么都不读，把队列撑爆。
	for i := 0; i < eventQueueSize+10; i++ {
		h.Publish(host.Event{Type: host.EventConsole, Data: map[string]any{"text": "x"}})
	}
	select {
	case <-done:
		// 期望：收到断开信号（客户端可据此重连）。
	case <-time.After(2 * time.Second):
		t.Fatal("事件队列溢出后应断开订阅端，而不是静默丢弃日志")
	}
	if n := h.Subscribers(); n != 0 {
		t.Fatalf("溢出订阅端应从集合中移除，实际剩余 %d", n)
	}
	_ = events
}

// TestHub_BacklogReplayedForLateSubscriber 晚接入的订阅端应看到已发生的事件。
//
// 这是「调试面板」与「实时画面」的关键差别：
// 用户晚点开面板，也必须能看到刚才发生的 console 报错。
func TestHub_BacklogReplayedForLateSubscriber(t *testing.T) {
	h := NewHub(10)
	h.Publish(host.Event{Type: host.EventConsole, Data: map[string]any{"text": "早期报错"}})

	frames, events, done := h.Subscribe()
	defer h.Unsubscribe(frames, nil, done)

	select {
	case ev := <-events:
		if ev.Data["text"] != "早期报错" {
			t.Fatalf("回放内容不符: %v", ev.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("新订阅端应回放 backlog 中的历史事件")
	}
}

// TestHub_BacklogExcludesFrames 帧不得进 backlog（base64 占内存且旧画面无价值）。
func TestHub_BacklogExcludesFrames(t *testing.T) {
	h := NewHub(10)
	h.Publish(host.Event{Type: host.EventFrame, Data: map[string]any{"data": "big-base64"}})

	frames, events, done := h.Subscribe()
	defer h.Unsubscribe(frames, nil, done)

	select {
	case ev := <-events:
		t.Fatalf("帧不得回放进事件队列，实际收到 %v", ev.Type)
	case <-time.After(100 * time.Millisecond):
		// 期望：无事件回放。
	}
}

// TestHub_LatestFrameForReconnect 重连兜底：应能取到最近一帧（避免黑屏）。
func TestHub_LatestFrameForReconnect(t *testing.T) {
	h := NewHub(10)
	if _, ok := h.LatestFrame(); ok {
		t.Fatal("尚无帧时不应返回 ok")
	}
	h.Publish(host.Event{Type: host.EventFrame, Data: map[string]any{"n": 1}})
	ev, ok := h.LatestFrame()
	if !ok {
		t.Fatal("发布后应能取到最近一帧")
	}
	if ev.Data["n"].(int) != 1 {
		t.Fatalf("帧内容不符: %v", ev.Data)
	}
}

// TestHub_SeqMonotonic 序号由 Hub 统一分配且单调递增（跨帧与事件共全序）。
func TestHub_SeqMonotonic(t *testing.T) {
	h := NewHub(10)
	_, events, done := h.Subscribe()
	defer h.Unsubscribe(nil, events, done)

	h.Publish(host.Event{Type: host.EventConsole, Data: map[string]any{}})
	h.Publish(host.Event{Type: host.EventNetwork, Data: map[string]any{}})

	var last int64
	for i := 0; i < 2; i++ {
		ev := <-events
		if ev.Seq <= last {
			t.Fatalf("序号必须单调递增：上一条 %d，本条 %d", last, ev.Seq)
		}
		last = ev.Seq
	}
}

// TestHub_CloseDisconnectsAll 会话结束时必须断开全部订阅端（防泄漏）。
func TestHub_CloseDisconnectsAll(t *testing.T) {
	h := NewHub(10)
	_, _, done1 := h.Subscribe()
	_, _, done2 := h.Subscribe()

	h.Close()
	for i, done := range []<-chan struct{}{done1, done2} {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("第 %d 个订阅端未收到关闭信号", i+1)
		}
	}
	if n := h.Subscribers(); n != 0 {
		t.Fatalf("关闭后不应有订阅端，实际 %d", n)
	}
	// 关闭后 Publish 不得 panic，也不得再投递。
	h.Publish(host.Event{Type: host.EventConsole})
}

// TestHub_MultiSubscriberBroadcast 多端可见：所有订阅端都应收到同一事件。
//
// 这就是「多端可见」的最底层保证：Web / 桌面端 / 移动端订阅同一个 Hub。
func TestHub_MultiSubscriberBroadcast(t *testing.T) {
	h := NewHub(10)
	const n = 3
	var wg sync.WaitGroup
	got := make([]int, n)
	for i := 0; i < n; i++ {
		_, events, done := h.Subscribe()
		wg.Add(1)
		go func(idx int, ch <-chan host.Event) {
			defer wg.Done()
			select {
			case <-ch:
				got[idx] = 1
			case <-time.After(2 * time.Second):
			}
		}(i, events)
		_ = done
	}
	h.Publish(host.Event{Type: host.EventJournal, Data: map[string]any{"action": "click"}})
	wg.Wait()
	for i, v := range got {
		if v != 1 {
			t.Fatalf("第 %d 个订阅端未收到广播事件（多端可见失效）", i+1)
		}
	}
}
