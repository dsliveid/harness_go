package device

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"harness-go/internal/tools/hostimpl"
)

// ============ 能力代理适配器（把 WorkspaceProxy 接到工具内核）============
//
// ## 为什么需要这一层
//
// `internal/tools` 通过**窄接口** `hostimpl.CapabilityProxy` 使用能力代理，
// 刻意不 import `internal/device`（保持工具内核可独立替换执行面，
// 与 `DeviceExecutor` 同源的设计约束）。
//
// 本文件是那个窄接口的 device 侧实现：把「读/写/列举三个原语」翻译成
// `WorkspaceProxy.Invoke` 的帧请求。
//
// ## 双向依赖的处理
//
// device 包 import hostimpl（拿到接口定义）是**单向**的：
// tools 包不认识 device，device 包认识 tools 的 hostimpl。
// 这保证了「工具内核不依赖设备域」这条约束不被破坏。

// Compile-time 断言：适配器必须满足 tools 包定义的窄接口。
var _ hostimpl.CapabilityProxy = (*ProxyAdapter)(nil)

// ProxyAdapter 把一个设备的 WorkspaceProxy 适配成 hostimpl.CapabilityProxy。
//
// 一次工具调用期使用一个实例（内部持有 deviceID，不加锁）。
type ProxyAdapter struct {
	proxy    *WorkspaceProxy
	deviceID string
	// workspaceRoot 会话工作区根（端侧机器上的绝对路径），随每次原语下发。
	//
	// 为什么在适配器上而不是每次现查：一次工具调用可能连发多个原语
	// （write_file 会先 read 旧内容做 diff），现查会重复打库；
	// 且同一调用期内该值不变。
	workspaceRoot string
}

// NewProxyAdapter 创建适配器。proxy 为 nil 时返回 nil（调用方据此关闭代理）。
//
// workspaceRoot 可为空（未取到会话项目目录 / 旧数据）：端侧会回落到自己的
// workspace_base 或白名单首根，行为与改造前一致。
func NewProxyAdapter(proxy *WorkspaceProxy, deviceID, workspaceRoot string) *ProxyAdapter {
	if proxy == nil || strings.TrimSpace(deviceID) == "" {
		return nil
	}
	return &ProxyAdapter{
		proxy:         proxy,
		deviceID:      strings.TrimSpace(deviceID),
		workspaceRoot: strings.TrimSpace(workspaceRoot),
	}
}

// ReadFile 实现 hostimpl.CapabilityProxy。
func (a *ProxyAdapter) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	res, err := a.proxy.Invoke(ctx, a.deviceID, WorkspaceInvokePayload{
		Op:            WorkspaceOpReadFile,
		Path:          rel,
		WorkspaceRoot: a.workspaceRoot,
	})
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, fmt.Errorf("端侧读取 %s 失败: %s", rel, res.Error)
	}
	data, decErr := base64.StdEncoding.DecodeString(res.Data)
	if decErr != nil {
		// 解码失败说明端侧返回了非法数据：显式失败，绝不返回空内容让上层
		// 误以为「文件是空的」——那会让 memory/skill 类插件静默覆盖用户数据。
		return nil, fmt.Errorf("端侧返回的 %s 内容不是合法 base64: %w", rel, decErr)
	}
	return data, nil
}

// WriteFile 实现 hostimpl.CapabilityProxy。
func (a *ProxyAdapter) WriteFile(ctx context.Context, rel string, data []byte) error {
	res, err := a.proxy.Invoke(ctx, a.deviceID, WorkspaceInvokePayload{
		Op:            WorkspaceOpWriteFile,
		Path:          rel,
		Data:          base64.StdEncoding.EncodeToString(data),
		WorkspaceRoot: a.workspaceRoot,
	})
	if err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("端侧写入 %s 失败: %s", rel, res.Error)
	}
	return nil
}

// List 实现 hostimpl.CapabilityProxy。
func (a *ProxyAdapter) List(ctx context.Context, rel string) ([]string, error) {
	res, err := a.proxy.Invoke(ctx, a.deviceID, WorkspaceInvokePayload{
		Op:            WorkspaceOpList,
		Path:          rel,
		WorkspaceRoot: a.workspaceRoot,
	})
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, fmt.Errorf("端侧列举 %s 失败: %s", rel, res.Error)
	}
	return res.Entries, nil
}

// ProxyFactory 按设备 ID 造能力代理（实现 tools.CapabilityProxyFactory 的语义）。
type ProxyFactory struct {
	proxy *WorkspaceProxy
}

// NewProxyFactory 创建工厂。proxy 为 nil 时工厂返回 nil（代理关闭）。
func NewProxyFactory(proxy *WorkspaceProxy) *ProxyFactory {
	return &ProxyFactory{proxy: proxy}
}

// ProxyFor 为该设备创建一次调用期使用的代理。
//
// 返回 nil 表示代理未装配（调用方据此走服务端本地执行）。
//
// workspaceRoot 原样带进适配器，随每次原语下发（详见 NewProxyAdapter 注释）。
func (f *ProxyFactory) ProxyFor(_ context.Context, deviceID, workspaceRoot string) hostimpl.CapabilityProxy {
	if f == nil || f.proxy == nil {
		return nil
	}
	return NewProxyAdapter(f.proxy, deviceID, workspaceRoot)
}
