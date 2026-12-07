package service

import (
	"context"
	"testing"

	"harness-go/internal/model"
)

// 本文件锁定「设备工具安装投影」的 P0 语义（客户端本地是真源，服务端 capabilities 表只是投影）。
//
// 三条必须钉死的不变量：
//  1. 合并（mergePluginCaps / SetPluginKeys）**不得**抹掉既有已装项 ——
//     这是 D-A 缺陷：名字叫 merge 而实现是 replace，导致批量安装只上报新增项时旧清单全丢。
//  2. 整份覆盖（replacePluginCaps / ReplacePluginKeys）必须清掉全部旧 plugin: 项，
//     同时**原样保留**协议能力（workspace.list 等，目录列举能力协商直接依赖）。
//  3. hello 上报的全量清单能经 Hub → service 落到能力投影。

// TestMergePluginCapsKeepsExistingPlugins 合并语义：既有已装项一个都不能丢。
//
// 场景即 D-A 的线上表现：客户端已装 3 个工具，批量安装时只上报本次新增的 1 个，
// 旧实现会把前 3 个一起抹掉（"旧插件清单整体作废"），投影与端侧真实清单永久分叉。
func TestMergePluginCapsKeepsExistingPlugins(t *testing.T) {
	existing := []model.Capability{
		{Name: "workspace.list", Version: "1.0"},
		{Name: "plugin:tool:read_file"},
		{Name: "plugin:tool:write_file"},
		{Name: "plugin:mcp:github"},
	}
	// 本次批量安装只上报新增项（真实端侧行为：安装器回执只带本批次）
	keys := []string{"tool:grep"}

	caps, written := mergePluginCaps(existing, keys)

	got := make(map[string]int, len(caps))
	for _, c := range caps {
		got[c.Name]++
	}
	for _, want := range []string{
		"workspace.list", "plugin:tool:read_file", "plugin:tool:write_file",
		"plugin:mcp:github", "plugin:tool:grep",
	} {
		if got[want] != 1 {
			t.Fatalf("合并后 %q 应恰好存在 1 份，实际 %d 份（全量：%v）", want, got[want], got)
		}
	}
	if len(caps) != 5 {
		t.Fatalf("合并后能力项应为 5 条，实际 %d 条：%v", len(caps), caps)
	}
	// 只有本次新增的算「本次写入」
	if len(written) != 1 || written[0] != "tool:grep" {
		t.Fatalf("回写裸 key 应只含本次新增的 tool:grep，实际 %v", written)
	}
}

// TestMergePluginCapsIdempotentOnReinstall 重复上报已装项：幂等，不产生重复行、不重复回写。
//
// capabilities 表 (device_id,name) 是主键，重复插入会让整次 Replace 事务失败。
func TestMergePluginCapsIdempotentOnReinstall(t *testing.T) {
	existing := []model.Capability{{Name: "plugin:tool:read_file"}}
	keys := []string{"tool:read_file", "plugin:tool:read_file", "  ", "tool:read_file"}

	caps, written := mergePluginCaps(existing, keys)

	if len(caps) != 1 || caps[0].Name != "plugin:tool:read_file" {
		t.Fatalf("重复上报已装项不应新增行，实际 %v", caps)
	}
	if len(written) != 0 {
		t.Fatalf("已装项不应算作本次新写入，实际 %v", written)
	}
}

// TestReplacePluginCapsFullOverwriteKeepsProtocolCaps 整份覆盖语义 + 协议能力红线。
//
// 协议能力 workspace.list 必须在覆盖中存活：一旦丢失，桌面端选目录会立刻报
// 「该设备未申报目录列举能力」（见 api/fs_handler.go hasFsListCapability）。
func TestReplacePluginCapsFullOverwriteKeepsProtocolCaps(t *testing.T) {
	existing := []model.Capability{
		{Name: "workspace.list", Version: "1.0"},
		{Name: "fs.list", Version: "0.9"},
		{Name: "plugin:tool:stale_a"},
		{Name: "plugin:tool:stale_b"},
		{Name: "plugin:skill:old_skill"},
	}
	keys := []string{"tool:read_file", "plugin:mcp:github", "tool:read_file", "", "   "}

	caps, written := replacePluginCaps(existing, keys)

	var hasProtoList, hasFsList bool
	plugins := make(map[string]bool, len(caps))
	for _, c := range caps {
		switch c.Name {
		case "workspace.list":
			hasProtoList = true
			if c.Version != "1.0" {
				t.Fatalf("协议能力版本应原样保留，实际 %q", c.Version)
			}
		case "fs.list":
			hasFsList = true
		default:
			plugins[c.Name] = true
		}
	}
	if !hasProtoList || !hasFsList {
		t.Fatalf("协议能力必须原样保留：workspace.list=%v fs.list=%v（全量：%v）",
			hasProtoList, hasFsList, caps)
	}
	for _, stale := range []string{"plugin:tool:stale_a", "plugin:tool:stale_b", "plugin:skill:old_skill"} {
		if plugins[stale] {
			t.Fatalf("全量覆盖必须清掉旧插件项 %q，实际残留：%v", stale, plugins)
		}
	}
	if len(plugins) != 2 || !plugins["plugin:tool:read_file"] || !plugins["plugin:mcp:github"] {
		t.Fatalf("覆盖后插件项应恰为 2 条（去重 + 跳空），实际 %v", plugins)
	}
	if len(written) != 2 || written[0] != "tool:read_file" || written[1] != "mcp:github" {
		t.Fatalf("回写裸 key 不符：%v", written)
	}
}

// TestReplacePluginKeysAndSetPluginKeysOnStore 两条入口在真库上的语义差异。
//
// 断言的是**端到端**效果（不是纯函数）：Set 追加、Replace 覆盖，且两者都保住协议能力。
func TestReplacePluginKeysAndSetPluginKeysOnStore(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	ctx := context.Background()

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "装机机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("生成配对码失败: %v", err)
	}
	res, err := svc.Pair(ctx, "10.0.0.9", PairRequest{
		Code: view.Code,
		Kind: model.DeviceKindDesktop,
		Capabilities: []model.Capability{
			{Name: "workspace.list", Version: "1.0"},
			{Name: "plugin:tool:read_file"},
		},
	})
	if err != nil {
		t.Fatalf("配对失败: %v", err)
	}

	// 合并：既有 read_file 保留，新装 grep
	if _, err := svc.SetPluginKeys(ctx, res.DeviceID, []string{"tool:grep"}); err != nil {
		t.Fatalf("SetPluginKeys 失败: %v", err)
	}
	keys, err := svc.PluginKeys(ctx, res.DeviceID)
	if err != nil {
		t.Fatalf("PluginKeys 失败: %v", err)
	}
	// 顺序由 store 决定（非插入序），此处按集合断言
	if !sameKeySet(keys, "tool:read_file", "tool:grep") {
		t.Fatalf("合并语义应保留既有已装项，实际 %v", keys)
	}

	// 全量覆盖：只上报 mcp:github → read_file / grep 全部消失
	if _, err := svc.ReplacePluginKeys(ctx, res.DeviceID, []string{"mcp:github"}); err != nil {
		t.Fatalf("ReplacePluginKeys 失败: %v", err)
	}
	keys, err = svc.PluginKeys(ctx, res.DeviceID)
	if err != nil {
		t.Fatalf("PluginKeys 失败: %v", err)
	}
	if len(keys) != 1 || keys[0] != "mcp:github" {
		t.Fatalf("全量覆盖应只剩 mcp:github，实际 %v", keys)
	}

	// 覆盖后协议能力必须仍在（安全红线）
	d, err := svc.Get(ctx, res.DeviceID)
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if !hasFsListCapabilityOf(d.Capabilities) {
		t.Fatalf("全量覆盖后 workspace.list 必须原样保留，实际 %+v", d.Capabilities)
	}
}

// hasFsListCapabilityOf 测试侧的独立判定（不 import api 包，避免循环依赖；
// 口径与 api/fs_handler.go hasFsListCapability 一致：只精确比对两个名字）。
func hasFsListCapabilityOf(caps []model.Capability) bool {
	for _, c := range caps {
		if c.Name == "workspace.list" || c.Name == "fs.list" {
			return true
		}
	}
	return false
}

// sameKeySet 按集合比较（PluginKeys 顺序由 store 决定，不保证插入序）。
func sameKeySet(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	set := make(map[string]struct{}, len(got))
	for _, k := range got {
		set[k] = struct{}{}
	}
	for _, w := range want {
		if _, ok := set[w]; !ok {
			return false
		}
	}
	return true
}

// TestPairWithoutPluginCapsStillSucceedsButProjectionEmpty 配对未上报清单：不报错，投影为空。
//
// D-B：重配对会生成新 device_id、旧记录被删，投影只能靠配对请求重建。
// 客户端没带清单时**不能**让配对失败（会破既有端点行为与既有测试），
// 只能记 warn；此处以「设备创建成功 + 投影为空」作为可断言的替代。
func TestPairWithoutPluginCapsStillSucceedsButProjectionEmpty(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	ctx := context.Background()

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "无清单机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("生成配对码失败: %v", err)
	}
	res, err := svc.Pair(ctx, "10.0.0.10", PairRequest{
		Code: view.Code,
		Kind: model.DeviceKindDesktop,
		// 只报协议能力，不带任何 plugin: 项
		Capabilities: []model.Capability{{Name: "workspace.list", Version: "1.0"}},
	})
	if err != nil {
		t.Fatalf("未上报插件清单时配对**必须**成功（只记 warn），实际失败: %v", err)
	}
	if res.DeviceID == "" {
		t.Fatal("设备应已创建")
	}
	keys, err := svc.PluginKeys(ctx, res.DeviceID)
	if err != nil {
		t.Fatalf("PluginKeys 失败: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("端侧未上报清单时投影应为空，实际 %v", keys)
	}
}

// TestReplaceCapabilitiesFromHelloUpdatesProjection hello 携带清单 → 投影被整份覆盖更新。
//
// D-C：hello 的 Capabilities 此前被整份丢弃（只取 hash），运行期安装变化无法同步。
func TestReplaceCapabilitiesFromHelloUpdatesProjection(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	ctx := context.Background()

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "hello机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("生成配对码失败: %v", err)
	}
	res, err := svc.Pair(ctx, "10.0.0.11", PairRequest{
		Code: view.Code,
		Kind: model.DeviceKindDesktop,
		Capabilities: []model.Capability{
			{Name: "workspace.list", Version: "1.0"},
			{Name: "plugin:tool:old_only"},
		},
	})
	if err != nil {
		t.Fatalf("配对失败: %v", err)
	}

	// 运行期：装了新工具、卸了旧的 → hello 上报全量
	svc.ReplaceCapabilitiesFromHello(ctx, res.DeviceID, []model.Capability{
		{Name: "workspace.list", Version: "1.0"},
		{Name: "plugin:tool:new_tool"},
		{Name: "plugin:mcp:github"},
	})

	keys, err := svc.PluginKeys(ctx, res.DeviceID)
	if err != nil {
		t.Fatalf("PluginKeys 失败: %v", err)
	}
	if !sameKeySet(keys, "tool:new_tool", "mcp:github") {
		t.Fatalf("hello 全量清单应整份覆盖投影（旧 old_only 应消失），实际 %v", keys)
	}
	d, err := svc.Get(ctx, res.DeviceID)
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if !hasFsListCapabilityOf(d.Capabilities) {
		t.Fatalf("hello 覆盖后协议能力 workspace.list 必须保留，实际 %+v", d.Capabilities)
	}

	// 空清单必须被忽略：不能让一次省略字段的 hello 清空用户清单
	svc.ReplaceCapabilitiesFromHello(ctx, res.DeviceID, nil)
	keys, _ = svc.PluginKeys(ctx, res.DeviceID)
	if len(keys) != 2 {
		t.Fatalf("空清单不得清空投影，实际 %v", keys)
	}
}
