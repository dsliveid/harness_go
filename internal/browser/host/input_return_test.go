package host

// 本文件是 2026-12 端到端实测发现的**真实缺陷**的回归测试。
//
// # 缺陷形态（务必别再犯）
//
// `ServerHost.Input` 的 `case InputClick:` 分支末尾**缺少 `return nil`**，
// 控制流穿过 switch 落到函数末尾的「不支持的输入类型」错误返回。表现极其反直觉：
//
//	点击其实**已经成功执行**（CDP 发了 mousePressed/mouseReleased，journal 里也有记录），
//	但 HTTP 接口返回 500「不支持的输入类型: "click"（期望 "click"/...）」——
//	文案自相矛盾（说不支持 click，而期望值第一个就是 click），
//	排查时还会发现 `ev.Kind == InputClick` 判定为 true 却仍报错。
//
// 根因不是枚举/解码问题，只是**缺一行 return**。
//
// # 为什么测试要用「无会话」路径也能守住
//
// Input 的第一步是 `h.state(sessionID)`，会话不存在会**先**返回「会话不存在」，
// 因此无法用不存在的会话触发这个缺陷。这里改用真实浏览器（本机有 Chromium 时）
// 走完整链路；本机无浏览器则跳过（CI 环境），保证不因缺少外部依赖而红。

import (
	"context"
	"testing"
)

// TestInputAllKindsReachTarget 每种输入类型都必须**正常返回**（不再报「不支持的输入类型」）。
//
// 这是缺陷的直接回归：缺陷存在时，`click` 会返回
// `不支持的输入类型: "click"`，而本测试要求 err == nil。
func TestInputAllKindsReachTarget(t *testing.T) {
	bin, err := ProbeExecutable()
	if err != nil {
		t.Skipf("本机无 Chromium，跳过（CI 环境正常）：%v", err)
	}

	host := NewServerHost(bin, nil)
	sid := "b_test_input"
	ctx := context.Background()
	if err := host.Start(ctx, sid, "data:text/html,<h1>hi</h1><input id=i>"); err != nil {
		t.Fatalf("启动会话失败: %v", err)
	}
	defer func() { _ = host.Close(ctx, sid) }()

	// 5 种输入类型逐一验证：任何一种返回「不支持的输入类型」都说明分派表有穿透缺陷。
	cases := []InputEvent{
		{Kind: InputClick, X: 10, Y: 10},
		{Kind: InputMove, X: 12, Y: 14},
		{Kind: InputType, Text: "abc"},
		{Kind: InputKey, Key: "Tab"},
		{Kind: InputScroll, DX: 0, DY: 20},
	}
	for _, ev := range cases {
		if err := host.Input(ctx, sid, ev); err != nil {
			t.Fatalf("输入 %q 应当成功，实际报错: %v\n"+
				"若错误是「不支持的输入类型」，说明该 case 分支缺少 return（控制流穿透到函数末尾）",
				string(ev.Kind), err)
		}
	}

	// 反向验证：非法类型仍必须被明确拒绝（不能因为修 bug 而把校验也去掉）。
	if err := host.Input(ctx, sid, InputEvent{Kind: "not-a-kind"}); err == nil {
		t.Fatal("非法输入类型必须报错，不能静默成功")
	}
}

// TestInputClickWritesJournalAndReturnsNil 点击成功后必须返回 nil **且**留下 journal 记录。
//
// 这条同时锁住两件事：
//  1. 副作用确实发生了（journal 有 click）；
//  2. 返回值与副作用一致 —— 缺陷的怪异之处正是「副作用发生了但返回错误」。
func TestInputClickWritesJournalAndReturnsNil(t *testing.T) {
	bin, err := ProbeExecutable()
	if err != nil {
		t.Skipf("本机无 Chromium，跳过（CI 环境正常）：%v", err)
	}

	host := NewServerHost(bin, nil)
	sid := "b_test_click_journal"
	ctx := context.Background()
	if err := host.Start(ctx, sid, "data:text/html,<h1>hi</h1>"); err != nil {
		t.Fatalf("启动会话失败: %v", err)
	}
	defer func() { _ = host.Close(ctx, sid) }()

	if err := host.Input(ctx, sid, InputEvent{Kind: InputClick, X: 20, Y: 20}); err != nil {
		t.Fatalf("点击应成功，实际: %v", err)
	}
	snap, err := host.Snapshot(ctx, sid)
	if err != nil {
		t.Fatalf("取快照失败: %v", err)
	}
	found := false
	for _, ev := range snap.Journal {
		if ev.Data["action"] == "click" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("点击后应有 journal 记录，实际: %+v", snap.Journal)
	}
}
