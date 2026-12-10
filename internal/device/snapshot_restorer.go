package device

// 端侧快照恢复的原语实现（2026-12 阶段 B）。
//
// ## 职责
//
// 把 service.DeviceSnapshotRestorer 的语义翻译成一次 `workspace.invoke` 帧，
// 由端侧从它自己的本地 CAS 取内容写回磁盘。
//
// ## 为什么单独一个文件而不是塞进 proxy_adapter.go
//
// proxy_adapter.go 实现的是 hostimpl.CapabilityProxy（工具内核侧的窄接口：
// 读/写/列举三个原语），供 19 个插件在调用期使用。
// 而本文件服务的是**回滚服务**：它不在工具调用的 ctx 里，也不该绑上
// CapabilityProxy 的生命周期。两者调用方与语义都不同，分开更清晰。

import (
	"context"
	"strings"

	"harness-go/internal/apperr"
)

// 🚨 不要在本包 import internal/service：service 已经 import 本包
// （device_service.go 做设备域装配），再反向依赖会形成 import cycle。
//
// 因此这里**不声明** `var _ service.DeviceSnapshotRestorer = ...` 的编译期断言，
// 而在装配层（cmd/harness-go/main.go）用一个显式赋值来保证契约：
//
//	var _ service.DeviceSnapshotRestorer = restorer
//
// 那是装配层同时看得见两边的唯一位置，也是本项目既有做法（见 ToolView 的闭包注入）。

// SnapshotRestorer 通过 WorkspaceProxy 让端侧恢复快照。
type SnapshotRestorer struct {
	proxy *WorkspaceProxy
	// workspaceRoots 解析会话工作区根（可选）。
	//
	// 为什么要带：端侧恢复时要把相对路径归一成绝对路径再与快照 meta 比对，
	// 而端侧此刻可能还没有 workspace_base（时序问题，与能力代理同源）。
	// nil 时传空串，端侧回落到它自己的基准或白名单首根。
	workspaceRoots func(ctx context.Context, sessionID string) string
}

// NewSnapshotRestorer 创建恢复通道。proxy 为 nil 时返回 nil（表示不支持）。
func NewSnapshotRestorer(proxy *WorkspaceProxy, roots func(context.Context, string) string) *SnapshotRestorer {
	if proxy == nil {
		return nil
	}
	return &SnapshotRestorer{proxy: proxy, workspaceRoots: roots}
}

// RestoreDeviceSnapshot 实现 service.DeviceSnapshotRestorer。
//
// 失败语义：
//   - 设备离线/超时 → 由 WorkspaceProxy.Invoke 翻译成对应 apperr
//   - 端侧拒绝（路径不一致/越界/快照已淘汰）→ 原样透出端侧的 code
//
// 🚨 绝不降级到服务端本地：端侧快照的内容不在服务端 CAS，本地无从恢复，
// 静默退化成「回滚成功但内容没变」是最坏的结果。
func (r *SnapshotRestorer) RestoreDeviceSnapshot(
	ctx context.Context,
	sessionID, deviceID, snapshotID, relPath string,
) error {
	if r == nil || r.proxy == nil {
		return apperr.New(apperr.CodeFSHostUnsupported, "未装配设备快照恢复通道")
	}
	if strings.TrimSpace(deviceID) == "" {
		return apperr.New(apperr.CodeFSHostUnsupported, "恢复端侧快照必须指定设备")
	}
	if strings.TrimSpace(snapshotID) == "" {
		return apperr.New(apperr.CodeInternal, "恢复端侧快照缺少 snapshot_id")
	}

	root := ""
	if r.workspaceRoots != nil {
		root = r.workspaceRoots(ctx, sessionID)
	}

	res, err := r.proxy.Invoke(ctx, deviceID, WorkspaceInvokePayload{
		Op:            WorkspaceOpRestoreSnapshot,
		Path:          relPath,
		SnapshotID:    snapshotID,
		WorkspaceRoot: root,
	})
	if err != nil {
		return err
	}
	if !res.OK {
		// 端侧已给出分类好的 code，直接透出（translateInvokeResult 也会做一次，
		// 但 Invoke 在 !OK 时返回的是原样 res，故这里显式判定）。
		return apperr.New(apperr.CodeFSHostUnsupported,
			"端侧恢复快照失败（%s）：%s", res.Code, res.Error)
	}
	return nil
}
