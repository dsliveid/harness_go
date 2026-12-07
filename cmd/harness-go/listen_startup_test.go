package main

import (
	"net"
	"testing"
)

// ============ 启动日志必须可信（2026-12 可观测性补强）============
//
// 缺陷形态：原实现先打「harness-go 已启动」再调 `server.ListenAndServe()`。
// 端口被占用（或绑定失败）时，日志照样报「已启动」，而实际根本不可连 ——
// 方向正好相反，排障时会被彻底误导（2026-12 实测：端侧报连不上 127.0.0.1:5611，
// 服务端日志却像是正常启动过）。
//
// 修法：先显式 `net.Listen`，失败即返回错误；成功后才打启动日志。
// 本用例钉死「监听失败必须能被检测到」这一前提。

// TestListenFailsWhenPortOccupied 端口被占用时必须返回错误，
// 而不是静默拿到一个不可用的监听（这决定了启动日志能否可信）。
func TestListenFailsWhenPortOccupied(t *testing.T) {
	// 先用 :0 拿一个空闲端口，再占住它。
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("首次监听失败: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })

	addr := first.Addr().String()

	// 同地址再次监听必须失败（Windows/Linux 行为一致：addr in use）。
	second, err := net.Listen("tcp", addr)
	if err == nil {
		_ = second.Close()
		t.Fatalf("端口 %s 已被占用，第二次监听却成功了 —— "+
			"若如此，启动日志将无法区分「真的起来了」与「端口冲突」", addr)
	}
}

// TestListenReportsActualAddr 断言成功监听后能取到实际地址。
//
// 启动日志用 ln.Addr() 而非 cfg.Server.Addr：端口写 0 时两者不同，
// 只打配置值会让人找不到服务实际在哪。
func TestListenReportsActualAddr(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	actual := ln.Addr().String()
	if actual == "" {
		t.Fatal("实际监听地址不能为空（否则启动日志无法指示真实端口）")
	}
	if _, port, splitErr := net.SplitHostPort(actual); splitErr != nil || port == "0" {
		t.Fatalf("实际监听地址应含已分配的端口，得到 %q（err=%v）", actual, splitErr)
	}
}
