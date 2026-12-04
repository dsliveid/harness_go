package service

// ============ 制品安装计划：版本差量 / 批量下发 / 卸载回滚（纯逻辑层） ============
//
// ## 为什么单独成层（本任务的特殊约束）
// `artifacts` 表与制品端点仍卡在安全审批，尚未落地；而用户需求 3「客户端还要支持
// 更新工具和批量安装工具」的核心算法（比对版本 → 算差量 → 分批下发 → 卸载后全量
// 回执）与「表存不存在」毫无关系。因此本文件只做**入参 → 出参**的纯计算：
//
//	输入：可用制品描述（ArtifactRef，将来来自 artifacts 仓储）
//	     设备已装投影（InstalledRef，当前来自 capabilities 的 `plugin:` 命名空间）
//	输出：PlanItem 清单 / 分批下发清单 / 卸载后的目标全量清单
//
// ## 铁律
//  1. 本层**零 IO**：不查库、不发网络、不碰文件系统（故可直接单测，且将来换成
//     仓储查询结果时逻辑一行不改）。
//  2. 本层**不破坏工作区数据**：卸载只计算「注册项需要变成什么」，回收文件由端侧
//     安装器执行（P2 落地）。服务端绝不动用户工作区里的任何文件。
//  3. **绝不返回 nil slice**（调用方常直接 range / append / 序列化成 `[]`）。
//  4. **输入顺序无关**：所有输出按 Name 升序稳定排列，同一输入多次调用逐字节一致
//     （便于断言、便于按 hash 缓存计划）。
//  5. **判定口径唯一**：已装投影的 key 口径复用 toolview.go / device_service.go 的
//     `plugin:` + `tool:` 前缀约定（见 pluginCapabilityPrefix / pluginToolKeyPrefix），
//     不做第二套规则、不做模糊通配（协议能力 `fs.list` 与工具 `fs_list` 永不互相匹配）。
//
// ## 幂等语义（docs/系统内置工具可安装性与多端协同.md §2.5）
// 「以 (kind, name) + content_hash 作为幂等键；重复下发为 no-op，版本变化走升级流程」
// ⇒ 已装且版本一致 → ActionSkip（不发包、不改状态），这才是「重复批量安装不炸」。

import (
	"sort"
	"strings"

	"harness-go/internal/model"
	"harness-go/internal/store"
)

// InstallAction 单个制品在该设备上需要执行的动作。
//
// 与 device_artifacts.state（queued/installing/installed/blocked/failed）的分工：
// Action 是**计划态**（算出该干嘛），state 是**执行态**（端侧回执）。两者映射见
// InstallAction.DeviceState()，但本层不落库、不推进状态机（P4-1 由上层事务完成）。
type InstallAction string

const (
	// ActionInstall 未安装 → 需要下发安装。
	ActionInstall InstallAction = "install"
	// ActionUpgrade 已装但版本不同 → 走升级流程（不是卸载重装）。
	ActionUpgrade InstallAction = "upgrade"
	// ActionSkip 已装且一致 → no-op（幂等跳过，不发包）。
	ActionSkip InstallAction = "skip"
	// ActionBlocked 依赖缺失或宿主版本过低 → 不可安装，必须带可读 Reason。
	ActionBlocked InstallAction = "blocked"
)

// DeviceState 把计划动作映射到 device_artifacts.state 的初始值。
//
// 仅作语义映射，不涉及任何 IO：install/upgrade → queued（待端侧领取），
// skip → installed（已达成目标态），blocked → blocked（等人工/自动解阻）。
// failed 只能由端侧回执产生，故这里永不返回它。
func (a InstallAction) DeviceState() string {
	switch a {
	case ActionInstall, ActionUpgrade:
		return "queued"
	case ActionSkip:
		return "installed"
	case ActionBlocked:
		return "blocked"
	default:
		return ""
	}
}

// NeedsDispatch 该动作是否需要在网络上真正下发（skip / blocked 都不下发）。
func (a InstallAction) NeedsDispatch() bool {
	return a == ActionInstall || a == ActionUpgrade
}

// ArtifactRef 一个「可用制品」的最小描述（将来 1:1 对应 artifacts 表一行）。
//
// 字段口径对齐 docs/系统内置工具可安装性与多端协同.md §4.1：
// name / version / content_hash / deps / min_host_version。
type ArtifactRef struct {
	Name    string
	Version string
	// ContentHash 制品内容哈希，是幂等键的组成部分（同版本不同 hash 视为不同内容，
	// 上层应表现为强制重下发；本层当前仅能按 version 判定，原因见 InstalledRef）。
	ContentHash string
	// Deps 依赖的其它工具/能力名（可写 `tool:<name>` 或裸 `<name>`，本层归一化后比对）。
	Deps []string
	// MinHostVersion 可接受的最低宿主（客户端）版本，空串表示不限制。
	MinHostVersion string
}

// InstalledRef 设备已装投影中的一项。
//
// Name 允许两种口径：`tool:<name>`（capabilities 投影的原样裸 key）与裸 `<name>`
// （历史/手工写入），比对前统一归一化 —— 与 installedSet.hasTool 同源判定。
//
// 🚨 为什么没有 ContentHash 字段：capabilities 表只有 version 列（internal/model/device.go
// 的 Capability 结构无 hash 列）。因此「同版本不同 content_hash」目前**无法**从投影
// 侧判定，只能按 version 比较；等 P1 的 artifacts/device_artifacts 落地后，若投影能
// 带上 content_hash，则在 compareInstalled 里补一条 hash 比较即可（唯一改动点，
// 见文件末尾注释）。
type InstalledRef struct {
	Name    string
	Version string
}

// PlanItem 单个制品在计划中的一行结论。
type PlanItem struct {
	Artifact ArtifactRef
	Action   InstallAction
	// Reason 可读原因（blocked 必填；其余为便于排障/前端展示的说明）。
	Reason string
}

// BatchPlan 批量下发计划的完整结论。
type BatchPlan struct {
	// Items 全量计划（含 skip / blocked），按 Name 升序。
	Items []PlanItem
	// Dispatch 真正需要下发的项（Install + Upgrade），按 Name 升序。
	Dispatch []PlanItem
	// Batches Dispatch 按 batchSize 切分后的批次；batchSize<=0 时单批；无待下发项时为
	// 空切片（非 nil）。
	Batches [][]PlanItem
	// Skipped / Blocked 便于上层直接展示「已是最新」与「为什么装不了」。
	Skipped []PlanItem
	Blocked []PlanItem
}

// UninstallItem 一项被卸载的工具（保留旧版本，供上层落盘 previous_version）。
type UninstallItem struct {
	Name string
	// PreviousVersion 卸载前的版本；上层落盘 device_artifacts.previous_version 用它，
	// 从而支持「回滚到上一个版本」而无需重新下载旧包。
	PreviousVersion string
}

// UninstallPlan 卸载计划结论。
//
// 🚨 回执必须**全量**上报（P0 已确立的红线：增量回执会抹掉未提及的已装项），
// 所以这里返回的是卸载后的**目标全量清单** Target，而不是「要删哪些」的增量。
type UninstallPlan struct {
	// Target 卸载后设备的完整已装清单（按 Name 升序）。
	Target []InstalledRef
	// Removed 实际被卸载的项（含旧版本），按 Name 升序。
	Removed []UninstallItem
	// Missing 要求卸载但设备本就没装的项（按 Name 升序）；不算错误，供审计/幂等。
	Missing []string
}

// ============ 一、版本差量计算 ============

// PlanInstall 比较「可用制品」与「设备已装投影」，算出该设备需要做什么。
//
// 判据优先级（严格按此顺序，勿改）：
//
//	依赖缺失 / 宿主版本过低 → ActionBlocked（带可读 Reason）
//	未装                    → ActionInstall
//	版本不同                → ActionUpgrade
//	一致                    → ActionSkip
//
// 依赖满足性判据：dep ∈（已装清单 ∪ 本次待装清单），**任一命中即视为满足**。
// 为什么把 desired 也算进去：批量首装场景下 A 依赖 B、B 也在同一批里，
// 此时 B 尚未落库，「只查已装」会把 A 误判 blocked → 永远装不上。
//
// 输出按 Name 升序，长度 = 去重后的 desired 数量；返回值永不为 nil。
func PlanInstall(desired []ArtifactRef, installed []InstalledRef, hostVersion string) []PlanItem {
	artifacts := canonicalArtifacts(desired)

	// 先去重（同名取最高版本），保证「同名多条乱序上报」也收敛到同一结论。
	installedByName := make(map[string]InstalledRef, len(installed))
	available := make(map[string]struct{}, len(installed)+len(artifacts))
	for _, it := range canonicalInstalled(installed) {
		key := normalizeToolKey(it.Name)
		installedByName[key] = it
		available[key] = struct{}{}
	}
	for _, a := range artifacts {
		available[normalizeToolKey(a.Name)] = struct{}{}
	}

	out := make([]PlanItem, 0, len(artifacts))
	for _, a := range artifacts {
		item := PlanItem{Artifact: a}
		key := normalizeToolKey(a.Name)

		// ① Blocked 优先：依赖缺失
		if missing := missingDeps(a.Deps, available); len(missing) > 0 {
			item.Action = ActionBlocked
			item.Reason = "依赖未满足：" + strings.Join(missing, ", ")
			out = append(out, item)
			continue
		}
		// ① Blocked 优先：宿主版本过低
		if blocked, reason := hostVersionBlocked(a.MinHostVersion, hostVersion); blocked {
			item.Action = ActionBlocked
			item.Reason = reason
			out = append(out, item)
			continue
		}

		cur, ok := installedByName[key]
		switch {
		case !ok:
			item.Action = ActionInstall
			item.Reason = "未安装"
		case isSameVersion(cur.Version, a.Version):
			item.Action = ActionSkip
			item.Reason = "已是最新（" + versionLabel(a.Version) + "）"
		default:
			item.Action = ActionUpgrade
			item.Reason = "版本不一致：已装 " + versionLabel(cur.Version) +
				" → 目标 " + versionLabel(a.Version)
		}
		out = append(out, item)
	}
	return out
}

// ============ 二、批量下发计划 ============

// PlanBatch 基于 PlanInstall 生成批量下发计划。
//
// dispatch 只含 Install + Upgrade：
//   - Skip 下发是纯浪费（幂等 no-op，还会让端侧多做一次验签）；
//   - Blocked 下发必然失败，只会把状态机打到 failed，毫无价值。
//
// batchSize <= 0 → 全部塞进单批（调用方不分页）。无待下发项时 Batches 为空切片
// （**非 nil**），保证 `for _, b := range plan.Batches` 安全。
func PlanBatch(desired []ArtifactRef, installed []InstalledRef, hostVersion string, batchSize int) BatchPlan {
	items := PlanInstall(desired, installed, hostVersion)

	plan := BatchPlan{
		Items:    items,
		Dispatch: make([]PlanItem, 0, len(items)),
		Batches:  make([][]PlanItem, 0, 1),
		Skipped:  make([]PlanItem, 0, len(items)),
		Blocked:  make([]PlanItem, 0, len(items)),
	}
	for _, it := range items {
		switch {
		case it.Action.NeedsDispatch():
			plan.Dispatch = append(plan.Dispatch, it)
		case it.Action == ActionSkip:
			plan.Skipped = append(plan.Skipped, it)
		default:
			plan.Blocked = append(plan.Blocked, it)
		}
	}
	plan.Batches = splitBatches(plan.Dispatch, batchSize)
	return plan
}

// splitBatches 按固定大小切分（源切片已按 Name 升序，切分后每批内部仍稳定）。
func splitBatches(items []PlanItem, size int) [][]PlanItem {
	out := make([][]PlanItem, 0, 1)
	if len(items) == 0 {
		return out
	}
	if size <= 0 {
		size = len(items)
	}
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		batch := make([]PlanItem, end-start)
		copy(batch, items[start:end])
		out = append(out, batch)
	}
	return out
}

// ============ 三、卸载与回滚计划 ============

// PlanUninstall 给定设备已装清单与待卸载工具名集合，算出卸载后的目标全量清单。
//
// 边界声明（重要）：本函数**不碰文件系统**，也不负责回收端侧落盘文件。它只回答
// 「回执里该报什么」。端侧按 Target 做全量上报即是最终结果 —— 这正是 P0 确立的
// 「全量覆盖而非增量合并」语义，避免「卸载 A 时把 B 也抹掉」的事故重演。
//
// 待卸载名单容忍 `tool:<name>` 与裸 `<name>`（归一化后比对），
// 且对重复项/未装项幂等（未装的进 Missing，不报错）。
func PlanUninstall(installed []InstalledRef, uninstall []string) UninstallPlan {
	drop := make(map[string]struct{}, len(uninstall))
	for _, n := range uninstall {
		if key := normalizeToolKey(n); key != "" {
			drop[key] = struct{}{}
		}
	}

	plan := UninstallPlan{
		Target:  make([]InstalledRef, 0, len(installed)),
		Removed: make([]UninstallItem, 0, len(drop)),
		Missing: make([]string, 0),
	}
	hit := make(map[string]struct{}, len(drop))

	// 已装清单先去重 + 按 Name 升序，保证 Target 稳定。
	for _, it := range canonicalInstalled(installed) {
		key := normalizeToolKey(it.Name)
		if _, ok := drop[key]; ok {
			hit[key] = struct{}{}
			plan.Removed = append(plan.Removed, UninstallItem{
				Name:            it.Name,
				PreviousVersion: it.Version,
			})
			continue
		}
		plan.Target = append(plan.Target, it)
	}

	for _, key := range sortedKeys(drop) {
		if _, ok := hit[key]; ok {
			continue
		}
		plan.Missing = append(plan.Missing, key)
	}
	return plan
}

// InstalledRefsFromCapabilities 把 capabilities 行投影成已装清单（含版本）。
//
// 与 DeviceService.PluginKeys 的关系：**同一判据**（pluginCapabilityPrefix 过滤 +
// 剥前缀），只是额外保留 version 列 —— PluginKeys 只回裸 key，而差量计算必须知道
// 已装版本，否则「已装旧版本」会被误判为 skip。
func InstalledRefsFromCapabilities(caps []model.Capability) []InstalledRef {
	out := make([]InstalledRef, 0, len(caps))
	for _, c := range caps {
		name := strings.TrimSpace(c.Name)
		if !strings.HasPrefix(name, pluginCapabilityPrefix) {
			continue
		}
		out = append(out, InstalledRef{
			Name:    strings.TrimPrefix(name, pluginCapabilityPrefix),
			Version: strings.TrimSpace(c.Version),
		})
	}
	return out
}

// ArtifactRefsFromModels 把 artifacts 表行（model.Artifact）投影成本层入参。
//
// 为什么放在这里而不是上层：这是「表字段 → 计划字段」的**唯一映射点**，将来 manifest
// 增删字段只改这一处；且它仍是纯函数（不查库），入参由调用方从仓储取出。
//
// kind 过滤留给调用方：本层只做工具维度（tool）的差量，若将来要算 skill / mcp，
// 由调用方按 Kind 先筛后传，避免这里长出第二套策略。
func ArtifactRefsFromModels(items []model.Artifact) []ArtifactRef {
	out := make([]ArtifactRef, 0, len(items))
	for _, a := range items {
		out = append(out, ArtifactRef{
			Name:           a.Name,
			Version:        a.Version,
			ContentHash:    a.ContentHash,
			Deps:           a.Deps,
			MinHostVersion: a.MinHostVersion,
		})
	}
	return out
}

// ============ 内部纯函数 ============

// normalizeToolKey 归一化工具 key：去空白 + 剥掉 `tool:` 前缀。
//
// 只剥 `tool:`（与 installedSet.hasTool 的口径一致）：`mcp:<server>` / `skill:<name>`
// 自带命名空间，剥了会与工具名混淆（第二套规则是漂移之源）。
func normalizeToolKey(name string) string {
	s := strings.TrimSpace(name)
	if strings.HasPrefix(s, pluginToolKeyPrefix) {
		s = strings.TrimPrefix(s, pluginToolKeyPrefix)
	}
	return s
}

// canonicalArtifacts 去重 + 按 Name 升序（结果与输入顺序无关）。
//
// 同名多版本的取舍（deterministic）：取版本最高的一个；版本相同再取 ContentHash
// 字典序较小者。这样「乱序输入」与「同一批里有 1.0/1.1 两个包」都收敛到唯一结论。
func canonicalArtifacts(desired []ArtifactRef) []ArtifactRef {
	byName := make(map[string]ArtifactRef, len(desired))
	for _, a := range desired {
		key := normalizeToolKey(a.Name)
		if key == "" {
			continue
		}
		a.Name = strings.TrimSpace(a.Name)
		a.Version = strings.TrimSpace(a.Version)
		cur, ok := byName[key]
		if !ok {
			byName[key] = a
			continue
		}
		if c := store.CompareVersion(a.Version, cur.Version); c > 0 ||
			(c == 0 && a.ContentHash < cur.ContentHash) {
			byName[key] = a
		}
	}
	out := make([]ArtifactRef, 0, len(byName))
	for _, a := range byName {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		return normalizeToolKey(out[i].Name) < normalizeToolKey(out[j].Name)
	})
	return out
}

// canonicalInstalled 已装投影去重 + 按归一化 Name 升序（结果与输入顺序无关）。
//
// 同名多条时取「版本更高的那条」（重复上报的常见形态：一次全量 + 一次增量）；
// 版本相同则保留先出现的（等价，输出无差异）。
func canonicalInstalled(installed []InstalledRef) []InstalledRef {
	byName := make(map[string]InstalledRef, len(installed))
	for _, it := range installed {
		key := normalizeToolKey(it.Name)
		if key == "" {
			continue
		}
		cur, ok := byName[key]
		if !ok {
			byName[key] = it
			continue
		}
		if store.CompareVersion(it.Version, cur.Version) > 0 {
			byName[key] = it
		}
	}
	out := make([]InstalledRef, 0, len(byName))
	for _, it := range byName {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		return normalizeToolKey(out[i].Name) < normalizeToolKey(out[j].Name)
	})
	return out
}

// missingDeps 找出未满足的依赖（保持 deps 原始书写顺序，便于定位）。
func missingDeps(deps []string, available map[string]struct{}) []string {
	missing := make([]string, 0, len(deps))
	seen := make(map[string]struct{}, len(deps))
	for _, dep := range deps {
		raw := strings.TrimSpace(dep)
		key := normalizeToolKey(raw)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if _, ok := available[key]; ok {
			continue
		}
		missing = append(missing, raw)
	}
	return missing
}

// hostVersionBlocked 判定宿主版本是否过低。
//
// 语义：hostVersion 为空 → 视为未知，**不拦截**（宁放行也不因缺字段而全体 blocked，
// 真实可装性由端侧安装器二次校验）；minHostVersion 为空 → 不限制。
func hostVersionBlocked(minHostVersion, hostVersion string) (bool, string) {
	minV := strings.TrimSpace(minHostVersion)
	curV := strings.TrimSpace(hostVersion)
	if minV == "" || curV == "" {
		return false, ""
	}
	if store.CompareVersion(curV, minV) >= 0 {
		return false, ""
	}
	return true, "宿主版本过低：需要 ≥ " + minV + "，当前 " + curV
}

// isSameVersion 版本相等判定（空 vs 空算相等；一侧为空则不相等，走升级）。
func isSameVersion(a, b string) bool {
	x, y := strings.TrimSpace(a), strings.TrimSpace(b)
	if x == "" || y == "" {
		return x == "" && y == ""
	}
	return store.CompareVersion(x, y) == 0
}

// versionLabel 展示用版本文案（空版本显示 `(未标注)`，避免 Reason 里出现空洞）。
func versionLabel(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "(未标注)"
	}
	return "v" + v
}

// sortedKeys 稳定排序的 key 列表（Missing 输出用）。
func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// 后续接真实 artifacts 表时的改动点（就这一行，逻辑不变）
//
// 1) desired 的构造：把 store.Artifacts().ListLatest(ctx, kind)（或按设备能力筛选后的
//    结果）逐行映射成 ArtifactRef{ Name: a.Name, Version: a.Version,
//    ContentHash: a.ContentHash, Deps: a.Deps, MinHostVersion: a.MinHostVersion }，
//    然后直接调用 PlanInstall / PlanBatch —— 本文件不需要任何改动。
// 2) installed 的构造：当前用 InstalledRefsFromCapabilities(caps)（version 可用，无 hash）。
//    待上方 §InstalledRef 的注释落地后，若投影带上 content_hash，只需在 PlanInstall 的
//    「版本不同 → Upgrade」分支前补一条 `|| hash 不同` 判定（唯一改动行）。
// 3) 状态机推进（queued/installing/installed/blocked/failed）由 P4-1 的上层事务完成：
//    初始态取 PlanItem.Action.DeviceState()，之后由端侧全量回执驱动 installed/failed。
// ─────────────────────────────────────────────────────────────────────────────
