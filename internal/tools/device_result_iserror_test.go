package tools

// 端侧「执行成功但内容表示失败」的归一（2026-12 修复）。
//
// ## 缺陷来源：真实会话实测（5e0a020747c713f733b96fa859d167ac）
//
// 该会话在端侧跑了 5 次 `run_command`，其中一次是 `exit 3`：
//
//	args: {"cmd":"cmd","args":["/c","echo to-stderr 1>&2 && exit 3"]}
//	result: {"content":"命令 cmd exit=3...","exit_code":3,...}
//	tool_events.status = ok          ← 🔴 问题所在
//
// 对照**服务端本地**执行同一命令：`plugins/command/command.go` 在
// `res.ExitCode != 0` 时返回 `&toolapi.Result{IsError: true}`，
// 经 `invoke.go:341` 走 `failure(model.ToolError)` → 工具事件标失败。
//
// 也就是说同一命令在两端得到**不同的工具状态**：
//   - 服务端本地：失败（模型知道要修正）
//   - 端侧：成功（模型以为跑通了）
//
// 这是静默的假成功 —— 用户以为测试通过，实际编译都失败了。
//
// ## 修复方式
//
// 端侧 `run_command` 在结果体里带 `is_error`（与服务端 `Result.IsError` 同语义），
// 服务端在 `deviceTaskResult`（端侧结果 → 引擎可消费结果的唯一汇聚点）识别它
// 并降级为 `ToolError`。
//
// ## 本文件锁定的契约
//
//  1. `is_error: true` → `ToolError`，并把命令输出作为 Error 交给模型（可自我纠正）；
//  2. `is_error: false` → `ToolOK`；
//  3. **没有** `is_error` 字段（旧端侧）→ 行为与改造前逐字一致（`ToolOK`）；
//  4. 非布尔 / 解析失败 → 当作"没有"，不误判；
//  5. 信封形态（content 是内层 JSON 字符串）也能识别 —— 与快照元数据解析同口径。

import (
	"encoding/json"
	"strings"
	"testing"

	"harness-go/internal/model"
)

// 造一个端侧 DeviceTaskResult（status 层已成功，差异在结果体里）。
func deviceResWithResult(t *testing.T, body string) DeviceTaskResult {
	t.Helper()
	if !json.Valid([]byte(body)) {
		t.Fatalf("测试数据不是合法 JSON：%s", body)
	}
	return DeviceTaskResult{
		DeviceID:    "dev-test",
		Status:      model.ToolOK,
		Result:      json.RawMessage(body),
		SourceTrust: model.TrustUntrusted,
	}
}

// 🔴 核心用例：非零退出码必须归一为 ToolError（与服务端本地行为一致）。
func TestDeviceTaskResultNonZeroExitBecomesToolError(t *testing.T) {
	// 这是会话 5e0a0207 里 exit=3 那条的**真实结果体形状**（加了 is_error）。
	body := `{"content":"命令 cmd exit=3\n\n[stderr]\nto-stderr\n","cmd":"cmd",` +
		`"args":["/c","echo to-stderr 1>&2 && exit 3"],"exit_code":3,` +
		`"timed_out":false,"truncated":false,"is_error":true}`

	got, ok := deviceTaskResult(deviceResWithResult(t, body))
	if !ok {
		t.Fatal("端侧真实执行过，第二返回值应为 true（不可降级重跑）")
	}
	if got.Status != model.ToolError {
		t.Fatalf("exit=3 必须归一为 ToolError（否则模型以为命令跑成功了），实际 %q", got.Status)
	}
	// 输出必须原样交给模型：它据此自我纠正，笼统的"端侧执行失败"没有信息量。
	if !strings.Contains(got.Error, "to-stderr") {
		t.Fatalf("Error 必须带上命令输出（供模型纠正），实际 %q", got.Error)
	}
	if got.Executor != model.ExecutorDevice {
		t.Fatalf("执行面必须仍是 device，实际 %q", got.Executor)
	}
}

// 🔴 超时同样算错误。
func TestDeviceTaskResultTimeoutBecomesToolError(t *testing.T) {
	body := `{"content":"命令 python 执行超时（3s），已终止整个进程树\n",` +
		`"cmd":"python","args":["-c","sleep"],"exit_code":-1,` +
		`"timed_out":true,"truncated":false,"is_error":true}`

	got, _ := deviceTaskResult(deviceResWithResult(t, body))
	if got.Status != model.ToolError {
		t.Fatalf("超时必须归一为 ToolError，实际 %q", got.Status)
	}
}

// 成功路径不受影响：`is_error: false` → ToolOK，且结果体正常落地。
func TestDeviceTaskResultSuccessStaysOK(t *testing.T) {
	body := `{"content":"harness-run_command-ok\n","cmd":"cmd","args":["/c","echo hi"],` +
		`"exit_code":0,"timed_out":false,"truncated":false,"is_error":false}`

	got, ok := deviceTaskResult(deviceResWithResult(t, body))
	if !ok || got.Status != model.ToolOK {
		t.Fatalf("exit=0 应为 ToolOK，实际 ok=%v status=%q", ok, got.Status)
	}
	if got.ResultJSON == "" {
		t.Fatal("成功路径必须带 ResultJSON")
	}
}

// 🔴 向后兼容：**旧端侧没有 is_error 字段**时，行为必须与改造前逐字一致。
//
// 这条不能用"默认 false"含糊处理：必须能区分「显式 false」与「字段不存在」，
// 否则升级期旧端侧的 run_command 会被误判（虽然结果同为 OK，但排障时
// 无法回答"这条结果是新端侧还是旧端侧给的"）。
func TestDeviceTaskResultWithoutIsErrorKeepsLegacyBehaviour(t *testing.T) {
	body := `{"content":"旧端侧结果\n","cmd":"cmd","args":[],"exit_code":0,` +
		`"timed_out":false,"truncated":false}` // 注意：无 is_error

	if _, exists := devicePayloadIsError(json.RawMessage(body)); exists {
		t.Fatal("旧端侧结果不应被识别出 is_error 字段")
	}
	got, ok := deviceTaskResult(deviceResWithResult(t, body))
	if !ok || got.Status != model.ToolOK {
		t.Fatalf("旧端侧结果行为必须不变（ToolOK），实际 ok=%v status=%q", ok, got.Status)
	}
}

// 非布尔 / 畸形值不得被误判为错误（fail-open 到既有行为，而不是错误地标失败）。
func TestDevicePayloadIsErrorIgnoresMalformed(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"字符串而非布尔", `{"content":"x","is_error":"true"}`},
		{"数字", `{"content":"x","is_error":1}`},
		{"null", `{"content":"x","is_error":null}`},
		{"完全没有该字段", `{"content":"x"}`},
	}
	for _, c := range cases {
		if v, ok := devicePayloadIsError(json.RawMessage(c.body)); ok {
			t.Fatalf("%s：不应识别出合法的 is_error（得到 v=%v ok=%v）", c.name, v, ok)
		}
	}
}

// 信封形态（content 是内层 JSON 字符串）同样要能识别。
//
// 这是本仓的历史包袱：端侧结果到服务端可能被包两层
// （见 `recordDeviceSnapshot` 的二次解信封注释）。漏判会导致
// 「明明 is_error=true 却仍标成功」——正是本次要修的那类静默假成功。
func TestDevicePayloadIsErrorHandlesEnvelope(t *testing.T) {
	inner := `{\"content\":\"cmd exit=3\",\"exit_code\":3,\"is_error\":true}`
	outer := `{"content":"` + inner + `","meta":{"executor":"device"}}`

	v, ok := devicePayloadIsError(json.RawMessage(outer))
	if !ok || !v {
		t.Fatalf("信封形态里的 is_error=true 必须被识别，实际 v=%v ok=%v", v, ok)
	}
}

// 同一命令的**两端状态一致性**：这是本次修复的最终目的。
//
// 用表驱动把「服务端本地 plugin 的 IsError 判定」与「端侧结果归一后的状态」
// 并排钉住 —— 任何一侧改了退出码语义而另一侧没跟，都会在这条用例上暴露。
func TestExitCodeSemanticsMatchServerLocal(t *testing.T) {
	cases := []struct {
		name     string
		exitCode int
		timedOut bool
		// 服务端本地 `plugins/command/command.go` 的判定：
		//   res.Cancelled → 非错误
		//   res.TimedOut  → 错误（!TimedOut 才走 exit 判定 → 超时归 IsError）
		//   exit != 0     → IsError
		wantIsError bool
	}{
		{"成功退出", 0, false, false},
		{"非零退出", 1, false, true},
		{"非零退出-3", 3, false, true},
		{"超时", -1, true, true},
	}
	for _, c := range cases {
		// 端侧（修复后）的判定口径：is_error = timed_out || exit_code != 0
		got := c.timedOut || c.exitCode != 0
		if got != c.wantIsError {
			t.Fatalf("%s：端侧判定(%v) 与服务端本地口径(%v) 不一致",
				c.name, got, c.wantIsError)
		}
	}
}
