// Registry：浏览器调试会话的注册中心 + 宿主路由。
//
// # 职责边界（刻意收窄）
//
// 本文件**只做三件事**：
//
//	① 会话的增删查（含状态机推进）；
//	② 按 Session.HostDeviceID 选宿主实现（路由）；
//	③ 空闲回收（避免 Chromium 进程长期占内存）。
//
// 它**不做**：帧缓冲（→ stream.Hub）、HTTP 协议（→ internal/api）、
// CDP 细节（→ host.Server）。这样每层都能单独测，且未来加宿主不用动这里。
//
// # 两条 fail-closed 铁律（继承自 device_runner / resolveToolPolicy）
//
//  1. **先判 HostDeviceID 再判能力**：HostDeviceID 非空就只认设备宿主，
//     设备不可用 → 会话 Crashed + 显式错误。绝不"本地兜底"。
//  2. **设备宿主缺失 ≠ 可以降级**：没装配 DeviceHost 时返回 ErrDeviceHostMissing，
//     而不是悄悄用 ServerHost 跑在服务器上。
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"

	"harness-go/internal/browser/host"
)

// ErrNotFound 会话不存在（或已被回收）。
var ErrNotFound = errors.New("browser.session: 会话不存在")

// ErrDeviceHostMissing 会话要求设备宿主，但服务端未装配 DeviceHost。
//
// 刻意与 ErrNotFound 区分：这是**装配缺失**（部署问题），
// 不是用户的操作问题。API 层应映射为 503 而不是 404。
var ErrDeviceHostMissing = errors.New("browser.session: 未装配设备宿主（DeviceHost）")

// ErrHostUnavailable 宿主不可用（设备离线 / 被吊销 / 未申报浏览器能力）。
//
// 语义等价于既有 resolveToolPolicy 的 ToolPolicyNone：**工具全禁**，
// 绝不降级到服务端本地执行。
var ErrHostUnavailable = errors.New("browser.session: 宿主不可用（设备离线或已解绑），拒绝降级到服务端本地")

// Options 建会话参数。
type Options struct {
	// HostDeviceID 宿主设备。"" = 服务端本地。
	HostDeviceID string
	// URL 初始页面（"" = about:blank）。
	URL string
	// Owner 归属标识（会话所属的 user/session）。
	//
	// 用于越权防护：Attach 时校验 owner 一致，防止 A 用户订阅 B 用户的浏览器画面。
	// 这是比"猜不到 ID"更硬的边界 —— ID 随机只防猜，不防泄漏后重放。
	Owner string
	// IdleTimeout 空闲多久后回收（0 = 用 Registry 默认值）。
	IdleTimeout time.Duration
}

// Owner 查询会话归属（供工具层做越权校验；不存在返回空串）。
func (r *Registry) Owner(id string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.owners[id]
}

// Registry 会话注册中心。
//
// 并发安全：所有对 sessions 的读写都在 mu 内；对外只交出 Session 值拷贝。
type Registry struct {
	mu       sync.RWMutex
	sessions map[string]*Session
	owners   map[string]string        // sessionID → owner
	timeouts map[string]time.Duration // sessionID → 空闲超时

	// server 服务端本地宿主（nil 表示服务端浏览器能力未装配）。
	server host.Host
	// device 设备宿主（nil 表示设备域未装配）。
	device host.Host
	// DefaultIdle 默认空闲回收时长。
	DefaultIdle time.Duration
	// Now 时钟注入（测试用；nil 用 time.Now）。
	Now func() time.Time
}

// NewRegistry 构造注册中心。server / device 均可为 nil（对应能力未装配）。
func NewRegistry(server, device host.Host) *Registry {
	return &Registry{
		sessions:    make(map[string]*Session),
		owners:      make(map[string]string),
		timeouts:    make(map[string]time.Duration),
		server:      server,
		device:      device,
		DefaultIdle: 30 * time.Minute,
		Now:         time.Now,
	}
}

// SetHosts 后置注入宿主（cmd 装配时宿主可能晚于 Registry 创建）。
func (r *Registry) SetHosts(server, device host.Host) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.server, r.device = server, device
}

// now 取当前时间（测试可注入）。
func (r *Registry) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// newID 生成会话 ID（b_ + 16 位十六进制）。
//
// 为何不用自增序号：SNU 型 ID 可被枚举，而会话 ID 直接出现在 SSE URL 里。
// 随机 ID + owner 校验构成双重边界（前者防猜，后者防重放）。
func newID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "b_" + hex.EncodeToString(b[:]), nil
}

// hostFor 按 HostDeviceID 选宿主（**先判 DeviceID，再判能力**）。
//
// 这个顺序是历史缺陷的修复点：早期实现先看"有没有 server 宿主"，
// 导致要求设备宿主的会话被静默路由到服务端 —— 用户以为在调试自己的桌面浏览器，
// 实际跑在服务器上。此处顺序不得回退。
func (r *Registry) hostFor(hostDeviceID string) (host.Host, error) {
	if hostDeviceID != "" {
		// 情形 A：要求设备宿主。
		if r.device == nil {
			// 装配缺失 ≠ 可以降级。显式报错。
			return nil, ErrDeviceHostMissing
		}
		return r.device, nil
	}
	// 情形 B：服务端本地宿主。
	if r.server == nil {
		return nil, ErrHostUnavailable
	}
	return r.server, nil
}

// Create 注册并启动一个会话。
//
// 语义：Create 返回时浏览器**已就绪**（State=Ready）或**明确失败**。
// 不做"注册成功、后台慢慢启动"的异步语义 —— 那会让调用方拿到一个
// 状态未知的 ID，随后每个操作都得自己处理"还在启动中"。
func (r *Registry) Create(ctx context.Context, opts Options) (Session, error) {
	id, err := newID()
	if err != nil {
		return Session{}, err
	}
	// 路由校验放在加锁前：宿主装配缺失属于静态配置问题，不必占锁。
	h, err := r.hostFor(opts.HostDeviceID)
	if err != nil {
		return Session{}, err
	}
	idle := opts.IdleTimeout
	if idle <= 0 {
		idle = r.DefaultIdle
	}
	now := r.now()
	s := &Session{
		ID:           id,
		HostDeviceID: opts.HostDeviceID,
		State:        StateIdle,
		CurrentURL:   "about:blank",
		CreatedAt:    now,
		LastActiveAt: now,
	}
	r.mu.Lock()
	r.sessions[id] = s
	r.owners[id] = opts.Owner
	r.timeouts[id] = idle
	r.mu.Unlock()

	// 状态机推进在锁内完成，但宿主 IO 必须**在锁外**：
	// Start 可能耗时数秒（起浏览器 + 导航），持锁会把整个注册中心卡死。
	r.mu.Lock()
	_ = s.Transition(StateLaunching, "")
	r.mu.Unlock()

	// 设备宿主需要知道「该会话跑在哪台设备上」才能做在线判定。
	// 这是 Host 接口之外的可选能力（见 host.Binder），服务端宿主不实现它。
	if b, ok := h.(host.Binder); ok {
		b.Bind(id, opts.HostDeviceID)
	}

	if startErr := h.Start(ctx, id, opts.URL); startErr != nil {
		// 启动失败是「会话坏了」而非「会话不存在」：保留记录并置 Crashed，
		// 让面板/Agent 能查到失败原因，而不是拿到一个凭空消失的 ID。
		r.mu.Lock()
		_ = s.Transition(StateCrashed, "启动浏览器失败: "+startErr.Error())
		snap := s.Snapshot()
		r.mu.Unlock()
		return snap, startErr
	}

	r.mu.Lock()
	// Launching → Ready。若期间已被并发 Close（→Closed），此转移非法，
	// 此时必须回收刚启动的宿主资源，否则浏览器进程泄漏。
	if transErr := s.Transition(StateReady, ""); transErr != nil {
		r.mu.Unlock()
		_ = h.Close(context.WithoutCancel(ctx), id)
		return Session{}, transErr
	}
	s.CurrentURL = opts.URL
	if s.CurrentURL == "" {
		s.CurrentURL = "about:blank"
	}
	// 活动时间用注入时钟（见 Session.TouchAt 的说明）。
	s.TouchAt(r.now())
	snap := s.Snapshot()
	r.mu.Unlock()
	return snap, nil
}

// Get 查询会话（返回值拷贝）。
func (r *Registry) Get(id string) (Session, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.sessions[id]
	if !ok {
		return Session{}, ErrNotFound
	}
	return s.Snapshot(), nil
}

// List 列出全部会话（按创建时间倒序，最新在前）。
//
// ownerFilter 为空表示不按归属过滤（管理端/单用户部署）。
// 多用户场景必须传 owner —— 否则 A 用户的面板会列出 B 用户的会话。
func (r *Registry) List(ownerFilter string) []Session {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Session, 0, len(r.sessions))
	for id, s := range r.sessions {
		if ownerFilter != "" && r.owners[id] != ownerFilter {
			continue
		}
		out = append(out, s.Snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID // 稳定排序，测试可复现
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// Host 取会话对应的宿主实现（供 API 层做 Attach/Input/Snapshot）。
//
// 返回前会做三项校验，任何一项不满足都 fail-closed：
//   - 会话存在；
//   - 会话可用（Ready）—— Crashed/Closed 的会话不得再被操作；
//   - owner 一致（owner 为空表示调用方不做归属校验，如内部装配）。
func (r *Registry) Host(id, owner string) (host.Host, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	if !ok {
		return nil, ErrNotFound
	}
	if owner != "" && r.owners[id] != owner {
		// 归属不符一律按「不存在」处理，避免成为会话 ID 的探测口。
		return nil, ErrNotFound
	}
	if !s.Ready() {
		return nil, ErrNotReady
	}
	s.touch()
	return r.hostFor(s.HostDeviceID)
}

// ErrNotReady 会话存在但当前不可用（启动中 / 已崩溃 / 已关闭）。
var ErrNotReady = errors.New("browser.session: 会话当前不可用（启动中或已崩溃/关闭）")

// Touch 记录一次活动（有工具调用 / 有输入时调用，避免被空闲回收误杀）。
func (r *Registry) Touch(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.sessions[id]; ok {
		s.TouchAt(r.now())
	}
}

// MarkCrashed 把会话置为 Crashed（宿主掉线 / CDP 断链时由上层调用）。
//
// 幂等：已是 Crashed/Closed 时静默返回，不报错（故障路径不应再制造故障）。
func (r *Registry) MarkCrashed(id, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	if !ok || s.State == StateCrashed || s.State == StateClosed {
		return
	}
	_ = s.Transition(StateCrashed, reason)
}

// Close 关闭会话并释放宿主资源（幂等）。
//
// 关闭后会话记录**仍保留**但状态为 Closed：面板重连时能看到"已关闭"，
// 而不是 404（404 会让前端以为会话 ID 错了，实际是刚被回收）。
// 真正删除记录由 Reap 负责。
func (r *Registry) Close(ctx context.Context, id string) error {
	r.mu.Lock()
	s, ok := r.sessions[id]
	if !ok {
		r.mu.Unlock()
		return nil // 幂等：不存在即已关闭
	}
	if s.State == StateClosed {
		r.mu.Unlock()
		return nil
	}
	h, hostErr := r.hostFor(s.HostDeviceID)
	prev := s.State
	r.mu.Unlock()

	// 宿主资源释放必须在锁外（可能阻塞）。
	if hostErr == nil {
		_ = h.Close(ctx, id)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	// 状态机：Idle→Closed / Launching→Closed / Ready→Closed / Crashed→Closed 均合法。
	if err := s.Transition(StateClosed, ""); err != nil {
		// 极端竞态（并发 Close 已先把它置为 Closed）：视为成功。
		_ = prev
	}
	delete(r.timeouts, id)
	return nil
}

// Reap 回收空闲超时的会话，返回被回收的会话 ID 列表。
//
// 由 cmd 启动的定时器周期调用（如每分钟一次）。
// 为什么必须回收：Chromium 单实例常驻内存可达数百 MB，
// 用户关掉面板后并不代表他要立刻关会话，但也不能永远留着。
func (r *Registry) Reap(ctx context.Context) []string {
	now := r.now()
	// ① 先扫出候选（读锁），避免在持锁期间做可能阻塞的宿主 Close。
	r.mu.RLock()
	var expired []string
	for id, s := range r.sessions {
		if s.State == StateClosed || s.State == StateCrashed {
			continue
		}
		idle := r.timeouts[id]
		if idle <= 0 {
			idle = r.DefaultIdle
		}
		if now.Sub(s.LastActiveAt) >= idle {
			expired = append(expired, id)
		}
	}
	r.mu.RUnlock()

	// ② 逐个关闭（写操作在 Close 内部自行加锁）。
	for _, id := range expired {
		_ = r.Close(ctx, id)
	}
	// ③ 清理 Closed/Crashed 的残留记录，防止 map 无限增长。
	r.mu.Lock()
	for id, s := range r.sessions {
		if s.State == StateClosed {
			delete(r.sessions, id)
			delete(r.owners, id)
			delete(r.timeouts, id)
		}
	}
	r.mu.Unlock()
	return expired
}
