package device

// 端侧快照仓库占用查询的原语实现（2026-12 D-UI）。
//
// ## 职责
//
// 把 service.DeviceSnapshotUsage 的语义翻译成一次 `workspace.invoke` 帧，
// 由端侧统计它自己磁盘上的快照占用并回传。
//
// ## 为什么不能复用 SnapshotRestorer
//
// 两者共用同一个 WorkspaceProxy、同一份 workspaceRoots 注入，但语义完全不同：
//   - Restorer 是**写盘**（有副作用，必须过三道闸门）；
//   - 本文件是**只读统计**（无副作用）。
// 混在一个类型里会让"只读"这个性质无法从类型上看出，也容易在改动时误把
// 写盘逻辑带进查询路径。职责分开更安全，代价只是多一个几十行的文件。
//
// 🚨 不要在本包 import internal/service：service 已经 import 本包
// （device_service.go 做设备域装配），再反向依赖会形成 import cycle。
// 因此这里**不声明** `var _ service.DeviceSnapshotUsage = ...` 编译期断言，
// 而在装配层（cmd/harness-go/main.go）用显式赋值保证契约。

import (
	"context"
	"strings"

	"harness-go/internal/apperr"
)

// SnapshotUsage 端侧快照仓库的占用快照。
//
// 语义上是**设备全局**的（端侧快照目录不按会话隔离），不是「本会话占用」。
// 调用方（handler / UI）必须如实按设备粒度展示，不能伪装成会话粒度 ——
// 那会让用户在多会话场景下看到多条都被标成"12.3 MB"而困惑。
type SnapshotUsage struct {
	// Bytes 快照目录总占用字节数（只统计普通文件：content.bin + meta.json）。
	Bytes int64
	// Count 快照条数（只数子目录）。
	Count int64
}

// SnapshotUsageProbe 通过 WorkspaceProxy 查询端侧快照占用。
type SnapshotUsageProbe struct {
	proxy *WorkspaceProxy
	// workspaceRoots 解析会话工作区根（可选）。
	//
	// 为什么要带：端侧统计本身不依赖工作区根（快照根由端侧 state 目录派生），
	// 但端侧 `handle_workspace_invoke` 会用它热更 Policy 基准。留空不影响本查询，
	// 保持与 SnapshotRestorer 同形以便装配层用同一个 resolver。
	workspaceRoots func(ctx context.Context, sessionID string) string
}

// NewSnapshotUsageProbe 创建占用查询通道。proxy 为 nil 时返回 nil（表示不支持）。
func NewSnapshotUsageProbe(proxy *WorkspaceProxy, roots func(context.Context, string) string) *SnapshotUsageProbe {
	if proxy == nil {
		return nil
	}
	return &SnapshotUsageProbe{proxy: proxy, workspaceRoots: roots}
}

// QuerySnapshotUsage 实现 service.DeviceSnapshotUsage。
//
// ## 🔴 fail-closed
//
// 设备离线 / 未装配 / 端侧回 unsupported → 一律返回 error。
// **绝不返回 (0, 0)**：那会让 UI 显示"设备快照占用 0 字节"——
// 用户以为一切正常，实际磁盘可能已被占满。这是本接口唯一不可接受的失败方向。
//
// ## 设备是必需的
//
// 与能力代理同一条铁律：绝不"挑一台在线设备"满足请求。端侧快照在**特定机器**
// 的磁盘上，换一台设备查到的数字与用户的机器无关。
func (p *SnapshotUsageProbe) QuerySnapshotUsage(
	ctx context.Context,
	sessionID, deviceID string,
) (SnapshotUsage, error) {
	if p == nil || p.proxy == nil {
		return SnapshotUsage{}, apperr.New(
			apperr.CodeFSHostUnsupported, "未装配设备快照占用查询通道")
	}
	if strings.TrimSpace(deviceID) == "" {
		return SnapshotUsage{}, apperr.New(
			apperr.CodeFSHostUnsupported, "查询端侧快照占用必须指定设备")
	}

	root := ""
	if p.workspaceRoots != nil {
		root = p.workspaceRoots(ctx, sessionID)
	}

	res, err := p.proxy.Invoke(ctx, deviceID, WorkspaceInvokePayload{
		Op:            WorkspaceOpSnapshotUsage,
		WorkspaceRoot: root,
	})
	if err != nil {
		// Invoke 已把离线/超时/端侧拒绝翻译成对应 apperr，此处原样上抛。
		return SnapshotUsage{}, err
	}
	if !res.OK {
		// 端侧给出分类好的 code，原样透出便于排障（invoke 在 !OK 时返回原样 res）。
		return SnapshotUsage{}, apperr.New(
			apperr.CodeFSHostUnsupported,
			"端侧查询快照占用失败（%s）：%s", res.Code, res.Error)
	}

	// 端侧未装配快照能力时回 unsupported，上面 `!res.OK` 分支已拦截，
	// 故走到这里的 OK 帧要么是真的占用值、要么是真的空仓库（0 字节 0 条）。
	// 两者都是合法状态，无法也不该在这里区分 —— 区分会让"空仓库"被误报成错误。
	return SnapshotUsage{Bytes: res.Size, Count: res.SnapshotCount}, nil
}
