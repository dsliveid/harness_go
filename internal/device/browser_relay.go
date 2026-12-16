package device

// BrowserRelay：浏览器调试会话的端侧桥接。
//
// # 它解决两个方向的问题
//
//	上行（端 → 服）：端侧主动推来的画面帧 / console / network 必须按 **session_id**
//	                路由到对应会话的 Hub，由 Hub 广播给所有订阅端（Web / 移动端）。
//	下行（服 → 端）：会话控制（start/close/snapshot）与输入注入需要**请求-应答**，
//	                复用既有「信封 ID 配对」机制（与 fs.list / workspace.invoke 同构）。
//
// # 为什么上行不能按 device_id 路由（关键）
//
// 一台桌面设备可以同时跑多个浏览器会话（用户开两个面板调试两个页面）。
// 若按 device_id 路由，A 会话的画面会推给 B 会话的面板 —— 串台比没有画面更糟，
// 因为用户会对着错误的页面做判断。因此路由键恒为 payload.session_id。
//
// # 与 PathQuery 的区别（勿混用）
//
//	| 维度     | PathQuery / WorkspaceProxy | BrowserRelay 下行 | BrowserRelay 上行 |
//	| -------- | -------------------------- | ----------------- | ----------------- |
//	| 方向     | 服→端→服（一问一答）       | 服→端→服          | **端→服（单向）** |
//	| 有无请求 | 有                         | 有                | **无**            |
//	| 失败语义 | 超时 → 归类为 timeout/unsupported | 同左 | 无处可报，只能计日志 |
//
// 上行方向没有请求方，因此它**没有超时概念**，也不需要失败归类 —— 只有"来或不不来"。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/browser/host"
	"harness-go/internal/browser/stream"
)

// browserRelayTimeout 单次下行请求的应答超时。
//
// # 为什么不是 pathQueryTimeout 那样的 3s，也不是最初写的 15s
//
// `start` 需要在端侧机器上**拉起一个完整的 Chromium**：探测可执行文件 → 起进程 →
// 等 stderr 输出调试端点（最坏 15s）→ HTTP /json/new 建 page target（最坏 10s）
// → 连 CDP → 使能三个域 → 开 screencast → 导航 → 等渲染。
// 实测（2026-12，Windows + Chrome）这条链路稳定在 15~25s，原先的 15s 必然超时，
// 表现是「端侧还在拉浏览器，服务端已经判超时」，第二次还会被误判成
// 「该客户端未实现浏览器会话（请升级桌面端）」—— 归因完全错误。
//
// 因此给到 60s：既覆盖冷启动的最坏情况，又不至于让用户对着转圈无限等。
// 注意这只影响**服务端等端侧应答**的窗口，与端侧自己的 CDP 超时（独立）无关。
const browserRelayTimeout = 60 * time.Second

// browserRelayInputTimeout 输入注入的应答超时（独立、更短）。
//
// 输入是「已经在跑的会话」上的轻操作（一条 CDP 命令），不需要拉浏览器，
// 用 60s 会让人以为卡死。10s 足够本地页面响应；超时也说明会话真的出了问题。
const browserRelayInputTimeout = 10 * time.Second

// BrowserHubSource 会话事件汇聚中心（由 browser.Manager 实现）。
//
// 定义成窄接口而不是直接依赖 *browser.Manager：本包（internal/device）
// 是协议层，不应反向依赖业务装配层。
type BrowserHubSource interface {
	// Hub 取会话的事件汇聚中心（会话不存在时返回 error）。
	Hub(sessionID string) (*stream.Hub, error)
	// MarkCrashed 会话异常置崩溃态（宿主掉线等）。
	MarkCrashed(sessionID, reason string)
}

// BrowserRelay 浏览器会话端侧桥接。
type BrowserRelay struct {
	hub    *Hub
	source BrowserHubSource
	log    *slog.Logger

	mu      sync.Mutex
	waiters map[string]chan BrowserSessionResultPayload
	// inputWaiters 输入注入应答等待者（与 sessionWaiters 分开：
	// 两类请求的 payload 形状不同，合用一个 map 会需要类型断言，容易出错）。
	inputWaiters map[string]chan BrowserInputResultPayload
	// failures 每设备的连续超时计数（用于区分「端侧未实现」与「偶发超时」）。
	failures map[string]int
}

// NewBrowserRelay 创建桥接。source 为 nil 时全部请求明确失败（不放行）。
func NewBrowserRelay(hub *Hub, source BrowserHubSource, log *slog.Logger) *BrowserRelay {
	return &BrowserRelay{
		hub:          hub,
		source:       source,
		log:          log,
		waiters:      make(map[string]chan BrowserSessionResultPayload),
		inputWaiters: make(map[string]chan BrowserInputResultPayload),
		failures:     make(map[string]int),
	}
}

// Online 设备是否在线（实现 host.DeviceTransport）。
//
// 与 Hub.Get 一致：能取到连接即在线。设备离线时宿主层会 fail-closed 拒绝会话，
// 绝不降级服务端本地。
func (r *BrowserRelay) Online(deviceID string) bool {
	if r == nil || r.hub == nil || deviceID == "" {
		return false
	}
	c, ok := r.hub.Get(deviceID)
	return ok && c != nil
}

// newRelayID 生成请求 ID（breq_ 前缀便于日志识别浏览器流量）。
func newRelayID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "breq_fallback"
	}
	return "breq_" + hex.EncodeToString(b[:])
}

// ErrBrowserHostUnsupported 端侧未实现浏览器会话协议。
//
// 判别式与 fs.list 完全同型：连续多次超时且期间从未收到任何应答（含迟到应答）
// → 说明端侧把帧归入 Unknown 静默丢弃（老版本客户端）。
// 不可重试 —— 重试只会让用户反复等待。
var ErrBrowserHostUnsupported = errors.New("browser.relay: 该客户端未实现浏览器调试会话（请升级桌面端）")

// Start 在端侧拉起会话。
func (r *BrowserRelay) Start(ctx context.Context, deviceID, sessionID, pageURL string) error {
	res, err := r.requestSession(ctx, deviceID, BrowserSessionPayload{
		SessionID: sessionID,
		Op:        BrowserOpStart,
		URL:       pageURL,
	})
	if err != nil {
		return err
	}
	if !res.OK {
		return apperr.New(apperr.CodeUnavailable, "%s", nonEmpty(res.Error, "端侧启动浏览器会话失败"))
	}
	return nil
}

// Close 关闭端侧会话（幂等：端侧不存在该会话也视为成功）。
func (r *BrowserRelay) Close(ctx context.Context, deviceID, sessionID string) error {
	res, err := r.requestSession(ctx, deviceID, BrowserSessionPayload{
		SessionID: sessionID,
		Op:        BrowserOpClose,
	})
	if err != nil {
		return err
	}
	if !res.OK {
		return apperr.New(apperr.CodeInternal, "%s", nonEmpty(res.Error, "端侧关闭浏览器会话失败"))
	}
	return nil
}

// Snapshot 取端侧即时快照。
func (r *BrowserRelay) Snapshot(ctx context.Context, deviceID, sessionID string) (host.Snapshot, error) {
	res, err := r.requestSession(ctx, deviceID, BrowserSessionPayload{
		SessionID: sessionID,
		Op:        BrowserOpSnapshot,
	})
	if err != nil {
		return host.Snapshot{}, err
	}
	if !res.OK {
		return host.Snapshot{}, apperr.New(apperr.CodeUnavailable, "%s", nonEmpty(res.Error, "端侧取浏览器快照失败"))
	}
	// 端侧事件 → 宿主事件（payload 形状不同，此处做一次转换，避免上层感知协议字段）。
	return host.Snapshot{
		URL:     res.URL,
		Title:   res.Title,
		DOM:     res.DOM,
		Console: convertStreamEvents(res.Console),
		Network: convertStreamEvents(res.Network),
		Journal: convertStreamEvents(res.Journal),
	}, nil
}

// Input 向端侧注入输入。
func (r *BrowserRelay) Input(ctx context.Context, deviceID string, ev host.InputEvent, sessionID string) error {
	if r == nil || r.hub == nil {
		return apperr.New(apperr.CodeUnavailable, "服务端未启用设备域，无法向端侧注入浏览器输入")
	}
	c, ok := r.hub.Get(deviceID)
	if !ok || c == nil {
		return apperr.New(apperr.CodeUnavailable, "该设备当前不在线，无法注入浏览器输入").WithDetails(map[string]any{
			"device_id": deviceID,
		})
	}
	reqID := newRelayID()
	ch := make(chan BrowserInputResultPayload, 1)
	r.mu.Lock()
	r.inputWaiters[reqID] = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.inputWaiters, reqID)
		r.mu.Unlock()
	}()

	env := MustEnvelope(MsgBrowserInput, reqID, BrowserInputPayload{
		SessionID: sessionID,
		Kind:      string(ev.Kind),
		X:         ev.X,
		Y:         ev.Y,
		Text:      ev.Text,
		Selector:  ev.Selector,
		Key:       ev.Key,
		DX:        ev.DX,
		DY:        ev.DY,
	})
	if err := c.Send(env); err != nil {
		return apperr.New(apperr.CodeUnavailable, "向该设备下发浏览器输入失败，请确认设备连接状态").WithDetails(map[string]any{
			"device_id": deviceID,
		})
	}

	timer := time.NewTimer(browserRelayInputTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		if !res.OK {
			return apperr.New(apperr.CodeUnavailable, "%s", nonEmpty(res.Error, "端侧注入浏览器输入失败"))
		}
		return nil
	case <-timer.C:
		return apperr.New(apperr.CodeUnavailable, "端侧注入浏览器输入超时（%s），请稍后重试", browserRelayInputTimeout)
	case <-ctx.Done():
		return apperr.New(apperr.CodeUnavailable, "端侧注入浏览器输入被取消")
	}
}

// requestSession 发起一次会话控制请求并等待应答（reqID 配对）。
func (r *BrowserRelay) requestSession(
	ctx context.Context, deviceID string, payload BrowserSessionPayload,
) (BrowserSessionResultPayload, error) {
	if r == nil || r.hub == nil {
		return BrowserSessionResultPayload{}, apperr.New(
			apperr.CodeUnavailable, "服务端未启用设备域，无法执行浏览器会话操作")
	}
	if deviceID == "" {
		// 铁律：绝不靠"挑一台在线设备"满足请求（与 fs.list 同口径）。
		return BrowserSessionResultPayload{}, apperr.New(
			apperr.CodeUnavailable, "必须指定宿主设备，不允许改选其他设备")
	}
	c, ok := r.hub.Get(deviceID)
	if !ok || c == nil {
		return BrowserSessionResultPayload{}, apperr.New(
			apperr.CodeUnavailable, "该设备当前不在线，无法在其上运行浏览器会话").WithDetails(map[string]any{
			"device_id": deviceID,
		})
	}

	reqID := newRelayID()
	ch := make(chan BrowserSessionResultPayload, 1)
	r.mu.Lock()
	r.waiters[reqID] = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.waiters, reqID)
		r.mu.Unlock()
	}()

	if err := c.Send(MustEnvelope(MsgBrowserSession, reqID, payload)); err != nil {
		return BrowserSessionResultPayload{}, apperr.New(
			apperr.CodeUnavailable, "向该设备下发浏览器会话请求失败，请确认设备连接状态").WithDetails(map[string]any{
			"device_id": deviceID,
		})
	}

	timer := time.NewTimer(browserRelayTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		r.noteReply(deviceID)
		return res, nil
	case <-timer.C:
		return BrowserSessionResultPayload{}, r.failTimeout(deviceID, reqID, payload.Op, "timer")
	case <-ctx.Done():
		return BrowserSessionResultPayload{}, r.failTimeout(deviceID, reqID, payload.Op, "ctx")
	}
}

// failTimeout 超时统一出口：计数 → 判别「未实现」还是「偶发超时」→ 日志 → 错误。
//
// 判据与 classifyPathQueryFailure 同型（连续 2 次且从未收到应答 = 端侧未实现），
// 但这里**简化了迟到应答的追踪**：浏览器会话请求都是用户显式操作（点击一次），
// 不存在 fs.list 那种"快速翻目录产生大量迟到应答"的场景，
// 因此用「连续超时且从未成功过」即可判定，不必再维护 lateReqs 表。
func (r *BrowserRelay) failTimeout(deviceID, reqID, op, reason string) error {
	r.mu.Lock()
	r.failures[deviceID]++
	consecutive := r.failures[deviceID]
	r.mu.Unlock()

	if r.log != nil {
		r.log.Warn("浏览器会话请求超时",
			"device_id", deviceID, "req_id", reqID, "op", op,
			"reason", reason, "consecutive", consecutive)
	}
	if consecutive >= 2 {
		return apperr.New(apperr.CodeUnavailable, "%s", ErrBrowserHostUnsupported.Error()).WithDetails(map[string]any{
			"device_id":   deviceID,
			"consecutive": consecutive,
		})
	}
	return apperr.New(apperr.CodeUnavailable, "端侧浏览器会话操作超时，请稍后重试").WithDetails(map[string]any{
		"device_id":   deviceID,
		"consecutive": consecutive,
	})
}

// noteReply 收到任何应答（含失败应答）都说明协议壳已实现 → 清零失败计数。
func (r *BrowserRelay) noteReply(deviceID string) {
	r.mu.Lock()
	delete(r.failures, deviceID)
	r.mu.Unlock()
}

// DeliverSessionResult 由网关在收到 browser.session.result 时调用（reqID 配对）。
func (r *BrowserRelay) DeliverSessionResult(reqID string, res BrowserSessionResultPayload) {
	r.mu.Lock()
	ch, ok := r.waiters[reqID]
	r.mu.Unlock()
	if ok {
		// 缓冲 1，不会阻塞；重复应答直接丢弃（首个为准）。
		select {
		case ch <- res:
		default:
		}
	}
}

// DeliverInputResult 由网关在收到 browser.input.result 时调用。
func (r *BrowserRelay) DeliverInputResult(reqID string, res BrowserInputResultPayload) {
	r.mu.Lock()
	ch, ok := r.inputWaiters[reqID]
	r.mu.Unlock()
	if ok {
		select {
		case ch <- res:
		default:
		}
	}
}

// DeliverStream 由网关在收到 browser.stream 时调用（**单向，无应答**）。
//
// 路由键是 session_id 而非 device_id —— 一台设备可同时跑多个会话，
// 按设备路由会让 A 会话画面推给 B 会话面板（串台比没画面更糟）。
//
// 会话不存在（已被回收 / 从未创建）时**只记 debug 日志**：
// 端侧浏览器的推流可能比服务端的 Close 晚到几帧，这是正常的收尾竞态，
// 不该刷 warn（否则每次关会话都会留一条噪音）。
func (r *BrowserRelay) DeliverStream(deviceID string, p BrowserStreamPayload) {
	if r == nil || r.source == nil {
		return
	}
	hub, err := r.source.Hub(p.SessionID)
	if err != nil || hub == nil {
		if r.log != nil {
			r.log.Debug("浏览器流帧到达但会话不存在（正常收尾竞态）",
				"device_id", deviceID, "session_id", p.SessionID, "kind", p.Kind)
		}
		return
	}
	hub.Publish(toHostEvent(p))
}

// toHostEvent 协议 payload → 宿主事件。
//
// 这是**跨语言字段名 → Go 结构**的唯一转换点：所有协议字段的语义解释都收在这里，
// 上层（Hub / API / 面板）只认 host.Event，不感知设备协议。
func toHostEvent(p BrowserStreamPayload) host.Event {
	ev := host.Event{At: p.At}
	data := map[string]any{"session_id": p.SessionID}
	switch p.Kind {
	case BrowserEventFrame:
		ev.Type = host.EventFrame
		data["format"] = "jpeg"
		data["data"] = p.Data
		data["w"] = p.W
		data["h"] = p.H
	case BrowserEventConsole:
		ev.Type = host.EventConsole
		data["level"] = p.Level
		data["text"] = p.Text
	case BrowserEventNetwork:
		ev.Type = host.EventNetwork
		data["phase"] = p.Phase
		data["url"] = p.URL
		data["method"] = p.Method
		if p.ReqID != "" {
			data["request_id"] = p.ReqID
		}
		data["ok"] = p.NetOK
		if p.NetError != "" {
			data["error"] = p.NetError
		}
	case BrowserEventJournal:
		ev.Type = host.EventJournal
		// journal 的 action 复用 text 字段承载（端侧约定，见 hd-browser session.rs）。
		if p.Text != "" {
			data["action"] = p.Text
		}
	case BrowserEventState:
		ev.Type = host.EventState
		if p.Text != "" {
			data["state"] = p.Text
		}
		if p.URL != "" {
			data["url"] = p.URL
		}
	default:
		// 未知子类型：不猜语义，但也不丢帧错误信息（便于端侧新增类型时排查）。
		ev.Type = host.EventJournal
		data["action"] = "unknown:" + p.Kind
	}
	ev.Data = data
	return ev
}

// convertStreamEvents 把端侧快照里的历史事件转成宿主事件列表。
func convertStreamEvents(list []BrowserStreamPayload) []host.Event {
	if len(list) == 0 {
		return nil
	}
	out := make([]host.Event, 0, len(list))
	for _, p := range list {
		out = append(out, toHostEvent(p))
	}
	return out
}

// nonEmpty 取 s；为空时退回 fallback（错误文案兜底，避免给用户一个空消息）。
func nonEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
