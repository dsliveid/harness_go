package service

import (
	"context"
	"strings"

	"harness-go/internal/agent"
	"harness-go/internal/model"
	"harness-go/internal/store"
)

// ============ 移动端工具能力：由「kind 硬编码零工具」改为「能力驱动」 ============
//
// ## 一、为什么必须改
// 2026-11 把移动端从 readonly 收紧成 None，注释里写得很清楚（见 mobile_policy_test.go:15-17）：
// 当时移动端**没有任何可执行工具**，readonly 会让 UI 说「可以只读」而每次调用必失败，
// 体验比直接不提供更差。
//
// ⇒ 问题从来不是「readonly 这个策略错了」，而是「策略放开了但端侧没有东西可执行」。
// 因此本文件的改造方向是：**判定依据从「工作空间 kind」换成「端侧真实申报的工具清单」**。
// 有工具才给 readonly，没工具仍是 None —— 那个坏体验在结构上不可能复现。
//
// ## 二、为什么执行顺序不能反（对既有规划的一处纠正）
// docs/移动端工具声明式能力规划.md §4.4 曾建议「①服务端先放开 mobile 分支 → ②移动端扩白名单
// → ③工具清单上报」。该顺序会原样复现上述坏体验（策略先放开、清单还是空）。
// 本实现的顺序是反的：**判定完全依赖端侧真实上报**，端侧不上报就自动 None。
// 于是「先放开服务端」不再危险——因为放开是有条件的、可逆的。
//
// ## 三、唯一入口铁律（与 resolveToolPolicy 同源）
// 移动端策略判定只在本文件实现。workspace 视图（workspace_service.go:view）与
// RunService.resolveToolPolicy 都调用 mobileToolPolicyOf，严禁各自写一套 ——
// 两套规则漂移的直接后果是「下拉显示可只读、实际零工具」的错位（历史缺陷同型）。
//
// ## 四、安全边界（不需要额外写禁止逻辑）
// 下发策略恒为 ToolPolicyReadonly 或 ToolPolicyNone，**永远不会是 full**。
// 而 agent.ToolPolicy.Allows（agent/engine.go:238-239）对 readonly 只放行 RiskReadonly，
// write / command / danger 三类一律 false。放开 readonly ≠ 放开写。

// installedToolKeyPrefix partitionPluginKeys（device_service.go:490）剥掉 `plugin:` 后的键口径。
//
// 端侧上报的是能力名 `plugin:tool:<name>`，剥前缀后得到 `tool:<name>`；
// 这里只需要判「有没有工具」，不关心具体名字。
const installedToolKeyPrefix = "tool:"

// installedToolCountFromCaps 统计设备已申报的工具条数（纯函数，便于单测）。
//
// 只认 `plugin:tool:<name>` 命名空间：`plugin:mcp:` / `plugin:skill:` 与协议能力
// （workspace.list 等）都不算「可执行工具」。这条边界很重要——若把 MCP/Skill 也算进来，
// 一个只装了 MCP Server 的移动端会因为「清单非空」而拿到 readonly，但实际仍调不动任何工具，
// 坏体验照旧。
func installedToolCountFromCaps(caps []model.Capability) int {
	n := 0
	for _, key := range partitionPluginKeys(caps) {
		if strings.HasPrefix(key, installedToolKeyPrefix) {
			if strings.TrimSpace(strings.TrimPrefix(key, installedToolKeyPrefix)) == "" {
				continue // `tool:` 空名视为无效申报，不计入
			}
			n++
		}
	}
	return n
}

// policyStringsOf 把 mobileToolPolicyOf 的结果转成视图层需要的字符串对。
//
// 存在的唯一理由：WorkspaceView.ToolPolicy/PolicyReason 是 string 字段，而裁决是在
// RunService 用的 agent.ToolPolicy 域里做的。**转换只做一次、只在此处**，
// 严禁在 workspace_service.go 里再写一套 string 比较（那会让唯一入口铁律失效）。
func policyStringsOf(ctx context.Context, main *store.MainStore, deviceID string) (string, string) {
	p, reason := mobileToolPolicyOf(ctx, main, deviceID)
	return string(p), reason
}

// mobileToolPolicyOf 依据端侧真实申报的工具清单裁决移动端工具策略。
//
// 返回值：
//   - 清单为空 / 查不到 / 出错 → (ToolPolicyNone, policyReasonMobile)，与改造前行为**逐字一致**；
//   - 清单非空 → (ToolPolicyReadonly, "")，交由调用方继续做「设备在线」等后续判定。
//
// fail-closed：任何读取失败都按「没有工具」处理，绝不因为读不到就放宽。
func mobileToolPolicyOf(ctx context.Context, main *store.MainStore, deviceID string) (agent.ToolPolicy, string) {
	if main == nil {
		return agent.ToolPolicyNone, policyReasonMobile
	}
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		// 移动端空间却没绑设备：无宿主，零工具（与 Unbound 语义一致）。
		return agent.ToolPolicyNone, policyReasonUnbound
	}
	caps, err := main.Capabilities().ListByDevice(ctx, deviceID)
	if err != nil {
		// 读出失败不得放宽：宁可零工具。
		return agent.ToolPolicyNone, policyReasonMobile
	}
	if installedToolCountFromCaps(caps) == 0 {
		return agent.ToolPolicyNone, policyReasonMobile
	}
	// 有工具 → 只读档（write/command/danger 由 ToolPolicy.Allows 拦死）。
	return agent.ToolPolicyReadonly, ""
}
