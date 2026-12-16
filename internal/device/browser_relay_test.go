package device

// 本文件钉死 BrowserRelay 的两条核心承诺：
//  ① 上行帧按 **session_id** 路由，绝不按 device_id —— 一台设备可跑多会话，
//     按设备路由会让 A 会话的画面推给 B 会话面板（串台比没画面更糟，用户会对着错的页面判断）。
//  ② 端侧未实现协议时给出**可读且不可误判**的错误，而不是笼统的「超时」。

import (
	"context"
	"strings"
	"testing"
	"time"

	"harness-go/internal/browser/host"
	"harness-go/internal/browser/stream"
)

// stubHubSource 汇聚中心桩：按 sessionID 返回预设 Hub，并记录 MarkCrashed 调用。
type stubHubSource struct {
	hubs     map[string]*stream.Hub
	crashed  map[string]string
	hubCalls int
}

func (s *stubHubSource) Hub(sessionID string) (*stream.Hub, error) {
	s.hubCalls++
	if h, ok := s.hubs[sessionID]; ok {
		return h, nil
	}
	return nil, context.Canceled // 任意非 nil error 即可（模拟"会话不存在"）
}

func (s *stubHubSource) MarkCrashed(sessionID, reason string) {
	if s.crashed == nil {
		s.crashed = make(map[string]string)
	}
	s.crashed[sessionID] = reason
}

// TestDeliverStreamRoutesBySessionID 两个会话的画面必须各进各的 Hub（不串台）。
func TestDeliverStreamRoutesBySessionID(t *testing.T) {
	hubA := stream.NewHub(10)
	hubB := stream.NewHub(10)
	src := &stubHubSource{hubs: map[string]*stream.Hub{"b_a": hubA, "b_b": hubB}}
	relay := NewBrowserRelay(nil, src, nil)

	// 同一台设备推两个会话的帧。
	relay.DeliverStream("dev-1", BrowserStreamPayload{
		SessionID: "b_a", Kind: BrowserEventFrame, Data: "AFPAGE_A", W: 800, H: 600,
	})
	relay.DeliverStream("dev-1", BrowserStreamPayload{
		SessionID: "b_b", Kind: BrowserEventFrame, Data: "AFPAGE_B", W: 800, H: 600,
	})

	fa, ok := hubA.LatestFrame()
	if !ok || fa.Data["data"] != "AFPAGE_A" {
		t.Fatalf("b_a 的 Hub 应只有 A 的帧，实际 %+v", fa.Data)
	}
	fb, ok := hubB.LatestFrame()
	if !ok || fb.Data["data"] != "AFPAGE_B" {
		t.Fatalf("b_b 的 Hub 应只有 B 的帧，实际 %+v", fb.Data)
	}
}

// TestDeliverStreamUnknownSessionIsSilent 会话不存在时静默丢弃，不得 panic、不得刷 warn。
//
// 场景：端侧推流比服务端 Close 晚到几帧（正常收尾竞态）。
func TestDeliverStreamUnknownSessionIsSilent(t *testing.T) {
	src := &stubHubSource{hubs: map[string]*stream.Hub{}}
	relay := NewBrowserRelay(nil, src, nil)

	// 不 panic 即通过（真实断言是"不崩"）。
	relay.DeliverStream("dev-1", BrowserStreamPayload{
		SessionID: "b_gone", Kind: BrowserEventFrame, Data: "X",
	})
	if src.hubCalls != 1 {
		t.Fatalf("应尝试路由 1 次，实际 %d", src.hubCalls)
	}
}

// TestToHostEvent_Kinds 协议子类型 → 宿主事件类型的映射必须逐条正确。
//
// 这是跨语言字段解释的唯一转换点：映射错了面板就会「有帧但不显示/有日志但归错页」。
func TestToHostEvent_Kinds(t *testing.T) {
	cases := []struct {
		kind string
		want host.EventType
	}{
		{BrowserEventFrame, host.EventFrame},
		{BrowserEventConsole, host.EventConsole},
		{BrowserEventNetwork, host.EventNetwork},
		{BrowserEventJournal, host.EventJournal},
		{BrowserEventState, host.EventState},
		// 未知子类型：不猜语义，但也不能整条丢掉（便于端侧新增类型时排查）。
		{"something_new", host.EventJournal},
	}
	for _, c := range cases {
		ev := toHostEvent(BrowserStreamPayload{SessionID: "b_1", Kind: c.kind})
		if ev.Type != c.want {
			t.Fatalf("kind=%q 应映射为 %s，实际 %s", c.kind, c.want, ev.Type)
		}
		if ev.Data["session_id"] != "b_1" {
			t.Fatalf("kind=%q 的事件必须带 session_id，实际 %v", c.kind, ev.Data)
		}
	}
}

// TestToHostEvent_FrameCarriesDimensions 帧必须带宽高（面板坐标映射依赖它）。
func TestToHostEvent_FrameCarriesDimensions(t *testing.T) {
	ev := toHostEvent(BrowserStreamPayload{
		SessionID: "b_1", Kind: BrowserEventFrame, Data: "ABC", W: 1280, H: 800,
	})
	if ev.Data["w"] != 1280 || ev.Data["h"] != 800 {
		t.Fatalf("帧必须带 w/h，实际 w=%v h=%v", ev.Data["w"], ev.Data["h"])
	}
	if ev.Data["format"] != "jpeg" {
		t.Fatalf("帧格式应为 jpeg，实际 %v", ev.Data["format"])
	}
}

// TestRelay_UnsupportedAfterConsecutiveTimeouts 连续超时必须给出「端侧未实现」的明确文案，
// 而不是笼统的「超时」（否则用户会反复重试一个必然失败的请求）。
func TestRelay_UnsupportedAfterConsecutiveTimeouts(t *testing.T) {
	relay := NewBrowserRelay(nil, &stubHubSource{}, nil)
	// hub 为 nil → requestSession 会直接报"未启用设备域"，走不到超时分支。
	// 因此这里直接验 failTimeout 的判别逻辑（它是唯一判据出口）。
	first := relay.failTimeout("dev-1", "req_1", BrowserOpStart, "timer")
	if strings.Contains(first.Error(), "未实现") {
		t.Fatalf("首次超时不应直接判「未实现」（必须给一次重试机会），实际: %v", first)
	}
	second := relay.failTimeout("dev-1", "req_2", BrowserOpStart, "timer")
	if !strings.Contains(second.Error(), "未实现") {
		t.Fatalf("连续两次超时应判「端侧未实现」，实际: %v", second)
	}
}

// TestRelay_NoteReplyClearsFailure 收到任何应答（含失败）都要清零失败计数。
//
// 理由：能回帧就说明协议壳已实现，只是业务失败 —— 这两种故障必须区分，
// 否则一次业务失败会让后续请求被误判成「端侧不支持」。
func TestRelay_NoteReplyClearsFailure(t *testing.T) {
	relay := NewBrowserRelay(nil, &stubHubSource{}, nil)
	_ = relay.failTimeout("dev-1", "req_1", BrowserOpStart, "timer")
	relay.noteReply("dev-1")
	again := relay.failTimeout("dev-1", "req_3", BrowserOpStart, "timer")
	if strings.Contains(again.Error(), "未实现") {
		t.Fatalf("应答后计数应清零，实际仍判「未实现」: %v", again)
	}
}

// TestBrowserRelayTimeoutIsBounded 超时必须有界（防止用户永久等待）。
func TestBrowserRelayTimeoutIsBounded(t *testing.T) {
	if browserRelayTimeout <= 0 || browserRelayTimeout > time.Minute {
		t.Fatalf("下游请求超时应落在 (0, 1m] 区间，实际 %s", browserRelayTimeout)
	}
}
