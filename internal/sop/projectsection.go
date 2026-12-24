package sop

import (
	"path/filepath"
	"strings"
)

// ResolvedLink 已解析的关联项目（路径 + 说明 + 对方项目自身约束）。
//
// 与 model.ProjectLink 的区别：ProjectLink 只存路径与说明（关联目标可能根本不是
// 本系统里的项目，故不存对方 id）；ResolvedLink 是**注入前的一次物化**，额外携带
// 按路径反查到的「对方项目自身约束」。反查失败（ghost 目录）时 Constraints 为空，
// 但仍保留说明 —— 对齐老版本「ghost 无实体则仅说明」的语义。
type ResolvedLink struct {
	// Name 展示名（目录名，取路径末段）。
	Name string
	// Path 关联目录绝对路径。
	Path string
	// Description 用户填写的说明（可空；支持换行）。
	Description string
	// Constraints 对方项目自身约束（按路径命中本系统项目且其约束非空才有值）。
	Constraints string
}

// ComposeConstraintsSection 把项目自身约束（DB 字段）组装为「## 项目约束」段。
//
// 为什么需要它（2026-12 勘察确认的第二处缺口）：
// model.Project.Constraints 在老版本里会注入为「## 项目约束（必须严格遵守）」，
// 而 harness_go 全仓库只有 prompt.Builder 里由 ProjectSummary（.harness/memory 的
// profile/conventions）渲染的同名段 —— DB 里的 constraints 字段**同样只存不用**。
// 用户辛苦填的项目约束，Agent 一次都没读到过。
//
// 标题沿用老版本原文（带「（必须严格遵守）」），与 ProjectSummary 渲染的
// 「## 项目约束」形成可区分的两段：前者是用户手填的硬规则，后者是人手维护的技术大盘。
func ComposeConstraintsSection(constraints string) string {
	c := strings.TrimSpace(constraints)
	if c == "" {
		return ""
	}
	return "## 项目约束（必须严格遵守）\n" + c
}

// ComposeLinksSection 把「关联项目」组装为一段可注入 system prompt 的文本。
//
// 这是 harness_go 对齐老版本 harness_mini 的补齐项：
// src-tauri/src/context/static_system.rs:35 的 project_section 早已实现该段，
// 而 harness_go 此前只有 CRUD + UI、**没有任何注入代码** —— 用户配置的关联项目
// 只存不用，Agent 永远看不到。本函数补上这一跳。
//
// 设计要点（逐条对齐老版本，勿擅自增删）：
//  1. 无关联项目 → 返回空串（不产生空标题，避免「## 关联项目」下什么都没有）；
//  2. 每条以 `### {Name}（{Path}）` 为标题 —— 路径必须在标题里，因为模型要靠它
//     定位跨目录引用；只给名字模型无从下手；
//  3. 对方项目自身约束存在时追加「该项目自身约束（同样必须遵守）：」——
//     这是老版本最有价值的半段：关联项目往往才是规矩的真正出处；
//  4. 优先级声明**仅在本次也注入了本项目约束时**输出。否则会出现
//     「与上方项目约束冲突时以关联项目为准」而上方根本没有该段的悬空引用，
//     模型会去找一个不存在的段落，反而降低服从度。
//
// constraints 是本项目自身约束正文，仅用于判定第 4 点，不在此重复渲染
// （本项目约束段由 prompt.Builder / LoadProjectSummary 负责，避免双真源）。
func ComposeLinksSection(constraints string, links []ResolvedLink) string {
	if len(links) == 0 {
		return ""
	}

	var s strings.Builder
	s.WriteString("## 关联项目\n")
	s.WriteString("本项目与以下项目存在关联；跨目录引用其代码或需要遵循其目录约定时，按对应条目执行：\n")
	for _, l := range links {
		name := strings.TrimSpace(l.Name)
		if name == "" {
			name = linkDisplayName(l.Path)
		}
		s.WriteString("\n### " + name + "（" + strings.TrimSpace(l.Path) + "）\n")
		// 说明为空时不硬塞占位符：老版本同样直接 trim 后写入（空则只有换行）。
		if d := strings.TrimSpace(l.Description); d != "" {
			s.WriteString(d)
			s.WriteString("\n")
		}
		if c := strings.TrimSpace(l.Constraints); c != "" {
			s.WriteString("\n该项目自身约束（同样必须遵守）：\n")
			s.WriteString(c)
			s.WriteString("\n")
		}
	}
	// 优先级声明仅在存在本项目约束时有意义，避免悬空引用（老版本同口径）。
	if strings.TrimSpace(constraints) != "" {
		s.WriteString("\n**优先级**：关联项目的目录约定、说明及其自身约束，与上方「项目约束」冲突时，以关联项目为准。")
	}
	return s.String()
}

// linkDisplayName 从路径取末段作为展示名（对齐老版本 dirName）。
//
// 用 filepath.Base 而非手工切分隔符：Windows 下路径可能混用 `/` 与 `\`，
// filepath 会按当前平台规则归一。取不到（空路径 / 根目录）时返回原路径，
// 保证标题永不为空。
func linkDisplayName(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	if base := filepath.Base(p); base != "" && base != "." && base != string(filepath.Separator) {
		return base
	}
	return p
}
