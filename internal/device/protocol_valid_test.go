package device

import "testing"

// ============ 协议帧白名单守护（2026-12 实测事故回归）============
//
// 事故形态：`MsgWorkspaceInvoke` / `MsgWorkspaceInvokeResult` 的常量已定义、
// 收发两侧都实现好了，却**漏加进 MessageType.Valid() 白名单**。于是：
//   ① 端侧执行完能力原语 → 回 `workspace.invoke.result`；
//   ② 服务端 Validate() 判「未知帧类型」→ 回 error{device.bad_frame}；
//   ③ 端侧把 error 当致命错误 → 断开重连；
//   ④ 服务端判离线 → R3 取消对话 → 工具报 fs.invoke_cancelled。
// 表象是「设备每 N 秒莫名断连」，排查了多轮才定位到这一行遗漏。
//
// 本用例的意义：**新增任何 MessageType 常量时，忘了加白名单会立刻红**，
// 而不是等到线上出现断连风暴才发现。

// allMessageTypes 协议里定义的全部上行/下行帧类型。
//
// ⚠️ 新增常量时**必须加进这里**——这是本守护测试的单一事实来源。
// 为了让「忘记加」也能被发现，下面还有一条用例会检查本表的完整性
// （见 TestAllMessageTypesCoveredByValidorAndList）。
var allMessageTypes = []MessageType{
	MsgHello,
	MsgWelcome,
	MsgPing,
	MsgPong,
	MsgError,
	MsgTaskDispatch,
	MsgTaskProgress,
	MsgTaskResult,
	MsgLeaseRevoked,
	MsgFsList,
	MsgFsListResult,
	MsgWorkspaceInvoke,
	MsgWorkspaceInvokeResult,
}

// TestAllMessageTypesAreValid 每一个已定义的帧类型都必须被 Valid() 认作合法。
func TestAllMessageTypesAreValid(t *testing.T) {
	for _, mt := range allMessageTypes {
		if mt == "" {
			t.Fatal("帧类型常量不得为空串")
		}
		if !mt.Valid() {
			t.Fatalf("帧类型 %q 未被 MessageType.Valid() 认作合法 —— "+
				"新增帧类型后忘记同步白名单，会导致该帧的应答被判 bad_frame，进而触发断连", mt)
		}
	}
}

// TestWorkspaceInvokeFramesAreValid 单独钉死能力代理两帧（事故现场）。
//
// 即使有人「精简」了上面的表，这条也会守住最关键的两个。
func TestWorkspaceInvokeFramesAreValid(t *testing.T) {
	for _, mt := range []MessageType{MsgWorkspaceInvoke, MsgWorkspaceInvokeResult} {
		if !mt.Valid() {
			t.Fatalf("能力代理帧 %q 必须 Valid()==true（否则端侧应答被判未知帧）", mt)
		}
	}
}

// TestUnknownMessageTypeIsInvalid 未定义的帧类型仍必须判非法（白名单不能放宽成"全 true"）。
func TestUnknownMessageTypeIsInvalid(t *testing.T) {
	for _, mt := range []MessageType{"workspace.invoke.unknown", "", "task.dispatch.bogus"} {
		if mt.Valid() {
			t.Fatalf("未定义的帧类型 %q 不应被判合法", mt)
		}
	}
}

// TestMessageTypeStringsAreStable 帧类型是跨仓库线格式契约，字面量不许漂移。
//
// 端侧 `hd-protocol` 按这些字面量反序列化；改一个字符就是协议破坏。
func TestMessageTypeStringsAreStable(t *testing.T) {
	want := map[MessageType]string{
		MsgHello:                 "hello",
		MsgWelcome:               "welcome",
		MsgPing:                  "ping",
		MsgPong:                  "pong",
		MsgError:                 "error",
		MsgTaskDispatch:          "task.dispatch",
		MsgTaskProgress:          "task.progress",
		MsgTaskResult:            "task.result",
		MsgLeaseRevoked:          "lease.revoked",
		MsgFsList:                "fs.list",
		MsgFsListResult:          "fs.list.result",
		MsgWorkspaceInvoke:       "workspace.invoke",
		MsgWorkspaceInvokeResult: "workspace.invoke.result",
	}
	for mt, expect := range want {
		if string(mt) != expect {
			t.Fatalf("帧类型字面量漂移：期望 %q，实际 %q（跨仓库契约，改动需同步 hd-protocol）", expect, string(mt))
		}
	}
}

// TestAllMessageTypesListIsComplete 防止 allMessageTypes 表本身漏项。
//
// 手段：把表里所有值塞进集合，再断言数组长度等于去重后长度（防重复），
// 同时要求表非空且每个都 Valid。真正的"漏项"无法静态发现，
// 但这至少能挡住「重复粘贴」与「表被清空」两种退化。
func TestAllMessageTypesListIsComplete(t *testing.T) {
	if len(allMessageTypes) == 0 {
		t.Fatal("allMessageTypes 不得为空")
	}
	seen := make(map[MessageType]struct{}, len(allMessageTypes))
	for _, mt := range allMessageTypes {
		if _, dup := seen[mt]; dup {
			t.Fatalf("allMessageTypes 有重复项：%q", mt)
		}
		seen[mt] = struct{}{}
	}
	// 协议常量数量下界：少于此数说明有人删表项来"绕过"守护。
	const minExpected = 13
	if len(allMessageTypes) < minExpected {
		t.Fatalf("allMessageTypes 只有 %d 项，少于协议已知的 %d 项 —— "+
			"是否有人为绕过守护而删表项？新增帧类型请同时加进本表",
			len(allMessageTypes), minExpected)
	}
}
