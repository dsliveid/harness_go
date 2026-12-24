package service

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"

	"harness-go/internal/model"
	"harness-go/internal/sop"
)

// ============ 关联项目 → system prompt 注入（对齐老版本 harness_mini） ============
//
// 缺陷背景（2026-12 勘察确认）：
// harness_go 早已具备关联项目的完整 CRUD（model.ProjectLink / ProjectService.ListLinks
// / 4 条 REST / web 端可视化+文本双模式 UI），但**全仓库没有任何注入代码** ——
// grep「## 关联项目」在 internal/{prompt,sop,agent,service} 全部零命中。
// 结果是：用户在项目设置里精心填写的关联项目，只进数据库、从不进模型上下文，
// 「新对话会一并注入关联说明」这句 UI 文案是**空头承诺**。
//
// 老版本 harness_mini 在 src-tauri/src/context/static_system.rs:35 的 project_section
// 里完整实现了这一段，并且特别处理了两件事，harness_go 必须一并补齐：
//  1. 关联目标若**本身就是**本系统里的另一个项目 → 追加它的自身约束；
//  2. 存在本项目约束时才输出优先级声明（以关联项目为准），避免悬空引用。
//
// 本文件负责第 1 件（需要 IO：反查项目库），第 2 件由 sop.ComposeLinksSection 判定。

// projectSection 项目相关注入段（约束在前、关联在后，可直接拼进 ProjectSummary）。
type projectSection struct {
	// constraints 本项目自身约束段（DB constraints 字段，空 = 不注入）。
	constraints string
	// links 关联项目段（空 = 不注入）。
	links string
}

// String 按 prompt 渲染顺序拼接两段（约束在上、关联在下）。
//
// 🚨 顺序不可颠倒：关联段末尾的优先级声明写的是「与**上方**「项目约束」冲突时」，
// 一旦关联段跑到约束段之前，这句话就指向了下方，模型会找不到所指段落。
func (p projectSection) String() string {
	parts := make([]string, 0, 2)
	if c := strings.TrimSpace(p.constraints); c != "" {
		parts = append(parts, c)
	}
	if l := strings.TrimSpace(p.links); l != "" {
		parts = append(parts, l)
	}
	return strings.Join(parts, "\n\n")
}

// buildProjectSection 一次性组装「项目自身约束 + 关联项目」两段（全空时返回零值）。
func (s *RunService) buildProjectSection(ctx context.Context, projectID string) projectSection {
	var out projectSection
	pid := strings.TrimSpace(projectID)
	if pid == "" || s.main == nil || s.main.Projects() == nil {
		return out
	}
	repo := s.main.Projects()

	// 本项目自身约束：取失败视作「无约束」（非致命，绝不影响 Run）。
	constraints := ""
	if proj, perr := repo.Get(ctx, pid); perr == nil && proj != nil {
		constraints = proj.Constraints
	}
	out.constraints = sop.ComposeConstraintsSection(constraints)

	// 关联项目：无条目则不注入；优先级声明只在 constraints 非空时出现。
	links, err := repo.ListLinks(ctx, pid)
	if err != nil || len(links) == 0 {
		return out
	}
	out.links = sop.ComposeLinksSection(constraints, s.resolveLinks(ctx, links))
	return out
}

// resolveLinks 把 ProjectLink 物化为 ResolvedLink（补上对方项目自身约束）。
//
// 反查口径：**按目录路径**匹配本系统项目，而不是按 id ——
// ProjectLink 结构里刻意不存对方 project_id（关联目标可能根本不是本系统项目，
// 见 model.ProjectLink 注释），所以路径是唯一可用线索。
//
// 性能：一次 List 全量项目后内存比对，而不是逐条 link 查库。
// 关联条目通常个位数、项目总数也有限，一次 List 足够且避免 N+1。
func (s *RunService) resolveLinks(ctx context.Context, links []model.ProjectLink) []sop.ResolvedLink {
	out := make([]sop.ResolvedLink, 0, len(links))

	// 项目表读失败 → 全部按 ghost 处理（仍注入路径与说明，只是没有对方约束）。
	// 这是有意的降级：关联说明本身对模型仍然有用。
	var projects []model.Project
	if all, err := s.main.Projects().List(ctx); err == nil {
		projects = all
	}

	for _, l := range links {
		rl := sop.ResolvedLink{
			Path:        strings.TrimSpace(l.Path),
			Description: l.Description,
		}
		if c := findConstraintsByPath(projects, rl.Path); c != "" {
			rl.Constraints = c
		}
		out = append(out, rl)
	}
	return out
}

// findConstraintsByPath 在项目列表里按路径找到对应项目的约束正文（找不到返回空串）。
//
// 路径比较必须宽容，否则「填了 D:\b 但项目里存的是 d:/b/」就静默失配：
//   - 去首尾空白 + filepath.Clean 归一（收敛 `..`、重复分隔符、末尾分隔符）；
//   - Windows 下大小写不敏感（盘符与目录名大小写在用户输入里极不一致）。
//
// 🚨 这里只做**展示用途的相等判定**，绝不承担安全职责（不用于授权/白名单）。
func findConstraintsByPath(projects []model.Project, path string) string {
	want := strings.TrimSpace(path)
	if want == "" {
		return ""
	}
	for _, p := range projects {
		if p.Path == "" {
			continue
		}
		if pathsEqual(p.Path, want) {
			return p.Constraints
		}
	}
	return ""
}

// pathsEqual 比较两个目录路径是否指向同一位置（仅用于匹配项目，不作安全判定）。
func pathsEqual(a, b string) bool {
	ca := normalizeDirPath(a)
	cb := normalizeDirPath(b)
	if ca == "" || cb == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// normalizeDirPath 归一化目录路径（Clean + 统一分隔符口径交由 filepath 处理）。
func normalizeDirPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

// joinNonEmpty 用空行连接非空片段（全空返回空串）。
//
// 用于把「项目自身约束 + 关联项目」（DB 配置）与「项目约束摘要」
// （.harness/memory 的 profile/conventions）拼成同一个 ProjectSummary。
// 之所以要判空再连：任何一段为空时若直接拼接，会留下多余空行，
// 让 prompt 里出现空段落，既费 token 又干扰模型注意力。
func joinNonEmpty(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, strings.TrimRight(s, "\n"))
		}
	}
	return strings.Join(out, "\n\n")
}
