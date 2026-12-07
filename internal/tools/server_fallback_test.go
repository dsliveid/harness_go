package tools

import (
	"testing"

	"harness-go/pkg/toolapi"
)

// ============ canFallbackToServer 判据单测（D1 决策，2026-12） ============
//
// 这组用例钉死「哪些工具能在设备空间回落服务端」。每一条都对应一个真实风险，
// 不要为了让某个新工具通过而放宽断言——先判断该工具是否真的不碰端侧资源。

func TestFallbackAllowsServerToolWithoutProcessRequire(t *testing.T) {
	// 纯服务端状态类（plan/todo/memory/decision/growth/subagent/skill/sop）
	// 的实际形态：Executor=server（或未声明经 Normalized 补成 server），
	// requires 不含 process。
	cases := []toolapi.Spec{
		{Name: "create_plan", Executor: toolapi.ExecutorServer, Risk: toolapi.RiskWrite},
		{Name: "todo", Executor: toolapi.ExecutorServer, Risk: toolapi.RiskWrite},
		{Name: "record_memory", Executor: toolapi.ExecutorServer, Risk: toolapi.RiskWrite},
		// 未声明 executor → Normalized 补 server（spec.go:156-157）
		{Name: "decision_record", Risk: toolapi.RiskWrite},
		// requires 有 llm 但无 process：llm 是服务端能力，不构成回落障碍
		{Name: "spawn_subagent", Executor: toolapi.ExecutorServer, Requires: []string{"llm"}},
	}
	for _, spec := range cases {
		if !canFallbackToServer(spec) {
			t.Fatalf("%s 应可回落服务端（纯状态类），实际不可", spec.Name)
		}
	}
}

func TestFallbackAllowsUndeclaredExecutorAsServer(t *testing.T) {
	// 关键：绝大多数服务端工具**根本没写** executor 字段，
	// 靠 Spec.Normalized() 补成 server。判据必须能识别这种情况。
	spec := toolapi.Spec{Name: "some_new_tool"}
	if !canFallbackToServer(spec) {
		t.Fatal("未声明 executor 的工具经 Normalized 应为 server，可回落")
	}
}

func TestFallbackDeniesWhenRequiresProcess(t *testing.T) {
	// 🚨 硬边界：需要端侧子进程却声明为 server → 绝不回落。
	//    当前无此类工具（run_command 是 executor=any，不会进分支），
	//    但代码必须拦住未来新增。
	spec := toolapi.Spec{
		Name:     "needs_process",
		Executor: toolapi.ExecutorServer,
		Requires: []string{"process"},
	}
	if canFallbackToServer(spec) {
		t.Fatal("requires 含 process 的工具不得回落服务端（端侧才有进程）")
	}
}

func TestFallbackDeniesWhenAnyRequireIsProcess(t *testing.T) {
	// 混合 requires：只要含 process 就拒绝（不能被其它无害依赖掩盖）。
	spec := toolapi.Spec{
		Name:     "mixed",
		Executor: toolapi.ExecutorServer,
		Requires: []string{"llm", "process", "net"},
	}
	if canFallbackToServer(spec) {
		t.Fatal("requires 含 process 时应拒绝，无论其它依赖是什么")
	}
}

func TestFallbackDeniesDeviceAndAnyExecutors(t *testing.T) {
	// 🚨 声明了 device/any 的工具**必须**在端侧跑。
	//    回落到服务端等于「在错误的机器上执行」（L3 铁律的核心禁止项）。
	for _, ex := range []toolapi.Executor{toolapi.ExecutorDevice, toolapi.ExecutorAny} {
		spec := toolapi.Spec{Name: "fs_tool", Executor: ex}
		if canFallbackToServer(spec) {
			t.Fatalf("executor=%s 的工具不得回落服务端", ex)
		}
	}
}

func TestFallbackDeniesRealFsTools(t *testing.T) {
	// 真实 fs 族工具的形态：executor=any。它们进入不了回落分支，
	// 这条用例是「L3 铁律没被 D1 破坏」的直接证据。
	fsTools := []string{
		"list_dir", "read_file", "write_file", "edit_file",
		"glob", "grep", "file_outline",
	}
	for _, name := range fsTools {
		spec := toolapi.Spec{Name: name, Executor: toolapi.ExecutorAny}
		if canFallbackToServer(spec) {
			t.Fatalf("fs 族工具 %s（executor=any）绝不可回落服务端", name)
		}
	}
}

func TestFallbackAllowsRunCommandShapeOnlyBecauseItIsAny(t *testing.T) {
	// run_command 的真实形态：executor=any + requires=[process]。
	// 它不可回落**是因为 executor=any**（端侧执行），而不是因为 process。
	// 若未来有人把 run_command 改成 executor=server，则必须是「不可回落」——
	// 这条用例把这两种情况都钉死，防止改配置时静默破坏。
	asAny := toolapi.Spec{
		Name:     "run_command",
		Executor: toolapi.ExecutorAny,
		Requires: []string{"process"},
	}
	if canFallbackToServer(asAny) {
		t.Fatal("run_command(executor=any) 不该回落（它本就该在端侧跑）")
	}

	asServer := toolapi.Spec{
		Name:     "run_command",
		Executor: toolapi.ExecutorServer,
		Requires: []string{"process"},
	}
	if canFallbackToServer(asServer) {
		t.Fatal("若 run_command 被改成 server，因 requires 含 process 仍不可回落")
	}
}
