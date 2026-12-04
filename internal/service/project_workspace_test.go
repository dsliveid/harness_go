package service

// 项目归属工作空间的落地自检（0016）。
//
// 背景（2026-12 实测缺陷）：项目在桌面端显示归属正确、在浏览器 web 端却全部显示为
// 「服务端项目」。根因是 workspace_id 只在**前端 localStorage** 里记着，服务端
// createProject 链路压根没有这个字段 —— 换一份 localStorage（换个浏览器）归属即蒸发。
//
// 本文件守住三条不可退化的约束：
//  1. 显式 workspace_id 必须落库并能读回（这是跨端一致的前提）；
//  2. 留空必须回落 ws-server（保证旧客户端/桌面端旧版本行为完全不变）；
//  3. 指向不存在空间的 workspace_id 必须 400，绝不静默降级成兜底值
//     （静默降级会造出"悬空归属"，前端在任何端都查不到宿主）。

import (
	"context"
	"testing"

	"harness-go/internal/model"
	"harness-go/internal/store"
)

// seedWorkspace 插入一台桌面设备空间，返回其 id。
func seedWorkspace(t *testing.T, main *store.MainStore, id string) {
	t.Helper()
	ctx := context.Background()
	if err := main.Workspaces().Create(ctx, &model.Workspace{
		ID:       id,
		Name:     "我的桌面",
		Kind:     model.WorkspaceKindDesktop,
		DeviceID: "dev-" + id,
		RootPath: "/home/me/proj",
	}); err != nil {
		t.Fatalf("插入工作空间失败: %v", err)
	}
}

// 显式归属：创建时带上桌面空间 id，必须原样落库并能从 List 读回。
func TestCreateProjectPersistsWorkspaceID(t *testing.T) {
	ctx := context.Background()
	projSvc, _, main := newProjectTestEnv(t)
	seedWorkspace(t, main, "ws-desk-1")

	p, err := projSvc.Create(ctx, "桌面项目", `D:\desk\proj`, "confirm", "ws-desk-1")
	if err != nil {
		t.Fatalf("创建项目失败: %v", err)
	}
	if p.WorkspaceID != "ws-desk-1" {
		t.Fatalf("返回值归属应为 ws-desk-1，实际 %q", p.WorkspaceID)
	}

	// 从列表读回（这才是浏览器端 GET /projects 的路径）。
	list, err := projSvc.List(ctx)
	if err != nil {
		t.Fatalf("列出项目失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("应只有 1 个项目，实际 %d", len(list))
	}
	if list[0].WorkspaceID != "ws-desk-1" {
		t.Fatalf("列表读回归属应为 ws-desk-1，实际 %q（说明归属没落库，跨端必然丢失）",
			list[0].WorkspaceID)
	}
}

// 缺省归属：不传 workspace_id 必须回落 ws-server（旧客户端兼容，行为不可变）。
func TestCreateProjectDefaultsToServerWorkspace(t *testing.T) {
	ctx := context.Background()
	projSvc, _, _ := newProjectTestEnv(t)

	p, err := projSvc.Create(ctx, "旧客户端项目", `D:\x`, "confirm", "")
	if err != nil {
		t.Fatalf("创建项目失败: %v", err)
	}
	if p.WorkspaceID != store.BuiltinWorkspaceServerID {
		t.Fatalf("留空应回落 %q，实际 %q", store.BuiltinWorkspaceServerID, p.WorkspaceID)
	}
}

// 悬空归属：指向不存在的空间必须 400，绝不允许静默落成 ws-server。
func TestCreateProjectRejectsUnknownWorkspace(t *testing.T) {
	ctx := context.Background()
	projSvc, _, _ := newProjectTestEnv(t)

	_, err := projSvc.Create(ctx, "悬空项目", `D:\y`, "confirm", "ws-not-exist")
	if !isInvalidArg(t, err) {
		t.Fatalf("指向不存在空间应返回 invalid_argument，实际 %v", err)
	}
}

// 迁移归属：PATCH 能把项目从服务端内置空间改挂到桌面设备空间（存量数据自愈通道）。
func TestUpdateProjectMigratesWorkspace(t *testing.T) {
	ctx := context.Background()
	projSvc, _, main := newProjectTestEnv(t)
	seedWorkspace(t, main, "ws-desk-2")

	p, err := projSvc.Create(ctx, "待迁移项目", `D:\z`, "confirm", "")
	if err != nil {
		t.Fatalf("创建项目失败: %v", err)
	}

	target := "ws-desk-2"
	if err := projSvc.Update(ctx, p.ID, UpdateProjectInput{WorkspaceID: &target}); err != nil {
		t.Fatalf("迁移归属失败: %v", err)
	}
	got, err := projSvc.Get(ctx, p.ID)
	if err != nil {
		t.Fatalf("读取项目失败: %v", err)
	}
	if got.WorkspaceID != "ws-desk-2" {
		t.Fatalf("迁移后归属应为 ws-desk-2，实际 %q", got.WorkspaceID)
	}

	// 显式置空 = 迁回服务端内置空间，不允许出现"无归属项目"。
	empty := ""
	if err := projSvc.Update(ctx, p.ID, UpdateProjectInput{WorkspaceID: &empty}); err != nil {
		t.Fatalf("迁回内置空间失败: %v", err)
	}
	got, err = projSvc.Get(ctx, p.ID)
	if err != nil {
		t.Fatalf("读取项目失败: %v", err)
	}
	if got.WorkspaceID != store.BuiltinWorkspaceServerID {
		t.Fatalf("置空后应回落 %q，实际 %q", store.BuiltinWorkspaceServerID, got.WorkspaceID)
	}
}

// nil 不动：PATCH 不传 workspace_id 时，既有归属不得被顺手改掉。
func TestUpdateProjectKeepsWorkspaceWhenOmitted(t *testing.T) {
	ctx := context.Background()
	projSvc, _, main := newProjectTestEnv(t)
	seedWorkspace(t, main, "ws-desk-3")

	p, err := projSvc.Create(ctx, "保留归属项目", `D:\w`, "confirm", "ws-desk-3")
	if err != nil {
		t.Fatalf("创建项目失败: %v", err)
	}

	newName := "改名后"
	if err := projSvc.Update(ctx, p.ID, UpdateProjectInput{Name: &newName}); err != nil {
		t.Fatalf("改名失败: %v", err)
	}
	got, err := projSvc.Get(ctx, p.ID)
	if err != nil {
		t.Fatalf("读取项目失败: %v", err)
	}
	if got.WorkspaceID != "ws-desk-3" {
		t.Fatalf("未传 workspace_id 时归属不应变化，实际变成 %q", got.WorkspaceID)
	}
	if got.Name != newName {
		t.Fatalf("名字应更新为 %q，实际 %q", newName, got.Name)
	}
}
