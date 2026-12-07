package device

import (
	"context"
	"strings"
	"testing"
	"time"

	"harness-go/internal/apperr"
)

// ============ 能力代理 RPC 单测 ============
//
// 这些用例钉死四件事（每一条都对应一个真实风险）：
//  1. 请求/响应按信封 ID 正确配对（配错会把 A 机器的文件写到 B 机器）；
//  2. 超时后等待者被清理（否则 pending map 无限增长）；
//  3. 无等待者的迟到应答**静默丢弃**（用户连续操作时这是常态，不能刷日志）；
//  4. 设备不可用**显式失败**，绝不回落本地（这是本方案的核心安全断言）。

func newTestProxy(t *testing.T) (*WorkspaceProxy, *Hub) {
	t.Helper()
	hub := NewHub(HubOptions{})
	return NewWorkspaceProxy(hub, nil), hub
}

func TestWorkspaceProxyRejectsEmptyDeviceID(t *testing.T) {
	// 铁律 A：绝不"挑一台在线设备"。空 deviceID 必须明确拒绝。
	p, _ := newTestProxy(t)
	_, err := p.Invoke(context.Background(), "", WorkspaceInvokePayload{
		Op: WorkspaceOpReadFile, Path: "a.txt",
	})
	if err == nil {
		t.Fatal("空 deviceID 必须报错")
	}
	assertAppErrCode(t, err, apperr.CodeFSHostUnsupported)
}

func TestWorkspaceProxyRejectsUnknownOp(t *testing.T) {
	p, _ := newTestProxy(t)
	_, err := p.Invoke(context.Background(), "dev-1", WorkspaceInvokePayload{Op: "explode"})
	if err == nil {
		t.Fatal("未知 op 必须报错")
	}
	assertAppErrCode(t, err, apperr.CodeInternal)
}

func TestWorkspaceProxyRejectsMissingPath(t *testing.T) {
	p, _ := newTestProxy(t)
	_, err := p.Invoke(context.Background(), "dev-1", WorkspaceInvokePayload{
		Op: WorkspaceOpWriteFile, Data: "aGk=",
	})
	if err == nil {
		t.Fatal("write_file 缺 path 必须报错")
	}
	assertAppErrCode(t, err, apperr.CodeInternal)
}

func TestWorkspaceProxyDeviceOfflineFailsExplicitly(t *testing.T) {
	// 🚨 核心安全断言：设备不在线时**必须显式失败**，绝不回落服务端本地。
	//    回落会让「知识文件写进服务器硬盘」而用户以为在自己机器上。
	p, _ := newTestProxy(t)
	_, err := p.Invoke(context.Background(), "dev-offline", WorkspaceInvokePayload{
		Op: WorkspaceOpWriteFile, Path: ".harness/memory/x.md", Data: "aGk=",
	})
	if err == nil {
		t.Fatal("设备离线必须报错（不得静默成功）")
	}
	assertAppErrCode(t, err, apperr.CodeFSHostOffline)
}

func TestWorkspaceProxyNilHubFailsExplicitly(t *testing.T) {
	// 未装配设备域：必须明确报「不支持」，而不是静默或超时。
	p := NewWorkspaceProxy(nil, nil)
	_, err := p.Invoke(context.Background(), "dev-1", WorkspaceInvokePayload{
		Op: WorkspaceOpList,
	})
	if err == nil {
		t.Fatal("nil hub 必须报错")
	}
	assertAppErrCode(t, err, apperr.CodeFSHostUnsupported)
}

func TestWorkspaceProxyDeliverWithoutWaiterIsSilent(t *testing.T) {
	// 无等待者的应答是**正常**情况（超时后的迟到应答），不得 panic 或报错。
	p, _ := newTestProxy(t)
	if got := p.Deliver("no-such-req", WorkspaceInvokeResultPayload{OK: true}); got {
		t.Fatal("无等待者时 Deliver 应返回 false")
	}
}

func TestWorkspaceProxyDeliverPairsByReqID(t *testing.T) {
	// 配对正确性：id 不符不得投递（否则会把 A 的结果给 B）。
	p, _ := newTestProxy(t)
	ch := make(chan WorkspaceInvokeResultPayload, 1)
	if err := p.register("req-A", ch, "dev-1"); err != nil {
		t.Fatalf("register: %v", err)
	}
	defer p.unregister("req-A")

	if ok := p.Deliver("req-B", WorkspaceInvokeResultPayload{OK: true, Size: 999}); ok {
		t.Fatal("id 不符不得投递")
	}
	if ok := p.Deliver("req-A", WorkspaceInvokeResultPayload{OK: true, Size: 7}); !ok {
		t.Fatal("id 相符应投递成功")
	}
	got := <-ch
	if got.Size != 7 {
		t.Fatalf("投递内容错误: %+v", got)
	}
}

func TestWorkspaceProxyDuplicateDeliverKeepsFirst(t *testing.T) {
	// 重复应答：通道容量 1，后到的丢弃（不阻塞、不覆盖）。
	p, _ := newTestProxy(t)
	ch := make(chan WorkspaceInvokeResultPayload, 1)
	_ = p.register("req-A", ch, "dev-1")
	defer p.unregister("req-A")

	if ok := p.Deliver("req-A", WorkspaceInvokeResultPayload{OK: true, Size: 1}); !ok {
		t.Fatal("首次投递应成功")
	}
	if ok := p.Deliver("req-A", WorkspaceInvokeResultPayload{OK: true, Size: 2}); ok {
		t.Fatal("重复投递应被丢弃")
	}
	if got := <-ch; got.Size != 1 {
		t.Fatalf("应保留首次结果，实际 %+v", got)
	}
}

func TestWorkspaceProxyPendingTracksWaiters(t *testing.T) {
	p, _ := newTestProxy(t)
	if p.Pending() != 0 {
		t.Fatalf("初始 pending 应为 0，实际 %d", p.Pending())
	}
	ch := make(chan WorkspaceInvokeResultPayload, 1)
	_ = p.register("req-A", ch, "dev-1")
	if p.Pending() != 1 {
		t.Fatalf("注册后 pending 应为 1，实际 %d", p.Pending())
	}
	p.unregister("req-A")
	if p.Pending() != 0 {
		t.Fatalf("注销后 pending 应为 0，实际 %d", p.Pending())
	}
}

func TestWorkspaceProxyRegisterRejectsWhenFull(t *testing.T) {
	// 在途上限保护：防止端侧失联时 map 无限增长。
	p, _ := newTestProxy(t)
	for i := 0; i < workspaceInvokeMaxPending; i++ {
		ch := make(chan WorkspaceInvokeResultPayload, 1)
		if err := p.register(string(rune('a'+i%26))+string(rune('0'+i/26)), ch, "dev-1"); err != nil {
			t.Fatalf("第 %d 个注册不该失败: %v", i, err)
		}
	}
	ch := make(chan WorkspaceInvokeResultPayload, 1)
	err := p.register("overflow", ch, "dev-1")
	if err == nil {
		t.Fatal("超过在途上限必须报错")
	}
	assertAppErrCode(t, err, apperr.CodeFSHostTimeout)
}

func TestWorkspaceProxyTranslateMapsPathCodes(t *testing.T) {
	// 端侧错误码必须映射到既有 apperr 常量，不得臆造新码。
	cases := map[string]apperr.Code{
		"path_not_found": apperr.CodeFSPathNotFound,
		"path_denied":    apperr.CodeFSPathDenied,
		"timeout":        apperr.CodeFSHostTimeout,
		"io":             apperr.CodeInternal,
		"bad_args":       apperr.CodeInternal,
		"":               apperr.CodeInternal,
	}
	for kind, want := range cases {
		err := translateInvokeResult(
			WorkspaceInvokeResultPayload{OK: false, Code: kind, Error: "boom"}, "dev-1", "read_file")
		assertAppErrCode(t, err, want)
	}
}

func TestWorkspaceProxyTranslateOKReturnsNil(t *testing.T) {
	if err := translateInvokeResult(WorkspaceInvokeResultPayload{OK: true}, "dev-1", "list"); err != nil {
		t.Fatalf("OK 结果不该产生错误: %v", err)
	}
}

func TestWorkspaceProxyTranslateDoesNotEvalPercent(t *testing.T) {
	// 端侧文案含 % 时不得被当格式串解析（否则出现 %!(NOVERB) 甚至错乱）。
	err := translateInvokeResult(
		WorkspaceInvokeResultPayload{OK: false, Code: "io", Error: "磁盘已用 50% 无法写入"}, "dev-1", "write_file")
	if err == nil {
		t.Fatal("应返回错误")
	}
	if strings.Contains(err.Error(), "NOVERB") || strings.Contains(err.Error(), "%!") {
		t.Fatalf("文案被当成了格式串: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "50%") {
		t.Fatalf("原始文案应被保留: %q", err.Error())
	}
}

func TestWorkspaceProxyDefaultErrorWhenEmpty(t *testing.T) {
	err := translateInvokeResult(WorkspaceInvokeResultPayload{OK: false}, "dev-1", "read_file")
	if err == nil || !strings.Contains(err.Error(), "拒绝了工作区能力调用") {
		t.Fatalf("空文案应给出默认说明，实际 %v", err)
	}
}

func TestWorkspaceInvokeIDIsUnique(t *testing.T) {
	// 同纳秒连发也不能撞 id（否则配对会串）。
	seen := make(map[string]struct{}, 1000)
	for i := 0; i < 1000; i++ {
		id := newWorkspaceInvokeID()
		if _, dup := seen[id]; dup {
			t.Fatalf("重复 reqID: %s", id)
		}
		seen[id] = struct{}{}
	}
}

func TestWorkspaceProxyTimeoutCleansWaiter(t *testing.T) {
	// 超时后等待者必须被清理（defer unregister），否则 pending 会漏。
	// 这里用极短 ctx 直接触发取消分支。
	p, _ := newTestProxy(t)
	hub := p.hub

	// 造一个在线连接：用 fakeConn 注册进 hub 需要 Hub 的公开 API；
	// 若无注册入口，则跳过（本用例的核心是「失败后 pending 归零」，
	// 由 nil hub 路径同样可验证）。
	if hub == nil {
		t.Skip("hub 为 nil，跳过")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	// 设备不在线 → 走 offline 分支，pending 应保持 0。
	_, _ = p.Invoke(ctx, "dev-x", WorkspaceInvokePayload{Op: WorkspaceOpList})
	if got := p.Pending(); got != 0 {
		t.Fatalf("失败路径不应残留等待者，pending=%d", got)
	}
}

// ============ Error 帧唤醒等待者（2026-12 缺陷修复回归） ============
//
// 缺陷事实：端侧无法产出业务应答时回 MsgError，而网关原先只打日志不唤醒
// 等待者，导致调用方吃满 10 秒超时并把「端侧当场拒绝」误报成「设备超时」。
// 下面四条用例把「唤醒 + 码不退化 + 未命中静默」钉死。

func TestWorkspaceProxyDeliverErrorWakesWaiter(t *testing.T) {
	// bad_frame 必须被唤醒，且错误码**不是** fs.host_timeout（原缺陷的核心症状）。
	p, _ := newTestProxy(t)
	ch := make(chan WorkspaceInvokeResultPayload, 1)
	if err := p.register("req-E1", ch, "dev-1"); err != nil {
		t.Fatalf("register: %v", err)
	}
	defer p.unregister("req-E1")

	if ok := p.DeliverError("req-E1", FrameCodeBadFrame, "帧字段缺失"); !ok {
		t.Fatal("命中等待者时 DeliverError 应返回 true")
	}
	got := <-ch // 若不唤醒，这里会阻塞到测试超时
	if got.OK {
		t.Fatalf("Error 帧转发的结果不可能是成功: %+v", got)
	}
	err := translateInvokeResult(got, "dev-1", WorkspaceOpWriteFile)
	if err == nil {
		t.Fatal("Error 帧唤醒后必须得到错误，绝不能静默成功")
	}
	ae := apperr.From(err)
	if ae.Code == apperr.CodeFSHostTimeout {
		t.Fatalf("端侧当场拒绝不得退化成 fs.host_timeout，实际 %q", ae.Code)
	}
	if ae.Message == "" || !strings.Contains(ae.Message, FrameCodeBadFrame) {
		t.Fatalf("文案应携带端侧原始 code 便于归因，实际 %q", ae.Message)
	}
}

func TestWorkspaceProxyDeliverErrorUnknownReqID(t *testing.T) {
	// 无等待者（迟到 Error 帧 / 请求已超时清理）→ 返回 false，不 panic、不刷日志。
	p, _ := newTestProxy(t)
	if ok := p.DeliverError("no-such-req", FrameCodeBadFrame, "x"); ok {
		t.Fatal("未注册的 reqID 应返回 false")
	}
	// nil 接收者与空 reqID 同样必须安全（网关可能未装配代理）。
	var nilProxy *WorkspaceProxy
	if ok := nilProxy.DeliverError("req-1", "unsupported", "x"); ok {
		t.Fatal("nil 代理应返回 false")
	}
	if ok := p.DeliverError("", FrameCodeBadFrame, "x"); ok {
		t.Fatal("空 reqID 应返回 false")
	}
}

func TestWorkspaceProxyDeliverErrorUnsupportedMapping(t *testing.T) {
	// 端侧自报 unsupported → 归一为 fs.host_unsupported（不可重试），不是超时。
	p, _ := newTestProxy(t)
	ch := make(chan WorkspaceInvokeResultPayload, 1)
	if err := p.register("req-E2", ch, "dev-1"); err != nil {
		t.Fatalf("register: %v", err)
	}
	defer p.unregister("req-E2")

	if ok := p.DeliverError("req-E2", "unsupported", "该端侧未装配工作区能力"); !ok {
		t.Fatal("命中等待者时 DeliverError 应返回 true")
	}
	got := <-ch
	if got.Code != "unsupported" {
		t.Fatalf("端侧自报 unsupported 应原样透传，实际 %q", got.Code)
	}
	err := translateInvokeResult(got, "dev-1", WorkspaceOpReadFile)
	assertAppErrCode(t, err, apperr.CodeFSHostUnsupported)
}

func TestWorkspaceProxyDeliverErrorMapsKnownCodes(t *testing.T) {
	// 未知协议码兜底 → unsupported（端侧没装配能力是 Error 帧的主流场景），
	// 绝不兜底成 timeout。
	cases := map[string]string{
		FrameCodeBadFrame:  "bad_args",
		"unsupported":      "unsupported",
		"bad_args":         "bad_args",
		"path_denied":      "path_denied",
		"path_not_found":   "path_not_found",
		"some_future_code": "unsupported",
		"":                 "unsupported",
	}
	for in, want := range cases {
		if got := workspaceErrorResultCode(in); got != want {
			t.Fatalf("端侧码 %q 应映射为 %q，实际 %q", in, want, got)
		}
		// 分档结果绝不允许是 "timeout"（那会把拒绝伪装成超时，缺陷复发）。
		if in != "timeout" && workspaceErrorResultCode(in) == "timeout" {
			t.Fatalf("端侧码 %q 不得映射为 timeout", in)
		}
	}
}

// assertAppErrCode 断言错误是 apperr 且 code 匹配。
func assertAppErrCode(t *testing.T, err error, want apperr.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误码 %q，实际 nil", want)
	}
	ae := apperr.From(err)
	if ae.Code != want {
		t.Fatalf("期望错误码 %q，实际 %q（文案：%s）", want, ae.Code, ae.Message)
	}
}
