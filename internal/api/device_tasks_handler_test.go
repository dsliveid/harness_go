package api

// device_tasks_handler_test.go —— 调试派发端点的不变量测试（docs/Agent自驱动联调CLI实施计划.md §3）。
//
// 刻意走完整 router（含全局 Auth 中间件）：本端点「必须携带用户令牌」是契约的一部分，
// 与 fs_handler_test.go 的令牌放行手法一致，鉴权失败用例才能真实生效。
// 不启动真 DB / 真设备：DeviceTask 用假实现注入，Dispatcher 语义由 device 包自身单测覆盖。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/approval"
	"harness-go/internal/device"
	"harness-go/internal/model"
	"harness-go/internal/observ"
)

// fakeDeviceDispatcher 假派发器：按预设结果/错误返回，并记录收到的请求。
type fakeDeviceDispatcher struct {
	res  device.TaskResult
	err  error
	got  device.TaskRequest
	hits int
}

func (f *fakeDeviceDispatcher) Dispatch(_ context.Context, req device.TaskRequest) (device.TaskResult, error) {
	f.hits++
	f.got = req
	return f.res, f.err
}

// deviceTasksEnv 派发端点测试环境。
type deviceTasksEnv struct {
	srv        *httptest.Server
	token      string
	dispatcher *fakeDeviceDispatcher
}

// newDeviceTasksEnv 起一个挂了完整 router 的测试服务器。
//
// fake 为 nil 时不注入任何派发端口（用于 fail-closed 用例）。
func newDeviceTasksEnv(t *testing.T, fake *fakeDeviceDispatcher, install bool) *deviceTasksEnv {
	t.Helper()
	logger := observ.NewLogger("error", "text", io.Discard)
	allow := TokenVerifier(func(_ context.Context, token string) (string, error) {
		if token == "good" {
			return "user-1", nil
		}
		return "", apperr.New(apperr.CodeUnauthorized, "令牌无效")
	})

	deps := Deps{
		Version:     "test",
		Log:         logger,
		AuthConfig:  AuthConfig{SessionTTL: 60 * 1e9},
		VerifyToken: allow,
	}
	if install {
		var port DeviceTaskDispatcher
		if fake != nil {
			port = fake
		}
		deps.DeviceTask = port
		deps.ApprovalGate = approval.NewGate(time.Second)
		deps.ToolRisk = func(toolName string) (model.Risk, bool) {
			if toolName == "fs.list" {
				return model.RiskReadonly, true
			}
			return "", false // 未知工具 → handler 保守按 danger
		}
	}

	srv := httptest.NewServer(NewRouter(deps))
	t.Cleanup(srv.Close)
	return &deviceTasksEnv{srv: srv, token: "good", dispatcher: fake}
}

// doPost 发起派发请求，返回状态码与已解析响应体。
//
// token 为空时不带 Authorization 头（用于 401 用例）。
func (e *deviceTasksEnv) doPost(t *testing.T, body string, withToken bool) (int, map[string]any, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/devices/tasks", strings.NewReader(body))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if withToken {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	var parsed map[string]any
	_ = json.Unmarshal(raw, &parsed)
	code := ""
	if parsed != nil {
		// 错误体形如 {"error":{"code":"...","message":"...","trace_id":"..."}}（apperr.Body）。
		if inner, ok := parsed["error"].(map[string]any); ok {
			if c, ok := inner["code"].(string); ok {
				code = c
			}
		}
	}
	return resp.StatusCode, parsed, code
}

// errMessage 从统一错误体中取出 message（成功响应返回空串）。
func errMessage(body map[string]any) string {
	if inner, ok := body["error"].(map[string]any); ok {
		if m, ok := inner["message"].(string); ok {
			return m
		}
	}
	return ""
}

// TestDeviceTasksPortsNil 端口未装配 → 503 device.disabled（fail-closed）。
func TestDeviceTasksPortsNil(t *testing.T) {
	env := newDeviceTasksEnv(t, nil, false)
	status, _, code := env.doPost(t, `{"tool_name":"fs.list"}`, true)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("端口为 nil 应 503，得到 %d", status)
	}
	if code != string(apperr.CodeDeviceDisabled) {
		t.Fatalf("错误码应为 %s，得到 %q", apperr.CodeDeviceDisabled, code)
	}
}

// TestDeviceTasksGateNil 只缺审批闸门也必须 503（两者都是装配缺失）。
func TestDeviceTasksGateNil(t *testing.T) {
	logger := observ.NewLogger("error", "text", io.Discard)
	allow := TokenVerifier(func(_ context.Context, _ string) (string, error) { return "user-1", nil })
	srv := httptest.NewServer(NewRouter(Deps{
		Version:     "test",
		Log:         logger,
		AuthConfig:  AuthConfig{SessionTTL: 60 * 1e9},
		VerifyToken: allow,
		DeviceTask:  &fakeDeviceDispatcher{},
	}))
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/devices/tasks", strings.NewReader(`{"tool_name":"fs.list"}`))
	req.Header.Set("Authorization", "Bearer x")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("ApprovalGate 为 nil 应 503，得到 %d", resp.StatusCode)
	}
}

// TestDeviceTasksUnauthorized 不带令牌 → 401（端点不进 publicPaths）。
func TestDeviceTasksUnauthorized(t *testing.T) {
	env := newDeviceTasksEnv(t, &fakeDeviceDispatcher{}, true)
	status, _, _ := env.doPost(t, `{"tool_name":"fs.list"}`, false)
	if status != http.StatusUnauthorized {
		t.Fatalf("未授权应 401，得到 %d", status)
	}
	if env.dispatcher.hits != 0 {
		t.Fatalf("未授权请求不应触达派发器，实际 %d 次", env.dispatcher.hits)
	}
}

// TestDeviceTasksEmptyToolName tool_name 为空 → 400。
func TestDeviceTasksEmptyToolName(t *testing.T) {
	env := newDeviceTasksEnv(t, &fakeDeviceDispatcher{}, true)
	status, _, code := env.doPost(t, `{"tool_name":"  "}`, true)
	if status != http.StatusBadRequest {
		t.Fatalf("tool_name 为空应 400，得到 %d", status)
	}
	if code != string(apperr.CodeInvalidArgument) {
		t.Fatalf("错误码应为 %s，得到 %q", apperr.CodeInvalidArgument, code)
	}
}

// TestDeviceTasksIDConflict I-1：task_id 与 tool_event_id 不等 → 400，绝不静默择一。
func TestDeviceTasksIDConflict(t *testing.T) {
	env := newDeviceTasksEnv(t, &fakeDeviceDispatcher{}, true)
	body := `{"tool_name":"fs.list","task_id":"a","tool_event_id":"b"}`
	status, _, code := env.doPost(t, body, true)
	if status != http.StatusBadRequest {
		t.Fatalf("ID 冲突应 400，得到 %d", status)
	}
	if code != string(apperr.CodeInvalidArgument) {
		t.Fatalf("错误码应为 %s，得到 %q", apperr.CodeInvalidArgument, code)
	}
	if env.dispatcher.hits != 0 {
		t.Fatalf("参数非法不应触达派发器，实际 %d 次", env.dispatcher.hits)
	}
}

// TestDeviceTasksIDComplement I-1 互补：只传其一 → 另一侧补齐为同值。
func TestDeviceTasksIDComplement(t *testing.T) {
	fake := &fakeDeviceDispatcher{res: device.TaskResult{
		TaskID: "evt-1", DeviceID: "dev-1", Status: model.ToolOK,
		SourceTrust: model.TrustUntrusted,
	}}
	env := newDeviceTasksEnv(t, fake, true)
	status, _, _ := env.doPost(t, `{"tool_name":"fs.list","tool_event_id":"evt-1"}`, true)
	if status != http.StatusOK {
		t.Fatalf("应 200，得到 %d", status)
	}
	if fake.got.TaskID != "evt-1" || fake.got.ToolEventID != "evt-1" {
		t.Fatalf("I-1 互补失败：TaskID=%q ToolEventID=%q", fake.got.TaskID, fake.got.ToolEventID)
	}
}

// TestDeviceTasksAutoID 两者都空 → 服务端生成 dbg_ 前缀 ID。
func TestDeviceTasksAutoID(t *testing.T) {
	fake := &fakeDeviceDispatcher{res: device.TaskResult{
		Status: model.ToolOK, SourceTrust: model.TrustUntrusted,
	}}
	env := newDeviceTasksEnv(t, fake, true)
	status, _, _ := env.doPost(t, `{"tool_name":"fs.list"}`, true)
	if status != http.StatusOK {
		t.Fatalf("应 200，得到 %d", status)
	}
	if !strings.HasPrefix(fake.got.TaskID, "dbg_") {
		t.Fatalf("服务端生成的 ID 应带 dbg_ 前缀（与产品侧 tx_ 区分），得到 %q", fake.got.TaskID)
	}
	if fake.got.TaskID != fake.got.ToolEventID {
		t.Fatalf("I-1：TaskID 与 ToolEventID 必须一致，得到 %q / %q", fake.got.TaskID, fake.got.ToolEventID)
	}
}

// TestDeviceTasksApprovalRequired 非只读工具 → 403，且绝不派发、绝不阻塞。
func TestDeviceTasksApprovalRequired(t *testing.T) {
	fake := &fakeDeviceDispatcher{}
	env := newDeviceTasksEnv(t, fake, true)

	// write_file 不在 ToolRisk 白名单内 → ok=false → handler 保守按 danger → 需审批。
	status, body, code := env.doPost(t, `{"tool_name":"write_file","args":{"path":"a"}}`, true)
	if status != http.StatusForbidden {
		t.Fatalf("需审批工具应 403，得到 %d（body=%v）", status, body)
	}
	if code != string(apperr.CodeDeviceApprovalRequired) {
		t.Fatalf("错误码应为 %s，得到 %q", apperr.CodeDeviceApprovalRequired, code)
	}
	if fake.hits != 0 {
		t.Fatalf("需审批时绝不应派发，实际 %d 次", fake.hits)
	}
	// message 必须带闸门给出的 reason（便于调用方理解为何被拒）。
	if msg := errMessage(body); !strings.Contains(msg, "逐次确认") && !strings.Contains(msg, "审批") {
		t.Fatalf("错误 message 应说明审批原因，得到 %q", msg)
	}
}

// TestDeviceTasksReadonlyOK 只读工具 → 200，且 source_trust 原样透出 untrusted。
func TestDeviceTasksReadonlyOK(t *testing.T) {
	fake := &fakeDeviceDispatcher{res: device.TaskResult{
		TaskID:      "t1",
		DeviceID:    "dev-1",
		Status:      model.ToolOK,
		Result:      json.RawMessage(`{"entries":[]}`),
		SourceTrust: model.TrustUntrusted,
	}}
	env := newDeviceTasksEnv(t, fake, true)
	status, body, _ := env.doPost(t, `{"tool_name":"fs.list","args":{"path":"."},"task_id":"t1","timeout_s":30}`, true)
	if status != http.StatusOK {
		t.Fatalf("只读工具应 200，得到 %d（body=%v）", status, body)
	}
	if got, _ := body["source_trust"].(string); got != string(model.TrustUntrusted) {
		t.Fatalf("I-2：source_trust 应为 untrusted，得到 %q", got)
	}
	if got, _ := body["status"].(string); got != "ok" {
		t.Fatalf("status 应为 ok，得到 %q", got)
	}
	if fake.hits != 1 {
		t.Fatalf("应恰好派发 1 次，实际 %d", fake.hits)
	}
	if fake.got.Timeout != 30*time.Second {
		t.Fatalf("timeout_s=30 应转为 30s，得到 %v", fake.got.Timeout)
	}
	if fake.got.DeviceID != "" {
		t.Fatalf("未传 device_id 时应为空（由派发器自动挑选），得到 %q", fake.got.DeviceID)
	}
}

// TestDeviceTasksTimeoutCapped timeout_s 超上限时按 300s 截断。
func TestDeviceTasksTimeoutCapped(t *testing.T) {
	fake := &fakeDeviceDispatcher{res: device.TaskResult{Status: model.ToolOK, SourceTrust: model.TrustUntrusted}}
	env := newDeviceTasksEnv(t, fake, true)
	if status, _, _ := env.doPost(t, `{"tool_name":"fs.list","task_id":"t","timeout_s":100000}`, true); status != http.StatusOK {
		t.Fatalf("应 200，得到 %d", status)
	}
	if fake.got.Timeout != maxDeviceTaskTimeoutS*time.Second {
		t.Fatalf("超上限应截断为 %ds，得到 %v", maxDeviceTaskTimeoutS, fake.got.Timeout)
	}
}

// TestDeviceTasksDegradedNotOK I-3 铁律：Degraded==true 必须 5xx，绝不 200。
func TestDeviceTasksDegradedNotOK(t *testing.T) {
	fake := &fakeDeviceDispatcher{res: device.TaskResult{
		TaskID:      "t1",
		Status:      model.ToolError,
		SourceTrust: model.TrustUntrusted,
		Degraded:    true,
	}}
	env := newDeviceTasksEnv(t, fake, true)
	status, body, code := env.doPost(t, `{"tool_name":"fs.list","task_id":"t1"}`, true)
	if status == http.StatusOK {
		t.Fatalf("I-3 违反：Degraded 不得返回 200（body=%v）", body)
	}
	if status != http.StatusServiceUnavailable {
		t.Fatalf("降级应 503，得到 %d", status)
	}
	if code != string(apperr.CodeDeviceNoOnlineDevice) {
		t.Fatalf("错误码应为 %s，得到 %q", apperr.CodeDeviceNoOnlineDevice, code)
	}
}

// TestDeviceTasksInFlight ErrTaskInFlight → 409。
func TestDeviceTasksInFlight(t *testing.T) {
	fake := &fakeDeviceDispatcher{err: device.ErrTaskInFlight}
	env := newDeviceTasksEnv(t, fake, true)
	status, _, code := env.doPost(t, `{"tool_name":"fs.list","task_id":"t1"}`, true)
	if status != http.StatusConflict {
		t.Fatalf("在途冲突应 409，得到 %d", status)
	}
	if code != string(apperr.CodeDeviceTaskInFlight) {
		t.Fatalf("错误码应为 %s，得到 %q", apperr.CodeDeviceTaskInFlight, code)
	}
}

// TestDeviceTasksUnavailable ErrDeviceUnavailable → 503 device.no_online_device。
func TestDeviceTasksUnavailable(t *testing.T) {
	fake := &fakeDeviceDispatcher{err: device.ErrDeviceUnavailable}
	env := newDeviceTasksEnv(t, fake, true)
	status, _, code := env.doPost(t, `{"tool_name":"fs.list","task_id":"t1"}`, true)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("无在线设备应 503，得到 %d", status)
	}
	if code != string(apperr.CodeDeviceNoOnlineDevice) {
		t.Fatalf("错误码应为 %s，得到 %q", apperr.CodeDeviceNoOnlineDevice, code)
	}
}

// TestDeviceTasksOtherError 其他错误 → 502 device.dispatch_failed。
func TestDeviceTasksOtherError(t *testing.T) {
	fake := &fakeDeviceDispatcher{err: errors.New("端侧回包畸形")}
	env := newDeviceTasksEnv(t, fake, true)
	status, _, code := env.doPost(t, `{"tool_name":"fs.list","task_id":"t1"}`, true)
	if status != http.StatusBadGateway {
		t.Fatalf("其他派发错误应 502，得到 %d", status)
	}
	if code != string(apperr.CodeDeviceDispatchFailed) {
		t.Fatalf("错误码应为 %s，得到 %q", apperr.CodeDeviceDispatchFailed, code)
	}
}

// TestDeviceTasksNoSourceTrustInRequest I-2：请求体不含 source_trust 也能工作；
// 反过来传 source_trust 必须被拒（decodeJSON 用 DisallowUnknownFields）。
func TestDeviceTasksNoSourceTrustInRequest(t *testing.T) {
	fake := &fakeDeviceDispatcher{res: device.TaskResult{
		TaskID: "t1", Status: model.ToolOK, SourceTrust: model.TrustUntrusted,
	}}
	env := newDeviceTasksEnv(t, fake, true)

	// ① 不传该字段：正常 200，且值来自 TaskResult 而非请求体。
	status, body, _ := env.doPost(t, `{"tool_name":"fs.list","task_id":"t1"}`, true)
	if status != http.StatusOK {
		t.Fatalf("不含 source_trust 的请求应正常工作，得到 %d", status)
	}
	if got, _ := body["source_trust"].(string); got != string(model.TrustUntrusted) {
		t.Fatalf("source_trust 应来自 TaskResult，得到 %q", got)
	}

	// ② 试图传入 source_trust：请求体结构里没有该字段 → 400，绝不接受调用方影响可信度。
	before := fake.hits
	status, _, _ = env.doPost(t, `{"tool_name":"fs.list","task_id":"t2","source_trust":"trusted"}`, true)
	if status != http.StatusBadRequest {
		t.Fatalf("传入 source_trust 应被拒（400），得到 %d", status)
	}
	if fake.hits != before {
		t.Fatalf("被拒的请求不应触达派发器")
	}
}
