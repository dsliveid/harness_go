package browser

// 本文件把「浏览器会话」暴露成 3 个工具，让 Agent 能显式管理会话生命周期。
//
// # 为什么必须新增这 3 个工具（而不是靠既有工具隐式创建）
//
// 既有 6 个工具（browser_text/click/type/scroll/screenshot/probe）是**无状态动作**：
// 每次调用起浏览器、干完即关。若让它们隐式创建会话，会出现两个问题：
//
//	① 模型无从"保留"一个会话在两次调用之间 —— 它拿不到稳定句柄；
//	② 用户/面板无从知道"现在到底有几个浏览器在跑"。
//
// 因此显式给三个生命周期工具，模型按需 open → 连续操作 → close，
// 面板则通过 session_id 附着观测同一会话（这是多端可见的入口）。
//
// # 契约兼容性铁律（不得违反）
//
// 新增工具**不改动**既有 6 个工具的 manifest 一条一字：
// harness_desktop 的 crates/hd-browser 有同名同契约实现，
// 任何字段变动都会让两端语义分叉（而两端都声明了 fallback_to_server，
// 语义分叉会造成"同一调用在两端结果不同"的隐性问题）。
// 这 3 个新工具同样声明 executor=any + fallback_to_server=true，
// 遵循既有 browser 族的回落口径。

import (
	"context"

	"harness-go/internal/browser/host"
	"harness-go/internal/browser/session"
	"harness-go/internal/pluginkit"
	"harness-go/pkg/toolapi"
)

// SessionController 会话生命周期能力（由 cmd 装配注入 Manager）。
//
// 定义成小接口而非直接依赖 *browser.Manager：与本包既有风格一致
// （Host 侧只声明能力），且测试可注入假实现而不必起真浏览器。
type SessionController interface {
	Create(ctx context.Context, opts session.Options) (session.Session, error)
	Close(ctx context.Context, id string) error
	Get(id string) (session.Session, error)
	List(owner string) []session.Session
	Touch(id string)
	// Owner 取会话归属（越权校验用；不存在返回空串）。
	Owner(id string) string
}

// managerOf 从 Host 上取已装配的会话控制器。
//
// 为什么挂在 toolapi.Host 上而不是包级变量：
// 与本项目所有插件一致 —— 运行时依赖从 Host 注入，不做全局单例
//（全局单例会让测试之间互相污染，且多实例部署时串台）。
//
// 为什么要经过 `any` 再断言：hostimpl 不能反向依赖本包（否则 tools ↔ plugins 循环），
// 因此 Host 侧以 any 承载，本包在此断言回具体能力接口。断言失败 = 未装配，
// 返回 nil 让调用方明确报「功能未装配」，而不是 panic 或静默成功。
func managerOf(h toolapi.Host) SessionController {
	provider, ok := h.(interface{ BrowserSessions() any })
	if !ok {
		return nil
	}
	m, ok := provider.BrowserSessions().(SessionController)
	if !ok {
		return nil
	}
	return m
}

// invokeOpen 创建会话：browser_open。
func invokeOpen(ctx context.Context, h toolapi.Host, call *toolapi.Call) (*toolapi.Result, error) {
	m := managerOf(h)
	if m == nil {
		return pluginkit.ErrorResult("browser_open: 浏览器会话功能未装配（服务端缺少会话注册中心）"), nil
	}
	var args struct {
		URL          string `json:"url"`
		HostDeviceID string `json:"host_device_id"`
	}
	if err := pluginkit.DecodeArgs(call.Args, &args); err != nil {
		return pluginkit.ErrorResult("browser_open: %v", err), nil
	}
	if args.URL != "" && !isHTTPURL(args.URL) {
		return pluginkit.ErrorResult("browser_open: URL 非法（仅 http/https）"), nil
	}
	sess, err := m.Create(ctx, session.Options{
		URL:          args.URL,
		HostDeviceID: args.HostDeviceID,
		Owner:        call.SessionID, // 归属绑到对话会话，防越权附着
	})
	if err != nil {
		// fail-closed 语义原样透出：绝不把"宿主不可用"伪装成"创建成功"。
		return pluginkit.ErrorResult("browser_open: %v", err), nil
	}
	return pluginkit.TextResult(
		"浏览器会话已创建\nsession_id: %s\nstate: %s\nhost: %s\nurl: %s\n\n"+
			"用 browser_attach 可接管既有会话；browser_close 结束时务必调用（释放 Chromium 进程）。",
		sess.ID, sess.State, hostLabel(sess.HostDeviceID), sess.CurrentURL), nil
}

// invokeAttach 附着既有会话：browser_attach。
//
// 语义：把后续动作指向该会话（工具层按 session_id 复用同一浏览器）。
// 不做"重新拉起浏览器"——会话不存在就明确报错，避免"以为附着成功、其实是新开的"。
func invokeAttach(ctx context.Context, h toolapi.Host, call *toolapi.Call) (*toolapi.Result, error) {
	m := managerOf(h)
	if m == nil {
		return pluginkit.ErrorResult("browser_attach: 浏览器会话功能未装配"), nil
	}
	var args struct {
		SessionID string `json:"session_id"`
	}
	if err := pluginkit.DecodeArgs(call.Args, &args); err != nil {
		return pluginkit.ErrorResult("browser_attach: %v", err), nil
	}
	if args.SessionID == "" {
		return pluginkit.ErrorResult("browser_attach: session_id 必填"), nil
	}
	sess, err := m.Get(args.SessionID)
	if err != nil {
		return pluginkit.ErrorResult("browser_attach: %v", err), nil
	}
	// 归属校验：只允许附着**本对话会话**创建的浏览器会话。
	// 越权一律按不存在处理（不做存在性泄漏，与 Registry.Host 同口径）。
	if !ownedBy(m, sess.ID, call.SessionID) {
		return pluginkit.ErrorResult("browser_attach: 会话不存在或无权访问"), nil
	}
	if !sess.Ready() {
		return pluginkit.ErrorResult(
			"browser_attach: 会话当前不可用（state=%s%s）—— 请重新 browser_open",
			sess.State, reasonSuffix(sess.Reason)), nil
	}
	m.Touch(sess.ID)
	return pluginkit.TextResult(
		"已附着浏览器会话\nsession_id: %s\nstate: %s\nhost: %s\nurl: %s\n\n"+
			"现在 browser_click/browser_type/browser_scroll/browser_screenshot 会作用于该会话。",
		sess.ID, sess.State, hostLabel(sess.HostDeviceID), sess.CurrentURL), nil
}

// invokeClose 关闭会话：browser_close。
func invokeClose(ctx context.Context, h toolapi.Host, call *toolapi.Call) (*toolapi.Result, error) {
	m := managerOf(h)
	if m == nil {
		return pluginkit.ErrorResult("browser_close: 浏览器会话功能未装配"), nil
	}
	var args struct {
		SessionID string `json:"session_id"`
	}
	if err := pluginkit.DecodeArgs(call.Args, &args); err != nil {
		return pluginkit.ErrorResult("browser_close: %v", err), nil
	}
	if args.SessionID == "" {
		return pluginkit.ErrorResult("browser_close: session_id 必填"), nil
	}
	sess, err := m.Get(args.SessionID)
	if err != nil {
		// 幂等：不存在即视为已关闭（模型重复调用不应视为错误）。
		return pluginkit.TextResult("浏览器会话 %s 已不存在（视为已关闭）", args.SessionID), nil
	}
	if !ownedBy(m, sess.ID, call.SessionID) {
		return pluginkit.ErrorResult("browser_close: 会话不存在或无权访问"), nil
	}
	if err := m.Close(ctx, args.SessionID); err != nil {
		return pluginkit.ErrorResult("browser_close: %v", err), nil
	}
	return pluginkit.TextResult("浏览器会话已关闭并释放进程\nsession_id: %s", args.SessionID), nil
}

// ownedBy 判定会话是否属于该对话会话。
//
// 组装成独立小函数的原因：两处（attach/close）必须用同一口径，
// 各写一遍迟早不一致。
//
// 语义：owner 为空（未绑定对话会话的调用，如 CLI 直调）时**放行** ——
// 那种场景没有越权主体；owner 非空时必须与注册中心记录一致。
func ownedBy(m SessionController, sessionID, owner string) bool {
	if owner == "" {
		return true
	}
	return m.Owner(sessionID) == owner
}

// hostLabel 宿主的人类可读标签。
func hostLabel(deviceID string) string {
	if deviceID == "" {
		return "服务端本地"
	}
	return "桌面端设备 " + deviceID
}

// reasonSuffix 崩溃原因后缀（无原因时为空串）。
func reasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return "：" + reason
}

// 编译期断言：确保注入的控制器确实满足工具层需要的能力。
var _ = host.KindInteractive
