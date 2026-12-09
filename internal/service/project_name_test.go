package service

// 项目名称留空时的兜底命名（2026-12 需求：建项目可不填名称，自动取目录名）。
//
// 本文件守住四条不可退化的约束：
//  1. name 留空 + path 有值 → 项目名 = 目录 basename（这是本次需求的正面断言）；
//  2. URL/Windows 两种分隔符都要认（服务端跑 Linux、客户端下发 `D:\a\b` 是常态，
//     退化成 filepath.Base 会把整条路径当名字）；
//  3. 末尾分隔符要裁掉（`D:\a\proj\` → `proj`），否则名字尾随空格/空串；
//  4. 名称与路径**同时为空**仍必须 400 —— 不允许落出无意义的空项目。

import (
	"context"
	"testing"
)

// 名称留空 + 目录有值 → 自动用目录名，且能落库读回（不只是返回值对）。
func TestCreateProjectDerivesNameFromPath(t *testing.T) {
	ctx := context.Background()
	projSvc, _, _ := newProjectTestEnv(t)

	p, err := projSvc.Create(ctx, "   ", `D:\WorkSpace\Other\harness_go`, "confirm", "")
	if err != nil {
		t.Fatalf("留空名称应能创建，实际失败: %v", err)
	}
	if p.Name != "harness_go" {
		t.Fatalf("项目名应回落目录名 harness_go，实际 %q", p.Name)
	}

	list, err := projSvc.List(ctx)
	if err != nil {
		t.Fatalf("列出项目失败: %v", err)
	}
	if len(list) != 1 || list[0].Name != "harness_go" {
		t.Fatalf("落库读回的项目名应为 harness_go，实际 %+v", list)
	}
}

// 两种分隔符 + 末尾分隔符都要正确取到目录名。
func TestProjectNameFromPath(t *testing.T) {
	cases := []struct{ in, want string }{
		{`D:\WorkSpace\Other\harness_go`, "harness_go"},
		{`D:\WorkSpace\Other\harness_go\`, "harness_go"}, // 末尾反斜杠
		{"/home/me/harness_go", "harness_go"},
		{"/home/me/harness_go/", "harness_go"}, // 末尾正斜杠
		{"  /home/me/proj  ", "proj"},          // 两侧空白
		{"relative-dir", "relative-dir"},       // 无分隔符
		// 纯根路径：裁尾分隔符后是空串，退回原路径本身（对齐历史 filepath.Base("/")=="/"）。
		// 关键是不能变成空串 —— 否则「在根目录建项目」会被误判成「名称与路径都为空」。
		{"/", "/"},
		{`D:\`, "D:"},
		{"", ""},
	}
	for _, c := range cases {
		if got := projectNameFromPath(c.in); got != c.want {
			t.Fatalf("projectNameFromPath(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// 名称与目录同时为空仍必须 400：不能让留空名称的口子把空项目放进来。
func TestCreateProjectRejectsEmptyNameAndPath(t *testing.T) {
	ctx := context.Background()
	projSvc, _, _ := newProjectTestEnv(t)

	_, err := projSvc.Create(ctx, "", "   ", "confirm", "")
	if !isInvalidArg(t, err) {
		t.Fatalf("名称与路径同时为空应返回 invalid_argument，实际 %v", err)
	}
}
