package service

// 端侧快照占用查询（2026-12 D-UI）。
//
// ## 为什么这组测试的重点是 fail-closed
//
// 本接口的唯一用途是「让用户看到快照占了多少磁盘」。它的价值完全建立在
// **数字可信**之上：一旦在查询失败时返回 0，UI 会显示"占用 0 字节"，
// 用户认为一切正常，而磁盘可能正在被静默占满 —— 那正是本功能要解决的问题，
// 返回假 0 等于把问题藏得更深。
//
// 因此这里锁定三条不可退让的行为：
//  1. 通道未装配 → 明确报错（不是 (0,0)）；
//  2. 设备通道失败 → 原样上抛（不吞、不降级成 0）；
//  3. 正常路径 → 把 session/device 正确传给通道，并原样返回其数字。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"harness-go/internal/device"
)

// fakeUsageQuerier 记录调用并模拟成功/失败。
type fakeUsageQuerier struct {
	calls        int
	gotSessionID string
	gotDeviceID  string
	usage        device.SnapshotUsage
	err          error
}

func (f *fakeUsageQuerier) QuerySnapshotUsage(
	_ context.Context, sessionID, deviceID string,
) (device.SnapshotUsage, error) {
	f.calls++
	f.gotSessionID = sessionID
	f.gotDeviceID = deviceID
	return f.usage, f.err
}

// 🔴 未装配查询通道必须明确报错，绝不以 (0,0) 假装"没占用"。
//
// 反向验证过：把这里改成 `return device.SnapshotUsage{}, nil` 后本用例失败。
func TestSnapshotUsageFailsClosedWhenChannelMissing(t *testing.T) {
	svc := &RollbackService{} // 未装配 usage 通道

	got, err := svc.SnapshotUsage(context.Background(), "sess-1", "dev-1")
	if err == nil {
		t.Fatalf("未装配通道时必须报错，却返回了 %+v", got)
	}
	if got.Bytes != 0 || got.Count != 0 {
		t.Fatalf("失败时不得带任何数字（避免被误读为真实占用），实际 %+v", got)
	}
	if !strings.Contains(err.Error(), "未接线") {
		t.Fatalf("错误文案应说明是装配问题而非数据问题，实际：%v", err)
	}
}

// nil 接收者同样必须 fail-closed（而不是 panic）。
func TestSnapshotUsageNilReceiverFailsClosed(t *testing.T) {
	var svc *RollbackService
	if _, err := svc.SnapshotUsage(context.Background(), "s", "d"); err == nil {
		t.Fatal("nil 服务必须报错而不是 panic 或返回零值")
	}
}

// 设备通道失败 → 原样上抛，绝不吞掉降级成 0。
func TestSnapshotUsagePropagatesDeviceError(t *testing.T) {
	wantErr := errors.New("该设备当前不在线")
	q := &fakeUsageQuerier{err: wantErr}
	svc := &RollbackService{usage: q}

	got, err := svc.SnapshotUsage(context.Background(), "sess-1", "dev-1")
	if !errors.Is(err, wantErr) {
		t.Fatalf("设备通道错误必须原样上抛，实际：%v", err)
	}
	if got.Bytes != 0 || got.Count != 0 {
		t.Fatalf("失败时不得返回任何数字，实际 %+v", got)
	}
	if q.calls != 1 {
		t.Fatalf("应恰好调用通道一次，实际 %d", q.calls)
	}
}

// 正常路径：session/device 必须原样传给通道，数字原样返回。
func TestSnapshotUsagePassesThroughDeviceNumbers(t *testing.T) {
	q := &fakeUsageQuerier{usage: device.SnapshotUsage{Bytes: 12_345, Count: 7}}
	svc := &RollbackService{usage: q}

	got, err := svc.SnapshotUsage(context.Background(), "sess-42", "dev-9")
	if err != nil {
		t.Fatalf("正常路径不应报错：%v", err)
	}
	if got.Bytes != 12_345 || got.Count != 7 {
		t.Fatalf("数字必须原样透传，实际 %+v", got)
	}
	if q.gotSessionID != "sess-42" || q.gotDeviceID != "dev-9" {
		t.Fatalf("session/device 必须原样传给通道，实际 session=%q device=%q",
			q.gotSessionID, q.gotDeviceID)
	}
}

// 真的空仓库（0 字节 0 条）必须被当作**成功**，不能被当成错误。
//
// 与上面「未装配时报错」看似矛盾，实则方向相反：前者是"不知道"，
// 这里是"知道，且确实是空的"。混淆两者会让空仓库永远显示为错误。
func TestSnapshotUsageEmptyRepoIsSuccess(t *testing.T) {
	q := &fakeUsageQuerier{usage: device.SnapshotUsage{Bytes: 0, Count: 0}}
	svc := &RollbackService{usage: q}

	got, err := svc.SnapshotUsage(context.Background(), "sess-1", "dev-1")
	if err != nil {
		t.Fatalf("空仓库是合法状态，不应报错：%v", err)
	}
	if got.Bytes != 0 || got.Count != 0 {
		t.Fatalf("空仓库应为 (0,0)，实际 %+v", got)
	}
}
