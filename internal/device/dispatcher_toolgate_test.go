package device

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"harness-go/internal/model"
)

// ============ P3-3 派发闸门单测 ============
//
// 断言口径（对齐「工具分发与端侧工具清单」§P3-3）：
//   ① 指定设备在线但**未装该工具** → 派发失败（ErrToolNotInstalled）、不发送任何帧、不降级不改派
//   ② 指定设备装了该工具 → 正常派发闭环
//   ③ DeviceTools 未注入 → 完全保持改造前行为（只看在线）—— 兼容性钉死
//   ④ 自动挑选场景 → 过滤掉未装该工具的设备；全都没装 → 明确报错，绝不「随便取一个在线的」
//
// 另钉两条判据边界：
//   ⑤ 清单口径容错（裸名 / tool: / plugin:tool:）
//   ⑥ 清单查询报错 → fail-closed（拒绝派发，绝不"当作装了"）

// toolGateHarness 多设备派发测试脚手架（真实 WS 网关 + 多个假 Runner）。
type toolGateHarness struct {
	d   *Dispatcher
	hub *Hub
	srv *httptest.Server
}

// newToolGateHarness 构建设备域（tokens 为 token → device_id 的鉴权映射）。
func newToolGateHarness(t *testing.T, tokens map[string]string, mutate func(*DispatcherOptions)) *toolGateHarness {
	t.Helper()
	hub := NewHub(HubOptions{OfflineAfter: 45 * time.Second})
	opts := DispatcherOptions{Hub: hub, TaskTTL: 2 * time.Second}
	if mutate != nil {
		mutate(&opts)
	}
	d := NewDispatcher(opts)
	gw := NewGateway(GatewayOptions{
		Hub: hub,
		Authenticate: func(_ context.Context, token string) (*model.Device, error) {
			id, ok := tokens[token]
			if !ok {
				return nil, errors.New("令牌无效")
			}
			return &model.Device{ID: id, Name: id, Kind: model.DeviceKindDesktop}, nil
		},
		Heartbeat:    15 * time.Second,
		OfflineAfter: 45 * time.Second,
		Handler:      d.HandleFrame,
		PendingCount: d.PendingCount,
	})
	srv := httptest.NewServer(http.HandlerFunc(gw.ServeHTTP))
	t.Cleanup(func() {
		srv.Close()
		hub.CloseAll("测试结束")
	})
	return &toolGateHarness{d: d, hub: hub, srv: srv}
}

// connect 以指定 token 拨号（吃掉 welcome）。
func (h *toolGateHarness) connect(t *testing.T, token, deviceID string) (*websocket.Conn, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	ws, _, err := websocket.Dial(ctx, wsURL(h.srv.URL, token), nil)
	if err != nil {
		t.Fatalf("假 Runner 拨号失败(%s): %v", deviceID, err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	if env := readEnvelope(t, ctx, ws); env.Type != MsgWelcome {
		t.Fatalf("首帧应为 welcome，得到 %s", env.Type)
	}
	waitFor(t, func() bool { return h.hub.Online(deviceID) })
	return ws, ctx
}

// expectNoFrame 断言在窗口期内**收不到**任何帧（用于证明闸门拒发，不是「发出去了但端侧没回」）。
func expectNoFrame(t *testing.T, ctx context.Context, ws *websocket.Conn, window time.Duration) {
	t.Helper()
	rctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	if _, data, err := ws.Read(rctx); err == nil {
		t.Fatalf("闸门应拒绝派发，却收到了帧: %s", string(data))
	}
}

// toolGateFixed 构造「固定已装清单」的 DeviceTools 回调，并记录调用次数。
func toolGateFixed(keys map[string][]string, calls *int32) DeviceToolsFunc {
	var mu sync.Mutex
	return func(_ context.Context, deviceID string) ([]string, error) {
		mu.Lock()
		*calls++
		mu.Unlock()
		return keys[deviceID], nil
	}
}

// TestDispatchGateRejectsDeviceWithoutTool ①：设备在线但未装该工具 → 明确失败，且**不发送**任何帧。
func TestDispatchGateRejectsDeviceWithoutTool(t *testing.T) {
	var calls int32
	h := newToolGateHarness(t,
		map[string]string{"tok-a": "dev-a"},
		func(o *DispatcherOptions) {
			o.DeviceTools = toolGateFixed(map[string][]string{"dev-a": {"tool:fs_list"}}, &calls)
		})
	ws, ctx := h.connect(t, "tok-a", "dev-a")

	res, err := h.d.Dispatch(ctx, TaskRequest{
		ToolEventID: "evt-gate-1", ToolName: "read_file", DeviceID: "dev-a",
	})

	// 错误必须是「未安装」这一族，且**不能**是 ErrDeviceUnavailable（那会触发静默降级）
	if !errors.Is(err, ErrToolNotInstalled) {
		t.Fatalf("应返回 ErrToolNotInstalled，得到 %v", err)
	}
	if errors.Is(err, ErrDeviceUnavailable) {
		t.Fatal("「未装工具」绝不能退化成 ErrDeviceUnavailable（会导致静默降级本地执行）")
	}
	// 文案必须含「未安装」+ 工具名 + 设备 ID，便于模型判断重试无用
	msg := err.Error()
	for _, want := range []string{"未安装", "read_file", "dev-a"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("错误文案必须含 %q，实际 %q", want, msg)
		}
	}
	// 结果字段：显式失败，非降级、非超时、归属 dev-a
	if res.Degraded {
		t.Fatal("绝不能标 Degraded=true（那会让上游静默降级到服务端本地执行）")
	}
	if res.Status != model.ToolError || res.Timeout {
		t.Fatalf("应为显式工具错误，得到 %+v", res)
	}
	if res.DeviceID != "dev-a" || res.SourceTrust != model.TrustUntrusted {
		t.Fatalf("归属字段错误: %+v", res)
	}
	if res.Error != TaskErrorToolNotInstalled && !strings.Contains(res.Error, "未安装") {
		t.Fatalf("结果 Error 应可读地表达未安装，得到 %q", res.Error)
	}
	// 铁律：一帧都不能发（发了 = 派到了未装工具的机器上）
	expectNoFrame(t, ctx, ws, 250*time.Millisecond)
	// 不应留下在途任务
	if n := h.d.PendingCount("dev-a"); n != 0 {
		t.Fatalf("拒绝派发不应留在途任务，得到 %d", n)
	}
}

// TestDispatchGateAllowsInstalledTool ②：设备装了该工具 → 正常派发并闭环。
func TestDispatchGateAllowsInstalledTool(t *testing.T) {
	var calls int32
	h := newToolGateHarness(t,
		map[string]string{"tok-a": "dev-a"},
		func(o *DispatcherOptions) {
			o.DeviceTools = toolGateFixed(map[string][]string{"dev-a": {"tool:read_file", "tool:fs_list"}}, &calls)
		})
	ws, ctx := h.connect(t, "tok-a", "dev-a")

	done := make(chan TaskResult, 1)
	go func() {
		res, err := h.d.Dispatch(ctx, TaskRequest{
			ToolEventID: "evt-gate-2", RunID: "run-gate-2",
			ToolName: "read_file", DeviceID: "dev-a",
		})
		if err != nil {
			t.Errorf("已装该工具应派发成功，得到错误: %v", err)
		}
		done <- res
	}()

	_, p := awaitDispatch(t, ctx, ws)
	if p.ToolName != "read_file" || p.TaskID != "evt-gate-2" {
		t.Fatalf("派发负载错误: %+v", p)
	}
	sendFrame(t, ctx, ws, MustEnvelope(MsgTaskResult, p.TaskID, TaskResultPayload{
		TaskID: p.TaskID, RunID: p.RunID, ToolEventID: p.ToolEventID,
		Status: TaskStatusSuccess, Result: json.RawMessage(`{"content":"ok"}`),
	}))

	res := <-done
	if res.Status != model.ToolOK || res.DeviceID != "dev-a" || res.Degraded {
		t.Fatalf("闭环结果错误: %+v", res)
	}
}

// TestDispatchGateNilKeepsLegacyBehavior ③：DeviceTools 未注入 → 完全保持改造前行为。
//
// 这是**兼容性钉死**：既有测试与 device-e2e 都不注入它，一旦默认行为变化会大面积回归。
func TestDispatchGateNilKeepsLegacyBehavior(t *testing.T) {
	h := newToolGateHarness(t, map[string]string{"tok-a": "dev-a"}, nil)
	ws, ctx := h.connect(t, "tok-a", "dev-a")

	// 即便工具名谁都没装，未注入时也必须照旧派出去（老语义：只看在线）
	done := make(chan TaskResult, 1)
	go func() {
		res, err := h.d.Dispatch(ctx, TaskRequest{
			ToolEventID: "evt-gate-3", RunID: "run-gate-3",
			ToolName: "totally_uninstalled_tool", DeviceID: "dev-a",
		})
		if err != nil {
			t.Errorf("未注入 DeviceTools 时不应拒绝派发，得到错误: %v", err)
		}
		done <- res
	}()

	_, p := awaitDispatch(t, ctx, ws)
	if p.ToolName != "totally_uninstalled_tool" {
		t.Fatalf("派发负载错误: %+v", p)
	}
	sendFrame(t, ctx, ws, MustEnvelope(MsgTaskResult, p.TaskID, TaskResultPayload{
		TaskID: p.TaskID, Status: TaskStatusSuccess, Result: json.RawMessage(`{}`),
	}))
	if res := <-done; res.Status != model.ToolOK {
		t.Fatalf("未注入时应保持老行为（正常闭环），得到 %+v", res)
	}
}

// TestDispatchGateAutoPickFiltersUninstalled ④：自动挑选场景过滤掉未装设备。
func TestDispatchGateAutoPickFiltersUninstalled(t *testing.T) {
	var calls int32
	h := newToolGateHarness(t,
		map[string]string{"tok-a": "dev-a", "tok-b": "dev-b"},
		func(o *DispatcherOptions) {
			// dev-a 没装 read_file，dev-b 装了；按 ID 排序 dev-a 在前，
			// 若闸门缺失就会派给 dev-a（正是本测试要防的失真）。
			o.DeviceTools = toolGateFixed(map[string][]string{
				"dev-a": {"tool:fs_list"},
				"dev-b": {"tool:read_file"},
			}, &calls)
		})
	wsA, ctxA := h.connect(t, "tok-a", "dev-a")
	wsB, ctxB := h.connect(t, "tok-b", "dev-b")

	done := make(chan TaskResult, 1)
	go func() {
		res, err := h.d.Dispatch(ctxB, TaskRequest{
			ToolEventID: "evt-gate-4", RunID: "run-gate-4", ToolName: "read_file", // 不指定设备
		})
		if err != nil {
			t.Errorf("dev-b 装了该工具，应派发成功: %v", err)
		}
		done <- res
	}()

	// 必须落到 dev-b（装了的那台）
	_, p := awaitDispatch(t, ctxB, wsB)
	if p.ToolName != "read_file" {
		t.Fatalf("派发负载错误: %+v", p)
	}
	// dev-a 绝不能收到任何帧
	expectNoFrame(t, ctxA, wsA, 250*time.Millisecond)

	sendFrame(t, ctxB, wsB, MustEnvelope(MsgTaskResult, p.TaskID, TaskResultPayload{
		TaskID: p.TaskID, Status: TaskStatusSuccess, Result: json.RawMessage(`{"content":"ok"}`),
	}))
	res := <-done
	if res.Status != model.ToolOK || res.DeviceID != "dev-b" {
		t.Fatalf("自动挑选应落到已安装该工具的 dev-b，得到 %+v", res)
	}
}

// TestDispatchGateAutoPickNoInstalledDeviceFails ④b：全都没装 → 明确报错，绝不「随便取一个在线的」。
func TestDispatchGateAutoPickNoInstalledDeviceFails(t *testing.T) {
	var calls int32
	h := newToolGateHarness(t,
		map[string]string{"tok-a": "dev-a", "tok-b": "dev-b"},
		func(o *DispatcherOptions) {
			o.DeviceTools = toolGateFixed(map[string][]string{
				"dev-a": {"tool:fs_list"},
				"dev-b": {"tool:fs_list"},
			}, &calls)
		})
	wsA, ctxA := h.connect(t, "tok-a", "dev-a")
	wsB, ctxB := h.connect(t, "tok-b", "dev-b")

	res, err := h.d.Dispatch(ctxB, TaskRequest{
		ToolEventID: "evt-gate-5", ToolName: "read_file", // 不指定设备，两台都没装
	})
	if !errors.Is(err, ErrToolNotInstalled) {
		t.Fatalf("应返回 ErrToolNotInstalled，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "没有已安装") {
		t.Fatalf("文案应说明「没有已安装该工具的在线设备」，得到 %q", err.Error())
	}
	if res.Degraded || res.Status != model.ToolError {
		t.Fatalf("应为显式失败且不降级，得到 %+v", res)
	}
	// 铁律：没有任何一台设备收到帧
	expectNoFrame(t, ctxA, wsA, 200*time.Millisecond)
	expectNoFrame(t, ctxB, wsB, 200*time.Millisecond)
}

// TestDispatchGateKeyFormats ⑤：清单口径容错（裸名 / tool: / plugin:tool:）。
func TestDispatchGateKeyFormats(t *testing.T) {
	cases := []struct {
		name string
		keys []string
	}{
		{"裸名", []string{"read_file"}},
		{"tool 前缀", []string{"tool:read_file"}},
		{"原始能力名", []string{"plugin:tool:read_file"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			h := newToolGateHarness(t,
				map[string]string{"tok-a": "dev-a"},
				func(o *DispatcherOptions) {
					o.DeviceTools = toolGateFixed(map[string][]string{"dev-a": tc.keys}, &calls)
				})
			ws, ctx := h.connect(t, "tok-a", "dev-a")

			done := make(chan TaskResult, 1)
			go func() {
				res, err := h.d.Dispatch(ctx, TaskRequest{
					ToolEventID: "evt-fmt", RunID: "run-fmt",
					ToolName: "read_file", DeviceID: "dev-a",
				})
				if err != nil {
					t.Errorf("清单口径 %v 应被识别为已安装，得到错误: %v", tc.keys, err)
				}
				done <- res
			}()
			_, p := awaitDispatch(t, ctx, ws)
			sendFrame(t, ctx, ws, MustEnvelope(MsgTaskResult, p.TaskID, TaskResultPayload{
				TaskID: p.TaskID, Status: TaskStatusSuccess,
			}))
			if res := <-done; res.Status != model.ToolOK {
				t.Fatalf("应正常闭环，得到 %+v", res)
			}
		})
	}
}

// TestDispatchGateQueryErrorIsFailClosed ⑥：清单查询报错 → 拒绝派发（绝不当作「已安装」）。
func TestDispatchGateQueryErrorIsFailClosed(t *testing.T) {
	h := newToolGateHarness(t,
		map[string]string{"tok-a": "dev-a"},
		func(o *DispatcherOptions) {
			o.DeviceTools = func(context.Context, string) ([]string, error) {
				return nil, errors.New("db 挂了")
			}
		})
	ws, ctx := h.connect(t, "tok-a", "dev-a")

	res, err := h.d.Dispatch(ctx, TaskRequest{
		ToolEventID: "evt-gate-6", ToolName: "read_file", DeviceID: "dev-a",
	})
	if !errors.Is(err, ErrToolNotInstalled) {
		t.Fatalf("查询失败应 fail-closed 为 ErrToolNotInstalled，得到 %v", err)
	}
	if res.Degraded {
		t.Fatal("绝不能标 Degraded（会触发本地降级执行）")
	}
	expectNoFrame(t, ctx, ws, 200*time.Millisecond)
}

// TestDispatchGateOfflineDeviceUnchanged 指定设备离线时保持老语义（ErrDeviceUnavailable，非未安装）。
func TestDispatchGateOfflineDeviceUnchanged(t *testing.T) {
	var calls int32
	h := newToolGateHarness(t,
		map[string]string{"tok-a": "dev-a"},
		func(o *DispatcherOptions) {
			o.DeviceTools = toolGateFixed(map[string][]string{"dev-a": {"tool:read_file"}}, &calls)
		})

	// 不连接任何设备：dev-a 离线
	res, err := h.d.Dispatch(context.Background(), TaskRequest{
		ToolEventID: "evt-gate-7", ToolName: "read_file", DeviceID: "dev-a",
	})
	if !errors.Is(err, ErrDeviceUnavailable) {
		t.Fatalf("设备离线应仍是 ErrDeviceUnavailable（保持现状），得到 %v", err)
	}
	if !res.Degraded {
		t.Fatalf("设备离线仍应标记降级，得到 %+v", res)
	}
}
