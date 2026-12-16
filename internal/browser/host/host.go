// Package host 定义「浏览器宿主」的跨端统一抽象。
//
// # 为什么需要一层 Host 接口（方案 C 的承重墙）
//
// 浏览器的宿主可能在两处：
//
//	① 服务端本地   —— 服务端自己起 Chromium（internal/browser/host/server.go）
//	② 桌面端设备   —— 浏览器跑在 hd-browser 里，帧与事件经 device 通道上行（host/device.go）
//
// 如果面板/API 层直接依赖某一种实现，「宿主可路由」就退化成两条互不相干的链路，
// 多端可见也就无从谈起。因此这里把宿主收敛成一组**能力接口**：
// Registry 按 Session.HostDeviceID 选实现，API 层与面板只认这些接口，
// 新增宿主（未来移动端 WebView？）不需要改面板一行代码。
//
// # 三条不可退让的约束
//
//  1. **fail-closed**：宿主不可用必须返回错误，绝不"悄悄换成服务端本地执行"。
//     用户以为在调试自己桌面的登录态，实际跑在服务器上 —— 这是安全事故。
//  2. **最新帧语义**：画面帧永远只保留最新一帧（见 stream.Hub），
//     因为帧是「当前画面」而非「历史事件」，积压毫无价值且会撑爆内存。
//  3. **只读必须在服务端强制**：移动端只读不能靠前端隐藏按钮，
//     必须在 Input 入口拒绝（见 Mode 与 ErrReadOnly）。
package host

import "context"

// Kind 读/写权限模式。
//
// 为什么把权限放在**宿主契约**而不是 API 层：
// 因为"能不能接管"本质是「宿主允不允许注入输入」，与传输方式无关。
// 放在这里，服务端宿主与设备宿主都必须在实现里显式处理，无法绕过。
type Kind string

const (
	// KindInteractive 可接管（Web / 桌面端）。
	KindInteractive Kind = "interactive"
	// KindReadOnly 只读（移动端）：可看画面与调试详情，禁止任何输入注入。
	KindReadOnly Kind = "readonly"
)

// EventType 事件类型（下行）。
type EventType string

const (
	// EventFrame 画面帧（jpeg base64）。**最新帧语义**，可丢。
	EventFrame EventType = "browser.frame"
	// EventConsole 页面 console 日志 / 运行时异常。事件语义，**不可丢**（有序、有 seq）。
	EventConsole EventType = "browser.console"
	// EventNetwork 网络请求（请求完成/失败）。事件语义。
	EventNetwork EventType = "browser.network"
	// EventJournal 动作流水（Agent 或用户做了什么：navigate/click/type/scroll）。
	//
	// 它是"审计 + 复现"的唯一依据：模型说做过什么，这里必须有记录。
	EventJournal EventType = "browser.journal"
	// EventState 会话状态变更（idle/launching/ready/crashed/closed）。
	EventState EventType = "browser.state"
)

// Event 一条下行事件。
type Event struct {
	// Type 事件类型（同时作为 SSE 的 event 名）。
	Type EventType `json:"type"`
	// Seq 会话内单调递增序号。
	//
	// 用途有二：
	//   - 画面帧去乱序（前端按 seq 丢弃比当前旧的帧）；
	//   - 事件类（console/network/journal）按 seq 对齐，客户端可判断是否丢过。
	//
	// 注意：帧可丢，所以 seq 会出现「跳号」——这是**正常现象**，
	// 前端不得把跳号当错误（否则慢客户端会疯狂报错）。
	Seq int64 `json:"seq"`
	// At 事件发生时间（Unix 毫秒）。
	At int64 `json:"at"`
	// Data 事件负载（按 Type 解释；由各宿主填充，API 层原样下发）。
	//
	// 刻意用 map 而非强类型：各事件的字段差异很大（帧有 data/w/h，
	// console 有 level/text，network 有 url/status），强类型化会造出
	// 一堆近乎空转的结构体，而这一层本来就不做业务解释。
	Data map[string]any `json:"data,omitempty"`
	// ReadOnly 该事件是否只能被只读端消费。
	//
	// 目前恒为 false（所有事件都可看）；保留字段是为了未来出现
	// 「敏感事件（如含 token 的网络请求头）仅交互端可见」时不必改协议。
	ReadOnly bool `json:"readonly,omitempty"`
}

// InputKind 输入动作类型。
type InputKind string

const (
	// InputClick 鼠标点击。Data 需含 x / y（页面坐标系）与可选 button。
	InputClick InputKind = "click"
	// InputType 文本输入。Data 需含 text，可选 selector（无则输入到聚焦元素）。
	InputType InputKind = "type"
	// InputKey 按键（Enter/Escape/Tab…）。Data 需含 key。
	InputKey InputKind = "key"
	// InputScroll 滚动。Data 需含 dx / dy（正数向下向右）。
	InputScroll InputKind = "scroll"
	// InputMove 鼠标移动（悬停高亮 / hover 菜单）。Data 需含 x / y。
	InputMove InputKind = "move"
)

// InputEvent 一条上行输入。
type InputEvent struct {
	Kind InputKind `json:"kind"`
	// X / Y 页面坐标系（CSS 像素，非截图缩放后的像素）。
	X float64 `json:"x,omitempty"`
	Y float64 `json:"y,omitempty"`
	// Text 输入文本（InputType）。
	Text string `json:"text,omitempty"`
	// Selector 目标 CSS 选择器（可选）。
	Selector string `json:"selector,omitempty"`
	// Key 按键名（InputKey）。
	Key string `json:"key,omitempty"`
	// DX / DY 滚动量（InputScroll）。
	DX float64 `json:"dx,omitempty"`
	DY float64 `json:"dy,omitempty"`
}

// Snapshot 会话的即时调试快照（非流式：面板切分页时按需拉一次）。
type Snapshot struct {
	// URL / Title 当前页面。
	URL   string `json:"url"`
	Title string `json:"title"`
	// DOM 渲染后的可见文本（elements 分页的粗粒度视图）。
	DOM string `json:"dom,omitempty"`
	// Console / Network 最近的缓冲（仅最近 N 条，不做全量历史）。
	Console []Event `json:"console,omitempty"`
	Network []Event `json:"network,omitempty"`
	// Journal 最近的动作流水。
	Journal []Event `json:"journal,omitempty"`
}

// Host 宿主能力接口。
//
// 实现方必须满足：
//   - 所有方法都尊重 ctx 取消（面板断开 / 会话关闭时能及时退出）；
//   - Start 幂等（同一 sessionID 重复 Start 不得起两个浏览器）；
//   - Close 幂等且必须释放子进程（绝不泄漏 Chromium）。
type Host interface {
	// Kind 该宿主的读写模式。移动端宿主恒为 KindReadOnly。
	Kind() Kind
	// Start 拉起浏览器并导航到 url（"" 表示 about:blank）。
	Start(ctx context.Context, sessionID, url string) error
	// Attach 订阅该会话的事件流。
	//
	// 返回的 channel 由**宿主**负责关闭（会话结束 / ctx 取消时）；
	// 调用方不得自行 close，只能停止读取并让 GC 回收。
	Attach(ctx context.Context, sessionID string) (<-chan Event, error)
	// Input 注入一条输入。只读宿主必须返回 ErrReadOnly。
	Input(ctx context.Context, sessionID string, ev InputEvent) error
	// Snapshot 取即时快照。
	Snapshot(ctx context.Context, sessionID string) (Snapshot, error)
	// Close 关闭并释放资源（幂等）。
	Close(ctx context.Context, sessionID string) error
}

// Binder 可选接口：宿主需要知道「该会话跑在哪个设备上」时实现它。
//
// # 为什么需要这个额外接口
//
// Host 的方法签名只带 sessionID（因为服务端宿主根本不关心设备），
// 但设备宿主必须按会话做在线判定 —— 否则它无从知道该查哪台设备的 Online。
// 若把 deviceID 塞进每个方法签名，服务端宿主会凭空多出一个永远用不到的参数，
// 且未来每加一种宿主都要再动一次接口。用可选绑定接口可同时满足两边。
//
// 装配约定：Registry.Create 在路由到设备宿主前调用 Bind(sessionID, deviceID)。
type Binder interface {
	// Bind 绑定会话与宿主设备。
	Bind(sessionID, deviceID string)
}

// ErrReadOnly 只读宿主拒绝输入注入（移动端）。
//
// 这是**服务端强制**的边界：一旦把"隐藏按钮"当作权限控制，
// 任何人都能直接 POST /input 绕过界面。此错误必须在 API 层映射为 403。
type ErrReadOnly struct{ SessionID string }

// Error 实现 error。
func (e ErrReadOnly) Error() string {
	return "browser.host: 该会话为只读（移动端仅可查看，禁止注入输入）: " + e.SessionID
}
