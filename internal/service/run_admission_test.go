package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/events"
	"harness-go/internal/llm"
	"harness-go/internal/model"
	"harness-go/internal/store"
)

// R2 对话准入·物理层拦截：归属设备离线 → 拒绝发起 Run。
//
// 核心断言（缺一不可）：
//   1. 返回错误码必须是 device.offline（前端据此精准提示，R4）
//   2. **用户消息不得落库** —— 这是「物理层」与「上下文层」的本质区别
//   3. 设备恢复在线后，同一会话可正常发起
//   4. 服务端内置空间（ws-server）在任何设备离线时都不受影响（R5）

// newRunAdmissionEnv 构造 Run 准入测试环境（fake provider，无工具）。
type runAdmissionEnv struct {
	svc      *RunService
	main     *store.MainStore
	sessions *store.SessionStore
	hub      *fakeHub
	bus      *events.Bus
	ctx      context.Context
}

func newRunAdmissionEnv(t *testing.T) *runAdmissionEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	main, err := store.OpenMain(ctx, dir)
	if err != nil {
		t.Fatalf("打开主库失败: %v", err)
	}
	t.Cleanup(func() { _ = main.Close() })
	sessions, err := store.OpenSessionStore(store.SessionStoreOptions{DataDir: dir, MaxOpen: 4})
	if err != nil {
		t.Fatalf("打开会话库失败: %v", err)
	}
	t.Cleanup(func() { _ = sessions.Close() })
	bus := events.NewBus(100, 32)
	t.Cleanup(bus.Close)

	provider := llm.NewFakeProvider()
	provider.Delay = 0
	engine, err := newRunAdmissionEngine(t, main, sessions, bus, provider)
	if err != nil {
		t.Fatalf("构造引擎失败: %v", err)
	}
	hub := &fakeHub{online: map[string]bool{}}
	svc := NewRunService(RunServiceOptions{
		Main: main, Engine: engine, Sessions: sessions, Hub: hub,
		// 未选模型的 Run 不进引擎，需本层自己发终态事件（前端据此停转圈）
		Events: bus,
	})
	return &runAdmissionEnv{svc: svc, main: main, sessions: sessions, hub: hub, bus: bus, ctx: ctx}
}

// addDesktopWorkspace 插入一台桌面设备 + 其工作空间，返回 workspaceID。
func (e *runAdmissionEnv) addDesktopWorkspace(t *testing.T, devID, wsID string) {
	t.Helper()
	d := &model.Device{
		ID: devID, Name: "设备-" + devID, Kind: model.DeviceKindDesktop, Platform: "test",
		Status: model.DeviceOffline, ProtocolVersion: model.DefaultDeviceProtocolVersion,
		TokenHash: "hash-" + devID, PairedAt: store.NowMillis(),
	}
	if err := e.main.Devices().Create(e.ctx, d); err != nil {
		t.Fatalf("插入设备失败: %v", err)
	}
	w := &model.Workspace{
		ID: wsID, Name: "空间-" + wsID, Kind: model.WorkspaceKindDesktop, DeviceID: devID,
		CreatedAt: store.NowMillis(), UpdatedAt: store.NowMillis(),
	}
	if err := e.main.Workspaces().Create(e.ctx, w); err != nil {
		t.Fatalf("插入工作空间失败: %v", err)
	}
}

// countMessages 会话库内的消息条数（用于断言「未落库」）。
func (e *runAdmissionEnv) countMessages(t *testing.T, sessionID string) int {
	t.Helper()
	sdb, err := e.sessions.Acquire(e.ctx, sessionID)
	if err != nil {
		// 会话库文件尚未创建 = 零消息，符合预期。
		return 0
	}
	msgs, err := sdb.Messages().List(e.ctx, 0, 100)
	if err != nil {
		return 0
	}
	return len(msgs)
}

// waitMessages 轮询等待会话的消息计数增长（异步执行，不依赖会话库句柄）。
//
// 为什么用主库的 message_count 而不是枚举会话库消息：
// 会话库文件由异步 goroutine 打开，Windows 下句柄时序不稳；主库摘要在
// 用户消息落库后由 TouchMessage 回写，是更稳定的观测点。
func (e *runAdmissionEnv) waitMessages(t *testing.T, sessionID string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s, err := e.main.Sessions().Get(e.ctx, sessionID)
		if err == nil && s.MessageCount > 0 {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// waitRunDone 等待 Run 从进行中表注销（异步执行结束）。
func (e *runAdmissionEnv) waitRunDone(t *testing.T, runID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.svc.mu.Lock()
		_, running := e.svc.cancels[runID]
		e.svc.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("Run %s 在超时内未终结（不致命，可能是调度慢）", runID)
}

// TestCreateRunRejectedWhenOwnerDeviceOffline 核心用例：设备离线 → 拒绝且消息不落库。
func TestCreateRunRejectedWhenOwnerDeviceOffline(t *testing.T) {
	env := newRunAdmissionEnv(t)
	env.addDesktopWorkspace(t, "dev-1", "ws-1")

	sess := &model.Session{
		ID: "sess-offline", Title: "离线会话",
		WorkspaceID: "ws-1", AccessMode: "full", ModelRef: "fake-model",
	}
	if err := env.main.Sessions().Create(env.ctx, sess); err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	// 设备离线（hub 中不存在）
	env.hub.online["dev-1"] = false

	_, err := env.svc.CreateRun(env.ctx, "sess-offline", "你好", "fake-model")
	if err == nil {
		t.Fatal("设备离线时应拒绝发起 Run，却成功了")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code != apperr.CodeDeviceOffline {
		t.Fatalf("错误码应为 %q，得到 %v", apperr.CodeDeviceOffline, err)
	}
	// 关键断言：消息绝不落库。
	if n := env.countMessages(t, "sess-offline"); n != 0 {
		t.Fatalf("离线拒绝时用户消息不得落库，实际有 %d 条", n)
	}
}

// TestCreateRunAllowedWhenOwnerDeviceOnline 设备在线 → 正常受理。
func TestCreateRunAllowedWhenOwnerDeviceOnline(t *testing.T) {
	env := newRunAdmissionEnv(t)
	env.addDesktopWorkspace(t, "dev-1", "ws-1")
	sess := &model.Session{
		ID: "sess-online", Title: "在线会话",
		WorkspaceID: "ws-1", AccessMode: "full", ModelRef: "fake-model",
	}
	if err := env.main.Sessions().Create(env.ctx, sess); err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	env.hub.online["dev-1"] = true

	run, err := env.svc.CreateRun(env.ctx, "sess-online", "你好", "fake-model")
	if err != nil {
		t.Fatalf("设备在线时应可发起 Run，却失败: %v", err)
	}
	if run == nil || run.ID == "" {
		t.Fatal("应返回有效 Run")
	}
	// 用户消息由异步 goroutine 落库，轮询等待（避免依赖调度时序）。
	if !env.waitMessages(t, "sess-online", 3*time.Second) {
		t.Fatal("在线发起后用户消息应已落库")
	}
}

// TestCreateRunServerWorkspaceUnaffectedByDeviceOffline 服务端空间不受任何设备离线影响（R5）。
func TestCreateRunServerWorkspaceUnaffectedByDeviceOffline(t *testing.T) {
	env := newRunAdmissionEnv(t)
	sess := &model.Session{
		ID: "sess-srv", Title: "服务端会话",
		WorkspaceID: store.BuiltinWorkspaceServerID, AccessMode: "full", ModelRef: "fake-model",
	}
	if err := env.main.Sessions().Create(env.ctx, sess); err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	// 无任何在线设备。
	run, err := env.svc.CreateRun(env.ctx, "sess-srv", "你好", "fake-model")
	if err != nil {
		t.Fatalf("服务端内置空间应恒可对话，却失败: %v", err)
	}
	if run == nil || run.ID == "" {
		t.Fatal("应返回有效 Run")
	}
	// 等待 Run 终结，确保会话库文件句柄在所有平台上都能释放（Windows 下必需）。
	env.waitRunDone(t, run.ID)
}

// TestCreateRunUnboundDeviceStillAllowedButNoTools 未绑定设备的会话沿用既有行为（不因 R2 被拦）。
//
// 设计边界：R2 只拦「设备离线」这一种在线状态问题。未绑定/设备已删/已解绑
// 属于归属异常，它们由 resolveToolPolicy 判 none（工具全禁）——见下方策略断言。
//
// 🚨 L1 语义变更（2026-12，勿回退）：归属异常**不再允许继续发起 Run**。
// 旧行为是「对话照发、工具全禁」，但 RunRequest.ExecutionDeviceID 会被静默填成空串，
// 一旦策略判定有任何漂移，工具就会落到服务端本地执行（用户实测故障）。
// 现在改为 fail-closed：归属解析失败 ⇒ 本次 Run 立即以 failed 终态收口 + 返回明确错误，
// 绝不留下一个「执行面为空 = 允许本地执行」的 Run。
func TestCreateRunUnboundDeviceFailsClosedWithoutLocalExecution(t *testing.T) {
	env := newRunAdmissionEnv(t)
	w := &model.Workspace{
		ID: "ws-unbound", Name: "未绑定空间", Kind: model.WorkspaceKindDesktop,
		CreatedAt: store.NowMillis(), UpdatedAt: store.NowMillis(),
	}
	if err := env.main.Workspaces().Create(env.ctx, w); err != nil {
		t.Fatalf("插入工作空间失败: %v", err)
	}
	sess := &model.Session{
		ID: "sess-unbound", Title: "未绑定会话",
		WorkspaceID: "ws-unbound", AccessMode: "full", ModelRef: "fake-model",
	}
	if err := env.main.Sessions().Create(env.ctx, sess); err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}

	// 工具策略仍是 none（能力天花板不变）。
	policy, reason := env.svc.resolveToolPolicy(env.ctx, sess)
	if policy != "none" {
		t.Fatalf("未绑定设备的会话工具策略应为 none，得到 %s（reason=%q）", policy, reason)
	}
	// L1：发起 Run 必须被拒绝（fail-closed），且给出归属错误而非笼统内部错误。
	_, err := env.svc.CreateRun(env.ctx, "sess-unbound", "你好", "fake-model")
	if err == nil {
		t.Fatal("未绑定设备的工作空间必须拒绝发起 Run（不得降级到服务端本地执行）")
	}
	if !errors.Is(err, ErrExecutionHostUnbound) {
		t.Fatalf("错误应为 ErrExecutionHostUnbound，得到 %v", err)
	}
	// Run 必须已被收口为 failed 终态，不能留下孤儿 pending（否则 active-run 永远命中）。
	assertRunFailedTerminal(t, env, "sess-unbound", "execution_host_unresolved")
}

// assertRunFailedTerminal 断言归属异常的 Run 已被收口：无未终结 Run 残留，
// 且主库投影 last_run_status 已是 failed（前端徽标与恢复扫描都靠它）。
func assertRunFailedTerminal(t *testing.T, env *runAdmissionEnv, sessionID, wantStopReason string) {
	t.Helper()
	sdb, err := env.sessions.Acquire(env.ctx, sessionID)
	if err != nil {
		t.Fatalf("打开会话库失败: %v", err)
	}
	runs, err := sdb.Runs().ListUnfinished(env.ctx)
	if err != nil {
		t.Fatalf("列举未终结 Run 失败: %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("归属异常时不得留下未终结 Run（孤儿 pending 会让 active-run 永远命中），实际残留 %d 条", len(runs))
	}
	s, err := env.main.Sessions().Get(env.ctx, sessionID)
	if err != nil {
		t.Fatalf("读取会话摘要失败: %v", err)
	}
	if s.LastRunStatus != model.RunFailed {
		t.Fatalf("主库投影 last_run_status 应为 %q，得到 %q（stop_reason 期望 %q）",
			model.RunFailed, s.LastRunStatus, wantStopReason)
	}
}

// TestCreateRunDanglingWorkspaceFailsClosed 悬空 workspace_id ⇒ 拒绝发起 + Run 收口为 failed。
func TestCreateRunDanglingWorkspaceFailsClosed(t *testing.T) {
	env := newRunAdmissionEnv(t)
	sess := &model.Session{
		ID: "sess-dangling", Title: "悬空会话",
		WorkspaceID: "ws-gone", AccessMode: "full", ModelRef: "fake-model",
	}
	if err := env.main.Sessions().Create(env.ctx, sess); err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}

	_, err := env.svc.CreateRun(env.ctx, "sess-dangling", "你好", "fake-model")
	if err == nil {
		t.Fatal("悬空 workspace_id 必须拒绝发起 Run（不得降级到服务端本地执行）")
	}
	if !errors.Is(err, ErrExecutionHostDangling) {
		t.Fatalf("错误应为 ErrExecutionHostDangling，得到 %v", err)
	}
	assertRunFailedTerminal(t, env, "sess-dangling", "execution_host_unresolved")
}
