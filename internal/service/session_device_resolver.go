package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"harness-go/internal/store"
)

// ============ 会话执行端解析器（能力代理，2026-12）============
//
// ## 与 ExecutionRootResolver 的分工（两件正交的事）
//
//	ExecutionRootResolver  → 工具在**哪个目录**执行（project_dir）
//	SessionDeviceResolver  → 读写**落到哪台机器**（workspace.device_id）
//
// 权威定义见 docs/术语表-工作空间与项目目录.md：WorkspaceID 是执行面归属，
// ProjectDir 只是磁盘落盘路径，两者互相独立。
//
// 能力代理只关心后者：把 `.harness/` 的读写从服务器硬盘挪到用户机器上，
// 与「项目目录是哪个」无关。

// SessionDeviceResolver 解析「该会话的执行端设备 ID」。
//
// 返回 ("", nil) 的三种正常情形（都表示应走服务端本地执行）：
//  1. 会话未绑定工作空间（纯对话）；
//  2. 工作空间是内置服务端空间（`ws-server`，执行面就是服务端）；
//  3. 工作空间未绑定设备。
//
// 返回 error 表示**无法确定执行端**（主库读取失败等）：调用方必须 fail-closed，
// 绝不回落本地读写——否则会在不确定的机器上产生文件副作用。
type SessionDeviceResolver struct {
	main *store.MainStore
	log  *slog.Logger
}

// NewSessionDeviceResolver 创建解析器。main 为 nil 时一律返回空（走本地）。
func NewSessionDeviceResolver(main *store.MainStore, log *slog.Logger) *SessionDeviceResolver {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &SessionDeviceResolver{main: main, log: log}
}

// ResolveSessionDevice 实现 tools.DeviceWorkspaceResolver。
//
// # 为什么服务端空间要返回空
//
// 内置服务端空间（`store.BuiltinWorkspaceServerID`）的执行面**就是服务端**，
// 此时 `record_memory` 写服务端本地目录是正确的行为，不是 bug。
// 只有绑定了具体设备的工作空间才需要把读写下沉。
func (r *SessionDeviceResolver) ResolveSessionDevice(ctx context.Context, sessionID string) (string, error) {
	if r == nil || r.main == nil || strings.TrimSpace(sessionID) == "" {
		return "", nil
	}
	sess, err := r.main.Sessions().Get(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// 会话不存在：无法确定执行端，但也不必因此阻断（与 ExecutionRootResolver
			// 同口径：调用方回落本地）。这里的「本地」是安全的，因为——
			// 注意：这条路径**只**在会话真的不存在时命中，正常会话不会走到。
			return "", nil
		}
		r.warn("读取会话失败，无法确定执行端", sessionID, err)
		return "", err
	}
	wsID := strings.TrimSpace(sess.WorkspaceID)
	if wsID == "" {
		return "", nil
	}
	ws, err := r.main.Workspaces().Get(ctx, wsID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// 悬空外键：工作空间已被删除。按 fail-closed 处理（返回 error），
			// 因为此时「读写该落到哪台机器」完全未知。
			return "", errors.New("会话绑定的工作空间已不存在，无法确定执行端")
		}
		r.warn("读取工作空间失败", wsID, err)
		return "", err
	}
	if ws.ID == store.BuiltinWorkspaceServerID {
		// 服务端内置空间：执行面就是服务端本地，写本地是正确行为。
		return "", nil
	}
	return strings.TrimSpace(ws.DeviceID), nil
}

func (r *SessionDeviceResolver) warn(msg, id string, err error) {
	if r == nil || r.log == nil {
		return
	}
	r.log.Warn(msg, "id", id, "err", err)
}
