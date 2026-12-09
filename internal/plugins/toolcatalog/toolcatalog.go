// Package toolcatalog 是工具发现插件：让模型能按名取到任意已注册工具的完整参数规范。
//
// # 为什么需要这个插件（结构性缺口）
//
// 提示词的工具分三档注入：
//
//	core      → 全量定义（name + description + schema）
//	deferred  → 只有「名称 + 一行描述」进 system 索引段
//	on_demand → 完全不注入（模型不可自主发现）
//
// 而 builder 渲染索引段时写的是「可按需调用的工具（需要时请显式加载）」——
// 但改造前**全仓没有任何"显式加载"的手段**（无 lookup_tool / call_extended_tool）。
// 结果：模型看得见 deferred 的名字，却拿不到 schema，只能盲猜参数调用；
// on_demand 更彻底——连名字都看不到，等于死档。
//
// lookup_tool 补上这一环后：
//   - deferred 真正"可自举"（看见名字 → 取 schema → 正确调用）；
//   - on_demand 变成"默认零成本、需要时按名拉取"的合理第三档，
//     不必为了让它可用而把每个工具都提级到 deferred（那要每轮付常驻 token）。
//
// 本插件自身必须声明为 **core** 档：它是自举的入口，若连它都不可见，整条链就断了。
//
// # 名录必须按会话可见集投影（2026-12 事故修复）
//
// 事故会话 d9763577：模型通过 lookup_tool 看到 run_command 被标成 core「定义已全量
// 注入」，于是直接调用 —— 而该设备 capabilities 只申报了 7 个 fs 工具 + workspace
// 原语，没有 run_command，端侧硬闸 device_tool_not_installed 直接拒绝（不可重试、
// 不降级、不改派）。根因是名录读的是**全局注册表全量**，与真正注入给模型的
// 按设备投影集（service.ToolView.RefsForSession）完全脱节。
//
// 现在名录优先走 toolapi.SessionToolCatalogHost（会话投影）；拿不到投影时
// **fail-closed**：明确告知「无法判定本会话可见集」，绝不回落全量造成同样的误导。
package toolcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"harness-go/internal/pluginkit"
	"harness-go/pkg/toolapi"
)

// notInstalledNotice 投影不可得时的收敛文案（fail-closed）。
//
// 为什么不一味沿用「注册表为空」：那是"工具本来就没有"，而这里是"我不知道"。
// 模型需要知道两者的区别，否则会把"判不了"误读成"没有工具可用"。
const notInstalledNotice = "lookup_tool: 无法判定本次会话实际可用的工具集（会话/设备归属未解析），" +
	"为避免误导已**不列出**任何工具。请先确认会话已绑定工作区与执行设备；" +
	"若确需某工具的参数规范，可直接按名传 name —— 但请注意：未在本会话工具清单中的工具调用必失败（不可重试）。"

// lookupTool 返回指定工具的完整参数规范；不传 name 时列出全部工具名录。
func lookupTool(ctx context.Context, host toolapi.Host, call *toolapi.Call) (*toolapi.Result, error) {
	var args struct {
		Name string `json:"name"`
	}
	if err := pluginkit.DecodeArgs(call.Args, &args); err != nil {
		return pluginkit.ErrorResult("lookup_tool: %v", err), nil
	}
	catalogHost, ok := host.(toolapi.ToolCatalogHost)
	if !ok {
		return pluginkit.ErrorResult("lookup_tool: 工具目录能力未接线"), nil
	}
	// 会话投影优先（本次修复的核心）：可见集与真正注入给模型的工具集同源。
	specs, projection := sessionSpecs(ctx, host)
	switch projection {
	case projectionUnavailable:
		// 宿主接了投影能力但**判不出**（会话/设备归属未解析）→ fail-closed：
		// 不列名录（列全量正是事故里的误导来源），只允许按名取单工具规范供排障。
		if name := strings.TrimSpace(args.Name); name != "" {
			if s, found := findSpec(catalogHost.ToolSpecs(), name); found {
				return renderSpec(s), nil
			}
			return pluginkit.ErrorResult("lookup_tool: 未找到工具 %q。"+
				"省略 name 可查看全部可用工具名录（注意工具名必须完全一致）", name), nil
		}
		return pluginkit.ErrorResult("%s", notInstalledNotice), nil
	case projectionUnsupported:
		// 宿主压根没实现投影能力（旧桩/第三方）：保持改造前的全量行为，
		// 只把核心文案改成不误导的表述（见 listCatalog 注释）。
		specs = catalogHost.ToolSpecs()
	}
	if len(specs) == 0 {
		// 区分「注册表本来就空」（装配问题）与「本会话可见集为空」（投影结果）。
		if len(catalogHost.ToolSpecs()) == 0 {
			return pluginkit.ErrorResult("lookup_tool: 注册表为空，无法查询"), nil
		}
		return pluginkit.ErrorResult("lookup_tool: 本会话当前没有任何可调用工具（工具集为空），请检查工作区与设备绑定状态"), nil
	}

	name := strings.TrimSpace(args.Name)
	if name == "" {
		return listCatalog(specs), nil
	}
	if s, found := findSpec(specs, name); found {
		return renderSpec(s), nil
	}
	// 未命中时要区分「全仓不存在」与「存在但本设备未安装」——后者是事故里的真正坑。
	if _, existsGlobally := findSpec(catalogHost.ToolSpecs(), name); existsGlobally {
		return pluginkit.ErrorResult("lookup_tool: 工具 %q 本设备未安装，调用必失败（device_tool_not_installed，不可重试）。"+
			"请改用本会话名录中已有工具完成任务（省略 name 可查看）", name), nil
	}
	return pluginkit.ErrorResult("lookup_tool: 未找到工具 %q。"+
		"省略 name 可查看全部可用工具名录（注意工具名必须完全一致）", name), nil
}

// projectionState 表示「会话可见集投影」的取得结果。
type projectionState int

const (
	// projectionUnsupported 宿主未实现会话投影能力（旧桩/第三方）→ 维持全量行为。
	projectionUnsupported projectionState = iota
	// projectionOK 投影成功（specs 为本次会话真实可见集）。
	projectionOK
	// projectionUnavailable 宿主接入了投影但**判不出**（无会话锚点 / 会话或设备解析失败）。
	//
	// 🚨 这是 fail-closed 分支：调用方必须"少给"（不列名录），
	// 绝不可回落全量 —— 回落全量正是被修复的误导来源。
	projectionUnavailable
)

// sessionSpecs 取本次会话可见的工具集。
//
// 🚨 顺序铁律：先问会话投影，投影判不出就**停在这里**，绝不回落全量 ToolSpecs。
func sessionSpecs(ctx context.Context, host toolapi.Host) ([]toolapi.Spec, projectionState) {
	sh, ok := host.(toolapi.SessionToolCatalogHost)
	if !ok || sh == nil {
		return nil, projectionUnsupported
	}
	specs, projected := sh.ToolSpecsForSession(ctx)
	if !projected {
		return nil, projectionUnavailable
	}
	return specs, projectionOK
}

// findSpec 在给定规格集中按名查找。
func findSpec(specs []toolapi.Spec, name string) (toolapi.Spec, bool) {
	for _, s := range specs {
		if s.Name == name {
			return s, true
		}
	}
	return toolapi.Spec{}, false
}

// listCatalog 渲染工具名录（按 tier 分组，便于模型判断哪些需要先 lookup）。
//
// 传入的 specs 必须是**本会话可见集**（见 sessionSpecs），不是注册表全量。
func listCatalog(specs []toolapi.Spec) *toolapi.Result {
	byTier := map[toolapi.Tier][]string{}
	for _, s := range specs {
		n := s.Normalized()
		byTier[n.Tier] = append(byTier[n.Tier], n.Name)
	}
	var b strings.Builder
	b.WriteString("本会话可用工具名录（已按执行设备投影；用 lookup_tool 传 name 可取到完整参数规范）：\n")
	for _, group := range []struct {
		tier toolapi.Tier
		desc string
	}{
		// 🚨 文案必须与事实一致：core 档能被执行，是因为其**定义已注入且本设备已安装**，
		// 不是"注册表里所有 core 档都能调"。改造前这里写「core（定义已全量注入，通常无需
		// lookup）」，却没说明名录是全量的，直接诱导模型去调本设备未安装的 run_command。
		{toolapi.TierCore, "core（本轮已注入完整定义，可直接调用）"},
		{toolapi.TierDeferred, "deferred（仅有名称索引，调用前建议先 lookup 取 Schema）"},
		{toolapi.TierOnDemand, "on_demand（零注入，必须 lookup 后才能正确调用）"},
	} {
		names := byTier[group.tier]
		if len(names) == 0 {
			continue
		}
		sort.Strings(names)
		fmt.Fprintf(&b, "\n## %s\n%s\n", group.desc, strings.Join(names, ", "))
	}
	b.WriteString("\n（说明：名录已按本会话执行设备的已装能力过滤。**未在此列出的工具**在本设备未安装，" +
		"调用必失败且不可重试 —— 请勿尝试换工具名重试，应改用上述已有工具达成目标。）")
	return pluginkit.TextResult("%s", strings.TrimRight(b.String(), "\n"))
}

// renderSpec 渲染单个工具的完整规范（schema 原样输出 JSON）。
func renderSpec(s toolapi.Spec) *toolapi.Result {
	n := s.Normalized()
	schema := "{}"
	if len(n.SchemaJSON) > 0 {
		// 压缩成单行：pretty 打印会让输出膨胀，且模型的解析能力不依赖缩进。
		var buf bytes.Buffer
		if err := json.Compact(&buf, n.SchemaJSON); err == nil {
			schema = buf.String()
		} else {
			schema = string(n.SchemaJSON)
		}
	}
	return pluginkit.TextResult(
		"【工具 %s 完整参数规范】\n"+
			"功能描述：%s\n"+
			"注入档位：%s\n"+
			"风险级别：%s（readonly 无需审批；write/command 需按访问模式审批；danger 任何模式都逐次审批）\n"+
			"参数 Schema：%s",
		n.Name, strings.TrimSpace(n.Description), n.Tier, n.Risk, schema)
}
