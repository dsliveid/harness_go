// Package stream 会话事件流的汇聚与多订阅端广播。
//
// # 为什么帧与事件要分开处理（本包的核心结论）
//
// 画面帧与调试事件（console/network/journal）在语义上根本不是一类东西：
//
//	| 维度     | 帧（browser.frame）      | 事件（console/network/journal） |
//	| -------- | ------------------------ | ------------------------------- |
//	| 语义     | 当前画面的**最新值**     | 曾经发生过的**历史事实**        |
//	| 丢一条   | 无害（下一帧就补上）     | 有害（日志/请求记录永久缺失）   |
//	| 积压价值 | 零（旧画面毫无意义）     | 有（要按序展示）                |
//
// 所以本 Hub 用两套投递策略：
//
//	① 帧：**每订阅端只保 1 帧**（新帧覆盖未消费的旧帧）。
//	   慢客户端不会拖住生产者，内存也不会随客户端变慢而膨胀。
//	② 事件：每订阅端一个有界队列；队列满时**断开该订阅端**并让前端重连，
//	   绝不静默丢弃（静默丢日志会让人以为"没发生"，比断线更糟）。
//
// # 为什么不用 WebSocket
//
// 服务端已有 internal/events + web/src/lib/sessionEvents.ts 的 SSE 全套底座与测试，
// 复用它的成本远低于重新设计一条带鉴权、连接治理的 WS 通道。
// 上行（点击/输入）用普通 POST 即可 —— 输入对往返延迟不敏感。
package stream

import (
	"encoding/json"
	"sync"
	"time"

	"harness-go/internal/browser/host"
)

// subscriber 单个订阅端。
//
// 设计要点：**帧槽与事件队列是两个独立字段**，不是同一个 channel。
// 若合用一条 channel，则「帧太快」会把事件挤掉（或反之），
// 而两类数据的正确投递策略恰好相反，共用一个缓冲必然有一类被牺牲。
type subscriber struct {
	// frame 最新帧槽（长度 1 的带缓冲 channel）。
	//
	// 写入方用「非阻塞写 + 满则丢弃旧值再写」实现覆盖语义。
	frame chan host.Event
	// events 事件队列（有界）。
	events chan host.Event
	// done 订阅端关闭信号（Hub 关闭 / 队列溢出时关闭）。
	done chan struct{}
	// closed 幂等保护（防重复 close 同一个 channel 导致 panic）。
	closed bool
}

// Hub 单会话的事件汇聚中心。
//
// 生命周期：随会话创建而创建，随会话关闭而关闭（由上层 Registry/API 驱动）。
type Hub struct {
	mu     sync.Mutex
	subs   map[*subscriber]struct{}
	seq    int64 // 单调递增序号（帧与事件共用，保证全序）
	closed bool

	// backlog 事件环形缓冲：新订阅端接入时先补齐最近 N 条，
	// 避免"晚打开面板的人看不到已经发生的 console 报错"。
	backlog     []host.Event
	backlogSize int
	// lastFrame 最近一帧（不放进 backlog：base64 太占内存，只需留一张）。
	lastFrame *host.Event
}

// nowMillis 当前 Unix 毫秒（单独抽函数便于测试替换阅读成本更低）。
func nowMillis() int64 { return time.Now().UnixMilli() }

// NewHub 构造 Hub。backlogSize <= 0 时用默认 200。
func NewHub(backlogSize int) *Hub {
	if backlogSize <= 0 {
		backlogSize = 200
	}
	return &Hub{
		subs:        make(map[*subscriber]struct{}),
		backlogSize: backlogSize,
	}
}

// eventQueueSize 单订阅端事件队列深度。
//
// 取 256 的理由：console/network 事件的正常速率是「每秒个位数到数十条」，
// 256 足以吸收网络突发；真超过说明客户端已经卡死，此时断开让它重连更好。
const eventQueueSize = 256

// Publish 发布一条事件（帧或事件类）。
//
// 语义保证：
//   - 序号由 Hub 统一分配（调用方不必也不能自填），保证多宿主下全序；
//   - 帧：覆盖式投递，永不阻塞；
//   - 事件：入 backlog + 有界队列入队；队列满则断开该订阅端（不静默丢）；
//   - 永不返回错误：事件流是**旁路**，绝不能因为它出错而让主业务（工具调用）失败。
func (h *Hub) Publish(ev host.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.seq++
	ev.Seq = h.seq
	if ev.At == 0 {
		ev.At = nowMillis()
	}

	// 事件类进 backlog（帧不进：旧画面毫无价值，且 base64 占内存）。
	if ev.Type != host.EventFrame {
		h.backlog = append(h.backlog, ev)
		if len(h.backlog) > h.backlogSize {
			// 环形覆盖：丢弃最旧的一条。
			h.backlog = h.backlog[1:]
		}
	} else {
		// 帧单独留一张（供重连兜底），不占 backlog。
		h.setLastFrame(ev)
	}

	for sub := range h.subs {
		if sub.closed {
			continue
		}
		if ev.Type == host.EventFrame {
			h.deliverFrame(sub, ev)
			continue
		}
		h.deliverEvent(sub, ev)
	}
}

// deliverFrame 帧覆盖式投递（**调用方须持锁**）。
//
// 实现：先尝试非阻塞读走旧帧（丢弃），再写入新帧。
// 这样无论订阅端多慢，槽里永远只有「最新的一帧」，且写操作永不阻塞。
func (h *Hub) deliverFrame(sub *subscriber, ev host.Event) {
	select {
	case <-sub.frame: // 排空旧帧（若有）
	default:
	}
	select {
	case sub.frame <- ev:
	default:
		// 极端竞态：刚排空又被别的 goroutine 填满。此处容忍单帧丢弃 ——
		// 帧本来就是最新值语义，丢一帧由下一帧补上。
	}
}

// deliverEvent 事件投递（**调用方须持锁**）。
//
// 队列满 → 关闭该订阅端（done 关闭 + 从集合移除）。
// 为什么不静默丢弃：console/network 是调试依据，丢一条就可能让人得出错误结论；
// 而"断线重连"是客户端能明确感知并自愈的信号。
func (h *Hub) deliverEvent(sub *subscriber, ev host.Event) {
	select {
	case sub.events <- ev:
	default:
		// 慢客户端：断开。前端 EventSource 会自动重连并重拿快照。
		sub.closed = true
		close(sub.done)
		delete(h.subs, sub)
	}
}

// Subscribe 新增订阅端。
//
// 返回的 frame / events 两条 channel 由**本 Hub**负责关闭（订阅端不得自行 close）。
// 接入时会先回放 backlog 中的历史事件（帧不回放），保证晚打开的面板也能看到
// 已经发生的 console 报错 —— 这正是"调试面板"与"实时画面"的区别。
func (h *Hub) Subscribe() (<-chan host.Event, <-chan host.Event, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sub := &subscriber{
		frame:  make(chan host.Event, 1),
		events: make(chan host.Event, eventQueueSize),
		done:   make(chan struct{}),
	}
	if h.closed {
		// Hub 已关闭：立刻给一个已关闭信号，让调用方立即退出而不是挂住。
		sub.closed = true
		close(sub.done)
		close(sub.frame)
		close(sub.events)
		return sub.frame, sub.events, sub.done
	}
	// 回放 backlog（注意：必须用**当前队列剩余容量**兜底，
	// 极端情况 backlog 比队列还长时只回放最近的 eventQueueSize 条）。
	start := 0
	if len(h.backlog) > eventQueueSize {
		start = len(h.backlog) - eventQueueSize
	}
	for _, ev := range h.backlog[start:] {
		sub.events <- ev
	}
	h.subs[sub] = struct{}{}
	return sub.frame, sub.events, sub.done
}

// Unsubscribe 移除订阅端（幂等）。
//
// 由调用方在读完流后 defer 调用；若不调用，该订阅端会一直留在集合里，
// 每次 Publish 都会往里写（虽然帧会被覆盖、事件最终溢出断开，但属于泄漏）。
func (h *Hub) Unsubscribe(frame, events <-chan host.Event, done <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subs {
		if sub.frame == frame {
			if !sub.closed {
				sub.closed = true
				close(sub.done)
			}
			delete(h.subs, sub)
			return
		}
	}
}

// Subscribers 当前订阅端数量（观测/测试用）。
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Close 关闭 Hub（会话结束时调用）：断开全部订阅端并拒绝后续 Publish。
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for sub := range h.subs {
		if !sub.closed {
			sub.closed = true
			close(sub.done)
		}
		delete(h.subs, sub)
	}
	h.backlog = nil
}

// LatestFrame 取最近一帧的原始负载（新订阅端首帧兜底用）。
//
// 为什么需要它：EventSource 重连后，若服务端没有新帧，面板会一直黑屏；
// 补一张"最后一次看到的画面"体验远好于黑屏。
// 本方法从 backlog 之外单独记录 lastFrame 提供。
func (h *Hub) LatestFrame() (host.Event, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastFrame == nil {
		return host.Event{}, false
	}
	return *h.lastFrame, true
}

// setLastFrame 记录最近一帧（Publish 内部调用，须持锁）。
func (h *Hub) setLastFrame(ev host.Event) {
	cp := ev
	h.lastFrame = &cp
}

// MarshalData JSON 序列化事件负载（API 层的 SSE 写出用）。
//
// 单独抽出来的原因：Data 是 map[string]any（可能含不可序列化的值，
// 如 chan），序列化失败必须显式报错而不是给前端一个空对象 ——
// 空对象会让"为什么面板没数据"变成玄学问题。
func MarshalData(ev host.Event) ([]byte, error) { return json.Marshal(ev) }
