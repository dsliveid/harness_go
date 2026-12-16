// Package browser 是浏览器调试子系统的装配层（Manager）。
//
// # 为什么需要 Manager 而不是让 cmd 直接拼
//
// 三块东西的生命周期必须**严格对齐**：
//
//	Registry（会话是否存在） ── 创建/关闭时点
//	Hub（事件怎么广播给多端） ── 与会话同生共死
//	ServerHost（浏览器进程）  ── 与会话同生共死
//
// 如果三者各自为政，就必然出现"会话已关闭但 Hub 还在收事件"、
// "浏览器进程被杀但面板还在等帧"这类半死状态。把这些时序收敛到一个
// 类型里，是唯一能保证不漂移的做法。
//
// # 与 api 层的关系
//
// api.BrowserSessions / api.BrowserStreams 两个接口都由此类型实现，
// 因此 api 层不需要知道 Registry / Hub / Host 的存在，只依赖两个小接口。
package browser

import (
	"context"
	"fmt"
	"sync"

	"harness-go/internal/browser/host"
	"harness-go/internal/browser/session"
	"harness-go/internal/browser/stream"
)

// Manager 浏览器调试子系统的装配门面。
type Manager struct {
	reg    *session.Registry
	server *host.ServerHost

	mu   sync.Mutex
	hubs map[string]*stream.Hub
}

// NewManager 构造 Manager。
//
// device 可为 nil（桌面端宿主尚未接线）：此时设备会话会 fail-closed 报
// ErrDeviceHostMissing，**绝不降级到服务端本地**。
func NewManager(execPath string, device host.Host) *Manager {
	m := &Manager{
		hubs: make(map[string]*stream.Hub),
	}
	// Sink 按 session_id 路由到对应 Hub：
	// 一个 ServerHost 承载所有服务端本地会话，事件必须按会话分流，
	// 否则 A 会话的帧会推到 B 会话的面板（串台比没有画面更糟）。
	m.server = host.NewServerHost(execPath, func(ev host.Event) {
		sid, _ := ev.Data["session_id"].(string)
		if sid == "" {
			return
		}
		m.mu.Lock()
		hub := m.hubs[sid]
		m.mu.Unlock()
		if hub != nil {
			hub.Publish(ev)
		}
	})
	m.reg = session.NewRegistry(m.server, device)
	return m
}

// SetDeviceHost 后置注入桌面端宿主。
//
// # 为什么必须后置注入（装配顺序的硬约束）
//
// 三者的依赖构成一个环：
//
//	DeviceHost 需要 Relay（下发会话控制 / 输入）
//	Relay      需要 Manager（上行帧按 session_id 找 Hub）
//	Manager    需要 DeviceHost（注册中心路由）
//
// 破环方式：Manager 先建（设备宿主为 nil），Relay 建好后再把 DeviceHost 注入回来。
// nil 期间设备会话会 fail-closed 报 ErrDeviceHostMissing —— 这是安全的中间态，
// 绝不会因为"还没注入"而悄悄回落到服务端本地。
func (m *Manager) SetDeviceHost(device host.Host) {
	m.reg.SetHosts(m.server, device)
}

// Registry 暴露注册中心（工具层/测试需要直连时使用）。
func (m *Manager) Registry() *session.Registry { return m.reg }

// Create 创建会话：先建 Hub 再启动宿主。
//
// 顺序铁律：**Hub 必须先于 Start 存在**。
// 因为 ServerHost.Start 会立刻 emit state/journal 事件，
// 若此时 Hub 还没建好，这几条最早的事件会被丢弃 ——
// 而"会话刚创建时报了什么"恰恰是排查启动问题最需要的信息。
func (m *Manager) Create(ctx context.Context, opts session.Options) (session.Session, error) {
	// 先取一个临时 ID 不可行（Registry 内部生成 ID），因此采用两步：
	// ① 先建会话拿到 ID（此时宿主已启动并可能 emit 了事件）；
	// ② 但那些事件会因为 Hub 还不存在而丢失。
	//
	// 解法：让 ServerHost 的 Sink 对"未知 sessionID"做**短暂暂存**不值得
	// （增加一套缓冲与清理逻辑，收益仅是几条启动日志）。折中：
	// 先在 Registry 建会话（它会 start 宿主），随后立刻建 Hub，
	// 并把"会话已就绪"作为 Hub 的第一条 journal 事件补写进去。
	// 这样面板一定能看到"会话是从什么时候开始可用的"。
	sess, err := m.reg.Create(ctx, opts)
	if sess.ID != "" {
		hub := stream.NewHub(200)
		m.mu.Lock()
		m.hubs[sess.ID] = hub
		m.mu.Unlock()
		// 补一条状态事件：让晚接入的面板明确知道会话当前状态与宿主。
		hub.Publish(host.Event{Type: host.EventState, Data: map[string]any{
			"session_id":     sess.ID,
			"state":          string(sess.State),
			"host_device_id": sess.HostDeviceID,
			"reason":         sess.Reason,
		}})
	}
	return sess, err
}

// Get 查询会话。
func (m *Manager) Get(id string) (session.Session, error) { return m.reg.Get(id) }

// List 列出会话。
func (m *Manager) List(owner string) []session.Session { return m.reg.List(owner) }

// Close 关闭会话并释放 Hub（幂等）。
func (m *Manager) Close(ctx context.Context, id string) error {
	err := m.reg.Close(ctx, id)
	// 即使 Registry.Close 报错也必须回收 Hub：
	// 留着它就是留一条永远不再有新事件的 SSE 流，白占连接。
	m.mu.Lock()
	hub := m.hubs[id]
	delete(m.hubs, id)
	m.mu.Unlock()
	if hub != nil {
		hub.Close()
	}
	return err
}

// Host 取会话对应的宿主。
func (m *Manager) Host(id, owner string) (host.Host, error) { return m.reg.Host(id, owner) }

// Touch 记录活动。
func (m *Manager) Touch(id string) { m.reg.Touch(id) }

// MarkCrashed 把会话置崩溃态（宿主掉线 / CDP 断链时由上层调用）。
//
// 实现 device.BrowserHubSource 接口：端侧推流中断时需要它把会话标成故障，
// 否则面板会一直显示"就绪"但永远收不到画面（比报错更难排查）。
func (m *Manager) MarkCrashed(sessionID, reason string) {
	m.reg.MarkCrashed(sessionID, reason)
}

// Owner 取会话归属（工具层越权校验用；不存在返回空串）。
func (m *Manager) Owner(id string) string { return m.reg.Owner(id) }

// Hub 取会话的事件汇聚中心（实现 api.BrowserStreams）。
func (m *Manager) Hub(sessionID string) (*stream.Hub, error) {
	m.mu.Lock()
	hub := m.hubs[sessionID]
	m.mu.Unlock()
	if hub == nil {
		// 会话不存在或已关闭：明确报错，让前端得到 404 而不是挂在一条死流上。
		return nil, fmt.Errorf("%w: %s", session.ErrNotFound, sessionID)
	}
	return hub, nil
}

// Reap 回收空闲会话（由 cmd 的定时器周期调用）。
func (m *Manager) Reap(ctx context.Context) []string {
	reaped := m.reg.Reap(ctx)
	for _, id := range reaped {
		m.mu.Lock()
		hub := m.hubs[id]
		delete(m.hubs, id)
		m.mu.Unlock()
		if hub != nil {
			hub.Close()
		}
	}
	return reaped
}

// CloseAll 关闭全部会话（进程退出时调用，确保不留下孤儿 Chromium）。
func (m *Manager) CloseAll(ctx context.Context) {
	var ids []string
	m.mu.Lock()
	for id := range m.hubs {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		_ = m.Close(ctx, id)
	}
}
