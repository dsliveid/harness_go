package service

import (
	"testing"

	"harness-go/internal/agent"
	"harness-go/internal/model"
	"harness-go/internal/prompt"
)

// ============ 移动端工具策略：能力驱动（P0 改造） ============
//
// 改造要点：判定依据从「工作空间 kind」换成「端侧真实申报的工具清单」。
//
// 🚨 本文件是 mobile_policy_test.go 的**扩展而非替换**：
//   - mobile_policy_test.go 原有的「未申报工具 → None」用例**逐字保留**，
//     它是这次改造的零回归护栏（未上报工具时行为必须与 2026-11 收紧口径完全一致）；
//   - 本文件负责新增「申报了工具 → readonly」的正向路径，以及三条安全边界。
//
// 为什么这两类用例必须同时存在：只测未申报 = 没测到新功能；只测已申报 =
// 会漏掉「改造把零工具兜底改坏了」的回归。

// reportTools 为设备写入工具能力清单（走真实 capabilities 表，不桩替）。
//
// 端侧上报的能力名口径是 `plugin:tool:<name>`（与桌面端 capabilities.rs:137
// installed_tools_of 同构，服务端解析点见 device_service.go:486-498）。
func (e *policyEnv) reportTools(t *testing.T, deviceID string, tools []string) {
	t.Helper()
	caps := make([]model.Capability, 0, len(tools))
	for _, name := range tools {
		caps = append(caps, model.Capability{Name: "plugin:tool:" + name, Version: "1.0.0"})
	}
	if err := e.main.Capabilities().Replace(e.ctx, deviceID, caps); err != nil {
		t.Fatalf("写入工具能力清单失败: %v", err)
	}
}

// reportCaps 写入任意能力项（用于验证非工具命名空间不得触发放行）。
func (e *policyEnv) reportCaps(t *testing.T, deviceID string, names []string) {
	t.Helper()
	caps := make([]model.Capability, 0, len(names))
	for _, name := range names {
		caps = append(caps, model.Capability{Name: name, Version: "1.0.0"})
	}
	if err := e.main.Capabilities().Replace(e.ctx, deviceID, caps); err != nil {
		t.Fatalf("写入能力清单失败: %v", err)
	}
}

// ① 正向：移动端申报了 1 个工具 → readonly，且不带拒绝文案。
//
// 这是本次改造的核心收益：有工具可执行时，才允许 UI 说「可以只读」。
func TestMobileWorkspaceWithReportedToolIsReadonly(t *testing.T) {
	env := newPolicyEnv(t)
	env.addDevice(t, "dev-phone", model.DeviceKindMobile)
	env.addWorkspace(t, "ws-phone", model.WorkspaceKindMobile, "dev-phone")
	env.hub.online["dev-phone"] = true
	env.reportTools(t, "dev-phone", []string{"device_info"})

	p, reason := env.policy(t, "ws-phone")
	if p != agent.ToolPolicyReadonly {
		t.Fatalf("申报了工具的移动端应为 readonly，得到 %s（reason=%q）", p, reason)
	}
	if reason != "" {
		t.Fatalf("readonly 不应带拒绝文案（否则前端会误显示为降级），得到 %q", reason)
	}
}

// ② 正向：视图层（WorkspaceView）与 RunService 裁决必须**同源**。
//
// 🚨 这条用例防的是「只改了一处组装代码」——workspace_service.go:view 与
// run_service.go:resolveToolPolicy 是两套独立组装，历史上正是这种错位造成
// 「下拉显示可只读、实际零工具」。改造后两者都调用 mobileToolPolicyOf，
// 本用例把「两边结论必须相等」钉死为契约。
func TestMobilePolicyViewAndRunServiceAgree(t *testing.T) {
	env := newPolicyEnv(t)
	env.addDevice(t, "dev-phone", model.DeviceKindMobile)
	env.addWorkspace(t, "ws-phone", model.WorkspaceKindMobile, "dev-phone")
	env.hub.online["dev-phone"] = true
	env.reportTools(t, "dev-phone", []string{"device_info"})

	// RunService 侧结论。
	p, runReason := env.policy(t, "ws-phone")
	if p != agent.ToolPolicyReadonly {
		t.Fatalf("RunService 侧应为 readonly，得到 %s（reason=%q）", p, runReason)
	}

	// 视图侧结论（同一份数据、同一份清单）。
	viewSvc := NewWorkspaceService(env.main, env.hub)
	ws, err := env.main.Workspaces().Get(env.ctx, "ws-phone")
	if err != nil {
		t.Fatalf("读取工作空间失败: %v", err)
	}
	v := viewSvc.view(env.ctx, *ws)
	if v.ToolPolicy != string(p) {
		t.Fatalf("视图与 RunService 策略漂移：视图 %q，RunService %q", v.ToolPolicy, p)
	}
	if v.PolicyReason != runReason {
		t.Fatalf("视图与 RunService 文案漂移：视图 %q，RunService %q", v.PolicyReason, runReason)
	}
}

// ③ 反向：申报了工具的移动端**离线**时仍为零工具。
//
// 安全红线：不能因为「清单非空」就绕过在线判定——离线时没有任何执行宿主，
// 放行只会让用户看到「可以只读」而每次调用都超时。
func TestMobileWithToolsButOfflineIsNone(t *testing.T) {
	env := newPolicyEnv(t)
	env.addDevice(t, "dev-phone", model.DeviceKindMobile)
	env.addWorkspace(t, "ws-phone", model.WorkspaceKindMobile, "dev-phone")
	env.hub.online["dev-phone"] = false // 离线
	env.reportTools(t, "dev-phone", []string{"device_info"})

	p, reason := env.policy(t, "ws-phone")
	if p != agent.ToolPolicyNone {
		t.Fatalf("离线移动端即使申报了工具也应为 none，得到 %s", p)
	}
	// 离线文案必须诚实指向「离线」，不得复用「移动端不提供工具」的旧文案，
	// 否则用户会以为这台设备永远用不了工具。
	if reason != policyReasonOffline {
		t.Fatalf("文案应为离线口径 %q，得到 %q", policyReasonOffline, reason)
	}
}

// ④ 反向：MCP / Skill / 协议能力不算「可执行工具」，不得触发 readonly。
//
// 边界依据：installedToolCountFromCaps 只认 `plugin:tool:<name>`。
// 若把 MCP/Skill 也算进来，只装了 MCP Server 的移动端会拿到 readonly，
// 但实际仍调不动任何工具 —— 正是 2026-11 被收紧的那种坏体验。
func TestMobileNonToolCapabilitiesDoNotUnlock(t *testing.T) {
	env := newPolicyEnv(t)
	env.addDevice(t, "dev-phone", model.DeviceKindMobile)
	env.addWorkspace(t, "ws-phone", model.WorkspaceKindMobile, "dev-phone")
	env.hub.online["dev-phone"] = true
	env.reportCaps(t, "dev-phone", []string{
		"network", "device", "workspace.list",
		"plugin:mcp:github", "plugin:skill:review",
	})

	p, reason := env.policy(t, "ws-phone")
	if p != agent.ToolPolicyNone {
		t.Fatalf("仅有非工具类能力时应保持 none，得到 %s（reason=%q）", p, reason)
	}
	if reason != policyReasonMobile {
		t.Fatalf("文案应为 %q，得到 %q", policyReasonMobile, reason)
	}
}

// ⑤ 安全红线：readonly 策略下 write / command / danger 一律不可用。
//
// 这条把「放开 readonly ≠ 放开写」钉死为契约。改造只放宽了「是否给 readonly」，
// 从未放宽 Allows 的风险级门槛。
func TestMobileReadonlyNeverAllowsWriteOrCommand(t *testing.T) {
	env := newPolicyEnv(t)
	env.addDevice(t, "dev-phone", model.DeviceKindMobile)
	env.addWorkspace(t, "ws-phone", model.WorkspaceKindMobile, "dev-phone")
	env.hub.online["dev-phone"] = true
	env.reportTools(t, "dev-phone", []string{"device_info"})

	p, _ := env.policy(t, "ws-phone")
	if p != agent.ToolPolicyReadonly {
		t.Fatalf("前置条件不成立：应为 readonly，得到 %s", p)
	}
	if !p.Allows(model.RiskReadonly) {
		t.Fatal("readonly 策略必须放行 readonly 级工具，否则移动端等于零工具")
	}
	for _, risk := range []model.Risk{model.RiskWrite, model.RiskCommand, model.RiskDanger} {
		if p.Allows(risk) {
			t.Fatalf("移动端 readonly 必须拦下 %s 级工具（放开 readonly ≠ 放开写）", risk)
		}
	}
}

// ⑦ 注入闸门：移动端 readonly 时，注入阶段必须真的**保留** readonly 工具。
//
// 🚨 这条补的是计划里的关键隐患：filterTools 对 policy != none 且 catalog == nil
// 的情形**不过滤（全保留）**，看似安全；但一旦装配了真实 catalog，风险级未知的工具
// 被保守保留、已知非 readonly 的被剔除。若此处语义被改坏（例如 readonly 也走
// 「全部剔除」），移动端就会出现「策略说可只读、模型却看不到任何工具」的错位。
// 本用例用假 catalog 把两端都钉住。
func TestMobileReadonlyFilterToolsKeepsReadonlyDropsWrite(t *testing.T) {
	catalog := mobileTestCatalog{
		"device_info": model.RiskReadonly, // readonly 级 → 必须保留
		"write_file":  model.RiskWrite,    // write 级 → 必须剔除
		"run_command": model.RiskCommand,  // command 级 → 必须剔除
	}
	svc := NewRunService(RunServiceOptions{Catalog: catalog})

	refs := []prompt.ToolRef{
		{Name: "device_info"}, {Name: "write_file"}, {Name: "run_command"},
	}

	// readonly：只留 device_info。
	got := svc.filterTools(refs, agent.ToolPolicyReadonly)
	if len(got) != 1 || got[0].Name != "device_info" {
		t.Fatalf("readonly 注入应只剩 device_info，得到 %+v", got)
	}

	// none：一个不留（绝对语义，与 catalog 无关）。
	if got := svc.filterTools(refs, agent.ToolPolicyNone); len(got) != 0 {
		t.Fatalf("none 注入必须全清空，得到 %+v", got)
	}
}

// ⑧ catalog 为 nil（未装配风险目录）时的保守行为必须保持原样：
// readonly 与 none 的差异依然成立 —— none 全清空，readonly 全保留。
//
// 这是 filterTools 注释里写明的既有契约（run_service.go:424-429），
// 本次改造不得改变它，否则会影响所有非移动端空间。
func TestFilterToolsNilCatalogContract(t *testing.T) {
	svc := NewRunService(RunServiceOptions{})
	refs := []prompt.ToolRef{{Name: "a"}, {Name: "b"}}

	if got := svc.filterTools(refs, agent.ToolPolicyNone); len(got) != 0 {
		t.Fatalf("nil catalog 下 none 仍须全清空，得到 %+v", got)
	}
	if got := svc.filterTools(refs, agent.ToolPolicyReadonly); len(got) != len(refs) {
		t.Fatalf("nil catalog 下 readonly 应保守全保留，得到 %d 条", len(got))
	}
}

// mobileTestCatalog 风险级桩（与 agent.ToolCatalog 同签名）。
type mobileTestCatalog map[string]model.Risk

func (c mobileTestCatalog) Risk(name string) (model.Risk, bool) {
	r, ok := c[name]
	return r, ok
}

// ⑥ 纯函数边界：空名 `plugin:tool:` 不计入，避免「形状像工具但实际无名」蒙过闸门。
func TestInstalledToolCountFromCaps(t *testing.T) {
	cases := []struct {
		name string
		caps []model.Capability
		want int
	}{
		{"空清单", nil, 0},
		{"单个工具", []model.Capability{{Name: "plugin:tool:read_file"}}, 1},
		{"两个工具", []model.Capability{
			{Name: "plugin:tool:a"}, {Name: "plugin:tool:b"},
		}, 2},
		{"非工具命名空间", []model.Capability{
			{Name: "plugin:mcp:x"}, {Name: "plugin:skill:y"}, {Name: "network"},
		}, 0},
		{"空工具名不计入", []model.Capability{{Name: "plugin:tool:"}}, 0},
		{"空工具名与真工具混合", []model.Capability{
			{Name: "plugin:tool:"}, {Name: "plugin:tool:real"},
		}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := installedToolCountFromCaps(c.caps); got != c.want {
				t.Fatalf("期望 %d，得到 %d", c.want, got)
			}
		})
	}
}
