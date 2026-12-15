package main

// 内置插件唯一装配点（docs/插件体系设计.md D12）。
//
// 约定：
//   - 插件实现在 internal/plugins/<name>/（manifest.json + factory.go + 实现），
//     只依赖 pkg/toolapi，**禁止** import internal/{store,llm,agent,api,service}（depguard 强制）；
//   - 新增内置插件只能改本文件的 builtinFactories 列表（改动收敛到一行）；
//   - 零改动的扩展路径是外部通道（MCP / HTTP 插件 / 本地工具包），不是改内核。
//
// 阶段 F 内置插件（tier 分层见各 manifest）：
//   core:        fs(6) + command(1) + todo(2)          —— 全量定义注入
//   deferred:    file_outline/plan/decision/webfetch/growth —— 仅名称索引
//   on_demand:   skill_save/memory/browser/subagent/collaborator —— 零注入，UI 启用
// 阶段 G 追加（deferred）：long-task(3) + sop(2) + session-bundle(2)

import (
	"context"
	"log/slog"

	"harness-go/internal/plugins/browser"
	"harness-go/internal/plugins/collaborator"
	"harness-go/internal/plugins/command"
	"harness-go/internal/plugins/decision"
	"harness-go/internal/plugins/echo"
	"harness-go/internal/plugins/fs"
	"harness-go/internal/plugins/growth"
	"harness-go/internal/plugins/image"
	"harness-go/internal/plugins/longtask"
	"harness-go/internal/plugins/memory"
	"harness-go/internal/plugins/plan"
	"harness-go/internal/plugins/sessionbundle"
	"harness-go/internal/plugins/skill"
	"harness-go/internal/plugins/sop"
	"harness-go/internal/plugins/subagent"
	"harness-go/internal/plugins/todo"
	"harness-go/internal/plugins/toolcatalog"
	"harness-go/internal/plugins/webfetch"
	"harness-go/internal/tools/registry"
	"harness-go/pkg/toolapi"
)

// setPluginProxySource 向需要出网的插件注入「代理地址来源」。
//
// 为什么装配点放在本文件而不是 main.go 的 run()：webfetch 是插件，其包被本文件
// 独占导入（main.go 不依赖插件子包）。把注入逻辑收敛到这里，既保持了
// 「新增内置插件只改 builtinFactories」的原有约定，也避免 main.go 多出一条
// 对 plugins/webfetch 的依赖。
//
// source 每次抓取时被调用 ⇒ 改完代理设置下一次调用即生效。
func setPluginProxySource(source func() string) {
	webfetch.SetProxySource(source)
}

// builtinFactories 内置插件清单（顺序即注册顺序）。
var builtinFactories = []toolapi.Factory{
	echo.Factory(),
	// —— core 档 ——
	fs.Factory(),
	command.Factory(),
	todo.Factory(),
	// toolcatalog 必须在 core 档：lookup_tool 是三档工具的**自举入口**，
	// 若连它自己都不可见，deferred / on_demand 就永远是"看得见摸不着"。
	toolcatalog.Factory(),
	// —— deferred 档 ——
	plan.Factory(),
	decision.Factory(),
	webfetch.Factory(),
	growth.Factory(),
	// —— on_demand 档 ——
	skill.Factory(),  // skill_save（写侧）on_demand；读侧 deferred 同包
	memory.Factory(), // memory 写侧
	image.Factory(),
	browser.Factory(),  // requires=chromium，缺失显式降级
	subagent.Factory(), // Host.Spawn 嵌套 Run
	collaborator.Factory(),
	// —— 阶段 G（deferred） ——
	longtask.Factory(),      // Host.Tasks 长任务状态机入口
	sop.Factory(),           // .harness/sop 全量注入 + 硬上限
	sessionbundle.Factory(), // Host.Bundles 会话导出包入口
}

// registerBuiltins 装配全部内置插件，返回 (成功数, 失败数)。
//
// 单个插件失败**不阻断启动**（仅告警）：工具能力属于可降级项，
// 内核对话链路必须保持可用（与「软上限只告警」同一原则）。
func registerBuiltins(ctx context.Context, reg *registry.Registry, host toolapi.Host, cfg toolapi.Config, logger *slog.Logger) (int, int) {
	var okCount, failCount int
	for _, f := range builtinFactories {
		if err := reg.RegisterFactory(ctx, f, host, cfg); err != nil {
			failCount++
			if logger != nil {
				logger.Error("内置插件装配失败（已跳过）", "plugin", f.Manifest().ID, "err", err)
			}
			continue
		}
		okCount++
	}
	return okCount, failCount
}
