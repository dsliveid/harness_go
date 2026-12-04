package service

import (
	"context"
	"strings"
	"testing"

	"harness-go/internal/model"
	"harness-go/internal/prompt"
	"harness-go/internal/store"
)

// ============ 工具视图（按会话归属设备投影注入清单）============
//
// 锁死用户需求 2 的可执行契约：「客户端工作空间的对话，工具列表都只能以客户端
// 实际的工具为准」。四类关键情形（交接书验收标准 ①~④）+ 缓存（⑤）+ fail-closed。
//
// 🚨 本文件是「视图层」的测试，不重复测 resolveToolPolicy（那是
// workspace_toolpolicy_test.go 的职责）。两层互补：策略决定**能不能用**，
// 视图决定**有哪些**。

// defaultToolRefs 测试基线（模拟全局注册表中的全量工具）。
//
// 分类刻意做成「端侧工具（fs/command 类）+ 服务端专属（subagent/image）」，
// 以便同时验证「按已装过滤」与「服务端专属保留可见」两条规则。
func defaultToolRefs() []prompt.ToolRef {
	return []prompt.ToolRef{
		{Name: "fs_list", Description: "列目录"},
		{Name: "read_file", Description: "读文件"},
		{Name: "glob", Description: "找文件"},
		{Name: "spawn_subagent", Description: "派生子 Agent"},
		{Name: "generate_image", Description: "生成图片"},
	}
}

// fakeServerOnly 服务端专属判据桩：与装配层的 toolapi.Executor == server 等价。
func fakeServerOnly(name string) bool {
	return name == "spawn_subagent" || name == "generate_image"
}

type toolViewEnv struct {
	main *store.MainStore
	view *ToolView
	ctx  context.Context
}

func newToolViewEnv(t *testing.T, now func() int64) *toolViewEnv {
	t.Helper()
	main, err := store.OpenMain(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("打开主库失败: %v", err)
	}
	t.Cleanup(func() { _ = main.Close() })
	view := NewToolView(ToolViewOptions{
		Main:       main,
		BaseRefs:   defaultToolRefs,
		ServerOnly: fakeServerOnly,
		Now:        now,
	})
	return &toolViewEnv{main: main, view: view, ctx: context.Background()}
}

// addDevice 插入设备（capabilities_hash 可控，用于缓存测试）。
func (e *toolViewEnv) addDevice(t *testing.T, id, hash string) {
	t.Helper()
	d := &model.Device{
		ID: id, Name: "设备-" + id, Kind: model.DeviceKindDesktop, Platform: "test",
		Status: model.DeviceOffline, ProtocolVersion: model.DefaultDeviceProtocolVersion,
		TokenHash: "hash-" + id, PairedAt: store.NowMillis(), CapabilitiesHash: hash,
	}
	if err := e.main.Devices().Create(e.ctx, d); err != nil {
		t.Fatalf("插入设备失败: %v", err)
	}
}

// addWorkspace 插入工作空间（deviceID 为空 = 非内置空间未绑设备）。
func (e *toolViewEnv) addWorkspace(t *testing.T, id string, kind model.WorkspaceKind, deviceID string) {
	t.Helper()
	w := &model.Workspace{
		ID: id, Name: id, Kind: kind, DeviceID: deviceID,
		CreatedAt: store.NowMillis(), UpdatedAt: store.NowMillis(),
	}
	if err := e.main.Workspaces().Create(e.ctx, w); err != nil {
		t.Fatalf("插入工作空间失败: %v", err)
	}
}

// setPluginCaps 全量替换设备的能力清单（裸 key，方法内补 plugin: 前缀）。
//
// 与 DeviceService.SetPluginKeys 的写入口径一致：plugin:tool:<name>。
func (e *toolViewEnv) setPluginCaps(t *testing.T, deviceID string, keys ...string) {
	t.Helper()
	caps := make([]model.Capability, 0, len(keys))
	for _, k := range keys {
		caps = append(caps, model.Capability{Name: "plugin:" + k})
	}
	if err := e.main.Capabilities().Replace(e.ctx, deviceID, caps); err != nil {
		t.Fatalf("写入设备能力失败: %v", err)
	}
}

// names 提取工具名集合。
func names(refs []prompt.ToolRef) map[string]prompt.ToolRef {
	out := make(map[string]prompt.ToolRef, len(refs))
	for _, r := range refs {
		out[r.Name] = r
	}
	return out
}

// ① 会话归属 device:X，X 只装了 fs_list ⇒ 视图含 fs_list + 服务端专属，
// **不含** read_file / glob 这类未装工具。
func TestToolViewDeviceSpaceOnlyInstalledTools(t *testing.T) {
	env := newToolViewEnv(t, nil)
	env.addDevice(t, "dev-1", "h1")
	env.addWorkspace(t, "ws-desktop", model.WorkspaceKindDesktop, "dev-1")
	// 注意口径：已装清单是 plugin:tool:<name>，不是裸 <name>。
	env.setPluginCaps(t, "dev-1", "tool:fs_list")

	sess := &model.Session{ID: "s1", WorkspaceID: "ws-desktop"}
	refs, err := env.view.RefsForSession(env.ctx, sess)
	if err != nil {
		t.Fatalf("解析工具视图失败: %v", err)
	}
	got := names(refs)

	if _, ok := got["fs_list"]; !ok {
		t.Fatalf("视图应包含已装工具 fs_list，实际: %v", keysOf(got))
	}
	for _, unexpected := range []string{"read_file", "glob"} {
		if _, ok := got[unexpected]; ok {
			t.Fatalf("视图不应包含未装工具 %s，实际: %v", unexpected, keysOf(got))
		}
	}
	// 服务端专属：保留可见 + 标注「仅服务端执行」。
	for _, serverOnly := range []string{"spawn_subagent", "generate_image"} {
		ref, ok := got[serverOnly]
		if !ok {
			t.Fatalf("视图应保留服务端专属工具 %s，实际: %v", serverOnly, keysOf(got))
		}
		if !strings.Contains(ref.Description, serverOnlyNote) {
			t.Fatalf("服务端专属工具 %s 的描述应标注 %q，得到 %q", serverOnly, serverOnlyNote, ref.Description)
		}
	}
	// 已装工具不得被误加标注（标注只针对端侧不可执行的那批）。
	if strings.Contains(got["fs_list"].Description, serverOnlyNote) {
		t.Fatal("已装工具的描述不该带「仅服务端执行」标注")
	}
	if len(refs) != 3 {
		t.Fatalf("视图应恰好 3 个（1 已装 + 2 服务端专属），实际 %d: %v", len(refs), keysOf(got))
	}
}

// ② 会话归属 ws-server ⇒ 视图等于全量（现状不变）。
func TestToolViewBuiltinServerWorkspaceIsFull(t *testing.T) {
	env := newToolViewEnv(t, nil)
	// 🚨 内置 ws-server 空间由迁移自动创建，测试**不得**重复插入（UNIQUE 冲突）。

	sess := &model.Session{ID: "s2", WorkspaceID: store.BuiltinWorkspaceServerID}
	refs, err := env.view.RefsForSession(env.ctx, sess)
	if err != nil {
		t.Fatalf("解析工具视图失败: %v", err)
	}
	if len(refs) != len(defaultToolRefs()) {
		t.Fatalf("ws-server 空间应返回全量 %d 个，实际 %d: %v",
			len(defaultToolRefs()), len(refs), keysOf(names(refs)))
	}
	// 服务端空间里的工具**不得**被加上标注（标注只属于客户端空间视图）。
	for _, ref := range refs {
		if strings.Contains(ref.Description, serverOnlyNote) {
			t.Fatalf("ws-server 空间的工具描述不应带标注：%q", ref.Description)
		}
	}
}

// ③ 会话无 workspace_id（纯对话）⇒ 视图等于全量。
func TestToolViewNoWorkspaceIsFull(t *testing.T) {
	env := newToolViewEnv(t, nil)
	sess := &model.Session{ID: "s3"}
	refs, err := env.view.RefsForSession(env.ctx, sess)
	if err != nil {
		t.Fatalf("解析工具视图失败: %v", err)
	}
	if len(refs) != len(defaultToolRefs()) {
		t.Fatalf("无 workspace_id 应返回全量 %d 个，实际 %d", len(defaultToolRefs()), len(refs))
	}
}

// ④ 设备未装任何工具 ⇒ 视图只剩服务端专属工具。
func TestToolViewDeviceWithNoToolsLeavesServerOnly(t *testing.T) {
	env := newToolViewEnv(t, nil)
	env.addDevice(t, "dev-2", "h2")
	env.addWorkspace(t, "ws-desktop-2", model.WorkspaceKindDesktop, "dev-2")
	// 只有协议能力，没有任何 plugin: 项（= 该设备什么都没装）。
	if err := env.main.Capabilities().Replace(env.ctx, "dev-2",
		[]model.Capability{{Name: "fs.list"}, {Name: "workspace.list"}}); err != nil {
		t.Fatalf("写入协议能力失败: %v", err)
	}

	refs, err := env.view.RefsForSession(env.ctx, &model.Session{ID: "s4", WorkspaceID: "ws-desktop-2"})
	if err != nil {
		t.Fatalf("解析工具视图失败: %v", err)
	}
	got := names(refs)
	if len(got) != 2 {
		t.Fatalf("空清单设备应只剩 2 个服务端专属工具，实际 %d: %v", len(got), keysOf(got))
	}
	if _, ok := got["spawn_subagent"]; !ok {
		t.Fatalf("服务端专属工具应保留，实际: %v", keysOf(got))
	}
	// 🚨 协议能力 fs.list 绝不能被当成「装了 fs_list 工具」（前缀零交集是安全红线）。
	if _, ok := got["fs_list"]; ok {
		t.Fatal("协议能力 fs.list 不得被误认为已装工具 fs_list")
	}
}

// ⑤ 缓存生效：capabilities_hash 不变 → 不重查；hash 变化 → 立即重查。
func TestToolViewCapabilitiesHashCache(t *testing.T) {
	env := newToolViewEnv(t, nil)
	env.addDevice(t, "dev-3", "hash-a")
	env.addWorkspace(t, "ws-cache", model.WorkspaceKindDesktop, "dev-3")
	env.setPluginCaps(t, "dev-3", "tool:fs_list")

	sess := &model.Session{ID: "s5", WorkspaceID: "ws-cache"}
	if got := viewNames(t, env, sess); !hasTool(got, "fs_list") {
		t.Fatalf("首次解析应包含 fs_list，实际: %v", keysOf(got))
	}

	// 偷偷换掉清单但**不改 hash**：应命中缓存（读不到新工具）。
	env.setPluginCaps(t, "dev-3", "tool:read_file")
	if got := viewNames(t, env, sess); hasTool(got, "read_file") {
		t.Fatalf("hash 未变时应命中缓存（不应看到新装的 read_file），实际: %v", keysOf(got))
	}

	// 上报新 hash（设备心跳路径）→ 缓存失效，立即生效。
	if err := env.main.Devices().UpdateHeartbeat(env.ctx, "dev-3", store.NowMillis(), nil, "hash-b", 0); err != nil {
		t.Fatalf("更新心跳失败: %v", err)
	}
	if got := viewNames(t, env, sess); !hasTool(got, "read_file") {
		t.Fatalf("hash 变化后应重新读取清单（read_file 可见），实际: %v", keysOf(got))
	}
}

// hasTool 判定集合中是否存在该工具名（测试辅助）。
func hasTool(m map[string]prompt.ToolRef, name string) bool {
	_, ok := m[name]
	return ok
}

// fail-closed：非内置空间未绑设备 / 工作空间不存在 ⇒ 返回错误，RefsOrNone 返回零工具。
//
// 🚨 这是本层最重要的安全断言：绝不因为「解析不出来」就放行全量。
func TestToolViewFailClosed(t *testing.T) {
	env := newToolViewEnv(t, nil)
	env.addWorkspace(t, "ws-unbound", model.WorkspaceKindDesktop, "")

	unbound := &model.Session{ID: "s6", WorkspaceID: "ws-unbound"}
	if _, err := env.view.RefsForSession(env.ctx, unbound); err == nil {
		t.Fatal("未绑定设备的空间应返回错误（fail-closed）")
	}
	if refs := env.view.RefsOrNone(env.ctx, unbound); len(refs) != 0 {
		t.Fatalf("fail-closed 应返回零工具，实际 %d 个", len(refs))
	}

	dangling := &model.Session{ID: "s7", WorkspaceID: "ws-not-exist"}
	if _, err := env.view.RefsForSession(env.ctx, dangling); err == nil {
		t.Fatal("悬空工作空间应返回错误（fail-closed）")
	}
	if refs := env.view.RefsOrNone(env.ctx, dangling); len(refs) != 0 {
		t.Fatalf("悬空工作空间应返回零工具，实际 %d 个", len(refs))
	}

	// 设备已吊销：同样 fail-closed。
	env.addDevice(t, "dev-4", "h4")
	env.addWorkspace(t, "ws-revoked", model.WorkspaceKindDesktop, "dev-4")
	env.setPluginCaps(t, "dev-4", "tool:fs_list")
	if err := env.main.Devices().Revoke(env.ctx, "dev-4", store.NowMillis()); err != nil {
		t.Fatalf("吊销设备失败: %v", err)
	}
	revoked := &model.Session{ID: "s8", WorkspaceID: "ws-revoked"}
	if _, err := env.view.RefsForSession(env.ctx, revoked); err == nil {
		t.Fatal("归属设备已解绑应返回错误（fail-closed）")
	}
}

// RunService 集成断言：currentToolsFor 解析失败时返回 nil（零工具），
// 绝不回落全量 —— 这是「注入与策略同向收敛」的关键一环。
func TestRunServiceToolViewFailClosed(t *testing.T) {
	env := newToolViewEnv(t, nil)
	env.addWorkspace(t, "ws-unbound", model.WorkspaceKindDesktop, "")
	svc := NewRunService(RunServiceOptions{
		Main:     env.main,
		ToolRefs: defaultToolRefs,
		ToolView: env.view,
	})
	refs := svc.currentToolsFor(env.ctx, &model.Session{ID: "s9", WorkspaceID: "ws-unbound"})
	if len(refs) != 0 {
		t.Fatalf("视图解析失败时 RunService 必须注入零工具，实际 %d 个", len(refs))
	}
	// 未装配 ToolView（降级）时保持改造前行为：全量。
	bare := NewRunService(RunServiceOptions{Main: env.main, ToolRefs: defaultToolRefs})
	if got := bare.currentToolsFor(env.ctx, &model.Session{ID: "s10", WorkspaceID: "ws-unbound"}); len(got) != len(defaultToolRefs()) {
		t.Fatalf("未装配 ToolView 时应退化为全量，实际 %d 个", len(got))
	}
}

func viewNames(t *testing.T, env *toolViewEnv, sess *model.Session) map[string]prompt.ToolRef {
	t.Helper()
	refs, err := env.view.RefsForSession(env.ctx, sess)
	if err != nil {
		t.Fatalf("解析工具视图失败: %v", err)
	}
	return names(refs)
}

func keysOf(m map[string]prompt.ToolRef) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
