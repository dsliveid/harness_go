package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"harness-go/internal/agent"
	"harness-go/internal/approval"
	"harness-go/internal/auth"
	"harness-go/internal/device"
	"harness-go/internal/events"
	"harness-go/internal/llm"
	"harness-go/internal/observ"
	"harness-go/internal/prompt"
	"harness-go/internal/secret"
	"harness-go/internal/service"
	"harness-go/internal/store"
	"harness-go/internal/tokenizer"
)

// newTestServer 组装完整链路（store → agent → service → api）用于端到端测试。
func newTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv, token, _ := newTestServerWithDevices(t)
	return srv, token
}

// newTestServerWithDevices 同 newTestServer，但额外返回设备用例（C-6 租约端点测试需要直接操作租约）。
func newTestServerWithDevices(t *testing.T) (*httptest.Server, string, *service.DeviceService) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	mainStore, err := store.OpenMain(ctx, dir)
	if err != nil {
		t.Fatalf("打开主库失败: %v", err)
	}
	sessionStore, err := store.OpenSessionStore(store.SessionStoreOptions{DataDir: dir, MaxOpen: 8})
	if err != nil {
		t.Fatalf("打开会话库失败: %v", err)
	}
	bus := events.NewBus(1000, 256)
	gate := approval.NewGate(2 * time.Second)

	// fake provider 无延迟：Run 会瞬间完成，正好验证「订阅晚到也能补发历史」
	provider := llm.NewFakeProvider()
	provider.Delay = 0

	// 阶段 C-6：会话租约管理器（引擎在 Execute 中 Acquire/Renew/Release）。
	// Hub 由下方 SetHub 后置注入，打破「引擎 → 租约 → 网关」的构造期循环。
	deviceLeases := service.NewLeaseAdapter(mainStore, nil)

	engine, err := agent.New(agent.Deps{
		Sessions: service.NewSessionProvider(sessionStore),
		Summary:  service.NewSummaryWriter(mainStore),
		Events:   bus,
		Models:   &testResolver{provider: provider},
		Builder: prompt.NewBuilder(tokenizer.NewHeuristic(), prompt.Limits{
			MaxDeferredIndex: 60,
			MaxSOP:           6,
		}),
		Gate:     gate,
		Leases:   deviceLeases,
		MaxSteps: 5,
		// 审批规则合并器（会话级 + 项目级下发）：与生产装配一致，验证项目规则真正进闸门
		Rules: service.NewApprovalPolicy(mainStore, sessionStore),
	})
	if err != nil {
		t.Fatalf("创建引擎失败: %v", err)
	}

	tokenSvc := auth.NewService(auth.Options{Main: mainStore})
	user, _, err := tokenSvc.EnsureBootstrapUser(ctx, "admin", "test-password-123")
	if err != nil {
		t.Fatalf("创建初始账号失败: %v", err)
	}
	_ = user
	plain, _, err := tokenSvc.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatalf("生成初始令牌失败: %v", err)
	}

	sessionSvc := service.NewSessionService(mainStore, sessionStore)
	// 对话附件：装配到 RunService 与路由，供集成测试走真实上传→发送链路。
	attachmentSvc := service.NewAttachmentService(service.AttachmentServiceOptions{DataDir: dir})
	runSvc := service.NewRunService(service.RunServiceOptions{
		Main:        mainStore,
		Sessions:    sessionStore,
		Engine:      engine,
		SystemBase:  "你是测试助手",
		Gate:        gate, // B-3：审批决策端点
		Attachments: attachmentSvc,
	})
	maintenanceSvc := service.NewMaintenanceService(mainStore, sessionStore, runSvc, gate.PendingCount)

	cipher, err := secret.New(make([]byte, secret.KeySize))
	if err != nil {
		t.Fatalf("创建密钥失败: %v", err)
	}
	providerSvc := service.NewProviderService(service.ProviderServiceOptions{Main: mainStore, Cipher: cipher})
	settingsSvc := service.NewSettingsService(mainStore)
	// 核心 SOP：出厂内置 + 运行时覆盖（dataDir 即 t.TempDir，天然隔离）。
	// 与生产装配同口径：启停 / 规划模式来自 settings 表（后置注入，打破构造循环）。
	sopSvc := service.NewSOPService(dir, 800)
	sopSvc.SetDisabledProvider(settingsSvc.DisabledSOPs)
	sopSvc.SetPlanModeProvider(settingsSvc.PlanMode)
	logSvc := service.NewLogService("", 100)
	// 阶段 C-2：设备域（配对 / 列表 / 吊销），TTL 120s
	// 阶段 C-6：会话租约（Hub 由 SetHub 后置注入，打破构造期循环）
	deviceSvc := service.NewDeviceService(service.DeviceServiceOptions{
		Main:    mainStore,
		Enabled: true,
		PairTTL: 120 * time.Second,
		Leases:  deviceLeases,
	})
	// 阶段 C-3：WS 网关（在线注册表 + 心跳超时 + 升级/读写循环）
	deviceHub := device.NewHub(device.HubOptions{
		OfflineAfter: 45 * time.Second,
		OnOnline:     deviceSvc.MarkOnline,
		OnHeartbeat:  deviceSvc.RecordHeartbeat,
		OnOffline:    deviceSvc.MarkOffline,
	})
	deviceSvc.SetDisconnector(deviceHub)
	// C-6：租约管理器接入在线连接表（抢占时向旧端推送 lease.revoked）
	deviceLeases.SetHub(deviceHub)
	deviceGW := device.NewGateway(device.GatewayOptions{
		Hub:          deviceHub,
		Authenticate: deviceSvc.Authenticate,
		Heartbeat:    15 * time.Second,
		OfflineAfter: 45 * time.Second,
	})

	logger := observ.NewLogger("error", "text", io.Discard)
	router := NewRouter(Deps{
		Version:     "test",
		Log:         logger,
		Sessions:    sessionSvc,
		Runs:        runSvc,
		Maintenance: maintenanceSvc,
		Providers:   providerSvc,
		Settings:    settingsSvc,
		Logs:        logSvc,
		Devices:     deviceSvc,
		DeviceWS:    deviceGW,
		Projects:    service.NewProjectService(mainStore),
		// 工作空间域：删除语义（migrate_refs）与「移除后刷新复活」回归依赖它装配。
		Workspaces: service.NewWorkspaceService(mainStore, deviceHub),
		// 对话附件端点（上传/下载）依赖它。
		Attachments: attachmentSvc,
		// 核心 SOP：出厂内置 + 运行时覆盖（dataDir 即 t.TempDir，天然隔离）。
		// 与生产装配同口径：启停与规划模式来自 settings 表（后置注入）。
		SOP:  sopSvc,
		Bus:  bus,
		Auth: tokenSvc,
		AuthConfig: AuthConfig{
			SSOEnabled:   true,
			SSOMode:      "plain",
			SessionTTL:   time.Hour,
			SecureCookie: false,
			SSOLimiter:   auth.NewLimiter(5, time.Minute),
		},
		VerifyToken: tokenSvc.VerifyToken,
	})

	srv := httptest.NewServer(router)
	t.Cleanup(func() {
		srv.Close()
		deviceHub.CloseAll("测试结束")
		bus.Close()
		_ = sessionStore.Close()
		_ = mainStore.Close()
	})
	return srv, plain, deviceSvc
}

type testResolver struct{ provider llm.Provider }

func (r *testResolver) Resolve(context.Context, string) (llm.Provider, string, error) {
	return r.provider, "fake-model", nil
}

func doJSON(t *testing.T, method, url, token string, body any, wantStatus int, out any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s 请求失败: %v", method, url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s %s 期望 %d，得到 %d: %s", method, url, wantStatus, resp.StatusCode, raw)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
	}
}

// activeRun 端点语义：无进行中 Run 不是 404（返回 200 + run_id 空串），有则回真实 run_id。
//
// 该端点是「刷新后界面看不到进行中状态」缺陷的服务端事实来源，语义一旦漂移
// （例如改成 404）前端恢复链路会静默失效，故用测试锁死契约。
func TestActiveRunEndpoint(t *testing.T) {
	srv, token := newTestServer(t)

	var sess struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "活跃 Run 测试", "model_ref": "fake-model"}, http.StatusCreated, &sess)

	// ① 空闲会话：200 + run_id 空串（**不是 404**）
	var idle struct {
		RunID  string `json:"run_id"`
		Status string `json:"status"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID+"/active-run", token,
		nil, http.StatusOK, &idle)
	if idle.RunID != "" {
		t.Fatalf("空闲会话不应有进行中 Run，得到 %q", idle.RunID)
	}

	// ② 起 Run 后（fake provider 极快，此处只校验端点可正常读取且形态正确）：
	//    不强断言「必然处于 running」—— 时序不稳会变成 flaky 测试。
	var runResp struct {
		RunID string `json:"run_id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/"+sess.ID+"/runs", token,
		map[string]any{"input": "你好"}, http.StatusAccepted, &runResp)
	if runResp.RunID == "" {
		t.Fatal("run_id 为空")
	}
	// 排空 SSE，确保 Run 走到终态后再查（终态会话必须回到「无进行中 Run」）
	_ = collectSSE(t, srv.URL, token, sess.ID, runResp.RunID)

	var after struct {
		RunID  string `json:"run_id"`
		Status string `json:"status"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID+"/active-run", token,
		nil, http.StatusOK, &after)
	if after.RunID != "" {
		t.Fatalf("Run 已终态，active-run 应为空，得到 %q（status=%s）", after.RunID, after.Status)
	}
}

// 全链路：healthz → 鉴权 → 建会话 → 起 Run → SSE 收流 → 消息落库 → 统计。
func TestEndToEndChatFlow(t *testing.T) {
	srv, token := newTestServer(t)

	// ① healthz 免鉴权
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&health)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || health["status"] != "ok" {
		t.Fatalf("healthz 异常: %d %v", resp.StatusCode, health)
	}
	if health["protocol_version"] != observ.ProtocolVersion {
		t.Fatalf("healthz 应暴露 protocol_version: %v", health)
	}

	// ② 无令牌 → 401
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions", "", nil, http.StatusUnauthorized, nil)
	// ③ 错误令牌 → 401（不区分原因）
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions", "hgt_wrong", nil, http.StatusUnauthorized, nil)

	// ④ 建会话
	var sess struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		ModelRef string `json:"model_ref"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "端到端测试", "model_ref": "fake-model"}, http.StatusCreated, &sess)
	if sess.ID == "" {
		t.Fatal("会话 ID 为空")
	}

	// ⑤ 起 Run → 202
	var runResp struct {
		RunID  string `json:"run_id"`
		Status string `json:"status"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/"+sess.ID+"/runs", token,
		map[string]any{"input": "你好"}, http.StatusAccepted, &runResp)
	if runResp.RunID == "" {
		t.Fatal("run_id 为空")
	}

	// ⑥ SSE 收事件（fake provider 无延迟，Run 可能已完成 —— 验证历史补发）
	sseEvents := collectSSE(t, srv.URL, token, sess.ID, runResp.RunID)
	if len(sseEvents) == 0 {
		t.Fatal("未收到任何 SSE 事件")
	}
	var types []string
	var deltas strings.Builder
	for _, ev := range sseEvents {
		types = append(types, ev.Type)
		if ev.Type == string(events.TypeMessageDelta) {
			var p struct {
				Delta string `json:"delta"`
			}
			_ = json.Unmarshal([]byte(ev.Data), &p)
			deltas.WriteString(p.Delta)
		}
	}
	joined := strings.Join(types, ",")
	for _, want := range []string{
		string(events.TypeMessageStart),
		string(events.TypeMessageDelta),
		string(events.TypeMessageEnd),
		string(events.TypeRunStatus),
		string(events.TypeResync),
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("事件流缺少 %s，实际: %s", want, joined)
		}
	}
	// fake provider 回显的是「最后一条 user 消息全文」，而引擎会把本轮可变尾段
	// （步数进度提示 / 思考语言锚定）拼在该 user 消息之前，故回显正文会带上
	// 「收到：（系统提示：……）\n\n你好」这类前置尾段。
	// 断言只应校验「用户原文被完整回显」，不能假设回显正文以用户输入开头。
	if !strings.Contains(deltas.String(), "收到：") || !strings.Contains(deltas.String(), "你好") {
		t.Fatalf("delta 拼接结果异常: %q", deltas.String())
	}

	// ⑦ Run 终态
	var run struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID+"/runs/"+runResp.RunID, token,
		nil, http.StatusOK, &run)
	if run.Status != "completed" {
		t.Fatalf("Run 应为 completed，得到 %s", run.Status)
	}

	// ⑧ 消息落库（DB 才是权威）：user + assistant
	var msgs struct {
		Items []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
			Seq     int64  `json:"seq"`
		} `json:"items"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID+"/messages", token,
		nil, http.StatusOK, &msgs)
	if len(msgs.Items) != 2 {
		t.Fatalf("应落 2 条消息（user + assistant），得到 %d", len(msgs.Items))
	}
	if msgs.Items[0].Role != "user" || msgs.Items[0].Content != "你好" {
		t.Fatalf("第 1 条应为用户消息: %+v", msgs.Items[0])
	}
	// 助手回复 = fake 回显（含引擎拼在本轮 user 消息前的可变尾段，如思考语言锚定），
	// 因此只断言「角色 + 用户原文被回显」，不断言正文前缀。
	if msgs.Items[1].Role != "assistant" ||
		!strings.Contains(msgs.Items[1].Content, "收到：") ||
		!strings.Contains(msgs.Items[1].Content, "你好") {
		t.Fatalf("第 2 条应为助手回复: %+v", msgs.Items[1])
	}
	if msgs.Items[1].Seq != 2 {
		t.Fatalf("seq 应递增为 2，得到 %d", msgs.Items[1].Seq)
	}

	// ⑨ 会话列表只读主库，摘要列已回写
	var list struct {
		Items []struct {
			ID           string `json:"id"`
			MessageCount int64  `json:"message_count"`
			LastRunState string `json:"last_run_status"`
		} `json:"items"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions", token, nil, http.StatusOK, &list)
	if len(list.Items) != 1 {
		t.Fatalf("应列出 1 个会话，得到 %d", len(list.Items))
	}
	if list.Items[0].MessageCount != 2 {
		t.Fatalf("摘要 message_count 应为 2，得到 %d", list.Items[0].MessageCount)
	}
	if list.Items[0].LastRunState != "completed" {
		t.Fatalf("摘要 last_run_status 应为 completed，得到 %q", list.Items[0].LastRunState)
	}

	// ⑩ 维护统计（双库视图）
	var stats struct {
		ProtocolVersion string `json:"protocol_version"`
		Sessions        int64  `json:"sessions"`
		OpenSessionDBs  int    `json:"open_session_dbs"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/settings/maintenance", token, nil, http.StatusOK, &stats)
	if stats.Sessions != 1 || stats.OpenSessionDBs < 1 {
		t.Fatalf("统计异常: %+v", stats)
	}

	// ⑪ 删除会话 → 204，再取 → 404
	doJSON(t, http.MethodDelete, srv.URL+"/api/v1/sessions/"+sess.ID, token, nil, http.StatusNoContent, nil)
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID, token, nil, http.StatusNotFound, nil)
}

// 请求体字段漂移必须被拒绝（DisallowUnknownFields）。
func TestUnknownFieldRejected(t *testing.T) {
	srv, token := newTestServer(t)
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "x", "unknown_field": 1}, http.StatusBadRequest, nil)
}

// 不存在的会话 → 404。
func TestSessionNotFound(t *testing.T) {
	srv, token := newTestServer(t)
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/nope", token, nil, http.StatusNotFound, nil)
}

// 归档 / 取消归档（对齐桌面端「归档中心」）：状态落库，列表携带 archived_at，刷新语义不丢。
func TestSessionArchiveRoundTrip(t *testing.T) {
	srv, token := newTestServer(t)

	var sess struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "归档测试"}, http.StatusCreated, &sess)

	// 新会话未归档
	var before struct {
		ArchivedAt *int64 `json:"archived_at"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID, token, nil, http.StatusOK, &before)
	if before.ArchivedAt != nil {
		t.Fatalf("新会话不应已归档: %v", *before.ArchivedAt)
	}

	// 归档 → 204，archived_at 有值
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/"+sess.ID+"/archive", token, nil, http.StatusNoContent, nil)
	var archived struct {
		ArchivedAt *int64 `json:"archived_at"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID, token, nil, http.StatusOK, &archived)
	if archived.ArchivedAt == nil || *archived.ArchivedAt == 0 {
		t.Fatal("归档后 archived_at 应有值")
	}
	// 列表仍返回该会话（归档由前端分组），且带 archived_at
	var list struct {
		Items []struct {
			ID         string `json:"id"`
			ArchivedAt *int64 `json:"archived_at"`
		} `json:"items"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions?limit=100", token, nil, http.StatusOK, &list)
	found := false
	for _, it := range list.Items {
		if it.ID == sess.ID {
			found = true
			if it.ArchivedAt == nil {
				t.Fatal("列表行应携带 archived_at")
			}
		}
	}
	if !found {
		t.Fatal("归档会话应仍在列表中（前端负责分组）")
	}

	// 幂等：重复归档仍 204
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/"+sess.ID+"/archive", token, nil, http.StatusNoContent, nil)

	// 取消归档 → archived_at 清空
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/"+sess.ID+"/unarchive", token, nil, http.StatusNoContent, nil)
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/"+sess.ID+"/unarchive", token, nil, http.StatusNoContent, nil)
	var after struct {
		ArchivedAt *int64 `json:"archived_at"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID, token, nil, http.StatusOK, &after)
	if after.ArchivedAt != nil {
		t.Fatalf("取消归档后 archived_at 应为空: %v", *after.ArchivedAt)
	}

	// 不存在的会话 → 404
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/nope/archive", token, nil, http.StatusNotFound, nil)
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/nope/unarchive", token, nil, http.StatusNotFound, nil)
}

// 访问模式 PATCH 落库（confirm/full）：引擎每次审批实时重读，运行中切换立即生效。
func TestSessionAccessModePatch(t *testing.T) {
	srv, token := newTestServer(t)

	var sess struct {
		ID         string `json:"id"`
		AccessMode string `json:"access_mode"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "访问模式测试"}, http.StatusCreated, &sess)
	if sess.AccessMode != "confirm" {
		t.Fatalf("新会话默认应为 confirm，得到 %q", sess.AccessMode)
	}

	// 切 full → 落库可读
	doJSON(t, http.MethodPatch, srv.URL+"/api/v1/sessions/"+sess.ID, token,
		map[string]any{"access_mode": "full"}, http.StatusNoContent, nil)
	var got struct {
		AccessMode string `json:"access_mode"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID, token, nil, http.StatusOK, &got)
	if got.AccessMode != "full" {
		t.Fatalf("切 full 后应读到 full，得到 %q", got.AccessMode)
	}

	// 切回 confirm
	doJSON(t, http.MethodPatch, srv.URL+"/api/v1/sessions/"+sess.ID, token,
		map[string]any{"access_mode": "confirm"}, http.StatusNoContent, nil)
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID, token, nil, http.StatusOK, &got)
	if got.AccessMode != "confirm" {
		t.Fatalf("切回 confirm 后应读到 confirm，得到 %q", got.AccessMode)
	}

	// 非法值 → 400，且不改动现值
	doJSON(t, http.MethodPatch, srv.URL+"/api/v1/sessions/"+sess.ID, token,
		map[string]any{"access_mode": "yolo"}, http.StatusBadRequest, nil)
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/sessions/"+sess.ID, token, nil, http.StatusOK, &got)
	if got.AccessMode != "confirm" {
		t.Fatalf("非法值不应改动现值，得到 %q", got.AccessMode)
	}

	// 不存在的会话 → 404
	doJSON(t, http.MethodPatch, srv.URL+"/api/v1/sessions/nope", token,
		map[string]any{"access_mode": "full"}, http.StatusNotFound, nil)
}

// 运行中引导端点：Run 不在运行中 → 409；空输入 → 400（fake provider 瞬时完成，
// 注册后立即结束，因此这里只覆盖失败分支；回灌机制由 agent 包 TestEngineGuidanceInjectedAtTurnBoundary 覆盖）。
func TestRunGuidanceValidation(t *testing.T) {
	srv, token := newTestServer(t)

	var sess struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "引导测试"}, http.StatusCreated, &sess)

	// Run 不存在 → 409（引导通道已注销/从未注册）
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/"+sess.ID+"/runs/nope/guidance", token,
		map[string]any{"input": "引导"}, http.StatusConflict, nil)

	// 空 Run id → 路由层 405（ServeMux 拒绝空路径段）
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/"+sess.ID+"/runs//guidance", token,
		map[string]any{"input": "引导"}, http.StatusMethodNotAllowed, nil)
}

// 空输入 → 400。
func TestCreateRunRequiresInput(t *testing.T) {
	srv, token := newTestServer(t)
	var sess struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "t", "model_ref": "m"}, http.StatusCreated, &sess)
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions/"+sess.ID+"/runs", token,
		map[string]any{"input": ""}, http.StatusBadRequest, nil)
}

// 限流：连续超过 burst 后返回 429。
func TestRateLimit(t *testing.T) {
	srv, token := newTestServer(t)
	limited := false
	for i := 0; i < 60; i++ {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/sessions", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("连续请求应触发限流 429")
	}
}

// ============ SSE 辅助 ============

type sseEvent struct {
	Seq  int64
	Type string
	Data string
}

// collectSSE 读取 SSE 直到 resync 事件或流关闭。
func collectSSE(t *testing.T, baseURL, token, sid, rid string) []sseEvent {
	t.Helper()
	url := baseURL + "/api/v1/sessions/" + sid + "/runs/" + rid + "/events"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("SSE 连接失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("SSE 状态码 %d: %s", resp.StatusCode, raw)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type 应为 text/event-stream，得到 %s", ct)
	}

	var out []sseEvent
	var cur sseEvent
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			if n, err := strconv.ParseInt(strings.TrimPrefix(line, "id: "), 10, 64); err == nil {
				cur.Seq = n
			}
		case strings.HasPrefix(line, "event: "):
			cur.Type = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.Data = strings.TrimPrefix(line, "data: ")
		case line == "":
			if cur.Type != "" {
				out = append(out, cur)
				if cur.Type == string(events.TypeResync) {
					return out
				}
				cur = sseEvent{}
			}
		}
	}
	return out
}
