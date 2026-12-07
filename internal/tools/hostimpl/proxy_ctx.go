package hostimpl

import "context"

// ============ 能力代理 ctx 载体（能力代理，2026-12） ============
//
// ## 为什么用 ctx 承载而不是换 Host 实现
//
// `toolapi.Host` 是 19 个插件共用的稳定契约（`internal/plugins/*` 全部只认
// `host.Workspace()`）。若为了「让部分工具有时走远端」去改接口签名或换实现，
// 会连锁改动 19 个插件与其全部测试 —— 而实际需求只是「本次调用的读写落到端侧」。
//
// 这与本文件已有的 `ContextWorkspace`（`RootFor(ctx)`）是**同一个范式**：
// ctx 只改变「在哪执行」，不改变「怎么执行」，也不扩大任何授权范围。
//
// ## 三条规则（与 RootFor 完全一致）
//
//  1. **未注入 = 行为逐字不变**：没有代理时走本地实现，既有测试与后台任务
//     完全不受影响（渐进增强，非硬切换）。
//  2. **注入了就绝不回落本地**：代理失败必须显式失败。回落本地会让
//     「用户以为文件在自己机器上」变成「其实写进了服务器硬盘」——
//     这正是 docs/工具执行面与跨端能力分层决策.md §5.3 要消灭的失败方向。
//  3. **沙箱判定不外包**：代理只负责搬运字节，路径校验仍由远端
//     （或本地，视执行侧而定）的既有闸门执行。ctx 载体不改变任何安全语义。

// CapabilityProxy 一次工具调用期间可用的远端能力原语。
//
// 路径一律是**相对于工作区根**的路径（与服务端本地实现的入参语义一致），
// 由远端负责把它解析成真实绝对路径并做沙箱校验。
type CapabilityProxy interface {
	// ReadFile 读取相对路径的文件内容。
	ReadFile(ctx context.Context, rel string) ([]byte, error)
	// WriteFile 写入相对路径的文件（父目录不存在时由远端创建）。
	WriteFile(ctx context.Context, rel string, data []byte) error
	// List 列举相对路径目录下的条目名（只含名字，不含类型）。
	List(ctx context.Context, rel string) ([]string, error)
}

// capabilityProxyKey 私有 ctx key 类型（避免与其它包的 key 冲突）。
type capabilityProxyKey struct{}

// WithCapabilityProxy 把远端能力代理注入 ctx。
//
// 传 nil 等价于「清除代理，走本地实现」——与不调用本函数效果相同。
func WithCapabilityProxy(ctx context.Context, p CapabilityProxy) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, capabilityProxyKey{}, p)
}

// CapabilityProxyFrom 取出 ctx 中的能力代理。
//
// 返回 ok=false 表示本次调用应走服务端本地实现（正常路径，不是错误）。
func CapabilityProxyFrom(ctx context.Context) (CapabilityProxy, bool) {
	if ctx == nil {
		return nil, false
	}
	p, ok := ctx.Value(capabilityProxyKey{}).(CapabilityProxy)
	if !ok || p == nil {
		return nil, false
	}
	return p, true
}
