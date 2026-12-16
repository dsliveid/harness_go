package host

// 本文件钉死两条安全/降级边界：
//  ① ReadOnlyHost 必须在**服务端**拒绝输入（移动端只读不可绕过）；
//  ② DeviceHost 在设备离线时 fail-closed，绝不悄悄改用服务端本地。

import (
	"context"
	"errors"
	"testing"
)

// fakeInner 供 ReadOnlyHost 包装的内部宿主。
type fakeInner struct {
	inputCalls int
	kind       Kind
}

func (f *fakeInner) Kind() Kind { return f.kind }
func (f *fakeInner) Start(context.Context, string, string) error {
	return nil
}
func (f *fakeInner) Attach(context.Context, string) (<-chan Event, error) { return nil, nil }
func (f *fakeInner) Input(context.Context, string, InputEvent) error {
	f.inputCalls++
	return nil
}
func (f *fakeInner) Snapshot(context.Context, string) (Snapshot, error) { return Snapshot{}, nil }
func (f *fakeInner) Close(context.Context, string) error               { return nil }

// TestReadOnlyHost_RejectsInput 只读包装必须拦下输入，且不得透传给内部宿主。
//
// 这是移动端只读的**服务端强制**边界：不这么做的话，
// 任何人直接 POST /input 就能绕过前端隐藏按钮。
func TestReadOnlyHost_RejectsInput(t *testing.T) {
	inner := &fakeInner{kind: KindInteractive}
	ro := ReadOnlyHost{Inner: inner}

	err := ro.Input(context.Background(), "b_1", InputEvent{Kind: InputClick, X: 10, Y: 10})
	var roErr ErrReadOnly
	if !errors.As(err, &roErr) {
		t.Fatalf("应返回 ErrReadOnly，实际: %v", err)
	}
	if roErr.SessionID != "b_1" {
		t.Fatalf("错误应携带会话 ID，实际 %q", roErr.SessionID)
	}
	if inner.inputCalls != 0 {
		t.Fatal("只读包装绝不允许把输入透传给内部宿主")
	}
}

// TestReadOnlyHost_KindIsReadOnly Kind 必须是 readonly（前端据此隐藏接管入口）。
func TestReadOnlyHost_KindIsReadOnly(t *testing.T) {
	ro := ReadOnlyHost{Inner: &fakeInner{kind: KindInteractive}}
	if ro.Kind() != KindReadOnly {
		t.Fatalf("Kind 应为 readonly，实际 %s", ro.Kind())
	}
}

// TestReadOnlyHost_StillProvidesSnapshot 只读端仍可看全部调试详情。
func TestReadOnlyHost_StillProvidesSnapshot(t *testing.T) {
	ro := ReadOnlyHost{Inner: &fakeInner{kind: KindInteractive}}
	if _, err := ro.Snapshot(context.Background(), "b_1"); err != nil {
		t.Fatalf("只读端应可读快照，实际: %v", err)
	}
}

// fakeTransport 端侧通道桩。
type fakeTransport struct {
	online bool
	// 调用记录：断言「到底有没有真的打到端侧」。
	startCalls   int
	closeCalls   int
	inputCalls   int
	snapCalls    int
	startErr     error
	lastDeviceID string
	lastSession  string
}

func (f *fakeTransport) Online(string) bool { return f.online }
func (f *fakeTransport) Start(_ context.Context, deviceID, sessionID, _ string) error {
	f.startCalls++
	f.lastDeviceID, f.lastSession = deviceID, sessionID
	return f.startErr
}
func (f *fakeTransport) Close(_ context.Context, deviceID, sessionID string) error {
	f.closeCalls++
	f.lastDeviceID, f.lastSession = deviceID, sessionID
	return nil
}
func (f *fakeTransport) Snapshot(_ context.Context, deviceID, sessionID string) (Snapshot, error) {
	f.snapCalls++
	f.lastDeviceID, f.lastSession = deviceID, sessionID
	return Snapshot{URL: "https://desktop.example", Title: "桌面端页面"}, nil
}
func (f *fakeTransport) Input(_ context.Context, deviceID string, _ InputEvent, sessionID string) error {
	f.inputCalls++
	f.lastDeviceID, f.lastSession = deviceID, sessionID
	return nil
}

// TestDeviceHost_OfflineFailsClosed 设备离线必须报错，**绝不降级服务端本地**。
func TestDeviceHost_OfflineFailsClosed(t *testing.T) {
	h := NewDeviceHost(&fakeTransport{online: false})
	h.Bind("b_1", "dev-1") // 绑定后才知道查哪台设备的在线状态
	err := h.Start(context.Background(), "b_1", "https://example.com")
	if !errors.Is(err, ErrDeviceOffline) {
		t.Fatalf("设备离线应报 ErrDeviceOffline，实际: %v", err)
	}
}

// TestDeviceHost_UnwiredFailsExplicitly 通道未接线时给可读错误（而非静默成功）。
func TestDeviceHost_UnwiredFailsExplicitly(t *testing.T) {
	h := NewDeviceHost(nil)
	err := h.Start(context.Background(), "b_1", "https://example.com")
	if !errors.Is(err, ErrDeviceHostUnimplemented) {
		t.Fatalf("未接线应报 ErrDeviceHostUnimplemented，实际: %v", err)
	}
}

// TestDeviceHost_OnlineButUnwiredPrefersUnimplemented 设备在线但端侧通道未实现时
// 报「未接线」而不是「离线」—— 否则用户会反复重连一台本来就在线的设备。
func TestDeviceHost_OnlineButUnwiredPrefersUnimplemented(t *testing.T) {
	h := NewDeviceHost(nil)
	h.Bind("b_1", "dev-1")
	err := h.Start(context.Background(), "b_1", "")
	if !errors.Is(err, ErrDeviceHostUnimplemented) {
		t.Fatalf("在线但未接线应报 ErrDeviceHostUnimplemented，实际: %v", err)
	}
}

// TestDeviceHost_StartRoutesToBoundDevice 接线后 Start 必须打到**绑定的那台设备**。
//
// 这是「宿主可路由」在端侧宿主这一层的落点：sessionID → deviceID 的绑定
// 由 Registry 在建会话时写入，宿主不得自行猜设备。
func TestDeviceHost_StartRoutesToBoundDevice(t *testing.T) {
	tr := &fakeTransport{online: true}
	h := NewDeviceHost(tr)
	h.Bind("b_1", "dev-42")

	if err := h.Start(context.Background(), "b_1", "https://example.com"); err != nil {
		t.Fatalf("Start 应成功，实际: %v", err)
	}
	if tr.startCalls != 1 {
		t.Fatalf("端侧 Start 应被调用 1 次，实际 %d", tr.startCalls)
	}
	if tr.lastDeviceID != "dev-42" {
		t.Fatalf("必须打到绑定的设备 dev-42，实际 %q", tr.lastDeviceID)
	}
	if tr.lastSession != "b_1" {
		t.Fatalf("会话 ID 必须透传，实际 %q", tr.lastSession)
	}
}

// TestDeviceHost_StartWithoutBindingFailsClosed 未绑定设备时 fail-closed，
// 绝不"随便挑一台设备"（与 fs.list 的铁律 A 同口径）。
func TestDeviceHost_StartWithoutBindingFailsClosed(t *testing.T) {
	tr := &fakeTransport{online: true}
	h := NewDeviceHost(tr) // 刻意不 Bind

	err := h.Start(context.Background(), "b_1", "")
	if !errors.Is(err, ErrDeviceHostUnimplemented) {
		t.Fatalf("未绑定设备应 fail-closed，实际: %v", err)
	}
	if tr.startCalls != 0 {
		t.Fatal("未绑定设备时绝不允许打到端侧（否则会跑在错误的机器上）")
	}
}

// TestDeviceHost_InputRoutes 输入注入走端侧通道。
func TestDeviceHost_InputRoutes(t *testing.T) {
	tr := &fakeTransport{online: true}
	h := NewDeviceHost(tr)
	h.Bind("b_1", "dev-42")

	if err := h.Input(context.Background(), "b_1", InputEvent{Kind: InputClick, X: 5, Y: 6}); err != nil {
		t.Fatalf("Input 应成功，实际: %v", err)
	}
	if tr.inputCalls != 1 {
		t.Fatalf("端侧 Input 应被调用 1 次，实际 %d", tr.inputCalls)
	}
}

// TestDeviceHost_SnapshotRoutes 快照走端侧通道并透传结果。
func TestDeviceHost_SnapshotRoutes(t *testing.T) {
	tr := &fakeTransport{online: true}
	h := NewDeviceHost(tr)
	h.Bind("b_1", "dev-42")

	snap, err := h.Snapshot(context.Background(), "b_1")
	if err != nil {
		t.Fatalf("Snapshot 应成功，实际: %v", err)
	}
	if snap.URL != "https://desktop.example" {
		t.Fatalf("端侧快照内容应透传，实际 %q", snap.URL)
	}
}

// TestDeviceHost_CloseWhenOfflineIsNoop 设备离线时关闭会话视为已关闭（幂等）。
//
// 理由：Close 是清理路径，此时抛错会让 Registry 留下无法回收的记录。
// 但也**绝不能**因此去调端侧（设备已离线，调用只会再失败一次）。
func TestDeviceHost_CloseWhenOfflineIsNoop(t *testing.T) {
	tr := &fakeTransport{online: false}
	h := NewDeviceHost(tr)
	h.Bind("b_1", "dev-42")

	if err := h.Close(context.Background(), "b_1"); err != nil {
		t.Fatalf("离线关闭应幂等返回 nil，实际: %v", err)
	}
	if tr.closeCalls != 0 {
		t.Fatal("设备离线时不得调用端侧 Close（只会再失败一次）")
	}
}

// TestDeviceHost_CloseClearsBinding 关闭后绑定必须清理（防 map 无限增长 + 防僵尸 ID）。
func TestDeviceHost_CloseClearsBinding(t *testing.T) {
	tr := &fakeTransport{online: true}
	h := NewDeviceHost(tr)
	h.Bind("b_1", "dev-42")

	if err := h.Close(context.Background(), "b_1"); err != nil {
		t.Fatal(err)
	}
	if got := h.deviceOf("b_1"); got != "" {
		t.Fatalf("关闭后绑定应被清理，实际仍有 %q", got)
	}
}

// TestProbeExecutable_NoPanic 探测不得 panic（无浏览器时返回可读错误）。
func TestProbeExecutable_NoPanic(t *testing.T) {
	// 不断言结果（CI 可能装了浏览器），只断言"不 panic 且返回可读错误或路径"。
	bin, err := ProbeExecutable()
	if err != nil && bin != "" {
		t.Fatalf("错误时应返回空路径，实际 %q", bin)
	}
}

// TestExtractPort 从 ws URL 提端口。
func TestExtractPort(t *testing.T) {
	cases := map[string]string{
		"ws://127.0.0.1:12345/devtools/browser/abc": "12345",
		"ws://127.0.0.1:9222/devtools/browser/x":    "9222",
		"ws://[::1]:8080/devtools/browser/x":        "8080",
		"garbage":                                   "9222", // 兜底默认端口
	}
	for in, want := range cases {
		if got := extractPort(in); got != want {
			t.Fatalf("extractPort(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// TestKeyText Enter/Tab/Backspace 必须带 text（否则默认行为不触发）。
func TestKeyText(t *testing.T) {
	if keyText("Enter") != "\r" || keyText("Tab") != "\t" || keyText("Backspace") != "\b" {
		t.Fatal("特殊键必须返回对应的 text 才能触发页面默认行为")
	}
	if keyText("a") != "" {
		t.Fatal("普通字符不应附加 text（避免重复插入）")
	}
}

// TestAppendRing 有界缓冲：超限丢最旧。
func TestAppendRing(t *testing.T) {
	var list []Event
	for i := 0; i < 5; i++ {
		list = appendRing(list, Event{Seq: int64(i)}, 3)
	}
	if len(list) != 3 {
		t.Fatalf("应保持 3 条，实际 %d", len(list))
	}
	if list[0].Seq != 2 || list[2].Seq != 4 {
		t.Fatalf("应保留最新 3 条（seq 2,3,4），实际首尾 %d/%d", list[0].Seq, list[2].Seq)
	}
}
