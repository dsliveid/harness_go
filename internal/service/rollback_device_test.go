package service

// 端侧快照回滚的越权防护（2026-12 阶段 B）。
//
// ## 为什么这组测试最重要
//
// 回滚是系统里风险最高的操作之一：它**改写用户磁盘上的真实文件**。
// 若不加校验，一个被猜中/泄露的 snapshot_id 就能把任意快照内容覆盖到目标文件。
//
// 本文件锁定 `restoreOne` 的三条分派与防护规则：
//  1. 服务端本地快照（device_id 为空）→ 走 CAS，行为不变；
//  2. 端侧快照（device_id 非空）→ 走设备通道；
//  3. 跨会话快照 → **拒绝**（防跨租户数据污染）；
//  4. 端侧快照但通道未装配 → **明确报错，绝不退回本地 CAS**
//     （本地没有该快照内容，静默退会变成「回滚了但内容没变」的假成功）。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"harness-go/internal/model"
)

// fakeRestorer 记录调用并模拟成功/失败。
type fakeRestorer struct {
	calls          int
	gotSessionID   string
	gotDeviceID    string
	gotSnapshotID  string
	gotRelPath     string
	err            error
	// 用于断言「端侧通道被调时不应该再碰本地 CAS」
	restoredViaCAS *int
}

func (f *fakeRestorer) RestoreDeviceSnapshot(
	_ context.Context, sessionID, deviceID, snapshotID, relPath string,
) error {
	f.calls++
	f.gotSessionID = sessionID
	f.gotDeviceID = deviceID
	f.gotSnapshotID = snapshotID
	f.gotRelPath = relPath
	return f.err
}

// newRollbackSvcForTest 造一个只用于 restoreOne 的服务（不装配真实 store 依赖）。
func newRollbackSvcForTest(dev DeviceSnapshotRestorer) *RollbackService {
	return &RollbackService{devices: dev}
}

// 🔴 跨会话快照必须被拒绝：防「A 会话的快照被 B 会话的回滚拿去恢复」。
//
// 这是跨租户数据污染的直接通道，必须在最前面拦。
func TestRestoreOneRejectsCrossSessionSnapshot(t *testing.T) {
	rec := &fakeRestorer{}
	svc := newRollbackSvcForTest(rec)

	snap := model.Snapshot{
		ID:        "snap-1",
		SessionID: "sess-OTHER", // 不属于当前会话
		DeviceID:  "dev-1",
		Kind:      model.SnapshotKindBefore,
	}
	_, err := svc.restoreOne(context.Background(), "sess-MINE", snap, "snap-1", "a.txt")
	if err == nil {
		t.Fatal("跨会话快照必须被拒绝，实际成功了")
	}
	if !strings.Contains(err.Error(), "不属于当前会话") {
		t.Fatalf("拒绝文案应说明会话归属，实际: %v", err)
	}
	// 关键：被拒时绝不能调用设备通道
	if rec.calls != 0 {
		t.Fatalf("跨会话快照不应触达设备通道，实际调用 %d 次", rec.calls)
	}
}

// 🔴 端侧快照但恢复通道未装配 → 明确报错，绝不退回本地 CAS。
//
// 退回本地 CAS 会「成功」返回（本地可能碰巧有同名路径），但内容根本不是
// 设备的快照内容 —— 那是「回滚了但内容没变」的假成功，比直接失败危险得多。
func TestRestoreOneDeviceSnapshotWithoutRestorerFailsClosed(t *testing.T) {
	svc := newRollbackSvcForTest(nil) // 未装配

	snap := model.Snapshot{
		ID:        "snap-2",
		SessionID: "sess-1",
		DeviceID:  "dev-1", // 端侧快照
		Kind:      model.SnapshotKindBefore,
	}
	_, err := svc.restoreOne(context.Background(), "sess-1", snap, "snap-2", "a.txt")
	if err == nil {
		t.Fatal("端侧快照在通道未装配时必须失败，不得静默成功")
	}
	msg := err.Error()
	if !strings.Contains(msg, "未装配设备恢复通道") {
		t.Fatalf("文案应指明通道未装配，实际: %s", msg)
	}
	// 必须明确指向设备，让用户知道该去检查什么
	if !strings.Contains(msg, "dev-1") {
		t.Fatalf("文案应带上设备 ID，实际: %s", msg)
	}
}

// 端侧快照正常路径：走设备通道，且把 session/device/snapshot/path 全传对。
func TestRestoreOneDispatchesToDeviceChannel(t *testing.T) {
	rec := &fakeRestorer{}
	svc := newRollbackSvcForTest(rec)

	snap := model.Snapshot{
		ID:        "snap-3",
		SessionID: "sess-9",
		DeviceID:  "dev-9",
		Kind:      model.SnapshotKindBefore,
	}
	res, err := svc.restoreOne(context.Background(), "sess-9", snap, "snap-3", "src/a.rs")
	if err != nil {
		t.Fatalf("正常路径不应失败: %v", err)
	}
	if rec.calls != 1 {
		t.Fatalf("应调用设备通道 1 次，实际 %d", rec.calls)
	}
	if rec.gotSessionID != "sess-9" || rec.gotDeviceID != "dev-9" ||
		rec.gotSnapshotID != "snap-3" || rec.gotRelPath != "src/a.rs" {
		t.Fatalf("参数传递错误: %+v", rec)
	}
	if res.Action != "restored" || res.Path != "src/a.rs" {
		t.Fatalf("恢复结果描述错误: %+v", res)
	}
}

// 设备通道失败 → 原样上抛，不吞不降级。
func TestRestoreOnePropagatesDeviceError(t *testing.T) {
	wantErr := errors.New("设备离线")
	rec := &fakeRestorer{err: wantErr}
	svc := newRollbackSvcForTest(rec)

	snap := model.Snapshot{
		ID: "snap-4", SessionID: "sess-1", DeviceID: "dev-1",
		Kind: model.SnapshotKindBefore,
	}
	_, err := svc.restoreOne(context.Background(), "sess-1", snap, "snap-4", "a.txt")
	if !errors.Is(err, wantErr) {
		t.Fatalf("设备错误应原样上抛，实际: %v", err)
	}
}

// 快照 session_id 为空（旧数据 / 迁移前）→ 不做归属拒绝。
//
// 这条保护向后兼容：迁移 0018 之前的快照行没有 device_id，也不一定有 session_id。
// 若此时硬拒，会让存量快照无法回滚。
//
// 断言方式：只验「没有被会话归属校验直接拒掉」与「没走设备通道」。
// 不走本地 CAS 的实际恢复（那需要真实 snapshot.Store + MainStore），
// 因为本测试针对的是**分派决策**，不是 CAS 恢复本身的正确性。
func TestRestoreOneAllowsEmptySessionID(t *testing.T) {
	rec := &fakeRestorer{}
	svc := newRollbackSvcForTest(rec)

	snap := model.Snapshot{
		ID: "snap-5",
		// SessionID 与 DeviceID 都为空 = 服务端本地旧快照
		Kind:  model.SnapshotKindBefore,
		Paths: []model.SnapshotBinding{{Path: "a.txt", Hash: "h1"}},
	}
	// svc.snaps 为 nil → 若真的进了本地 CAS 分支会 panic。
	// 用 recover 断言「没被归属校验拒绝」且「没走设备通道」。
	func() {
		defer func() {
			// nil store 导致的 panic 是预期的（说明确实走了本地分支），此处吞掉。
			_ = recover()
		}()
		_, err := svc.restoreOne(context.Background(), "sess-1", snap, "snap-5", "a.txt")
		if err != nil && strings.Contains(err.Error(), "不属于当前会话") {
			t.Fatalf("session_id 为空的存量快照不应被归属校验拒绝: %v", err)
		}
	}()
	// 关键：不应走设备通道（device_id 为空）
	if rec.calls != 0 {
		t.Fatalf("device_id 为空时不应走设备通道，实际调用 %d 次", rec.calls)
	}
}
