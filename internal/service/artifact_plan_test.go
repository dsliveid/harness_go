package service

import (
	"reflect"
	"testing"

	"harness-go/internal/model"
)

// 断言工具：PlanItem 只关心 (Name, Action, Reason 非空)，Reason 的逐字文案另有专项断言。
func actionsOf(items []PlanItem) map[string]InstallAction {
	out := make(map[string]InstallAction, len(items))
	for _, it := range items {
		out[normalizeToolKey(it.Artifact.Name)] = it.Action
	}
	return out
}

func namesOf(items []PlanItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, normalizeToolKey(it.Artifact.Name))
	}
	return out
}

func installedNames(refs []InstalledRef) []string {
	out := make([]string, 0, len(refs))
	for _, it := range refs {
		out = append(out, normalizeToolKey(it.Name))
	}
	return out
}

// ① 未装 → Install；已装同版本 → Skip；已装旧版本 → Upgrade。
func TestPlanInstallInstallSkipUpgrade(t *testing.T) {
	desired := []ArtifactRef{
		{Name: "alpha", Version: "1.0.0", ContentHash: "h-alpha"},
		{Name: "beta", Version: "2.0.0", ContentHash: "h-beta"},
		{Name: "gamma", Version: "3.1.0", ContentHash: "h-gamma"},
	}
	installed := []InstalledRef{
		{Name: "tool:beta", Version: "2.0.0"},  // 已是最新（带 tool: 前缀口径）
		{Name: "gamma", Version: "3.0.0"},      // 旧版本 → 升级（裸 key 口径）
	}
	got := PlanInstall(desired, installed, "1.0.0")
	if got == nil {
		t.Fatal("PlanInstall 不得返回 nil slice")
	}
	want := map[string]InstallAction{
		"alpha": ActionInstall,
		"beta":  ActionSkip,
		"gamma": ActionUpgrade,
	}
	gotActions := actionsOf(got)
	if !reflect.DeepEqual(gotActions, want) {
		t.Fatalf("动作不符：got=%v want=%v", gotActions, want)
	}
	// 每个 item 都应带可读 Reason（前端/排障直接展示）
	for _, it := range got {
		if it.Reason == "" {
			t.Fatalf("%s 的 Reason 为空", it.Artifact.Name)
		}
	}
	// 版本比较必须走语义化：1.10.0 > 1.9.0（字符串比较会判反）
	up := PlanInstall(
		[]ArtifactRef{{Name: "x", Version: "1.10.0"}},
		[]InstalledRef{{Name: "x", Version: "1.9.0"}},
		"",
	)
	if up[0].Action != ActionUpgrade {
		t.Fatalf("1.9.0 → 1.10.0 应为 upgrade，实际 %s", up[0].Action)
	}
}

// ② Blocked：依赖缺失 / 宿主版本过低，且 Reason 可读。
func TestPlanInstallBlocked(t *testing.T) {
	desired := []ArtifactRef{
		// 依赖 dep-missing 既没装也不在本批 → blocked
		{Name: "needs-missing", Version: "1.0.0", Deps: []string{"dep-missing"}},
		// 依赖同批次里的伙伴（尚未落库）→ 视为满足，不能误判 blocked
		{Name: "needs-sibling", Version: "1.0.0", Deps: []string{"sibling"}},
		{Name: "sibling", Version: "1.0.0"},
		// 宿主版本过低 → blocked
		{Name: "needs-new-host", Version: "1.0.0", MinHostVersion: "2.5.0"},
		// 依赖已装项（带 tool: 前缀）→ 满足
		{Name: "needs-installed", Version: "1.0.0", Deps: []string{"tool:already"}},
	}
	installed := []InstalledRef{{Name: "tool:already", Version: "1.0.0"}}

	got := actionsOf(PlanInstall(desired, installed, "2.0.0"))
	if got["needs-missing"] != ActionBlocked {
		t.Fatalf("依赖缺失应 blocked，实际 %s", got["needs-missing"])
	}
	if got["needs-new-host"] != ActionBlocked {
		t.Fatalf("宿主版本过低应 blocked，实际 %s", got["needs-new-host"])
	}
	if got["needs-sibling"] != ActionInstall || got["sibling"] != ActionInstall {
		t.Fatalf("同批依赖应互相满足，实际 needs-sibling=%s sibling=%s",
			got["needs-sibling"], got["sibling"])
	}
	if got["needs-installed"] != ActionInstall {
		t.Fatalf("依赖已装项应满足（本身未装 → install），实际 %s", got["needs-installed"])
	}

	// Reason 必须可读且点出具体依赖名 / 版本要求
	items := PlanInstall(desired, installed, "2.0.0")
	for _, it := range items {
		switch normalizeToolKey(it.Artifact.Name) {
		case "needs-missing":
			if !contains(it.Reason, "dep-missing") {
				t.Fatalf("blocked reason 未指明缺失依赖：%q", it.Reason)
			}
		case "needs-new-host":
			if !contains(it.Reason, "2.5.0") || !contains(it.Reason, "2.0.0") {
				t.Fatalf("blocked reason 未指明版本要求：%q", it.Reason)
			}
		}
	}

	// 宿主版本未知（空）不拦截 —— 不因缺字段全员 blocked
	unk := PlanInstall(
		[]ArtifactRef{{Name: "y", MinHostVersion: "9.9.9"}},
		nil, "",
	)
	if unk[0].Action != ActionInstall {
		t.Fatalf("宿主版本未知时不应 blocked，实际 %s", unk[0].Action)
	}
}

// ③ 输入乱序 → 输出稳定一致。
func TestPlanInstallOrderIndependent(t *testing.T) {
	a := []ArtifactRef{
		{Name: "b", Version: "1.0.0"},
		{Name: "a", Version: "2.0.0", MinHostVersion: "9.0"},
		{Name: "c", Version: "1.0.0", Deps: []string{"zzz"}},
	}
	b := []ArtifactRef{
		{Name: "c", Version: "1.0.0", Deps: []string{"zzz"}},
		{Name: "b", Version: "1.0.0"},
		{Name: "a", Version: "2.0.0", MinHostVersion: "9.0"},
	}
	inst1 := []InstalledRef{{Name: "b", Version: "1.0.0"}}
	inst2 := []InstalledRef{{Name: "tool:b", Version: "1.0.0"}}

	p1 := PlanInstall(a, inst1, "1.0")
	p2 := PlanInstall(b, inst2, "1.0")
	if !reflect.DeepEqual(p1, p2) {
		t.Fatalf("乱序输入应产出完全一致的计划：\n%+v\n%+v", p1, p2)
	}
	// 内部顺序按 Name 升序（稳定可断言）
	if names := namesOf(p1); !reflect.DeepEqual(names, []string{"a", "b", "c"}) {
		t.Fatalf("输出未按 Name 升序：%v", names)
	}
	// 幂等：同输入多次调用逐字段一致
	if again := PlanInstall(a, inst1, "1.0"); !reflect.DeepEqual(p1, again) {
		t.Fatal("相同输入多次调用结果应完全一致")
	}
	// 同名多版本乱序：取最高版本（deterministic）
	dup := PlanInstall([]ArtifactRef{
		{Name: "d", Version: "1.0.0"},
		{Name: "d", Version: "1.2.0"},
		{Name: "d", Version: "1.1.0"},
	}, nil, "")
	if len(dup) != 1 || dup[0].Artifact.Version != "1.2.0" {
		t.Fatalf("同名多版本应去重取最高版本：%+v", dup)
	}
}

// ④ 批量计划排除 Skip/Blocked，分批后内部顺序稳定，且不返回 nil。
func TestPlanBatchDispatchAndChunking(t *testing.T) {
	desired := []ArtifactRef{
		{Name: "t05", Version: "2.0.0"},
		{Name: "t01", Version: "2.0.0"},
		{Name: "t03", Version: "2.0.0"},
		{Name: "t02", Version: "1.0.0"}, // 已装同版本 → skip
		{Name: "t04", Version: "2.0.0", Deps: []string{"absent"}}, // blocked
	}
	installed := []InstalledRef{{Name: "t02", Version: "1.0.0"}}

	plan := PlanBatch(desired, installed, "1.0", 2)
	if plan.Dispatch == nil || plan.Batches == nil || plan.Items == nil ||
		plan.Skipped == nil || plan.Blocked == nil {
		t.Fatal("BatchPlan 各切片均不得为 nil")
	}
	if names := namesOf(plan.Dispatch); !reflect.DeepEqual(names, []string{"t01", "t03", "t05"}) {
		t.Fatalf("dispatch 应排除 skip/blocked 且按 Name 升序：%v", names)
	}
	if len(plan.Skipped) != 1 || normalizeToolKey(plan.Skipped[0].Artifact.Name) != "t02" {
		t.Fatalf("skipped 分类错误：%+v", plan.Skipped)
	}
	if len(plan.Blocked) != 1 || normalizeToolKey(plan.Blocked[0].Artifact.Name) != "t04" {
		t.Fatalf("blocked 分类错误：%+v", plan.Blocked)
	}
	// 分批：2 + 1，每批内部仍升序
	if len(plan.Batches) != 2 {
		t.Fatalf("batchSize=2 且 3 个待下发项应切 2 批，实际 %d 批", len(plan.Batches))
	}
	if names := namesOf(plan.Batches[0]); !reflect.DeepEqual(names, []string{"t01", "t03"}) {
		t.Fatalf("第 1 批顺序错：%v", names)
	}
	if names := namesOf(plan.Batches[1]); !reflect.DeepEqual(names, []string{"t05"}) {
		t.Fatalf("第 2 批顺序错：%v", names)
	}

	// batchSize<=0 → 单批
	single := PlanBatch(desired, installed, "1.0", 0)
	if len(single.Batches) != 1 || len(single.Batches[0]) != 3 {
		t.Fatalf("batchSize<=0 应单批全量，实际 %d 批", len(single.Batches))
	}

	// 全部 skip → Dispatch 为空切片（非 nil）、Batches 为空切片（非 nil）
	allSkip := PlanBatch(
		[]ArtifactRef{{Name: "z", Version: "1.0.0"}},
		[]InstalledRef{{Name: "z", Version: "1.0.0"}},
		"", 5,
	)
	if len(allSkip.Dispatch) != 0 || allSkip.Dispatch == nil {
		t.Fatal("无待下发项时 Dispatch 应为空非 nil 切片")
	}
	if allSkip.Batches == nil || len(allSkip.Batches) != 0 {
		t.Fatal("无待下发项时 Batches 应为空非 nil 切片")
	}

	// 乱序输入 → 同一批次的切分结果完全一致
	pA := PlanBatch(desired, installed, "1.0", 2)
	reversed := []ArtifactRef{desired[4], desired[3], desired[2], desired[1], desired[0]}
	pB := PlanBatch(reversed, installed, "1.0", 2)
	if !reflect.DeepEqual(pA, pB) {
		t.Fatal("乱序输入的批量计划应完全一致")
	}
}

// ⑤ 卸载 → 目标全量清单 + 被卸项旧版本；未装项进 Missing。
func TestPlanUninstallFullTarget(t *testing.T) {
	installed := []InstalledRef{
		{Name: "tool:keep-a", Version: "1.0.0"},
		{Name: "drop-b", Version: "0.9.0"},
		{Name: "keep-c", Version: "2.0.0"},
		{Name: "tool:drop-d", Version: "3.3.3"},
	}
	plan := PlanUninstall(installed, []string{"drop-b", "tool:drop-d", "not-installed"})

	if plan.Target == nil || plan.Removed == nil || plan.Missing == nil {
		t.Fatal("UninstallPlan 各切片均不得为 nil")
	}
	// 目标全量（回执必须全量，不能报增量）
	if names := installedNames(plan.Target); !reflect.DeepEqual(names, []string{"keep-a", "keep-c"}) {
		t.Fatalf("目标全量清单错：%v", names)
	}
	if plan.Target[0].Version != "1.0.0" || plan.Target[1].Version != "2.0.0" {
		t.Fatalf("目标清单必须保留未卸项的版本：%+v", plan.Target)
	}
	// 被卸项保留旧版本（供上层落盘 previous_version 以支持回滚）
	if len(plan.Removed) != 2 {
		t.Fatalf("应卸掉 2 项，实际 %d：%+v", len(plan.Removed), plan.Removed)
	}
	removed := map[string]string{}
	for _, r := range plan.Removed {
		removed[normalizeToolKey(r.Name)] = r.PreviousVersion
	}
	if removed["drop-b"] != "0.9.0" || removed["drop-d"] != "3.3.3" {
		t.Fatalf("被卸项旧版本丢失：%v", removed)
	}
	// 未装项幂等进 Missing
	if !reflect.DeepEqual(plan.Missing, []string{"not-installed"}) {
		t.Fatalf("Missing 错：%v", plan.Missing)
	}

	// 去重 + 乱序稳定
	dup := []InstalledRef{
		{Name: "x", Version: "1.0.0"},
		{Name: "tool:x", Version: "1.5.0"},
		{Name: "y", Version: "2.0.0"},
	}
	planD := PlanUninstall(dup, []string{"y", "tool:y"})
	if names := installedNames(planD.Target); !reflect.DeepEqual(names, []string{"x"}) {
		t.Fatalf("同名多条应去重，实际 %v", names)
	}
	if planD.Target[0].Version != "1.5.0" {
		t.Fatalf("同名多条应取最高版本，实际 %s", planD.Target[0].Version)
	}
	if len(planD.Removed) != 1 {
		t.Fatalf("重复卸载项应只记一次，实际 %+v", planD.Removed)
	}

	// 空入参：返回空非 nil
	empty := PlanUninstall(nil, nil)
	if empty.Target == nil || empty.Removed == nil || empty.Missing == nil {
		t.Fatal("空入参也应返回非 nil 切片")
	}
}

// 能力行 → 已装投影：只挑 plugin: 项、剥前缀、保留版本；协议能力不得混入。
func TestInstalledRefsFromCapabilities(t *testing.T) {
	caps := []model.Capability{
		{Name: "fs.list", Version: "1"},
		{Name: "plugin:tool:read_file", Version: "1.2.0"},
		{Name: "plugin:mcp:search", Version: ""},
		{Name: "plugin:skill:writer", Version: "0.1"},
	}
	got := InstalledRefsFromCapabilities(caps)
	if len(got) != 3 {
		t.Fatalf("应只挑出 3 个 plugin: 项，实际 %d：%+v", len(got), got)
	}
	if got[0].Name != "tool:read_file" || got[0].Version != "1.2.0" {
		t.Fatalf("前缀剥离或版本保留错：%+v", got[0])
	}
	// 协议能力 `fs.list` 与工具 `fs_list` 零交集（安全红线）
	plan := PlanInstall([]ArtifactRef{{Name: "fs_list", Version: "1.0.0"}}, got, "")
	if plan[0].Action != ActionInstall {
		t.Fatalf("协议能力不得被误判为已装工具，实际 %s", plan[0].Action)
	}
	// 空入参不返回 nil
	if empty := InstalledRefsFromCapabilities(nil); empty == nil {
		t.Fatal("空能力清单也应返回非 nil 切片")
	}
}

// 制品表行 → 计划入参的唯一映射点（纯函数，不查库）。
func TestArtifactRefsFromModels(t *testing.T) {
	rows := []model.Artifact{
		{Kind: "tool", Name: "read_file", Version: "1.4.0", ContentHash: "sha256:aa",
			Deps: []string{"tool:fs"}, MinHostVersion: "1.2.0"},
	}
	refs := ArtifactRefsFromModels(rows)
	if len(refs) != 1 {
		t.Fatalf("应映射 1 项，实际 %d", len(refs))
	}
	want := ArtifactRef{
		Name: "read_file", Version: "1.4.0", ContentHash: "sha256:aa",
		Deps: []string{"tool:fs"}, MinHostVersion: "1.2.0",
	}
	if !reflect.DeepEqual(refs[0], want) {
		t.Fatalf("映射字段错：%+v", refs[0])
	}
	// 映射结果可直接喂给 PlanInstall（同一批表的行 → 差量计划）
	plan := PlanInstall(refs, []InstalledRef{
		{Name: "read_file", Version: "1.3.0"},
		{Name: "tool:fs", Version: "1.0.0"}, // 满足 deps
	}, "2.0.0")
	if plan[0].Action != ActionUpgrade {
		t.Fatalf("1.3.0 → 1.4.0 应为 upgrade，实际 %s（reason=%s）",
			plan[0].Action, plan[0].Reason)
	}
	if empty := ArtifactRefsFromModels(nil); empty == nil {
		t.Fatal("空入参也应返回非 nil 切片")
	}
}

// 动作 → device_artifacts.state 语义映射。
func TestInstallActionDeviceState(t *testing.T) {
	cases := map[InstallAction]string{
		ActionInstall: "queued",
		ActionUpgrade: "queued",
		ActionSkip:    "installed",
		ActionBlocked: "blocked",
	}
	for act, want := range cases {
		if got := act.DeviceState(); got != want {
			t.Fatalf("%s.DeviceState() = %q，应为 %q", act, got, want)
		}
	}
	if ActionInstall.NeedsDispatch() != true || ActionUpgrade.NeedsDispatch() != true ||
		ActionSkip.NeedsDispatch() != false || ActionBlocked.NeedsDispatch() != false {
		t.Fatal("NeedsDispatch 判据错")
	}
}

// contains 简易子串判定（避免为一个断言引入 strings 之外的依赖）。
func contains(s, sub string) bool {
	if sub == "" {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
