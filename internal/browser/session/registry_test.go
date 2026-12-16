package session

// 本文件是**路由与 fail-closed** 的专项测试 —— 项目历史上最贵的一课就是
// "设备域不可用时悄悄降级到服务端本地"，所以这里逐条把边界钉死。

import (
	"context"
	"errors"
	"testing"
	"time"

	"harness-go/internal/browser/host"
)

// fakeHost 极简宿主桩：记录被调用的方法，便于断言"到底路由到了谁"。
type fakeHost struct {
	kind      host.Kind
	startErr  error
	closeCall int
	startCall int
}

func (f *fakeHost) Kind() host.Kind { return f.kind }
func (f *fakeHost) Start(_ context.Context, _, _ string) error {
	f.startCall++
	return f.startErr
}
func (f *fakeHost) Attach(context.Context, string) (<-chan host.Event, error) { return nil, nil }
func (f *fakeHost) Input(context.Context, string, host.InputEvent) error      { return nil }
func (f *fakeHost) Snapshot(context.Context, string) (host.Snapshot, error) {
	return host.Snapshot{}, nil
}
func (f *fakeHost) Close(context.Context, string) error {
	f.closeCall++
	return nil
}

// TestRoute_DeviceIDWinsOverServer 有 HostDeviceID 时必须走设备宿主，绝不落服务端。
//
// 这是判定顺序铁律的直接断言：先判 DeviceID，再判能力。
func TestRoute_DeviceIDWinsOverServer(t *testing.T) {
	srv := &fakeHost{kind: host.KindInteractive}
	dev := &fakeHost{kind: host.KindInteractive}
	r := NewRegistry(srv, dev)

	if _, err := r.Create(context.Background(), Options{HostDeviceID: "dev-1"}); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	if dev.startCall != 1 {
		t.Fatalf("设备宿主应被调用 1 次，实际 %d", dev.startCall)
	}
	if srv.startCall != 0 {
		t.Fatalf("服务端宿主不得被调用（fail-closed），实际 %d 次", srv.startCall)
	}
}

// TestRoute_DeviceHostMissingFailsClosed 未装配 DeviceHost 时**必须报错**，
// 绝不静默改用服务端宿主 —— 否则用户以为在调试自己的桌面浏览器，实际跑在服务器上。
func TestRoute_DeviceHostMissingFailsClosed(t *testing.T) {
	srv := &fakeHost{kind: host.KindInteractive}
	r := NewRegistry(srv, nil) // 刻意不装配设备宿主

	_, err := r.Create(context.Background(), Options{HostDeviceID: "dev-1"})
	if !errors.Is(err, ErrDeviceHostMissing) {
		t.Fatalf("应报 ErrDeviceHostMissing，实际: %v", err)
	}
	if srv.startCall != 0 {
		t.Fatal("设备宿主缺失时绝不允许回落服务端本地")
	}
}

// TestRoute_ServerHostMissing 服务端宿主未装配时明确报错（不返回空 Host）。
func TestRoute_ServerHostMissing(t *testing.T) {
	r := NewRegistry(nil, nil)
	_, err := r.Create(context.Background(), Options{})
	if !errors.Is(err, ErrHostUnavailable) {
		t.Fatalf("应报 ErrHostUnavailable，实际: %v", err)
	}
}

// TestCreate_StartFailureMarksCrashedWithReason 启动失败必须留下可查原因。
//
// 语义：会话 ID 不能"凭空消失"——否则面板刷新后看到 404，
// 用户无法分辨"会话 ID 错了"与"浏览器启动失败了"。
func TestCreate_StartFailureMarksCrashedWithReason(t *testing.T) {
	srv := &fakeHost{kind: host.KindInteractive, startErr: errors.New("未检测到 Chromium")}
	r := NewRegistry(srv, nil)

	sess, err := r.Create(context.Background(), Options{Owner: "u1"})
	if err == nil {
		t.Fatal("启动失败必须返回错误")
	}
	if sess.State != StateCrashed {
		t.Fatalf("启动失败后状态应为 crashed，实际 %s", sess.State)
	}
	if sess.Reason == "" {
		t.Fatal("必须记录失败原因")
	}
	// 记录必须仍可查（不是凭空消失）。
	if _, getErr := r.Get(sess.ID); getErr != nil {
		t.Fatalf("失败会话的记录应保留: %v", getErr)
	}
}

// TestCreate_SuccessReachesReady 成功创建后必须直接是 Ready（不做异步语义）。
func TestCreate_SuccessReachesReady(t *testing.T) {
	srv := &fakeHost{kind: host.KindInteractive}
	r := NewRegistry(srv, nil)
	sess, err := r.Create(context.Background(), Options{URL: "https://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if sess.State != StateReady {
		t.Fatalf("应为 ready，实际 %s", sess.State)
	}
	if sess.CurrentURL != "https://example.com" {
		t.Fatalf("初始 URL 未记录，实际 %q", sess.CurrentURL)
	}
}

// TestClose_Idempotent 重复关闭不得报错，且宿主 Close 只应生效一次。
func TestClose_Idempotent(t *testing.T) {
	srv := &fakeHost{kind: host.KindInteractive}
	r := NewRegistry(srv, nil)
	sess, _ := r.Create(context.Background(), Options{})

	if err := r.Close(context.Background(), sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(context.Background(), sess.ID); err != nil {
		t.Fatalf("重复关闭应幂等，实际: %v", err)
	}
	got, _ := r.Get(sess.ID)
	if got.State != StateClosed {
		t.Fatalf("状态应为 closed，实际 %s", got.State)
	}
	if srv.closeCall != 1 {
		t.Fatalf("宿主 Close 应只调 1 次，实际 %d", srv.closeCall)
	}
}

// TestClose_UnknownIsNoop 关闭不存在的会话视为已关闭（幂等，不报错）。
func TestClose_UnknownIsNoop(t *testing.T) {
	r := NewRegistry(&fakeHost{}, nil)
	if err := r.Close(context.Background(), "b_nope"); err != nil {
		t.Fatalf("关闭不存在的会话应幂等返回 nil，实际: %v", err)
	}
}

// TestReap_ClosesIdleAndDropsRecord 空闲超时必须回收并清理记录。
func TestReap_ClosesIdleAndDropsRecord(t *testing.T) {
	srv := &fakeHost{kind: host.KindInteractive}
	r := NewRegistry(srv, nil)
	now := time.Now()
	r.Now = func() time.Time { return now }

	sess, err := r.Create(context.Background(), Options{IdleTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	// 未超时：不应被回收。
	if reaped := r.Reap(context.Background()); len(reaped) != 0 {
		t.Fatalf("未超时不应回收，实际 %v", reaped)
	}
	// 推进时钟越过超时阈值。
	now = now.Add(2 * time.Minute)
	reaped := r.Reap(context.Background())
	if len(reaped) != 1 || reaped[0] != sess.ID {
		t.Fatalf("超时应回收该会话，实际 %v", reaped)
	}
	// 记录已被清理（不是仅置 Closed）。
	if _, err := r.Get(sess.ID); err == nil {
		t.Fatal("回收后记录应被删除，避免 map 无限增长")
	}
	if srv.closeCall != 1 {
		t.Fatalf("回收必须调用宿主 Close 释放进程，实际 %d", srv.closeCall)
	}
}

// TestTouch_PreventsReap 有活动（Touch）的会话不得被误杀。
func TestTouch_PreventsReap(t *testing.T) {
	srv := &fakeHost{kind: host.KindInteractive}
	r := NewRegistry(srv, nil)
	now := time.Now()
	r.Now = func() time.Time { return now }

	sess, _ := r.Create(context.Background(), Options{IdleTimeout: time.Minute})
	now = now.Add(50 * time.Second)
	r.Touch(sess.ID) // 活动发生
	now = now.Add(50 * time.Second)
	if reaped := r.Reap(context.Background()); len(reaped) != 0 {
		t.Fatalf("刚活动过不应被回收，实际 %v", reaped)
	}
}

// TestMarkCrashed_Idempotent 崩溃标记幂等（故障路径不应再制造故障）。
func TestMarkCrashed_Idempotent(t *testing.T) {
	r := NewRegistry(&fakeHost{}, nil)
	sess, _ := r.Create(context.Background(), Options{})
	r.MarkCrashed(sess.ID, "对方关闭")
	r.MarkCrashed(sess.ID, "又一次") // 不得覆盖/报错
	got, _ := r.Get(sess.ID)
	if got.State != StateCrashed {
		t.Fatalf("应为 crashed，实际 %s", got.State)
	}
	if got.Reason != "对方关闭" {
		t.Fatalf("首次原因应保留，实际 %q", got.Reason)
	}
}
