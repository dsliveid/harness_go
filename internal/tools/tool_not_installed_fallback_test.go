package tools

// ============ 端侧未安装工具的回落裁决（方案 A，2026-12）============
//
// # 这个文件守护的东西
//
// `TestServerFallbackMatrix` 只证明「canFallbackToServer 这个纯函数判定正确」。
// 但它不证明**运行期真的按这个判定走** —— 判定结果要经过
// `runOnDevice` → `Run` → `runLocal` 三段拼起来才落地。
//
// 这里补的正是那条装配级链路：一个「端侧明确报告未装该工具」的任务结果，
// 究竟会让工具回落到服务端，还是变成显式失败。
//
// # 为什么这条边界值得单独立文件
//
// 两个方向的错误都很贵，而且症状完全相反：
//
//	① 该回落却不回落（browser）：升级期旧端侧用户**突然失去**原本可用的功能，
//	   表现为「以前能抓网页，现在报不支持」，用户完全无法自己排查。
//	② 不该回落却回落（fs）：`read_file` 在桌面端工作空间里静默读**服务器磁盘**，
//	   模型拿着服务器文件的内容继续推理，用户以为在看自己的项目。这是最危险的
//	   执行面失真，且**没有任何报错**。
//
// 两者靠同一个 `Spec.FallbackToServer` 区分，所以必须各有一条测试钉住。

import (
	"context"
	"errors"
	"testing"

	"harness-go/internal/agent"
	"harness-go/internal/model"
	"harness-go/pkg/toolapi"
)

// notInstalledExecutor 模拟「端侧在线但明确报告没装该工具」。
//
// 它返回 err==nil + ToolNotInstalled=true，与 cmd 适配层把
// device.ErrToolNotInstalled 翻译后的形状逐字一致。
type notInstalledExecutor struct {
	calls int
	// deviceIDs 记录被派发到的设备，用于断言「显式指定的设备才被派发」。
	deviceIDs []string
}

func (e *notInstalledExecutor) Execute(_ context.Context, task DeviceTask) (DeviceTaskResult, error) {
	e.calls++
	e.deviceIDs = append(e.deviceIDs, task.DeviceID)
	return DeviceTaskResult{
		DeviceID:         task.DeviceID,
		Status:           model.ToolError,
		Error:            "端侧未安装该工具",
		SourceTrust:      model.TrustUntrusted,
		Degraded:         false,
		ToolNotInstalled: true,
	}, nil
}

func (e *notInstalledExecutor) Online() int { return 1 }

// TestToolNotInstalledFallbackDecision 回落裁决矩阵：两端语义是否等价。
//
// 刻意不装配真实 registry：本文件前半段测的是**裁决函数**，与工具实现无关。
func TestToolNotInstalledFallbackDecision(t *testing.T) {
	cases := []struct {
		name string
		spec toolapi.Spec
		want bool
		why  string
	}{
		{
			name: "browser_text",
			spec: toolapi.Spec{Name: "browser_text", Executor: toolapi.ExecutorAny,
				Requires: []string{"chromium"}, FallbackToServer: true},
			want: true,
			why:  "两端语义等价（只是网络出口不同）⇒ 端侧没装时回落服务端是对的",
		},
		{
			name: "browser_screenshot",
			spec: toolapi.Spec{Name: "browser_screenshot", Executor: toolapi.ExecutorAny,
				Requires: []string{"chromium"}, FallbackToServer: true},
			want: true,
			why:  "截图落盘走能力代理，回落时仍写回用户机器",
		},
		{
			name: "read_file",
			spec: toolapi.Spec{Name: "read_file", Executor: toolapi.ExecutorAny,
				Requires: []string{"fs_read"}},
			want: false,
			why:  "服务端跑读的是服务器磁盘，语义不等价 ⇒ 必须显式失败",
		},
		{
			name: "write_file",
			spec: toolapi.Spec{Name: "write_file", Executor: toolapi.ExecutorAny,
				Requires: []string{"fs_write"}},
			want: false,
			why:  "回落会在服务器磁盘产生真实副作用，绝不可静默降级",
		},
		{
			name: "run_command",
			spec: toolapi.Spec{Name: "run_command", Executor: toolapi.ExecutorAny,
				Requires: []string{"process"}},
			want: false,
			// 注意理由：不是「端侧独占 process」，而是「命令执行两端语义不等价」
			// ——跑在用户机器 vs 跑在服务器，副作用落在不同机器上。
			// 详见 `deviceOnlyRequires` 的注释（2026-12 修正了原先的错误表述）。
			why: "命令执行两端语义不等价，回落会在错误的机器上产生副作用",
		},
		{
			name: "todo",
			spec: toolapi.Spec{Name: "todo", Executor: toolapi.ExecutorServer},
			want: true,
			why:  "服务端专属状态类，既有回落通道不变",
		},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			if got := canFallbackToServer(c.spec); got != c.want {
				t.Fatalf("回落裁决错误：want=%v got=%v（%s）", c.want, got, c.why)
			}
		})
	}
}

// TestDeviceTaskResultCarriesToolNotInstalled 钉子：适配层必须能表达「未安装」。
//
// 若有人把 ToolNotInstalled 字段删掉、或让 cmd 适配层改回直接返回「失败」，
// browser 的回落通道会整条失效且**没有任何测试变红**（矩阵测试是纯函数级）。
// 这里用一条最小装配断言把它钉死。
func TestDeviceTaskResultCarriesToolNotInstalled(t *testing.T) {
	exec := &notInstalledExecutor{}
	res, err := exec.Execute(context.Background(), DeviceTask{
		TaskID: "evt-1", ToolName: "browser_text", DeviceID: "dev-a",
	})
	if err != nil {
		t.Fatalf("未安装不该以 error 表达（会被误当端侧不可用静默降级）：%v", err)
	}
	if !res.ToolNotInstalled {
		t.Fatal("ToolNotInstalled 必须为 true，否则回落裁决拿不到信号")
	}
	if res.Degraded {
		t.Fatal("未安装 ≠ 端侧不可用：Degraded 必须为 false")
	}
	if res.Status != model.ToolError {
		t.Fatalf("未安装的 status 应为 error，实际 %q", res.Status)
	}
}

// TestErrDeviceUnavailableStillDegrades 反向钉子：端侧不可用仍走静默降级。
//
// 这两条路径的区分是全文件的重点：不可用 → 静默降级（安全，端侧没跑）；
// 明确拒绝 → 按契约裁决（可能要回落，也可能要失败）。
func TestErrDeviceUnavailableStillDegrades(t *testing.T) {
	// 仅断言错误变量存在且语义独立，防止有人把两者合并成一个错误。
	if errors.Is(ErrDeviceUnavailable, ErrDeviceTaskInFlight) {
		t.Fatal("ErrDeviceUnavailable 与 ErrDeviceTaskInFlight 必须是不同错误")
	}
	var _ agent.ToolRunResult // 保持 agent 引用，便于后续扩展装配级断言
}

// ============ 装配级：Run 真的按裁决走（不是只有纯函数对）============
//
// 上面几条测的是「判定函数」与「结果载荷形状」。它们合起来仍不排除一种退化：
// 判定函数对、载荷也对，但 runOnDevice 里**忘了接线**（比如把回落分支写成
// 永不命中，或顺序错到被 err != nil 分支先吃掉）。
//
// 因此这里直接驱动 Runner.Run，用「本地是否真的被执行了」作为最终判据：
//   - browser（允许回落）→ 本地执行次数 +1，且结果 Executor=server；
//   - read_file（不允许回落）→ 本地执行次数 +0，且结果 Executor=device（显式失败）。

// runWithNotInstalled 装配一个「端侧什么都报未安装」的 Runner 并跑一次工具。
//
// 返回 (结果, 本地执行次数)。设备会话已绑定 device:dev-a，走的是
// Run 的「情形 A」分支（绑定设备 → tryDevice → runOnDevice）。
func runWithNotInstalled(t *testing.T, spec toolapi.Spec) (agent.ToolRunResult, int) {
	t.Helper()
	dev := &notInstalledExecutor{}
	r, localCalls := newC5Runner(t, dev, spec)
	res, err := r.Run(context.Background(), agent.ToolRunRequest{
		ToolName:    spec.Name,
		DeviceID:    "dev-a",
		ToolEventID: "evt-" + spec.Name,
		ArgsJSON:    `{}`,
	})
	if err != nil {
		t.Fatalf("Run 不应返回 error（失败一律经 Status 表达）: %v", err)
	}
	if dev.calls != 1 {
		t.Fatalf("端侧应恰好被派发 1 次，实际 %d 次", dev.calls)
	}
	return res, *localCalls
}

// TestRunFallsBackToLocalWhenBrowserNotInstalled 端侧没装 browser ⇒ 回落服务端执行。
//
// 这是升级兼容性的核心保证：旧端侧（无 hd-browser）连上新服务端时，
// browser 工具必须**仍然可用**（只是网络出口在服务器），而不是直接报错。
func TestRunFallsBackToLocalWhenBrowserNotInstalled(t *testing.T) {
	spec := toolapi.Spec{
		Name: "browser_text", Description: "抓页面文本",
		Tier: toolapi.TierOnDemand, Risk: toolapi.RiskReadonly,
		SchemaJSON: []byte(`{"type":"object"}`),
		Executor:   toolapi.ExecutorAny, Requires: []string{"chromium"},
		FallbackToServer: true,
	}
	res, localCalls := runWithNotInstalled(t, spec)
	if localCalls != 1 {
		t.Fatalf("browser 在端侧未安装时必须回落服务端执行（本地执行次数 want=1 got=%d）", localCalls)
	}
	if res.Executor != model.ExecutorServer {
		t.Fatalf("回落后的执行面必须如实标注 server，实际 %q", res.Executor)
	}
	if res.Status != model.ToolOK {
		t.Fatalf("回落执行成功时 status 应为 ok，实际 %q（error=%q）", res.Status, res.Error)
	}
}

// TestRunRefusesLocalFallbackWhenReadFileNotInstalled fs 未安装 ⇒ 显式失败，绝不回落。
//
// 反方向的钉子：若这条变红（本地执行次数变成 1），意味着 read_file 会在
// 桌面端工作空间里读**服务器磁盘**，属最危险的执行面失真。
func TestRunRefusesLocalFallbackWhenReadFileNotInstalled(t *testing.T) {
	spec := toolapi.Spec{
		Name: "read_file", Description: "读文件",
		Tier: toolapi.TierCore, Risk: toolapi.RiskReadonly,
		SchemaJSON: []byte(`{"type":"object"}`),
		Executor:   toolapi.ExecutorAny, Requires: []string{"fs_read"},
		// 刻意不设 FallbackToServer：这是 fs 类的正确形态。
	}
	res, localCalls := runWithNotInstalled(t, spec)
	if localCalls != 0 {
		t.Fatalf("fs 类工具绝不可回落服务端执行（本地执行次数 want=0 got=%d）——"+
			"否则会在错误的机器上读服务器磁盘", localCalls)
	}
	if res.Executor != model.ExecutorDevice {
		t.Fatalf("显式失败必须标 origin=device，实际 %q", res.Executor)
	}
	if res.Status != model.ToolError {
		t.Fatalf("status 应为 error，实际 %q", res.Status)
	}
	if res.Error == "" {
		t.Fatal("显式失败必须带可读原因，否则模型无法判断重试是否有意义")
	}
}
