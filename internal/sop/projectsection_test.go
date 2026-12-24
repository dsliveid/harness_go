package sop

import (
	"strings"
	"testing"
)

// ============ 为什么需要这组测试 ============
//
// 本文件的断言逐条对齐老版本 harness_mini
// （src-tauri/src/agent/mod.rs:3834-3890 的 project_section_* 系列测试），
// 目的是防止 harness_go 的关联项目注入在后续演进中被悄悄改坏。
//
// 最容易回归的三处，都在这里钉死：
//  1. 空关联列表**绝不能**产出空标题（否则每轮 prompt 都带一段「## 关联项目」却无内容）；
//  2. ghost 目录（关联的目录在本系统里不是项目）必须**只注入说明**，不能报错丢条目；
//  3. 优先级声明**只在本次有本项目约束时**出现，否则是对上方不存在段落的悬空引用。

// TestComposeLinksSectionEmpty 空关联列表必须返回空串（不产生空标题）。
func TestComposeLinksSectionEmpty(t *testing.T) {
	if got := ComposeLinksSection("本项目约束", nil); got != "" {
		t.Fatalf("空关联列表应返回空串，得到 %q", got)
	}
	if got := ComposeLinksSection("本项目约束", []ResolvedLink{}); got != "" {
		t.Fatalf("空切片应返回空串，得到 %q", got)
	}
}

// TestComposeLinksSectionContainsLinksAndPrecedence 有本项目约束时：
// 段标题、条目路径与说明、对方约束、优先级声明都必须出现。
func TestComposeLinksSectionContainsLinksAndPrecedence(t *testing.T) {
	links := []ResolvedLink{
		{Name: "harness_mini", Path: `F:\WorkSpace\Other\harness_mini`, Description: "老版本，桌面端实现参考"},
	}
	s := ComposeLinksSection("本项目约束正文", links)

	for _, want := range []string{
		"## 关联项目",
		"本项目与以下项目存在关联",
		"### harness_mini（F:\\WorkSpace\\Other\\harness_mini）",
		"老版本，桌面端实现参考",
		"**优先级**",
		"以关联项目为准",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("缺少 %q，实际内容：\n%s", want, s)
		}
	}
}

// TestComposeLinksSectionSkipsEmptyParts 无本项目约束时：
// 不出现优先级声明（避免悬空引用），但关联段本身必须存在。
//
// 这条对齐老版本 project_section_skips_empty_parts：
// 「无自身约束、仅关联 → 不出现约束标题，也不出现悬空的优先级声明」。
func TestComposeLinksSectionSkipsEmptyParts(t *testing.T) {
	links := []ResolvedLink{
		{Name: "tools", Path: `D:\c`, Description: "工具库"},
	}
	s := ComposeLinksSection("", links)

	if strings.Contains(s, "优先级") {
		t.Fatalf("无本项目约束时不应出现优先级声明，实际内容：\n%s", s)
	}
	if !strings.Contains(s, "## 关联项目") {
		t.Fatalf("关联段必须存在，实际内容：\n%s", s)
	}
	if !strings.Contains(s, "工具库") {
		t.Fatalf("说明必须保留，实际内容：\n%s", s)
	}
}

// TestComposeLinksSectionGhostKeepsDescription ghost 目录（对方非本系统项目、
// 反查不到约束）必须仍被注入，只是没有「该项目自身约束」子段。
func TestComposeLinksSectionGhostKeepsDescription(t *testing.T) {
	links := []ResolvedLink{
		{Name: "ghost", Path: `D:\ghost`, Description: "无实体目录", Constraints: ""},
	}
	s := ComposeLinksSection("", links)

	if !strings.Contains(s, "无实体目录") {
		t.Fatalf("ghost 目录的说明必须保留，实际内容：\n%s", s)
	}
	if strings.Contains(s, "该项目自身约束") {
		t.Fatalf("ghost 目录不应出现自身约束子段，实际内容：\n%s", s)
	}
}

// TestComposeLinksSectionInjectsLinkedConstraints 关联命中另一个本系统项目时，
// 必须注入其自身约束（这是老版本方案里最有价值的一段）。
func TestComposeLinksSectionInjectsLinkedConstraints(t *testing.T) {
	links := []ResolvedLink{
		{Name: "B", Path: `D:\b`, Description: "依赖 B", Constraints: "B 的规范"},
	}
	s := ComposeLinksSection("", links)

	if !strings.Contains(s, "该项目自身约束（同样必须遵守）：") {
		t.Fatalf("必须出现自身约束子段，实际内容：\n%s", s)
	}
	if !strings.Contains(s, "B 的规范") {
		t.Fatalf("必须注入对方约束正文，实际内容：\n%s", s)
	}
}

// TestComposeLinksSectionFallsBackToPathBase 未显式给 Name 时用路径末段兜底，
// 保证标题永不为空（Windows 混用分隔符也必须能取到）。
func TestComposeLinksSectionFallsBackToPathBase(t *testing.T) {
	cases := map[string]string{
		`F:\WorkSpace\Other\harness_mini`: "harness_mini",
		`F:\WorkSpace\Other\harness_mini/`: "harness_mini",
		`/home/dev/harness_mobile`:         "harness_mobile",
	}
	for path, wantName := range cases {
		s := ComposeLinksSection("", []ResolvedLink{{Path: path, Description: "x"}})
		if !strings.Contains(s, "### "+wantName+"（") {
			t.Fatalf("路径 %q 应回落到展示名 %q，实际内容：\n%s", path, wantName, s)
		}
	}
}
