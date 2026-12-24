package service

import (
	"context"
	"strings"
	"testing"

	"harness-go/internal/model"
	"harness-go/internal/store"
)

// ============ 为什么需要这组测试 ============
//
// 本文件钉死「关联项目 / 项目自身约束 → prompt 注入」这条链路，防止 2026-12
// 之前的缺陷回归：CRUD 与 UI 都在，但**没有任何注入代码**，用户填的配置
// 只存不用，Agent 一次都读不到。
//
// 断言覆盖四类最容易回归的行为：
//  1. 纯对话（projectID 为空）→ 不注入、不打库；
//  2. 无关联条目 → 只有约束段（或全空）；
//  3. 关联命中本系统另一项目 → 注入对方自身约束 + 优先级声明；
//  4. 路径大小写 / 分隔符 / 末尾分隔符差异 → 仍能命中（Windows 真实场景）。

// newLinkTestStore 造一个最小主库。
func newLinkTestStore(t *testing.T) *store.MainStore {
	t.Helper()
	main, err := store.OpenMain(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("打开主库失败: %v", err)
	}
	t.Cleanup(func() { _ = main.Close() })
	return main
}

// createProject 建一个项目并写入约束，返回项目。
func createProject(t *testing.T, main *store.MainStore, name, path, constraints string) *model.Project {
	t.Helper()
	ctx := context.Background()
	p := &model.Project{
		ID:          "proj-" + name,
		Name:        name,
		Path:        path,
		Constraints: constraints,
	}
	if err := main.Projects().Create(ctx, p); err != nil {
		t.Fatalf("建项目 %s 失败: %v", name, err)
	}
	return p
}

// TestBuildProjectSectionEmptyProjectID 纯对话会话（无项目）必须零注入。
func TestBuildProjectSectionEmptyProjectID(t *testing.T) {
	main := newLinkTestStore(t)
	s := &RunService{main: main}

	if got := s.buildProjectSection(context.Background(), "").String(); got != "" {
		t.Fatalf("纯对话不应注入任何项目段，得到 %q", got)
	}
}

// TestBuildProjectSectionConstraintsOnly 只有项目自身约束、没有关联时，
// 只应出现约束段，且不得出现关联段。
func TestBuildProjectSectionConstraintsOnly(t *testing.T) {
	main := newLinkTestStore(t)
	ctx := context.Background()
	proj := createProject(t, main, "P", `D:\p`, "禁止使用全局变量")

	s := &RunService{main: main}
	got := s.buildProjectSection(ctx, proj.ID).String()

	if !strings.Contains(got, "## 项目约束（必须严格遵守）") {
		t.Fatalf("应注入约束段，实际：%q", got)
	}
	if !strings.Contains(got, "禁止使用全局变量") {
		t.Fatalf("应注入约束正文，实际：%q", got)
	}
	if strings.Contains(got, "## 关联项目") {
		t.Fatalf("无关联条目时不应出现关联段，实际：%q", got)
	}
}

// TestBuildProjectSectionResolvesLinkedConstraints 关联命中本系统另一项目时，
// 必须注入对方约束，并在本项目有约束时输出优先级声明。
func TestBuildProjectSectionResolvesLinkedConstraints(t *testing.T) {
	main := newLinkTestStore(t)
	ctx := context.Background()

	a := createProject(t, main, "A", `D:\a`, "A 的规范")
	createProject(t, main, "B", `D:\b`, "B 的规范")

	if _, err := main.Projects().AddLink(ctx, a.ID, `D:\b`, "依赖 B"); err != nil {
		t.Fatalf("加关联失败: %v", err)
	}
	// ghost：本系统里不存在的目录 → 只注入说明，不报错
	if _, err := main.Projects().AddLink(ctx, a.ID, `D:\ghost`, "无实体目录"); err != nil {
		t.Fatalf("加 ghost 关联失败: %v", err)
	}

	s := &RunService{main: main}
	got := s.buildProjectSection(ctx, a.ID).String()

	for _, want := range []string{
		"## 项目约束（必须严格遵守）",
		"A 的规范",
		"## 关联项目",
		"依赖 B",
		"B 的规范",    // 对方项目约束按路径反查命中
		"无实体目录",    // ghost 说明保留
		"以关联项目为准", // A 有约束 → 优先级声明出现
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺少 %q，实际内容：\n%s", want, got)
		}
	}
	// ghost 不应带出「该项目自身约束」子段（它没有对应项目）
	if n := strings.Count(got, "该项目自身约束"); n != 1 {
		t.Fatalf("只有 B 应带自身约束子段，实际出现 %d 次，内容：\n%s", n, got)
	}
}

// TestBuildProjectSectionNoPrecedenceWithoutOwnConstraints 本项目无约束时，
// 即便有关联条目也不得输出优先级声明（避免对不存在段落的悬空引用）。
func TestBuildProjectSectionNoPrecedenceWithoutOwnConstraints(t *testing.T) {
	main := newLinkTestStore(t)
	ctx := context.Background()

	a := createProject(t, main, "A", `D:\a`, "")
	if _, err := main.Projects().AddLink(ctx, a.ID, `D:\c`, "工具库"); err != nil {
		t.Fatalf("加关联失败: %v", err)
	}

	s := &RunService{main: main}
	got := s.buildProjectSection(ctx, a.ID).String()

	if strings.Contains(got, "优先级") {
		t.Fatalf("本项目无约束时不应出现优先级声明，实际：\n%s", got)
	}
	if !strings.Contains(got, "## 关联项目") {
		t.Fatalf("关联段必须存在，实际：\n%s", got)
	}
}

// TestFindConstraintsByPathTolerance 路径写法差异仍应命中（Windows 真实场景）。
func TestFindConstraintsByPathTolerance(t *testing.T) {
	projects := []model.Project{
		{ID: "p1", Path: `D:\Work\Proj`, Constraints: "项目规范"},
	}

	cases := []string{
		`D:\Work\Proj`,
		`D:\Work\Proj\`,  // 末尾分隔符
		`d:\work\proj`,   // 大小写差异
		`D:\Work\.\Proj`, // 含 . 段
	}
	for _, p := range cases {
		if got := findConstraintsByPath(projects, p); got != "项目规范" {
			t.Fatalf("路径 %q 应命中项目约束，得到 %q", p, got)
		}
	}
	// 不存在的路径必须返回空（ghost）
	if got := findConstraintsByPath(projects, `D:\Other`); got != "" {
		t.Fatalf("不存在的路径不应命中，得到 %q", got)
	}
}

// TestJoinNonEmpty 空片段必须被剔除，不留空段落。
func TestJoinNonEmpty(t *testing.T) {
	if got := joinNonEmpty("", "  ", ""); got != "" {
		t.Fatalf("全空应返回空串，得到 %q", got)
	}
	if got := joinNonEmpty("A", "", "B"); got != "A\n\nB" {
		t.Fatalf("应只连非空片段，得到 %q", got)
	}
}
