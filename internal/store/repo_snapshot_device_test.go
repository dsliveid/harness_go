package store

// snapshots.device_id 列的行为契约（迁移 0018，2026-12）。
//
// ## 背景
//
// 端侧（desktop）执行的每次 write_file / edit_file / delete_file 都在**用户机器
// 本地盘**落快照，服务端原先完全不知情。实测（会话 d9763577）：14 次成功端侧写
// 操作，主库 snapshots 表该会话记录数 = 0 —— 于是 UI 看不到、RollbackService
// 也无行可依。
//
// 迁移 0018 给 snapshots 加 device_id：
//   - 空串 = 服务端本地快照（存量 120 行全部属于此类，天然语义正确，无需回填）
//   - 非空 = 设备本地快照（内容留在用户机器，服务端只存这一行元数据）
//
// 本文件锁定：默认值语义、写入读出往返、空串与"缺失"不混淆、按设备可检索。

import (
	"context"
	"testing"

	"harness-go/internal/model"
)

// 新建快照时 DeviceID 留空 → 落库为空串 → 读回仍为空串（服务端本地语义）。
//
// 这条保护的是**向后兼容**：所有既有调用点（服务端本地执行）不传 DeviceID，
// 行为必须与迁移前完全一致。
func TestSnapshotDeviceIDDefaultsToEmptyForServerLocal(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()

	snap := &model.Snapshot{
		ID:        "snap-local-1",
		SessionID: "sess-1",
		Kind:      model.SnapshotKindBefore,
		Paths:     []model.SnapshotBinding{{Path: "a.txt", Hash: "h1", Size: 3}},
		Size:      3,
	}
	if err := m.Snapshots().Insert(ctx, snap); err != nil {
		t.Fatalf("写入快照失败: %v", err)
	}

	got, err := m.Snapshots().Get(ctx, "snap-local-1")
	if err != nil {
		t.Fatalf("读取快照失败: %v", err)
	}
	if got.DeviceID != "" {
		t.Fatalf("未指定设备时应为空串（表示服务端本地），得到 %q", got.DeviceID)
	}
}

// 端侧快照带 device_id → 完整往返，不丢字段。
func TestSnapshotDeviceIDRoundTrip(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()

	const dev = "f5e220f8f98daca818eaf62a3c25763f"
	snap := &model.Snapshot{
		ID:        "snap-dev-1",
		SessionID: "sess-2",
		DeviceID:  dev,
		Kind:      model.SnapshotKindBefore,
		// 端侧快照在服务端**只有元数据**：没有 hash（内容不在服务端 CAS），
		// 用 Absent=false + 空 Hash 表示"设备上存在该文件，内容留在设备"。
		Paths: []model.SnapshotBinding{{Path: "build.sh", Size: 42}},
		Size:  42,
	}
	if err := m.Snapshots().Insert(ctx, snap); err != nil {
		t.Fatalf("写入端侧快照失败: %v", err)
	}

	got, err := m.Snapshots().Get(ctx, "snap-dev-1")
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.DeviceID != dev {
		t.Fatalf("device_id 往返丢失：期望 %q，得到 %q", dev, got.DeviceID)
	}
	if len(got.Paths) != 1 || got.Paths[0].Path != "build.sh" {
		t.Fatalf("路径元数据错误: %+v", got.Paths)
	}

	// 按会话列出时同样带 device_id（UI 要据此标注「设备本地」）。
	list, err := m.Snapshots().ListBySession(ctx, "sess-2", 10)
	if err != nil {
		t.Fatalf("列出会话快照失败: %v", err)
	}
	if len(list) != 1 || list[0].DeviceID != dev {
		t.Fatalf("列表中的 device_id 错误: %+v", list)
	}
}

// 同一会话内「服务端本地」与「设备本地」快照可共存且互不混淆。
//
// 这是阶段 A 的核心前提：UI 必须能区分两类来源。
func TestSnapshotMixedSourcesInSameSession(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()

	const dev = "dev-abc"
	for _, s := range []*model.Snapshot{
		{ID: "snap-a", SessionID: "sess-3", Kind: model.SnapshotKindBefore,
			Paths: []model.SnapshotBinding{{Path: "x.txt", Hash: "hx"}}},
		{ID: "snap-b", SessionID: "sess-3", DeviceID: dev, Kind: model.SnapshotKindBefore,
			Paths: []model.SnapshotBinding{{Path: "y.txt"}}},
	} {
		if err := m.Snapshots().Insert(ctx, s); err != nil {
			t.Fatalf("写入 %s 失败: %v", s.ID, err)
		}
	}

	list, err := m.Snapshots().ListBySession(ctx, "sess-3", 10)
	if err != nil {
		t.Fatalf("列出失败: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("期望 2 条快照，得到 %d", len(list))
	}

	var local, remote int
	for _, s := range list {
		switch s.DeviceID {
		case "":
			local++
		case dev:
			remote++
		default:
			t.Fatalf("出现预期外的 device_id: %q", s.DeviceID)
		}
	}
	if local != 1 || remote != 1 {
		t.Fatalf("两类来源应各 1 条，实际本地=%d 设备=%d", local, remote)
	}
}

// 删除含 device_id 的快照行不应报错（blob 归还逻辑对无 hash 的端侧行必须安全）。
//
// 端侧快照的 Paths 里 hash 为空（内容不在服务端 CAS）。若 bumpBlobRefs 对空
// hash 不做保护，删除时会去更新一个不存在的 blob 行 —— 必须验证这条路径安全。
func TestDeleteDeviceSnapshotWithNoBlobIsSafe(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()

	snap := &model.Snapshot{
		ID: "snap-dev-del", SessionID: "sess-4", DeviceID: "dev-x",
		Kind:  model.SnapshotKindBefore,
		Paths: []model.SnapshotBinding{{Path: "z.txt"}}, // 无 hash
	}
	if err := m.Snapshots().Insert(ctx, snap); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	freed, err := m.Snapshots().Delete(ctx, "snap-dev-del")
	if err != nil {
		t.Fatalf("删除端侧快照不应报错（无 blob 引用）: %v", err)
	}
	if len(freed) != 0 {
		t.Fatalf("无 hash 的端侧快照不应释放任何 blob，得到 %v", freed)
	}
	if _, err := m.Snapshots().Get(ctx, "snap-dev-del"); err == nil {
		t.Fatal("删除后应查不到该快照")
	}
}
