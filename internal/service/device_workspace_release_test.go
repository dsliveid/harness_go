package service

import (
	"context"
	"testing"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
)

// 本文件守护「设备解绑 → 工作空间自动释放归属 → 重新配对时可选回原空间」这条链路。
//
// 背景（历史缺陷，勿回退）：
//   - 每次配对都生成**新 device_id**（Pair 内 newID()），旧设备的 ID 永不回收；
//   - 若不释放，旧空间会永久停在 DeviceRevoked：既删不掉（device_id 非空）、
//     又绑不回新设备（新设备被自动新建的 ws-<新deviceID> 占用）。

// pairDesktopDevice 签发码 → 配对一台桌面设备，返回配对结果（测试脚手架）。
func pairDesktopDevice(t *testing.T, svc *DeviceService, ctx context.Context, code, name string) *PairResult {
	t.Helper()
	res, err := svc.Pair(ctx, "10.0.0.1", PairRequest{
		Code:         code,
		Name:         name,
		Kind:         model.DeviceKindDesktop,
		Platform:     "windows",
		Capabilities: []model.Capability{{Name: "workspace.list", Version: "1.0"}},
	})
	if err != nil {
		t.Fatalf("配对失败: %v", err)
	}
	return res
}

// TestRevokeReleasesWorkspaceBinding 设备吊销后，其工作空间必须自动解除归属。
//
// 这是「解绑即释放」的核心断言：不释放的话前端会显示「需解绑归属后重新配对」，
// 而用户实际上下次配对也绑不回来（旧 device_id 不复用）。
func TestRevokeReleasesWorkspaceBinding(t *testing.T) {
	svc, main := newDeviceTestService(t)
	ctx := context.Background()

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "办公机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	res := pairDesktopDevice(t, svc, ctx, view.Code, "办公机")

	// 配对自动建空间，归属指向新设备。
	ws, err := main.Workspaces().GetByDeviceID(ctx, res.DeviceID)
	if err != nil || ws == nil {
		t.Fatalf("配对后应有工作空间，err=%v", err)
	}
	if ws.DeviceID != res.DeviceID {
		t.Fatalf("空间归属应为 %s，得到 %s", res.DeviceID, ws.DeviceID)
	}

	// 吊销设备 → 空间归属必须被清空，且空间本身仍然存在。
	if err := svc.Revoke(ctx, res.DeviceID); err != nil {
		t.Fatalf("吊销设备失败: %v", err)
	}
	after, err := main.Workspaces().Get(ctx, ws.ID)
	if err != nil {
		t.Fatalf("空间不应因设备解绑而消失: %v", err)
	}
	if after.DeviceID != "" {
		t.Fatalf("设备解绑后空间归属应被自动释放，仍为 %q", after.DeviceID)
	}
	if after.RootPath != ws.RootPath || after.Kind != ws.Kind {
		t.Fatalf("释放归属不得改动 root_path/kind：before=%+v after=%+v", ws, after)
	}

	// 释放后即可移除（不再被 ErrWorkspaceBound 拦住）。
	if err := svc.main.Workspaces().Delete(ctx, ws.ID); err != nil {
		t.Fatalf("归属已释放的空间应可删除，得到 %v", err)
	}
}

// TestRevokeSelfReleasesWorkspaceBinding 端侧自我解约（unpair）同样要释放归属。
//
// 这条路径是桌面端点「解除本机绑定」的真实入口，最容易漏（它不走 Revoke）。
func TestRevokeSelfReleasesWorkspaceBinding(t *testing.T) {
	svc, main := newDeviceTestService(t)
	ctx := context.Background()

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "办公机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	res := pairDesktopDevice(t, svc, ctx, view.Code, "办公机")

	if err := svc.RevokeSelf(ctx, res.DeviceToken); err != nil {
		t.Fatalf("端侧自我解约失败: %v", err)
	}
	ws, err := main.Workspaces().Get(ctx, "ws-"+res.DeviceID)
	if err != nil {
		t.Fatalf("空间应仍然存在: %v", err)
	}
	if ws.DeviceID != "" {
		t.Fatalf("端侧解约后空间归属应被释放，仍为 %q", ws.DeviceID)
	}
}

// TestPairClaimsReleasedWorkspace 重新配对时指定原空间 → 认领而非新建。
//
// 这是「下次设备配对时可以选择未绑定的工作空间」的端到端断言：
// 空间 ID 不变（历史会话/项目仍指向它），新设备成为它的新归属。
func TestPairClaimsReleasedWorkspace(t *testing.T) {
	svc, main := newDeviceTestService(t)
	ctx := context.Background()

	// 第一轮：配对 → 自动建空间 → 解绑（归属自动释放）。
	view1, err := svc.IssuePairCode(ctx, testOwnerUserID, "旧机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	res1 := pairDesktopDevice(t, svc, ctx, view1.Code, "旧机")
	oldWsID := "ws-" + res1.DeviceID
	if err := svc.Revoke(ctx, res1.DeviceID); err != nil {
		t.Fatalf("解绑旧设备失败: %v", err)
	}

	// 第二轮：签发码时**显式选择**该空间。
	view2, err := svc.IssuePairCode(ctx, testOwnerUserID, "新机", model.DeviceKindDesktop, oldWsID)
	if err != nil {
		t.Fatalf("签发带目标空间的配对码失败: %v", err)
	}
	if view2.WorkspaceID != oldWsID {
		t.Fatalf("签发响应应回带目标空间 %s，得到 %q", oldWsID, view2.WorkspaceID)
	}
	res2 := pairDesktopDevice(t, svc, ctx, view2.Code, "新机")

	// 断言：空间被认领（不是新建），归属改为新设备。
	ws, err := main.Workspaces().Get(ctx, oldWsID)
	if err != nil {
		t.Fatalf("原空间应仍存在: %v", err)
	}
	if ws.DeviceID != res2.DeviceID {
		t.Fatalf("原空间应归属新设备 %s，得到 %q", res2.DeviceID, ws.DeviceID)
	}
	// 且**没有**为这台新设备另建空间。
	if dup, err := main.Workspaces().GetByDeviceID(ctx, res2.DeviceID); err != nil || dup == nil {
		t.Fatalf("新设备应通过认领拥有空间，err=%v", err)
	} else if dup.ID != oldWsID {
		t.Fatalf("认领后不应再新建空间：期望 %s，实际 %s", oldWsID, dup.ID)
	}
}

// TestPairRejectsKindMismatchOnIssue 签发时就拒绝形态不匹配的目标空间。
//
// kind 是**提权防线**：mobile 空间落到 desktop 设备上等于放弃能力天花板，
// desktop 空间落到 mobile 设备上则是提权。必须在签发时立刻报错。
func TestPairRejectsKindMismatchOnIssue(t *testing.T) {
	svc, main := newDeviceTestService(t)
	ctx := context.Background()

	// 手工造一个未绑定的 mobile 空间。
	if err := main.Workspaces().Create(ctx, &model.Workspace{
		ID: "ws-phone", Name: "手机空间", Kind: model.WorkspaceKindMobile,
	}); err != nil {
		t.Fatalf("预置移动端空间失败: %v", err)
	}

	_, err := svc.IssuePairCode(ctx, testOwnerUserID, "桌面机", model.DeviceKindDesktop, "ws-phone")
	if !isCode(err, apperr.CodeInvalidArgument) {
		t.Fatalf("形态不匹配应返回 invalid_argument，得到 %v", err)
	}
	// 被拒后空间必须仍然未被占用（签发失败不得留下半成品绑定）。
	if ws, gerr := main.Workspaces().Get(ctx, "ws-phone"); gerr != nil || ws.DeviceID != "" {
		t.Fatalf("签发失败不得占用空间：%+v err=%v", ws, gerr)
	}
}

// TestPairRejectsBoundWorkspaceOnIssue 目标空间已绑定设备时签发必须 409。
//
// 不允许抢占：那会把另一台正在用的设备从它的空间上挤下来。
func TestPairRejectsBoundWorkspaceOnIssue(t *testing.T) {
	svc, main := newDeviceTestService(t)
	ctx := context.Background()

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "在役设备", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	res := pairDesktopDevice(t, svc, ctx, view.Code, "在役设备")
	boundWsID := "ws-" + res.DeviceID

	_, err = svc.IssuePairCode(ctx, testOwnerUserID, "另一台", model.DeviceKindDesktop, boundWsID)
	if !isCode(err, apperr.CodeConflict) {
		t.Fatalf("已绑定空间应返回 conflict，得到 %v", err)
	}
	// 409 后原本的归属不得被改动（被拒的请求不能产生任何副作用）。
	if ws, gerr := main.Workspaces().Get(ctx, boundWsID); gerr != nil || ws.DeviceID != res.DeviceID {
		t.Fatalf("已绑定空间的归属不应被失败的签发改动：%+v err=%v", ws, gerr)
	}
}

// TestPairFallsBackToNewWorkspaceWhenClaimLoses 认领失败必须降级为新建空间（不阻断配对）。
//
// 场景：签发码之后、兑换之前，空间被另一台设备抢占（两个管理端同时操作）。
// 配对是主链路，绝不能因为一个可选的空间选择而失败。
func TestPairFallsBackToNewWorkspaceWhenClaimLoses(t *testing.T) {
	svc, main := newDeviceTestService(t)
	ctx := context.Background()

	// 预置一个未绑定的 desktop 空间，并签发指向它的码。
	if err := main.Workspaces().Create(ctx, &model.Workspace{
		ID: "ws-free", Name: "待认领空间", Kind: model.WorkspaceKindDesktop,
	}); err != nil {
		t.Fatalf("预置空间失败: %v", err)
	}
	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "后来者", model.DeviceKindDesktop, "ws-free")
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}

	// 兑换前空间被别人占了：认领的条件更新必须失败并降级。
	if ok, err := main.Workspaces().AssignDeviceIfUnbound(ctx, "ws-free", "dev_squatter"); err != nil || !ok {
		t.Fatalf("模拟抢占失败: ok=%v err=%v", ok, err)
	}

	res := pairDesktopDevice(t, svc, ctx, view.Code, "后来者")
	ws, err := main.Workspaces().GetByDeviceID(ctx, res.DeviceID)
	if err != nil || ws == nil {
		t.Fatalf("降级后新设备仍必须有空间，err=%v", err)
	}
	if ws.ID == "ws-free" {
		t.Fatalf("认领失败时不得覆盖他人空间")
	}
	// 被抢占的空间归属保持不变（没有被本次配对改写）。
	squatted, err := main.Workspaces().Get(ctx, "ws-free")
	if err != nil {
		t.Fatalf("被抢占的空间应仍存在: %v", err)
	}
	if squatted.DeviceID != "dev_squatter" {
		t.Fatalf("被抢占空间的归属不得被配对改写，得到 %q", squatted.DeviceID)
	}
}

// TestPhysicalDeleteReleasesWorkspaceBinding 设备被**物理删除**时也必须释放空间归属。
//
// 与 Revoke 的区别：Revoke 是软删（revoked_at），Delete 是真删行。后者若不释放，
// 空间会进入 DeviceMissing 态 —— 同样删不掉、绑不回，只是文案不同。
//
// 释放被钉在 DeviceRepo.Delete 的事务内（而不是靠每个调用方记得调用），
// 所以这里直接调仓储验证：新调用方天然不会漏。
func TestPhysicalDeleteReleasesWorkspaceBinding(t *testing.T) {
	_, main := newDeviceTestService(t)
	ctx := context.Background()

	// 直接落一条设备 + 一条归属它的空间（绕过配对，聚焦删除语义）。
	if err := main.Devices().Create(ctx, &model.Device{
		ID: "dev-del", Name: "待删设备", Kind: model.DeviceKindDesktop,
		Status: model.DeviceOffline, TokenHash: "hash-del",
	}); err != nil {
		t.Fatalf("预置设备失败: %v", err)
	}
	if err := main.Workspaces().Create(ctx, &model.Workspace{
		ID: "ws-del", Name: "待删设备空间", Kind: model.WorkspaceKindDesktop,
		DeviceID: "dev-del", RootPath: "D:/work",
	}); err != nil {
		t.Fatalf("预置空间失败: %v", err)
	}

	if err := main.Devices().Delete(ctx, "dev-del"); err != nil {
		t.Fatalf("物理删除设备失败: %v", err)
	}

	// 空间必须仍在，且归属已被释放（不再是 DeviceMissing 的形态）。
	ws, err := main.Workspaces().Get(ctx, "ws-del")
	if err != nil {
		t.Fatalf("空间不应因设备物理删除而消失: %v", err)
	}
	if ws.DeviceID != "" {
		t.Fatalf("设备物理删除后空间归属应被自动释放，仍为 %q", ws.DeviceID)
	}
	if ws.RootPath != "D:/work" {
		t.Fatalf("释放归属不得改动 root_path，得到 %q", ws.RootPath)
	}
	// 释放后即可正常删除（不再被 ErrWorkspaceBound 拦住）。
	if err := main.Workspaces().Delete(ctx, "ws-del"); err != nil {
		t.Fatalf("归属已释放的空间应可删除，得到 %v", err)
	}
}

// TestPhysicalDeleteNonExistentDeviceRollsBack 删除不存在的设备必须报错且不留副作用。
//
// 守住一个易错点：释放空间的那条 UPDATE 在事务**末尾**，若把 ensureAffected 的
// 错误吞掉（或调整顺序），删一个不存在的设备就会静默成功。
func TestPhysicalDeleteNonExistentDeviceRollsBack(t *testing.T) {
	_, main := newDeviceTestService(t)
	ctx := context.Background()

	// 造一条**归属未知设备**的空间：删除该设备必须失败，空间归属不得被动过。
	if err := main.Workspaces().Create(ctx, &model.Workspace{
		ID: "ws-orphan", Name: "孤儿空间", Kind: model.WorkspaceKindDesktop,
		DeviceID: "dev-ghost",
	}); err != nil {
		t.Fatalf("预置空间失败: %v", err)
	}
	if err := main.Devices().Delete(ctx, "dev-ghost"); err == nil {
		t.Fatal("删除不存在的设备应返回错误")
	}
	ws, err := main.Workspaces().Get(ctx, "ws-orphan")
	if err != nil {
		t.Fatalf("空间应仍然存在: %v", err)
	}
	if ws.DeviceID != "dev-ghost" {
		t.Fatalf("删除失败时不得释放任何归属，得到 %q", ws.DeviceID)
	}
}

// TestReleaseByDeviceIDIsIdempotent 释放归属幂等且不误伤其他空间。
func TestReleaseByDeviceIDIsIdempotent(t *testing.T) {
	_, main := newDeviceTestService(t)
	ctx := context.Background()

	if err := main.Workspaces().Create(ctx, &model.Workspace{
		ID: "ws-a", Name: "A", Kind: model.WorkspaceKindDesktop, DeviceID: "dev-1",
	}); err != nil {
		t.Fatalf("预置 A 失败: %v", err)
	}
	if err := main.Workspaces().Create(ctx, &model.Workspace{
		ID: "ws-b", Name: "B", Kind: model.WorkspaceKindDesktop, DeviceID: "dev-2",
	}); err != nil {
		t.Fatalf("预置 B 失败: %v", err)
	}

	n, err := main.Workspaces().ReleaseByDeviceID(ctx, "dev-1")
	if err != nil || n != 1 {
		t.Fatalf("应释放 1 个空间，得到 n=%d err=%v", n, err)
	}
	// 再释放一次：已无归属，命中 0 行且不报错。
	if n, err := main.Workspaces().ReleaseByDeviceID(ctx, "dev-1"); err != nil || n != 0 {
		t.Fatalf("重复释放应幂等，得到 n=%d err=%v", n, err)
	}
	// dev-2 的空间绝不能被误伤。
	b, err := main.Workspaces().Get(ctx, "ws-b")
	if err != nil || b.DeviceID != "dev-2" {
		t.Fatalf("其他设备的空间不得被释放：%+v err=%v", b, err)
	}
	// 空 device_id 不得当成「释放全部未绑定空间」。
	if n, err := main.Workspaces().ReleaseByDeviceID(ctx, ""); err != nil || n != 0 {
		t.Fatalf("空 device_id 必须直接返回 0，得到 n=%d err=%v", n, err)
	}
	if b2, err := main.Workspaces().Get(ctx, "ws-b"); err != nil || b2.DeviceID != "dev-2" {
		t.Fatalf("空 device_id 不得抹掉任何归属：%+v err=%v", b2, err)
	}
}

// TestIssuePairCodeTTLUnaffectedByWorkspace 带目标空间不影响 TTL 与码形状。
func TestIssuePairCodeTTLUnaffectedByWorkspace(t *testing.T) {
	svc, main := newDeviceTestService(t)
	ctx := context.Background()

	if err := main.Workspaces().Create(ctx, &model.Workspace{
		ID: "ws-free", Name: "空闲空间", Kind: model.WorkspaceKindDesktop,
	}); err != nil {
		t.Fatalf("预置空间失败: %v", err)
	}
	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "", model.DeviceKindDesktop, "ws-free")
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	if len(view.Code) != 6 || view.TTLSec != int((120*time.Second)/time.Second) {
		t.Fatalf("码形状/TTL 不应被目标空间影响，得到 %+v", view)
	}
	// 空间本身在签发阶段不能被占用（绑定发生在兑换成功之后）。
	ws, err := main.Workspaces().Get(ctx, "ws-free")
	if err != nil || ws.DeviceID != "" {
		t.Fatalf("签发阶段不得预先占用空间：%+v err=%v", ws, err)
	}
}
