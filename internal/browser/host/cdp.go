package host

// 本文件是**异步 CDP 客户端**，与 internal/plugins/browser/cdp.go 刻意不共用。
//
// # 为什么不复用既有 cdp（两个模型根本不同）
//
//	| 维度     | plugins/browser/cdp.go        | 本文件 cdpx                  |
//	| -------- | ----------------------------- | ---------------------------- |
//	| 生命周期 | 一次调用一个连接，用完即关    | 长驻连接，直到会话关闭        |
//	| 应答处理 | 串行：发一条取一条            | 并发：按 id 分发到对应 waiter |
//	| 事件处理 | **不处理**（丢弃非本次应答）  | 事件走独立 channel（帧/日志） |
//
// screencast 帧、console 日志、network 事件全部是**主动推送**的，
// 串行模型每发一条命令就只能拿到"下一条到达的帧"，业务命令会被帧淹死。
// 所以长驻会话必须有真正的读写分离。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// cdpEvent CDP 主动推送的一条事件。
type cdpEvent struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// cdpx 异步 CDP 客户端。
type cdpx struct {
	conn   *websocket.Conn
	nextID atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan cdpResult

	// events 主动事件流（由读循环投递，消费方为事件处理 goroutine）。
	//
	// 缓冲 256：screencast 帧在高帧率下可能突增，太小会导致读循环被阻塞
	// （阻塞读循环 → 所有命令应答也收不到 → 整个连接假死）。
	events chan cdpEvent
	// closed 连接关闭信号。
	closed chan struct{}
	// closeOnce 保证只关一次（多个关闭路径：读错误、主动 Close）。
	closeOnce sync.Once
	// err 关闭原因（关闭后读取）。
	err error
}

// cdpResult 一条命令应答。
type cdpResult struct {
	result json.RawMessage
	err    error
}

// dialCDPx 建立 CDP 连接并启动读循环。
func dialCDPx(ctx context.Context, wsURL string) (*cdpx, error) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dctx, wsURL, &websocket.DialOptions{
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
	})
	if err != nil {
		return nil, fmt.Errorf("连接 CDP 失败: %w", err)
	}
	c := &cdpx{
		conn:    conn,
		pending: make(map[int64]chan cdpResult),
		events:  make(chan cdpEvent, 256),
		closed:  make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// readLoop 读循环：按 id 分应答、无 id 走事件。
//
// 这是整个异步模型的核心。铁律：**读循环里绝不做任何可能阻塞的事**
// （不写业务 channel、不等锁以外的资源），否则一条慢消费就能拖死连接。
func (c *cdpx) readLoop() {
	for {
		_, data, err := c.conn.Read(context.Background())
		if err != nil {
			c.shutdown(fmt.Errorf("CDP 连接已关闭: %w", err))
			return
		}
		var msg struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue // 坏帧跳过，不因此断连
		}
		// 应答帧：有 id 且无 method。
		if msg.ID != 0 && msg.Method == "" {
			c.mu.Lock()
			ch, ok := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if !ok {
				continue // 已超时的应答，丢弃
			}
			if msg.Error != nil {
				ch <- cdpResult{err: fmt.Errorf("CDP 错误: %s", msg.Error.Message)}
			} else {
				ch <- cdpResult{result: msg.Result}
			}
			continue
		}
		// 事件帧。
		if msg.Method != "" {
			select {
			case c.events <- cdpEvent{Method: msg.Method, Params: msg.Params}:
			default:
				// 事件积压：丢弃最旧的再塞（保最新）。
				// 为什么可以丢：screencast 帧是最新值语义；console/network
				// 在正常速率下不会触发此分支，触发说明客户端已长时间不消费。
				select {
				case <-c.events:
				default:
				}
				select {
				case c.events <- cdpEvent{Method: msg.Method, Params: msg.Params}:
				default:
				}
			}
		}
	}
}

// shutdown 关闭连接并唤醒所有等待者（幂等）。
func (c *cdpx) shutdown(err error) {
	c.closeOnce.Do(func() {
		c.err = err
		_ = c.conn.CloseNow()
		close(c.closed)
		c.mu.Lock()
		for id, ch := range c.pending {
			ch <- cdpResult{err: err}
			delete(c.pending, id)
		}
		c.mu.Unlock()
	})
}

// call 执行一次命令（并发安全：按 id 等待自己的应答）。
func (c *cdpx) call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	req := map[string]any{"id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	ch := make(chan cdpResult, 1)
	c.mu.Lock()
	select {
	case <-c.closed:
		err := c.err
		c.mu.Unlock()
		return nil, err
	default:
	}
	c.pending[id] = ch
	c.mu.Unlock()
	// 注册完 waiter 后才写：写失败必须回收 waiter，否则泄漏。
	if err := c.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("CDP 写失败（%s）: %w", method, err)
	}
	select {
	case res := <-ch:
		return res.result, res.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("CDP 应答超时（%s）", method)
	case <-c.closed:
		return nil, fmt.Errorf("CDP 连接已关闭（%s）", method)
	}
}

// Close 主动关闭。
func (c *cdpx) Close() { c.shutdown(fmt.Errorf("CDP 已主动关闭")) }
