package main

// ============ P3-3 派发闸门的装配层断言（cmd 适配） ============
//
// 为什么必须单独测这一层：internal/device 只负责「拒绝派发并给出错误」，
// 真正决定「会不会静默降级到服务端本地执行」的翻译发生在 device_executor.go。
// 若把 ErrToolNotInstalled 误翻成 tools.ErrDeviceUnavailable 或 Degraded=true，
// 上层就会**在错误的机器上执行**（用户在手机空间里操作，改的却是服务端工作区）。
// 这个失真无法用 device 包单测发现，必须在装配点钉死。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"harness-go/internal/device"
	"harness-go/internal/model"
	"harness-go/internal/tools"
)

// stubConn 最小连接实现（只用于让 Hub 认为设备在线，不参与任何收发）。
type stubConn struct {
	id string
}

func (c *stubConn) DeviceID() string           { return c.id }
func (c *stubConn) Send(device.Envelope) error { return nil }
func (c *stubConn) CloseWith(string, string)   {}
func (c *stubConn) LastSeen() time.Time        { return time.Now() }
func (c *stubConn) RemoteAddr() string         { return "stub" }

// TestDeviceExecutorToolNotInstalledIsExplicitFailure
// 适配层语义：设备在线但没装该工具 → **显式失败**（err==nil、Degraded=false、Status=error）。
func TestDeviceExecutorToolNotInstalledIsExplicitFailure(t *testing.T) {
	hub := device.NewHub(device.HubOptions{OfflineAfter: 45 * time.Second})
	t.Cleanup(func() { hub.CloseAll("测试结束") })
	hub.Register(&stubConn{id: "dev-a"})
	if !hub.Online("dev-a") {
		t.Fatal("前置条件失败：dev-a 应在线")
	}
	dispatcher := device.NewDispatcher(device.DispatcherOptions{
		Hub:     hub,
		TaskTTL: 2 * time.Second,
		// 只装了 fs_list，没装 read_file
		DeviceTools: func(context.Context, string) ([]string, error) {
			return []string{"tool:fs_list"}, nil
		},
	})
	exec := newDeviceTaskExecutor(hub, dispatcher, nil)
	if exec == nil {
		t.Fatal("装配失败：适配层不应为 nil")
	}

	res, err := exec.Execute(context.Background(), tools.DeviceTask{
		TaskID:      "evt-adapter-1",
		RunID:       "run-adapter-1",
		ToolEventID: "evt-adapter-1",
		ToolName:    "read_file",
		Args:        json.RawMessage(`{}`),
		DeviceID:    "dev-a",
	})

	// 🚨 关键断言：既不能返回 ErrDeviceUnavailable（触发静默降级），也不能标 Degraded
	if err != nil {
		t.Fatalf("「未装工具」必须是显式失败结果（err==nil），得到 error=%v", err)
	}
	if res.Degraded {
		t.Fatal("绝不能标 Degraded=true —— 上层会因此降级到服务端本地执行（错误的机器）")
	}
	if res.Status != model.ToolError {
		t.Fatalf("应为 ToolError，得到 %q", res.Status)
	}
	if res.DeviceID != "dev-a" {
		t.Fatalf("归属设备应为 dev-a，得到 %q", res.DeviceID)
	}
	if res.SourceTrust != model.TrustUntrusted {
		t.Fatalf("结果可信度应为 untrusted，得到 %q", res.SourceTrust)
	}
	for _, want := range []string{"未安装", "read_file", "dev-a"} {
		if !strings.Contains(res.Error, want) {
			t.Fatalf("失败原因必须含 %q（便于模型判断重试无用），实际 %q", want, res.Error)
		}
	}
}

// TestDeviceExecutorNilDeviceToolsKeepsDegradeSemantics
// 兼容性：DeviceTools 未注入时不按工具过滤；设备离线仍走「静默降级」老语义。
func TestDeviceExecutorNilDeviceToolsKeepsDegradeSemantics(t *testing.T) {
	hub := device.NewHub(device.HubOptions{OfflineAfter: 45 * time.Second})
	t.Cleanup(func() { hub.CloseAll("测试结束") })
	// 不注册任何连接：设备离线
	dispatcher := device.NewDispatcher(device.DispatcherOptions{Hub: hub, TaskTTL: 2 * time.Second})
	exec := newDeviceTaskExecutor(hub, dispatcher, nil)
	if exec == nil {
		t.Fatal("装配失败：适配层不应为 nil")
	}

	res, err := exec.Execute(context.Background(), tools.DeviceTask{
		TaskID:      "evt-adapter-2",
		ToolEventID: "evt-adapter-2",
		ToolName:    "read_file",
		DeviceID:    "dev-a",
	})
	if !res.Degraded {
		t.Fatalf("设备离线应保持降级语义，得到 %+v", res)
	}
	if err == nil {
		t.Fatal("设备离线应返回错误（tools.ErrDeviceUnavailable 族），得到 nil")
	}
}
