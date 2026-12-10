package service

// 端侧快照入库（2026-12 阶段 A）。
//
// 锁定三件事：
//  1. 元数据被正确写成主库 snapshots 的一行，device_id 非空、hash 为空；
//  2. 空 id 不落库（无法恢复的记录只会污染列表）；
//  3. 重复写入幂等（端侧重派会撞主键，不应报错）。

import (
	"context"
	"testing"

	"harness-go/internal/agent"
	"harness-go/internal/store"
)

func newRecorder(t *testing.T) (*DeviceSnapshotRecorder, *store.MainStore) {
	t.Helper()
	m, err := store.OpenMain(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return NewDeviceSnapshotRecorder(m, nil), m
}

// 端侧快照写成一行：device_id 非空（区别于服务端本地）、hash 为空（内容在设备上）。
func TestRecordDeviceSnapshotWritesRow(t *testing.T) {
	ctx := context.Background()
	rec, m := newRecorder(t)

	err := rec.RecordDeviceSnapshot(ctx,
		agent.CallInfo{SessionID: "sess-a", RunID: "run-a", ToolEventID: "evt-a"},
		"dev-xyz",
		agent.DeviceSnapshotMeta{ID: "snap-dev-1", Path: "src/main.rs", Kind: "before", Size: 123})
	if err != nil {
		t.Fatalf("记录端侧快照失败: %v", err)
	}

	got, err := m.Snapshots().Get(ctx, "snap-dev-1")
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.DeviceID != "dev-xyz" {
		t.Fatalf("device_id 应为 dev-xyz，实际 %q", got.DeviceID)
	}
	if got.SessionID != "sess-a" || got.RunID != "run-a" || got.ToolEventID != "evt-a" {
		t.Fatalf("调用锚点错误: %+v", got)
	}
	if got.Kind != "before" {
		t.Fatalf("kind 应为 before，实际 %q", got.Kind)
	}
	if len(got.Paths) != 1 {
		t.Fatalf("应有一条路径绑定，实际 %d", len(got.Paths))
	}
	// 🔴 关键：hash 必须为空 —— 这是「内容在设备上、不在服务端 CAS」的显式标记。
	if got.Paths[0].Hash != "" {
		t.Fatalf("端侧快照的 hash 必须为空（内容不在服务端 CAS），实际 %q", got.Paths[0].Hash)
	}
	if got.Paths[0].Path != "src/main.rs" {
		t.Fatalf("路径错误: %q", got.Paths[0].Path)
	}
}

// kind 缺省时按 before 落库（端侧 commit_baseline 的语义就是写入前基线）。
//
// 这条保护的是 revert 方向：若漏成空串，RollbackService 找 before 快照时会漏掉它。
func TestRecordDeviceSnapshotDefaultsKindToBefore(t *testing.T) {
	ctx := context.Background()
	rec, m := newRecorder(t)

	err := rec.RecordDeviceSnapshot(ctx,
		agent.CallInfo{SessionID: "sess-b"}, "dev-1",
		agent.DeviceSnapshotMeta{ID: "snap-2", Path: "a.txt", Size: 1}) // 无 Kind
	if err != nil {
		t.Fatalf("记录失败: %v", err)
	}
	got, err := m.Snapshots().Get(ctx, "snap-2")
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.Kind != "before" {
		t.Fatalf("kind 缺省应回落 before，实际 %q", got.Kind)
	}
}

// 空 id 不落库：没有 id 的快照无法恢复，写进去只会污染列表。
func TestRecordDeviceSnapshotSkipsEmptyID(t *testing.T) {
	ctx := context.Background()
	rec, m := newRecorder(t)

	if err := rec.RecordDeviceSnapshot(ctx, agent.CallInfo{SessionID: "s"},
		"dev-1", agent.DeviceSnapshotMeta{ID: "", Path: "a.txt"}); err != nil {
		t.Fatalf("空 id 应静默跳过而不是报错: %v", err)
	}
	list, err := m.Snapshots().ListBySession(ctx, "s", 10)
	if err != nil {
		t.Fatalf("列出失败: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("空 id 不应落库，实际 %d 条", len(list))
	}
}

// 重复写入幂等：端侧重派（同一 snapshot_id）会撞主键，应按「已记录」处理。
func TestRecordDeviceSnapshotIsIdempotent(t *testing.T) {
	ctx := context.Background()
	rec, m := newRecorder(t)

	meta := agent.DeviceSnapshotMeta{ID: "snap-dup", Path: "x.txt", Kind: "before", Size: 5}
	for i := 0; i < 2; i++ {
		if err := rec.RecordDeviceSnapshot(ctx, agent.CallInfo{SessionID: "s"}, "dev-1", meta); err != nil {
			t.Fatalf("第 %d 次记录不应报错（应幂等）: %v", i+1, err)
		}
	}
	list, err := m.Snapshots().ListBySession(ctx, "s", 10)
	if err != nil {
		t.Fatalf("列出失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("重复记录应只有 1 行，实际 %d 行", len(list))
	}
}

// nil recorder 安全（未装配 main 时构造函数返回 nil，调用不应 panic）。
func TestRecordDeviceSnapshotNilSafe(t *testing.T) {
	var rec *DeviceSnapshotRecorder
	if err := rec.RecordDeviceSnapshot(context.Background(), agent.CallInfo{},
		"dev", agent.DeviceSnapshotMeta{ID: "x"}); err != nil {
		t.Fatalf("nil recorder 应安全返回 nil，实际 %v", err)
	}
}
