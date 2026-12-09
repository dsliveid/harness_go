package hostimpl

// lookup_tool 会话投影端口的接线与 fail-closed 语义回归测试。
//
// 事故背景（2026-12，会话 d9763577）：lookup_tool 的名录读的是全局注册表全量，
// 而真正注入给模型的工具集是按会话归属设备 capabilities 投影的。
// 于是模型看到 run_command（全局 core 档）就直接调用，被端侧硬闸
// device_tool_not_installed 拒绝（不可重试）。
//
// 本文件钉死两条：
//  1. 注入了投影源且 ctx 有会话锚点 → 采用投影结果；
//  2. 无投影源 / 无会话锚点 / 投影源自己判不出 → 一律 ok=false（fail-closed）。

import (
	"context"
	"testing"

	"harness-go/pkg/toolapi"
)

// TestToolSpecsForSessionRequiresCallInfo 无会话锚点的 ctx 不得产生投影。
//
// 理由：无 SessionID 就无从判定"哪个设备"，此时若回落全量注册表，
// 就是把本设备没装的工具列成可用 —— 正是被修复的误导来源。
func TestToolSpecsForSessionRequiresCallInfo(t *testing.T) {
	h := New(Options{})
	called := false
	h.SetToolSpecsForSession(func(_ context.Context) ([]toolapi.Spec, bool) {
		called = true
		return []toolapi.Spec{{Name: "read_file"}}, true
	})

	if _, ok := h.ToolSpecsForSession(context.Background()); ok {
		t.Fatal("无会话锚点时必须 ok=false（fail-closed）")
	}
	if called {
		t.Fatal("无会话锚点时不应调用投影源（避免无意义的库查询）")
	}
}

// TestToolSpecsForSessionNotWired 未注入投影源时必须诚实说"判不了"。
func TestToolSpecsForSessionNotWired(t *testing.T) {
	h := New(Options{})
	ctx := toolapi.WithCallInfo(context.Background(), toolapi.CallInfo{SessionID: "s1"})
	if _, ok := h.ToolSpecsForSession(ctx); ok {
		t.Fatal("未注入投影源时必须 ok=false")
	}
}

// TestToolSpecsForSessionUsesProjection 有锚点且注入投影源时采用投影结果。
func TestToolSpecsForSessionUsesProjection(t *testing.T) {
	h := New(Options{})
	h.SetToolSpecs(func() []toolapi.Spec {
		return []toolapi.Spec{{Name: "read_file"}, {Name: "run_command"}}
	})
	h.SetToolSpecsForSession(func(_ context.Context) ([]toolapi.Spec, bool) {
		return []toolapi.Spec{{Name: "read_file"}}, true
	})

	ctx := toolapi.WithCallInfo(context.Background(), toolapi.CallInfo{SessionID: "s1"})
	specs, ok := h.ToolSpecsForSession(ctx)
	if !ok {
		t.Fatal("有锚点+有投影源时必须 ok=true")
	}
	if len(specs) != 1 || specs[0].Name != "read_file" {
		t.Fatalf("应采用投影结果（只 read_file），实际 %+v", specs)
	}
}

// TestToolSpecsForSessionFailClosedPropagates 投影源自己判不出时不得伪造结果。
func TestToolSpecsForSessionFailClosedPropagates(t *testing.T) {
	h := New(Options{})
	h.SetToolSpecs(func() []toolapi.Spec { return []toolapi.Spec{{Name: "read_file"}} })
	h.SetToolSpecsForSession(func(_ context.Context) ([]toolapi.Spec, bool) {
		return nil, false // 会话查不到 / 设备归属解析失败
	})
	ctx := toolapi.WithCallInfo(context.Background(), toolapi.CallInfo{SessionID: "s1"})
	if specs, ok := h.ToolSpecsForSession(ctx); ok || specs != nil {
		t.Fatalf("投影源判不出时必须 (nil,false)，实际 (%+v,%v)", specs, ok)
	}
}
