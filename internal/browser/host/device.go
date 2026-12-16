package host

// 桌面端宿主：浏览器跑在 harness_desktop 的 crates/hd-browser 里，
// 帧与事件经 device 通道上行，输入经 device 通道下发。
//
// # 为什么这一层现在只做「接线点」而不是完整实现
//
// 端侧（Rust）的长驻会话与上行流需要跨工作区改造：
//   - harness_desktop/crates/hd-browser：新增长驻会话 + screencast + 上行（Rust）
//   - 端侧 agent 协议：新增 browser.stream.publish / browser.input 两端信封
//
// 这属于**跨工作区、跨语言**的改动，不在本期 P0~P2 的交付边界内。
// 但服务端的「宿主可路由」契约必须现在立起来，否则未来接入时又要改一堆调用点。
//
// 因此本文件提供：
//   ① 完整的 DeviceHost 类型与 fail-closed 语义（设备离线 → 明确报错，绝不降级）；
//   ② 一个明确的 Unimplemented 边界，调用时报可读错误而不是静默成功；
//   ③ 未来接线时只需实现三个方法，Registry / API / 面板一行不改。
//
// # 与 resolveToolPolicy 的语义对齐
//
// 端侧离线时既有实现是 ToolPolicyNone（工具全禁），**绝不降级服务端本地**。
// 本宿主同样：Online 返回 false → 会话不可建立/不可操作，而不是"换本地跑"。

import (
	"context"
	"errors"
	"sync"
)

// ErrDeviceOffline 设备离线（或未申报浏览器能力）。
var ErrDeviceOffline = errors.New("browser.host: 宿主设备离线或未申报浏览器能力（拒绝降级到服务端本地）")

// ErrDeviceHostUnimplemented 端侧长驻会话通道尚未接线。
//
// 刻意用独立错误（而不是笼统的 errors.New("未实现")）：
// 这样 API 层能把它映射成 501 + 明确文案「桌面端宿主待接入」，
// 用户看到的是"功能未接入"，而不是"浏览器坏了"。
var ErrDeviceHostUnimplemented = errors.New("browser.host: 桌面端长驻会话通道尚未接入（需 harness_desktop 侧实现 browser.stream）")

// DeviceTransport 端侧通道能力（由 cmd 装配注入）。
//
// 之所以定义成小接口而不是直接依赖 *device.Hub：
// 与 api 层的 Deps 风格一致 —— 本包只声明"我需要什么能力"，
// 具体实现由装配点决定，测试可注入假实现。
//
// 实现方：*device.BrowserRelay（协议层桥接）。
type DeviceTransport interface {
	// Online 设备是否在线（含未 revoked 判定）。
	Online(deviceID string) bool
	// Start 在端侧拉起会话（browser.session op=start）。
	Start(ctx context.Context, deviceID, sessionID, pageURL string) error
	// Close 关闭端侧会话（幂等）。
	Close(ctx context.Context, deviceID, sessionID string) error
	// Snapshot 取端侧即时快照。
	Snapshot(ctx context.Context, deviceID, sessionID string) (Snapshot, error)
	// Input 向端侧注入输入。
	Input(ctx context.Context, deviceID string, ev InputEvent, sessionID string) error
}

// DeviceHost 桌面端宿主。
type DeviceHost struct {
	// Transport 端侧通道（nil 表示设备域未装配）。
	Transport DeviceTransport

	mu      sync.Mutex
	devices map[string]string // sessionID → deviceID（Bind 写入）
}

// NewDeviceHost 构造桌面端宿主。
func NewDeviceHost(transport DeviceTransport) *DeviceHost {
	return &DeviceHost{Transport: transport, devices: make(map[string]string)}
}

// Kind 桌面端宿主可交互。
func (h *DeviceHost) Kind() Kind { return KindInteractive }

// Bind 实现 Binder：记录会话与宿主设备的绑定（Registry 路由前调用）。
func (h *DeviceHost) Bind(sessionID, deviceID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.devices == nil {
		h.devices = make(map[string]string)
	}
	h.devices[sessionID] = deviceID
}

// deviceOf 取会话绑定的设备 ID。
func (h *DeviceHost) deviceOf(sessionID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.devices[sessionID]
}

// unbind 清理绑定（Close 后调用，防 map 增长）。
func (h *DeviceHost) unbind(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.devices, sessionID)
}

// ensure 校验通道与在线状态（**所有方法的第一行**）。
//
// 判定顺序铁律：先判 **设备在线**，再判通道装配。
// 理由：设备离线是**用户的真实处境**（请重新连接设备），
// 而"通道未接线"是部署进度问题。用户没有设备时，
// 告诉他"请先连接桌面端"比告诉他"服务端还没实现"更有用。
// 但两者都必须 fail-closed —— 任何一个都不能变成"改用服务端本地跑"。
func (h *DeviceHost) ensure(sessionID string) error {
	deviceID := h.deviceOf(sessionID)
	if deviceID != "" && h.Transport != nil && !h.Transport.Online(deviceID) {
		// 设备离线：绝不降级本地。这是与既有 ExecutionDeviceID 铁律一致的行为。
		return ErrDeviceOffline
	}
	if h.Transport == nil {
		return ErrDeviceHostUnimplemented
	}
	return nil
}

// Start 在端侧拉起长驻浏览器会话。
func (h *DeviceHost) Start(ctx context.Context, sessionID, url string) error {
	if err := h.ensure(sessionID); err != nil {
		return err
	}
	deviceID := h.deviceOf(sessionID)
	if deviceID == "" {
		// 设备宿主却拿不到设备 ID：装配层 bug。fail-closed，绝不猜一台设备。
		return ErrDeviceHostUnimplemented
	}
	return h.Transport.Start(ctx, deviceID, sessionID, url)
}

// Attach 订阅端侧事件流。
//
// 返回 nil channel：端侧推流由 BrowserRelay 直接发布到服务端 Hub，
// 宿主不重复实现"每个订阅端一条流"（那是 Hub 的职责）。
// 与 ServerHost.Attach 同口径 —— 保留方法仅为接口完整性。
func (h *DeviceHost) Attach(ctx context.Context, sessionID string) (<-chan Event, error) {
	if err := h.ensure(sessionID); err != nil {
		return nil, err
	}
	_ = ctx
	return nil, nil
}

// Input 下发输入到端侧。
func (h *DeviceHost) Input(ctx context.Context, sessionID string, ev InputEvent) error {
	if err := h.ensure(sessionID); err != nil {
		return err
	}
	deviceID := h.deviceOf(sessionID)
	if deviceID == "" {
		return ErrDeviceHostUnimplemented
	}
	return h.Transport.Input(ctx, deviceID, ev, sessionID)
}

// Snapshot 取端侧快照。
func (h *DeviceHost) Snapshot(ctx context.Context, sessionID string) (Snapshot, error) {
	if err := h.ensure(sessionID); err != nil {
		return Snapshot{}, err
	}
	deviceID := h.deviceOf(sessionID)
	if deviceID == "" {
		return Snapshot{}, ErrDeviceHostUnimplemented
	}
	return h.Transport.Snapshot(ctx, deviceID, sessionID)
}

// Close 关闭端侧会话。
//
// 注意：先清理绑定再调端侧 —— 即使端侧调用失败（设备已掉线），
// 服务端也不该继续持有该会话的设备映射，否则下次 Close 会打到一个僵尸 ID 上。
func (h *DeviceHost) Close(ctx context.Context, sessionID string) error {
	defer h.unbind(sessionID)
	if err := h.ensure(sessionID); err != nil {
		// 设备离线时端侧会话已不存在，视为已关闭（幂等），不向上抛错。
		// 理由：Close 是清理路径，此时抛错只会让 Registry 留下一个无法回收的记录。
		return nil
	}
	deviceID := h.deviceOf(sessionID)
	if deviceID == "" {
		return nil
	}
	return h.Transport.Close(ctx, deviceID, sessionID)
}

// ReadOnlyHost 把任意宿主包装成只读（移动端视角）。
//
// # 为什么用装饰器而不是在 API 层判
//
// 只读是「宿主能力」而非「传输特性」：同一个会话，Web 端可接管、移动端只能看。
// 若把判定放在 API 层，未来任何新增入口（WS、MCP 工具）都要记得判一次，必漏。
// 装饰后 Input 在这里被拦住，任何调用路径都无法绕过。
type ReadOnlyHost struct {
	// Inner 被包装的宿主（提供 Kind 之外的全部能力）。
	Inner Host
}

// Kind 恒为只读。
func (h ReadOnlyHost) Kind() Kind { return KindReadOnly }

// Start 透传。
func (h ReadOnlyHost) Start(ctx context.Context, sessionID, url string) error {
	return h.Inner.Start(ctx, sessionID, url)
}

// Attach 透传。
func (h ReadOnlyHost) Attach(ctx context.Context, sessionID string) (<-chan Event, error) {
	return h.Inner.Attach(ctx, sessionID)
}

// Input 拒绝注入（**服务端强制**，不依赖前端隐藏按钮）。
func (h ReadOnlyHost) Input(_ context.Context, sessionID string, _ InputEvent) error {
	return ErrReadOnly{SessionID: sessionID}
}

// Snapshot 透传（只读端可看全部调试详情）。
func (h ReadOnlyHost) Snapshot(ctx context.Context, sessionID string) (Snapshot, error) {
	return h.Inner.Snapshot(ctx, sessionID)
}

// Close 透传。
func (h ReadOnlyHost) Close(ctx context.Context, sessionID string) error {
	return h.Inner.Close(ctx, sessionID)
}
