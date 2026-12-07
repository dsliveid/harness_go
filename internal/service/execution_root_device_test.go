package service

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"harness-go/internal/model"
	"harness-go/internal/store"
)

// ============ D3-A：执行根的设备空间判定（2026-12）============
//
// 本文件是 ADR §5.3「`.harness/` 落盘位置在跨机部署时静默错误」的修复门禁。
//
// 核心语义（勿记错）：
//   - 设备空间（workspace.ID != store.BuiltinWorkspaceServerID）：
//     **没有**服务端执行根 → 一律返回 ("", nil)，**不 stat、不报错、不告警**；
//   - 服务端空间（ws-server）与 wsID==""：行为与改造前逐字一致
//     （绝对路径 / 存在性 / 白名单 / 软链四道校验全保留）；
//   - 悬空工作空间（指向已删空间）：fail-closed 返回 error。
//
// 既有 execution_root_test.go 全部用例仍以 ws-server 会话执行，**必须零改动通过** ——
// 那是「服务端空间行为未变」的硬标准。

// warnCounter 极简 slog.Handler：只统计 Warn 及以上条数。
//
// 不用 strings.Builder 记账：本用例只需要「有没有告警」这一个可观测信号，
// 用计数即可，避免把测试写成日志比对。
type warnCounter struct {
	warns int
}

func (h *warnCounter) Enabled(context.Context, slog.Level) bool { return true }

func (h *warnCounter) Handle(_ context.Context, rec slog.Record) error {
	if rec.Level >= slog.LevelWarn {
		h.warns++
	}
	return nil
}

func (h *warnCounter) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *warnCounter) WithGroup(string) slog.Handler      { return h }

// newDeviceWorkspace 创建一个设备空间（kind=desktop，绑定 device:test-device）。
func newDeviceWorkspace(t *testing.T, main *store.MainStore, ctx context.Context, id string) model.Workspace {
	t.Helper()
	ws := model.Workspace{
		ID:       id,
		Name:     id,
		Kind:     model.WorkspaceKindDesktop,
		DeviceID: "dev-test",
	}
	if err := main.Workspaces().Create(ctx, &ws); err != nil {
		t.Fatalf("创建设备工作空间失败: %v", err)
	}
	return ws
}

// addSessWithWorkspace 插入一条指定 workspace_id 的会话（不覆盖 workspace 记录）。
func addSessWithWorkspace(t *testing.T, main *store.MainStore, ctx context.Context, id, projectDir, workspaceID string) {
	t.Helper()
	if err := main.Sessions().Create(ctx, &model.Session{
		ID: id, Title: id, ProjectDir: projectDir, WorkspaceID: workspaceID,
	}); err != nil {
		t.Fatalf("插入会话失败: %v", err)
	}
}

// ① 设备空间 + project_dir 指向**不存在**的路径 → ("", nil)，不报错。
//
// 若判定被绕过，os.Stat 失败会返回「项目目录不存在或不是目录」的 error。
func TestExecutionRootSkipsDeviceWorkspace(t *testing.T) {
	main, ctx, inside, _ := newExecRootEnv(t)
	newDeviceWorkspace(t, main, ctx, "ws-dev-1")
	missing := filepath.Join(inside, "device-side-not-exist")
	addSessWithWorkspace(t, main, ctx, "s-dev-1", missing, "ws-dev-1")

	r := NewExecutionRootResolver(main, []string{inside}, true, nil)
	got, err := r.ResolveExecutionRoot(ctx, "s-dev-1")
	if err != nil {
		t.Fatalf("设备空间不应因 project_dir 不存在而报错: %v", err)
	}
	if got != "" {
		t.Fatalf("设备空间必须返回空根，得到 %q", got)
	}
}

// ② 设备空间 + project_dir 是**服务端真实存在**的路径 → 仍返回 ("", nil)。
//
// 这条专治「未来有人优化成 stat 成功就把服务端路径当执行根返回」：
// 设备数的路径与服务端磁盘是否有该目录**完全无关**。
func TestExecutionRootSkipsDeviceWorkspaceWithoutStat(t *testing.T) {
	main, ctx, inside, _ := newExecRootEnv(t)
	newDeviceWorkspace(t, main, ctx, "ws-dev-2")
	addSessWithWorkspace(t, main, ctx, "s-dev-2", inside, "ws-dev-2")

	r := NewExecutionRootResolver(main, []string{filepath.Dir(inside)}, true, nil)
	got, err := r.ResolveExecutionRoot(ctx, "s-dev-2")
	if err != nil {
		t.Fatalf("设备空间不应报错: %v", err)
	}
	if got != "" {
		t.Fatalf("设备空间即使路径在服务端真实存在也必须返回空根，得到 %q", got)
	}
}

// ③ ws-server + 合法 project_dir → 返回该路径（服务端空间行为不变）。
func TestExecutionRootKeepsServerWorkspaceBehavior(t *testing.T) {
	main, ctx, inside, _ := newExecRootEnv(t)
	// 显式写入一条 ws-server 的 workspace 记录读取路径：迁移已插入，Get 应成功。
	addSessWithWorkspace(t, main, ctx, "s-srv-1", inside, store.BuiltinWorkspaceServerID)

	r := NewExecutionRootResolver(main, []string{filepath.Dir(inside)}, true, nil)
	got, err := r.ResolveExecutionRoot(ctx, "s-srv-1")
	if err != nil {
		t.Fatalf("ws-server + 合法路径不应报错: %v", err)
	}
	if filepath.Clean(got) != filepath.Clean(inside) {
		t.Fatalf("ws-server 应返回项目目录 %q，得到 %q", inside, got)
	}
}

// ④ ws-server + 不存在路径 → 仍返回 error（校验未放松）。
func TestExecutionRootServerWorkspaceStillValidates(t *testing.T) {
	main, ctx, inside, _ := newExecRootEnv(t)
	addSessWithWorkspace(t, main, ctx, "s-srv-2", filepath.Join(inside, "gone"), store.BuiltinWorkspaceServerID)

	r := NewExecutionRootResolver(main, []string{inside}, true, nil)
	got, err := r.ResolveExecutionRoot(ctx, "s-srv-2")
	if err == nil {
		t.Fatalf("ws-server + 不存在路径必须报错，实际返回 %q", got)
	}
	if got != "" {
		t.Fatalf("报错时必须返回空根，得到 %q", got)
	}
}

// ⑤ 会话 workspace_id 指向已删（不存在）的工作空间 → 返回 error（fail-closed）。
//
// 不得当成设备空间放行：执行面归属未知时既不能放行也不能当服务端校验。
func TestExecutionRootDanglingWorkspaceFailsClosed(t *testing.T) {
	main, ctx, inside, _ := newExecRootEnv(t)
	addSessWithWorkspace(t, main, ctx, "s-dangling", inside, "ws-deleted-forever")

	r := NewExecutionRootResolver(main, []string{filepath.Dir(inside)}, true, nil)
	got, err := r.ResolveExecutionRoot(ctx, "s-dangling")
	if err == nil {
		t.Fatalf("悬空工作空间必须报错（fail-closed），实际返回 %q", got)
	}
	if got != "" {
		t.Fatalf("悬空工作空间必须返回空根，得到 %q", got)
	}
}

// ⑥ 反向哨兵（最关键）：设备空间下**绝不**返回任何非空根。
//
// 用多组 project_dir 遍历（不存在 / 存在 / 相对路径 / 白名单外 / 空串），
// 任何一条返回非空根都意味着「设备路径被当成服务端执行根」，跨机部署时
// `.harness/` 就会重新写进服务器磁盘 —— 这正是 ADR §5.3 的最坏形态。
func TestExecutionRootDeviceWorkspaceNeverReturnsServerPath(t *testing.T) {
	main, ctx, inside, outside := newExecRootEnv(t)
	newDeviceWorkspace(t, main, ctx, "ws-dev-3")
	base := filepath.Dir(inside)

	cases := []struct {
		name string
		dir  string
	}{
		{"不存在路径", filepath.Join(inside, "no-such-dir")},
		{"服务端真实存在路径", inside},
		{"服务端白名单外路径", outside},
		{"相对路径", "relative/dir"},
		{"空路径", ""},
		{"根目录", string(filepath.Separator)},
	}
	for i, c := range cases {
		sid := "s-dev-sentinel-" + c.name
		addSessWithWorkspace(t, main, ctx, sid, c.dir, "ws-dev-3")
		r := NewExecutionRootResolver(main, []string{base}, true, nil)
		got, err := r.ResolveExecutionRoot(ctx, sid)
		if err != nil {
			t.Fatalf("第 %d 组[%s]设备空间不应报错: %v", i, c.name, err)
		}
		if got != "" {
			t.Fatalf("第 %d 组[%s]设备空间绝不允许返回非空根，得到 %q", i, c.name, got)
		}
	}
}

// ⑦ 「不 stat」的可观测铁证：设备空间 + project_dir 是**相对路径**。
//
// 相对路径在 ws-server 分支的第一道校验（filepath.IsAbs）就会被拒并 warn。
// 设备空间返回 ("", nil) 且 Warn 计数为 0 ⇒ 判定发生在**任何路径校验之前**，
// 自然也没有走到 os.Stat。
func TestExecutionRootDeviceWorkspaceSkipsPathValidationEntirely(t *testing.T) {
	main, ctx, _, _ := newExecRootEnv(t)
	newDeviceWorkspace(t, main, ctx, "ws-dev-4")
	addSessWithWorkspace(t, main, ctx, "s-dev-rel", "relative/dir", "ws-dev-4")

	counter := &warnCounter{}
	logger := slog.New(counter)

	r := NewExecutionRootResolver(main, nil, true, logger)
	got, err := r.ResolveExecutionRoot(ctx, "s-dev-rel")
	if err != nil {
		t.Fatalf("设备空间不应报错: %v", err)
	}
	if got != "" {
		t.Fatalf("设备空间必须返回空根，得到 %q", got)
	}
	if counter.warns != 0 {
		t.Fatalf("设备空间不应产生任何告警噪音，实际 %d 条（说明进入了路径校验/stats 失败分支）", counter.warns)
	}
}

// ⑧ 设备空间判定顺序铁证：wsID 非空但**不是** ws-server 时，即使 main.Sessions()
// 的 project_dir 完全畸形（含 NUL），也不会被服务端路径逻辑处理。
//
// 与 ⑦ 互补：⑦ 证明「没进校验」，本用例证明「判定不依赖 project_dir 的形态」。
func TestExecutionRootDeviceWorkspaceIgnoresMalformedProjectDir(t *testing.T) {
	main, ctx, inside, _ := newExecRootEnv(t)
	newDeviceWorkspace(t, main, ctx, "ws-dev-5")
	malformed := "F:\\WorkSpace\\proj\x00bad"
	addSessWithWorkspace(t, main, ctx, "s-dev-bad", malformed, "ws-dev-5")

	r := NewExecutionRootResolver(main, []string{inside}, true, nil)
	got, err := r.ResolveExecutionRoot(ctx, "s-dev-bad")
	if err != nil {
		t.Fatalf("设备空间不应因畸形 project_dir 报错: %v", err)
	}
	if got != "" {
		t.Fatalf("设备空间必须返回空根，得到 %q", got)
	}
}
