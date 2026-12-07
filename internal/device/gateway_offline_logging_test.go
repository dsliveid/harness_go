package device

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// ============ 离线判定必须留痕（2026-12 可观测性缺陷回归）============
//
// 缺陷形态：`onOffline` 有两个触发点 ——
//   - Sweep（巡检心跳超时）自带「设备心跳超时 + idle_s」日志；
//   - Unregister（读循环退出）**此前完全没有日志**。
//
// 于是线上只能看到结果（「设备离线，进行中的对话已中断」），看不到原因。
// 2026-12 实测事故正卡在这里：用户设备实际一直在线、两侧都没重启，
// 却没有任何证据能解释「为什么判了离线」。
//
// 本组用例钉死两条约束：
//  1. 真正注销当前连接 → OnOffline **必须**被触达（serve 据此记 Warn）；
//  2. 被新连接顶替的旧连接 → Unregister 返回 false、**不**触达 OnOffline
//     （否则重连风暴会刷出误导性的「判定离线」）。

// syncLogBuffer 并发安全的日志缓冲（Hub/Gateway 可能在别的协程写日志）。
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newCapturingLogger(buf *syncLogBuffer) *slog.Logger {
	// 用 TextHandler 而非默认 JSON：断言时只需 strings.Contains，无需解析结构。
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// testConn 满足 Connection 接口的最小桩（不参与任何真实收发）。
type testConn struct {
	id       string
	lastSeen time.Time
	closed   bool
}

func (c *testConn) DeviceID() string              { return c.id }
func (c *testConn) Send(Envelope) error           { return nil }
func (c *testConn) CloseWith(code, reason string) { c.closed = true }
func (c *testConn) LastSeen() time.Time           { return c.lastSeen }
func (c *testConn) RemoteAddr() string            { return "test-remote" }

// TestUnregisterTriggersOfflineForCurrentConnection 断言当前连接注销会触达 OnOffline。
//
// 这是「必须留痕」的前提：serve 的 defer 只有在 Unregister 返回 true 时才打
// 「设备连接已注销，判定离线」—— 所以这个返回值必须可靠。
func TestUnregisterTriggersOfflineForCurrentConnection(t *testing.T) {
	var offlineCalls int
	h := NewHub(HubOptions{
		OfflineAfter: 45 * time.Second,
		OnOffline:    func(context.Context, string) { offlineCalls++ },
	})

	c := &testConn{id: "dev-x", lastSeen: time.Now()}
	h.Register(c)

	if !h.Unregister(c) {
		t.Fatal("注销当前连接必须返回 true（否则 serve 不会记离线日志）")
	}
	if offlineCalls != 1 {
		t.Fatalf("OnOffline 应被触达 1 次，实际 %d", offlineCalls)
	}
	if h.Online("dev-x") {
		t.Fatal("注销后设备应离线")
	}
}

// TestReplacedConnectionDoesNotTriggerOffline 断言被顶替的旧连接不误判离线。
//
// 这是防噪音的关键：端侧重连时旧连接的读循环也会退出，若它照样记「判定离线」，
// 每次重连都会刷出两条互相矛盾的离线记录，真正的原因反而被掩埋。
func TestReplacedConnectionDoesNotTriggerOffline(t *testing.T) {
	var offlineCalls int
	h := NewHub(HubOptions{
		OfflineAfter: 45 * time.Second,
		OnOffline:    func(context.Context, string) { offlineCalls++ },
	})

	oldConn := &testConn{id: "dev-x", lastSeen: time.Now()}
	newConn := &testConn{id: "dev-x", lastSeen: time.Now()}

	h.Register(oldConn)
	if replaced := h.Register(newConn); !replaced {
		t.Fatal("同设备再次注册应返回 replaced=true")
	}

	// 旧连接注销：当前连接已是 newConn，必须返回 false 且不触达 OnOffline。
	if h.Unregister(oldConn) {
		t.Fatal("被顶替的旧连接注销必须返回 false，否则会误判离线")
	}
	if offlineCalls != 0 {
		t.Fatalf("被顶替的旧连接不得触达 OnOffline，实际 %d 次", offlineCalls)
	}
	if !h.Online("dev-x") {
		t.Fatal("新连接仍在线，设备不应被判离线")
	}

	// 新连接注销：这次才应真正判离线。
	if !h.Unregister(newConn) {
		t.Fatal("当前连接注销应返回 true")
	}
	if offlineCalls != 1 {
		t.Fatalf("当前连接注销应触达 OnOffline 1 次，实际 %d", offlineCalls)
	}
}

// TestSweepLogsOfflineAfterThreshold 断言心跳超时日志带 offline_after_s。
//
// 否则无法区分「设备没发心跳」与「阈值本身配得过小」—— 后者会让告警无端频繁触发。
func TestSweepLogsOfflineAfterThreshold(t *testing.T) {
	buf := &syncLogBuffer{}
	h := NewHub(HubOptions{
		Log:           newCapturingLogger(buf),
		OfflineAfter:  45 * time.Second,
		SweepInterval: time.Second,
	})
	c := &testConn{id: "dev-y", lastSeen: time.Now().Add(-2 * time.Minute)}
	h.Register(c)

	if n := h.Sweep(); n != 1 {
		t.Fatalf("应判定 1 台设备离线，实际 %d", n)
	}
	out := buf.String()
	if !strings.Contains(out, "设备心跳超时") {
		t.Fatalf("缺少心跳超时日志：%s", out)
	}
	if !strings.Contains(out, "offline_after_s=45") {
		t.Fatalf("心跳超时日志必须带 offline_after_s，实际：%s", out)
	}
}

// TestExitReasonsAreDistinct 防止新增原因时手滑复制成同一个字面量。
func TestExitReasonsAreDistinct(t *testing.T) {
	reasons := []string{
		exitReasonNormalClose, exitReasonPolicy, exitReasonReadTimeout,
		exitReasonReadError, exitReasonCtxDone, exitReasonFatalFrame,
		exitReasonServerClosed,
	}
	seen := make(map[string]struct{}, len(reasons))
	for _, r := range reasons {
		if r == "" {
			t.Fatal("退出原因不得为空")
		}
		if _, dup := seen[r]; dup {
			t.Fatalf("退出原因字面量重复：%s", r)
		}
		seen[r] = struct{}{}
	}
}
