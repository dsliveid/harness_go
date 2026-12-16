// Package session 定义浏览器调试**会话**的模型与状态机。
//
// # 为什么需要「会话」（本包存在的唯一理由）
//
// 改造前 internal/plugins/browser 是「一次性进程」模型：每次 browser_* 调用都
// 起一个 Chromium → 连 CDP → 干完活立刻 Kill。这带来三个结构性后果：
//
//	① 没有任何可附着的对象 → 调试面板无从订阅（只能靠模型显式调 browser_screenshot 抓一张静态图）；
//	② 每次动作丢登录态 / 滚动位置 / DOM 状态 → 与真实调试体验差距巨大；
//	③ 没有事件流 → Console / Network / 动作流水全部无从获取。
//
// 因此把浏览器升级为**长驻会话**，其余能力（实时画面、调试详情、点击接管、多端广播）
// 全部挂在会话上。本文件只负责「会话是什么、能怎么变」，不掺任何 IO。
//
// # 与 ExecutionDeviceID 的关系（务必对齐既有语义）
//
// HostDeviceID 与 RunRequest.ExecutionDeviceID 同源同语义：
//
//	""     → 服务端本地宿主（服务端就是浏览器进程的宿主）
//	非空    → 该设备是宿主（浏览器跑在桌面端 hd-browser 里）
//
// 判定顺序铁律同样继承：**先看 HostDeviceID，再看能力**。宿主设备若离线/被吊销，
// 会话必须 fail-closed 置 Crashed 并报错，**绝不静默降级到服务端本地** ——
// 否则「用户以为在调试自己桌面的登录态页面，实际跑在服务器上」，这是安全事故而非降级。
package session

import (
	"errors"
	"fmt"
	"time"
)

// State 会话状态机。
//
// 合法转移（其余一律非法，必须报错而不是「尽力而为」）：
//
//	Idle ──► Launching ──► Ready ──► Closed
//	  │           │           │
//	  └───────────┴───────────┴──► Crashed ──► Closed
//
// 设计要点：
//   - Crashed 是**可观测终态**（面板要显示"宿主掉线"），不能被 Ready 覆盖；
//     Agent 想继续只能显式 reopen（新建会话），杜绝"悄悄重连后状态看似正常"。
//   - Closed 是**不可逆终态**：任何从 Closed 出发的转移都非法。
type State string

const (
	// StateIdle 已注册但尚未拉起浏览器。
	StateIdle State = "idle"
	// StateLaunching 拉起中（宿主启动浏览器 + 连 CDP + 开页面 target）。
	StateLaunching State = "launching"
	// StateReady 可用：可附着、可接管、可产出事件流。
	StateReady State = "ready"
	// StateCrashed 异常终态：宿主掉线 / 浏览器进程死亡 / CDP 断链。
	// 面板据此显示故障，**不允许**服务端偷偷重启后仍保持原 ID。
	StateCrashed State = "crashed"
	// StateClosed 正常关闭（不可逆）。
	StateClosed State = "closed"
)

// transitions 合法转移表。键为 (from, to)。
var transitions = map[[2]State]bool{
	{StateIdle, StateLaunching}:      true,
	{StateIdle, StateClosed}:         true, // 注册后立刻取消（未启动就关闭）
	{StateLaunching, StateReady}:     true,
	{StateLaunching, StateCrashed}:   true,
	{StateLaunching, StateClosed}:    true, // 启动中用户主动关闭
	{StateReady, StateCrashed}:       true,
	{StateReady, StateClosed}:        true,
	{StateCrashed, StateClosed}:      true, // 故障后回收
}

// ErrIllegalTransition 非法状态转移（含"从 Closed 出发"的一切转移）。
var ErrIllegalTransition = errors.New("browser.session: 非法状态转移")

// Session 一个浏览器调试会话。
//
// 并发约定：本结构体**自身不加锁**，由 Registry 在私有锁内读写；
// 对外只交出不可变快照（Snapshot），避免调用方持有指针后越过锁改字段。
type Session struct {
	// ID 会话标识，同时作为「附着键」与 SSE 流的 URL 段。
	// 由 Registry 生成（b_ + 随机），客户端不可自选（避免撞号与越权猜测）。
	ID string `json:"id"`
	// HostDeviceID 宿主的设备 ID。"" = 服务端本地宿主。
	HostDeviceID string `json:"host_device_id"`
	// State 当前状态。
	State State `json:"state"`
	// CurrentURL 当前页面地址（about:blank 表示尚未导航）。
	CurrentURL string `json:"current_url"`
	// Title 当前页面标题（尽力采集，取不到为空串而不是报错）。
	Title string `json:"title"`
	// CreatedAt / LastActiveAt 建会话时间与最后活动时间（空闲回收依据）。
	CreatedAt    time.Time `json:"created_at"`
	LastActiveAt time.Time `json:"last_active_at"`
	// Reason 处于 Crashed 时的原因文案（显式降级：UI 必须能说明为什么坏了）。
	Reason string `json:"reason,omitempty"`
}

// CanTransition 判定 from → to 是否合法。
func CanTransition(from, to State) bool { return transitions[[2]State{from, to}] }

// Transition 执行一次状态转移（不合法则返回 ErrIllegalTransition）。
func (s *Session) Transition(to State, reason string) error {
	if !CanTransition(s.State, to) {
		return fmt.Errorf("%w: %s → %s", ErrIllegalTransition, s.State, to)
	}
	s.State = to
	if to == StateCrashed {
		s.Reason = reason
	}
	if to == StateClosed {
		// 关闭后原因无意义（界面只显示"已关闭"），清掉避免误导。
		s.Reason = ""
	}
	s.touch()
	return nil
}

// touch 刷新最后活动时间。
func (s *Session) touch() { s.LastActiveAt = time.Now() }

// Touch 记录一次活动（有工具调用 / 有输入 / 有订阅心跳）。
func (s *Session) Touch() { s.touch() }

// TouchAt 用指定时间记录活动（Registry 注入时钟时使用）。
//
// 为什么需要它：空闲回收的比较基准来自 Registry.Now（可注入），
// 若活动时间用 time.Now() 而回收基准用注入时钟，两者不同源，
// 测试里就会出现"刚活动过却被判超时"的假失败（真实缺陷也同理）。
func (s *Session) TouchAt(t time.Time) { s.LastActiveAt = t }

// Ready 是否处于可用态。
func (s *Session) Ready() bool { return s.State == StateReady }

// Closed 是否已终结（Closed / Crashed 之外都算"还活着"）。
//
// 注意：Crashed 仍算"活着"——它还需被显式 Close 回收（释放宿主资源），
// 只是不可再被业务使用（Ready() 为 false 挡住）。
func (s *Session) Closed() bool { return s.State == StateClosed }

// Snapshot 返回逐字段拷贝（不含指针字段，可安全跨 goroutine 传递 / 序列化）。
func (s *Session) Snapshot() Session { return *s }
