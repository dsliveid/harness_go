package tools

import (
	"context"
	"strings"
	"testing"

	"harness-go/internal/agent"
	"harness-go/internal/model"
	"harness-go/pkg/toolapi"
)

// ============ L3 执行面归属硬闸门（2026-12）============
//
// 本文件锁死三件事，任意一条被回退都会让「切工作空间 = 在对应设备上操作」失效：
//   ① req.DeviceID 非空 + 工具 Executor=server ⇒ 显式失败且**绝不调用本地 Invoke**；
//   ② req.DeviceID 非空 + 设备不可用 ⇒ 显式失败（fail-closed），不降级本地；
//   ③ req.DeviceID 非空 + 设备域未装配（devices==nil）⇒ 显式失败，不降级本地。
//
// 历史缺陷（勿回退）：tryDevice 把 `!wantsDevice(spec)` 判在 DeviceID 判定之前，
// 于是「会话绑定 device:X + 工具未声明端侧」静默降级到服务端本地执行——
// 用户在桌面端工作空间里让 Agent 探查项目，工具读到的却是服务端进程 CWD
// （harness-go.exe / data/session.db / 未展开的字面量 %SystemDrive%）。

// ① 绑定设备 + 服务端专属工具（requires=process）：显式失败，且本地 Invoke 零调用。
//
// 🚨 D1 决策（2026-12）**有意收窄**了本用例的范围，务必理解后再动：
//
//	改造前：任何 Executor=server 的工具绑定设备时都显式失败、本地零调用；
//	改造后：纯服务端状态类（plan / todo / memory / browser…）**允许回落服务端
//	        本地执行**（见 server_fallback.go 与 pinning_test.go 的
//	        TestTryDeviceSkipsServerOnlyTool）——那不是「在错误的机器上执行」。
//
// 剩下的真正硬边界是：**需要端侧独占资源（requires=process）却声明为 server**
// 的工具。它既不能回落本地（端侧才有子进程），也不能悄悄改派端侧（越权执行），
// 因此在绑定设备时必须显式失败。本用例继续守住这一条。
func TestHostGateServerOnlyToolOnBoundDeviceNeverRunsLocally(t *testing.T) {
	dev := &fakeDevice{online: 1}
	// requires=process：端侧独占资源，构成 D1 的拒绝条件。
	serverSpec := deviceSpecOf("server-only", toolapi.ExecutorServer)
	serverSpec.Requires = []string{"process"}
	r, localCalls := newC5Runner(t, dev, serverSpec)

	req := c5Req("server-only")
	req.DeviceID = "dev-a"

	res, err := r.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("失败必须通过 Status 表达，不应返回 error: %v", err)
	}
	if *localCalls != 0 {
		t.Fatalf("绑定设备时**绝不**允许在服务端本地执行，实际调用本地 Invoke %d 次", *localCalls)
	}
	if dev.calls != 0 {
		t.Fatalf("服务端专属工具也不应改派端侧（越权执行），实际派发 %d 次", dev.calls)
	}
	if res.Status != model.ToolError {
		t.Fatalf("应为显式失败，得到 status=%q", res.Status)
	}
	if res.Executor != model.ExecutorDevice || res.DeviceID != "dev-a" {
		t.Fatalf("归属必须是 device/dev-a（标 server 会掩盖执行面失真）: %+v", res)
	}
	if res.SourceTrust != model.TrustUntrusted {
		t.Fatalf("未真实执行的失败结果必须 untrusted，得到 %q", res.SourceTrust)
	}
	if !strings.Contains(res.Error, "dev-a") || !strings.Contains(res.Error, "本地资源") {
		t.Fatalf("文案须明确设备 X 缺本地资源（避免模型反复重试）: %q", res.Error)
	}
}

// ② 绑定设备 + 设备不可用：显式失败（runOnDevice 的 D7 铁律在 Run 层同样成立）。
func TestHostGateDeviceUnavailableFailsClosed(t *testing.T) {
	dev := &fakeDevice{online: 0, err: ErrDeviceUnavailable,
		result: DeviceTaskResult{Degraded: true, Error: "device_offline"}}
	r, localCalls := newC5Runner(t, dev, deviceSpecOf("fs", toolapi.ExecutorAny))

	req := c5Req("fs")
	req.DeviceID = "dev-a"

	res, err := r.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if *localCalls != 0 {
		t.Fatalf("设备不可用时禁止降级本地（错误机器上执行），实际本地调用 %d 次", *localCalls)
	}
	if res.Status != model.ToolError || res.Executor != model.ExecutorDevice ||
		res.DeviceID != "dev-a" || res.SourceTrust != model.TrustUntrusted || res.Error == "" {
		t.Fatalf("应为 device 归属的显式失败，得到 %+v", res)
	}
}

// ③ 绑定设备 + 设备域未装配：装配缺失不等于可以本地执行。
func TestHostGateNilDeviceExecutorOnBoundDeviceFailsClosed(t *testing.T) {
	r, localCalls := newC5Runner(t, nil, deviceSpecOf("fs", toolapi.ExecutorAny))
	if r.DeviceExecutor() != nil {
		t.Fatal("前提失败：本用例要求未装配端侧执行面")
	}

	req := c5Req("fs")
	req.DeviceID = "dev-a"

	res, err := r.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if *localCalls != 0 {
		t.Fatalf("设备域未装配时禁止降级本地，实际本地调用 %d 次", *localCalls)
	}
	if res.Status != model.ToolError || res.Executor != model.ExecutorDevice ||
		res.DeviceID != "dev-a" || res.SourceTrust != model.TrustUntrusted {
		t.Fatalf("应为 device 归属的显式失败，得到 %+v", res)
	}
}

// ④ 回归护栏：未绑定设备（ws-server 空间）时本地执行行为完全不变。
func TestHostGateNoBoundDeviceStillRunsLocally(t *testing.T) {
	dev := &fakeDevice{online: 0}
	r, localCalls := newC5Runner(t, dev, deviceSpecOf("fs", toolapi.ExecutorAny))

	res, err := r.Run(context.Background(), c5Req("fs"))
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if *localCalls != 1 {
		t.Fatalf("未绑定设备时应本地执行 1 次，实际 %d 次", *localCalls)
	}
	if res.Status != model.ToolOK || res.Executor != model.ExecutorServer ||
		res.SourceTrust != model.TrustTrusted {
		t.Fatalf("未绑定设备的本地执行结果应为 ok/server/trusted: %+v", res)
	}
}

// 编译期提示用：确保本文件对 agent 包的使用不因后续裁剪而残留未用导入。
var _ = agent.ToolRunRequest{}
