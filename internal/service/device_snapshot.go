package service

// 端侧快照元数据入库（2026-12 阶段 A）。
//
// ## 背景与缺口
//
// 端侧执行 write_file / edit_file / delete_file 时会在**用户机器本地**落快照
// （内容留在本机 `snapshots/write/`），但服务端原先对此一无所知。实测会话
// d9763577：14 次成功端侧写操作，主库 snapshots 表该会话记录数 = 0。
//
// 后果链：
//  1. UI 的「快照与回滚」面板看不到任何端侧快照；
//  2. RollbackService.Revert 依赖主库快照行 → 端侧改动无法通过界面回滚；
//  3. 端侧本地快照只能按条数/TTL 淘汰，用户不可见、不可选，形同"黑盒保险"。
//
// 本文件补齐「让服务端知道」这一步 —— 只记元数据，不动内容。
//
// ## 为什么只记元数据
//
// 端侧快照的内容在用户机器上（端侧 CAS）。若把内容也回传：
//   - 单文件可达 WRITE_MAX_BYTES，一次写操作回传全量会让 WS 帧暴涨；
//   - 端侧是绝对路径、服务端 CAS 以工作区相对路径为键，需额外归一。
// 故本层只写一行「这里有快照」的引用记录，恢复走设备通道（阶段 B）。

import (
	"context"
	"fmt"
	"strings"

	"harness-go/internal/agent"
	"harness-go/internal/model"
	"harness-go/internal/store"
)

// DeviceSnapshotRecorder 把引擎上报的端侧快照元数据写入主库 snapshots。
//
// 实现 agent.DeviceSnapshotRecorder。
type DeviceSnapshotRecorder struct {
	main *store.MainStore
	log  Logger
}

// Logger 最小日志端口（避免本包依赖具体日志实现）。
type Logger interface {
	Warn(msg string, args ...any)
}

// NewDeviceSnapshotRecorder 创建记录器。main 为 nil 时返回 nil（调用方据此关闭）。
func NewDeviceSnapshotRecorder(main *store.MainStore, log Logger) *DeviceSnapshotRecorder {
	if main == nil {
		return nil
	}
	return &DeviceSnapshotRecorder{main: main, log: log}
}

// RecordDeviceSnapshot 实现 agent.DeviceSnapshotRecorder。
//
// ## 关键设计：Paths[].Hash 留空
//
// 端侧快照的内容不在服务端 CAS 里，所以 hash 必须留空 —— 这是「内容在设备上」
// 的显式标记。已有的仓储代码对空 hash 是安全的（bumpBlobRefs 会跳过），
// 且删除这类行不会误动 blob 引用计数（见 store 包的
// TestDeleteDeviceSnapshotWithNoBlobIsSafe）。
//
// ## 为什么 Kind 缺省为 before
//
// 端侧 commit_baseline 是「写入前基线」，语义就是 before。端侧没传 kind 时
// 按 before 落库，保证 revert 方向能找到它。
func (r *DeviceSnapshotRecorder) RecordDeviceSnapshot(
	ctx context.Context,
	info agent.CallInfo,
	deviceID string,
	meta agent.DeviceSnapshotMeta,
) error {
	if r == nil || r.main == nil {
		return nil
	}
	if strings.TrimSpace(meta.ID) == "" {
		// 没有 id 的记录无法恢复，落库只会污染列表。
		return nil
	}
	kind := strings.TrimSpace(meta.Kind)
	if kind == "" {
		kind = model.SnapshotKindBefore
	}
	snap := &model.Snapshot{
		ID:          meta.ID,
		SessionID:   info.SessionID,
		RunID:       info.RunID,
		ToolEventID: info.ToolEventID,
		DeviceID:    strings.TrimSpace(deviceID),
		Kind:        kind,
		Paths: []model.SnapshotBinding{{
			Path: meta.Path,
			// Hash 留空 = 内容在设备上，不在服务端 CAS。
			Size: meta.Size,
		}},
		Size: meta.Size,
	}
	if err := r.main.Snapshots().Insert(ctx, snap); err != nil {
		// 幂等友好：端侧重派（同一 tool_event_id 重试）会撞主键。
		// 这不影响正确性 —— 同一快照只需一行 —— 故按"已记录"处理而不是报错。
		if isDuplicateKey(err) {
			return nil
		}
		return fmt.Errorf("记录端侧快照 %s 失败: %w", meta.ID, err)
	}
	return nil
}

// isDuplicateKey 判定主键冲突（SQLite UNIQUE constraint）。
//
// 不 import 具体驱动错误类型：modernc/sqlite 的错误信息含
// "UNIQUE constraint failed"，字符串匹配足够且不引入驱动依赖。
func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "constraint failed")
}
