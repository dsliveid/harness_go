package service

import (
	"context"
	"strings"
	"testing"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
)

// Annotate 的判定语义：它只在**已确定设备**时被调用（handler 在 deviceID 为空时
// 已分流为「纯目录」），因此每条结果都必须带 ActionKnown=true，且结论由 PlanInstall 给出。
// 特别钉死一个易错点：设备已装清单为空 + 制品声明了 Deps → 结论是 blocked（依赖未满足），
// 不是 install —— 否则会把「端上根本没有 fs 能力」的包推下去，安装必然失败。
func TestAnnotateEmptyInstalledWithDepsIsBlocked(t *testing.T) {
	items := []model.Artifact{
		{ID: "a", Kind: "package", Name: "needsfs", Version: "1.0.0", Deps: []string{"fs"}},
		{ID: "b", Kind: "package", Name: "nodeps", Version: "1.0.0"},
	}
	out := Annotate(items, nil, "")
	byName := map[string]ArtifactDelivery{}
	for _, d := range out {
		byName[d.Name] = d
		if !d.ActionKnown {
			t.Fatalf("Annotate 只用于已确定设备的场景，ActionKnown 必须为 true: %+v", d)
		}
	}
	if byName["needsfs"].Action != string(ActionBlocked) || byName["needsfs"].Reason == "" {
		t.Fatalf("依赖未满足应 blocked 且带 reason，实际 %+v", byName["needsfs"])
	}
	if byName["nodeps"].Action != string(ActionInstall) {
		t.Fatalf("无依赖且未装应 install，实际 %q", byName["nodeps"].Action)
	}
}

// Annotate 对空目录输入返回空非 nil 切片（调用方常直接 range / 序列化成 []）。
func TestAnnotateEmptyInput(t *testing.T) {
	out := Annotate(nil, nil, "")
	if out == nil || len(out) != 0 {
		t.Fatalf("应返回空非 nil 切片，实际 %#v", out)
	}
}

// Annotate：差量口径完全委托 PlanInstall（install / upgrade / skip / blocked 四档）。
func TestAnnotateDelegatesToPlanInstall(t *testing.T) {
	items := []model.Artifact{
		// 未装 → install
		{Kind: "package", Name: "fresh", Version: "1.0.0"},
		// 已装 1.0.0、目录 1.1.0 → upgrade
		{Kind: "package", Name: "older", Version: "1.1.0"},
		// 已装即最新 → skip
		{Kind: "package", Name: "same", Version: "2.0.0"},
		// 宿主版本过低 → blocked
		{Kind: "package", Name: "future", Version: "1.0.0", MinHostVersion: "9.0.0"},
	}
	installed := []InstalledRef{
		{Name: "tool:older", Version: "1.0.0"},
		{Name: "same", Version: "2.0.0"},
	}
	out := Annotate(items, installed, "1.0.0")
	byName := map[string]ArtifactDelivery{}
	for _, d := range out {
		byName[d.Name] = d
	}
	if byName["fresh"].Action != string(ActionInstall) {
		t.Fatalf("fresh 应为 install，实际 %q", byName["fresh"].Action)
	}
	if byName["older"].Action != string(ActionUpgrade) {
		t.Fatalf("older 应为 upgrade，实际 %q", byName["older"].Action)
	}
	if byName["same"].Action != string(ActionSkip) {
		t.Fatalf("same 应为 skip，实际 %q", byName["same"].Action)
	}
	if byName["future"].Action != string(ActionBlocked) || byName["future"].Reason == "" {
		t.Fatalf("future 应为 blocked 且带 reason，实际 %+v", byName["future"])
	}
	for _, d := range out {
		if !d.ActionKnown {
			t.Fatalf("做过判定时 ActionKnown 必须为 true: %+v", d)
		}
	}
}

// Annotate：同名多版本只输出最高版本一行（避免「1.0 说 install、1.1 说 skip」矛盾）。
func TestAnnotateCollapsesMultipleVersionsToLatest(t *testing.T) {
	items := []model.Artifact{
		{Kind: "package", Name: "multi", Version: "1.9.0"},
		{Kind: "package", Name: "multi", Version: "1.10.0"},
		{Kind: "package", Name: "other", Version: "1.0.0"},
	}
	out := Annotate(items, nil, "")
	if len(out) != 2 {
		t.Fatalf("同名多版本应收敛为 1 行 + other 1 行 = 2，实际 %d: %+v", len(out), out)
	}
	var got string
	for _, d := range out {
		if d.Name == "multi" {
			got = d.Version
		}
	}
	if got != "1.10.0" {
		t.Fatalf("应收敛到最高版本 1.10.0（语义化而非字典序），实际 %q", got)
	}
}

// InstalledRefsFromCapabilities 是 artifact_plan 的既有投影，Annotate 依赖它；
// 这里只钉死「协议能力不得混入工具投影」这条红线（复用既有实现，不新增规则）。
func TestInstalledRefsFromCapabilitiesIgnoresProtocolCaps(t *testing.T) {
	caps := []model.Capability{
		{Name: "workspace.list", Version: "1"},
		{Name: "plugin:tool:readfile", Version: "1.0.0"},
	}
	got := InstalledRefsFromCapabilities(caps)
	if len(got) != 1 || got[0].Name != "tool:readfile" || got[0].Version != "1.0.0" {
		t.Fatalf("应只投影 plugin: 项，实际 %+v", got)
	}
}

// ============ Register 入口守卫（R2，P0 事故的直接教训） ============
//
// 背景：端侧 parse_risk("") 返回 BadManifest，一条空 risk 就会让整批安装 0 成功；
// 空 signature 则必然 MissingSignature。守卫必须落在 Register 这个唯一入口上，
// 而不是只落在 ArtifactRegistry.registerOne 一条路径上，否则将来新增登记来源
// （人工导入 / 扩展市场）会把已修好的 P0 重新打开。

// 缺 risk → 拒绝登记，错误信息必须点明 risk，且**不得落库**。
func TestRegisterRejectsEmptyRisk(t *testing.T) {
	env := newArtifactRegistryEnvNoScan(t)
	ctx := context.Background()

	err := env.catalog.Register(ctx, &model.Artifact{
		ID:        "package:norisk@1.0.0",
		Kind:      "package",
		Name:      "norisk",
		Version:   "1.0.0",
		Signature: "ed25519:deadbeef",
	})
	if err == nil {
		t.Fatal("缺 risk 必须拒绝登记，实际返回 nil")
	}
	if code := apperr.From(err); code.Code != apperr.CodeInvalidArgument {
		t.Fatalf("缺 risk 应返回 invalid_argument，实际 %q（%v）", code.Code, err)
	}
	if !strings.Contains(err.Error(), "risk") {
		t.Fatalf("错误信息应点明缺失字段 risk，实际 %q", err.Error())
	}
	// 关键：拒绝必须发生在落库之前，不能留下一条「列表里能看到但装不上」的行。
	if _, getErr := env.main.Artifacts().Get(ctx, "package:norisk@1.0.0"); getErr == nil {
		t.Fatal("被拒绝的制品不得落库，实际查到了记录")
	}
}

// 缺 signature → 拒绝登记，错误信息必须点明 signature，且不得落库。
func TestRegisterRejectsEmptySignature(t *testing.T) {
	env := newArtifactRegistryEnvNoScan(t)
	ctx := context.Background()

	err := env.catalog.Register(ctx, &model.Artifact{
		ID:      "package:nosig@1.0.0",
		Kind:    "package",
		Name:    "nosig",
		Version: "1.0.0",
		Risk:    model.RiskReadonly,
	})
	if err == nil {
		t.Fatal("缺 signature 必须拒绝登记，实际返回 nil")
	}
	if code := apperr.From(err); code.Code != apperr.CodeInvalidArgument {
		t.Fatalf("缺 signature 应返回 invalid_argument，实际 %q（%v）", code.Code, err)
	}
	if !strings.Contains(err.Error(), "signature") {
		t.Fatalf("错误信息应点明缺失字段 signature，实际 %q", err.Error())
	}
	if _, getErr := env.main.Artifacts().Get(ctx, "package:nosig@1.0.0"); getErr == nil {
		t.Fatal("被拒绝的制品不得落库，实际查到了记录")
	}
}

// risk 与 signature 齐全 → 正常登记成功（**回归保护**：守卫不得误拒合法登记）。
func TestRegisterAcceptsCompleteArtifact(t *testing.T) {
	env := newArtifactRegistryEnvNoScan(t)
	ctx := context.Background()

	a := &model.Artifact{
		ID:      "package:complete@1.0.0",
		Kind:    "package",
		Name:    "complete",
		Version: "1.0.0",
		Risk:    model.RiskReadonly,
		// 签名内容本层不验真伪（那是端侧与 market 的职责），只要求非空。
		Signature: "ed25519:0123456789abcdef",
	}
	if err := env.catalog.Register(ctx, a); err != nil {
		t.Fatalf("元数据齐全应登记成功，实际 %v", err)
	}
	got, err := env.main.Artifacts().Get(ctx, a.ID)
	if err != nil {
		t.Fatalf("登记后应能查到制品，实际 %v", err)
	}
	if got.Risk != model.RiskReadonly || got.Signature == "" {
		t.Fatalf("落库的 risk/signature 应保持非空，实际 risk=%q signature=%q", got.Risk, got.Signature)
	}
}
