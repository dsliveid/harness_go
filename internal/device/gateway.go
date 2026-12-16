package device

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
)

// ============ WS 网关：升级 + 读写循环（阶段 C-3） ============
//
// 铁律：
//   - **鉴权在升级前完成**：先校验 device_token（查 devices.token_hash + 未吊销），
//     失败直接 401 JSON，绝不返回 101。升级后不再信任任何客户端自述的身份
//   - 一连接两协程：读循环（唯一读取者）+ 写循环（唯一写入者，经 writeMu 串行）
//   - 端侧只产事件，永不直写 DB（不变量 1）；落库一律经 Hub 回调 → service
//   - 协议不兼容 → 回 error{device.protocol_mismatch, fatal} 后关闭，**不静默降级执行**

// 读/写超时与帧上限。
const (
	// wsReadLimit 单帧上限（任务结果可能较大，但端侧不该回传巨型 blob）。
	wsReadLimit = 1 << 20 // 1 MiB
	// wsWriteTimeout 单帧写超时。
	wsWriteTimeout = 10 * time.Second
	// wsCloseGrace 关闭握手的等待上限。
	wsCloseGrace = 2 * time.Second
)

// FrameHandler 处理端→服的上行帧（task.progress / task.result 等由 C-4 注入）。
//
// 返回非 nil 错误时网关回 error 帧；返回 fatal=true 则关闭连接。
type FrameHandler func(ctx context.Context, c *Conn, env Envelope) (fatal bool, err error)

// GatewayOptions 网关依赖。
type GatewayOptions struct {
	Log *slog.Logger
	Hub *Hub

	// Authenticate 升级前鉴权（必填）：用 device_token 换取设备。
	// 失败必须返回 apperr（401 unauthorized / device.revoked），绝不返回 101。
	Authenticate func(ctx context.Context, token string) (*model.Device, error)

	// Heartbeat 端侧心跳间隔（下发 welcome 用）。
	Heartbeat time.Duration
	// OfflineAfter 无帧判离线阈值（下发 welcome 用）。
	OfflineAfter time.Duration

	// Handler 上行帧处理器（C-4 任务族；nil 时任务族帧回 device.task_unsupported）。
	Handler FrameHandler
	// PathQuery 目录列举 RPC（L1；nil 时 fs.list.result 帧按「无等待者」静默丢弃）。
	//
	// 之所以走独立字段而不并入 Handler：目录列举刻意**不**复用任务族链路
	// （不落 tool_event、不参与 dispatcher 幂等缓存），见 pathquery.go 头注释。
	PathQuery *PathQuery
	// WorkspaceProxy 工作区能力原语代理 RPC（能力和代理；nil 时
	// workspace.invoke.result 帧按「无等待者」静默丢弃）。
	//
	// 与 PathQuery 并列而非合并：两者是不同的能力域（目录浏览 vs 文件读写），
	// 共用同一套「非任务帧请求-应答」机制，但各自的超时/上限/错误语义不同。
	WorkspaceProxy *WorkspaceProxy
	// BrowserRelay 浏览器会话端侧桥接（nil 时 browser.* 帧按「无等待者」静默丢弃）。
	//
	// 为什么用**具体类型而非接口**：网关是协议层，relay 也是协议层（同包），
	// 二者不存在需要解耦的跨层依赖；而 HubSource 那层接口留在 relay 内部即可。
	BrowserRelay *BrowserRelay
	// PendingCount 待派发任务数（填充 pong.pending；nil 恒 0）。
	PendingCount func(deviceID string) int
	// AcceptOptions 覆盖 WS 升级参数（测试用）。
	AcceptOptions *websocket.AcceptOptions
}

// Gateway WS 网关（HTTP 升级入口 + 连接生命周期）。
type Gateway struct {
	log            *slog.Logger
	hub            *Hub
	authenticate   func(ctx context.Context, token string) (*model.Device, error)
	heartbeat      time.Duration
	offlineAfter   time.Duration
	handler        FrameHandler
	pathQuery      *PathQuery
	workspaceProxy *WorkspaceProxy
	// browserRelay 浏览器会话端侧桥接（nil 表示本部署未启用浏览器会话能力）。
	//
	// nil 时：browser.stream 上行帧被静默丢弃（不报错，避免触发端侧断连重连风暴）；
	// 下行请求由 relay 自身装配层拒绝（见 cmd 装配）。
	browserRelay *BrowserRelay
	pendingCount   func(deviceID string) int
	acceptOpts     *websocket.AcceptOptions

	now    func() time.Time
	connID atomic.Int64
}

// NewGateway 创建网关。
func NewGateway(opts GatewayOptions) *Gateway {
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	hb := opts.Heartbeat
	if hb <= 0 {
		hb = 15 * time.Second
	}
	offline := opts.OfflineAfter
	if offline <= 0 {
		offline = 3 * hb
	}
	return &Gateway{
		log:            log,
		hub:            opts.Hub,
		authenticate:   opts.Authenticate,
		heartbeat:      hb,
		offlineAfter:   offline,
		handler:        opts.Handler,
		pathQuery:      opts.PathQuery,
		workspaceProxy: opts.WorkspaceProxy,
		browserRelay:   opts.BrowserRelay,
		pendingCount:   opts.PendingCount,
		acceptOpts:     opts.AcceptOptions,
		now:            time.Now,
	}
}

// SetClock 注入时钟（测试用）。
func (g *Gateway) SetClock(fn func() time.Time) {
	if fn != nil {
		g.now = fn
	}
}

// TokenFromRequest 从请求提取设备令牌。
//
// WS 无法设置自定义请求头（浏览器/多数客户端的限制），故走 query `token`；
// 同时兼容 `Authorization: Bearer`（CLI/服务端 Runner 可用，更安全）。
// **日志脱敏**：access log 的 query 白名单不含 token，故 token 永不落日志（见 observ.RedactQuery）。
func TokenFromRequest(r *http.Request) string {
	if t := r.URL.Query().Get("token"); t != "" {
		return t
	}
	if h := r.Header.Get("Authorization"); len(h) > 7 && (h[:7] == "Bearer " || h[:7] == "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// atoiSafe 解析整数，失败返回 0（用于 query 版本号，容错优先）。
func atoiSafe(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

// ServeHTTP 处理 WS 升级。
//
// 响应语义：
//   - 设备域未启用 → 503（由上层 handler 拦截，这里兜底 503 device.disabled）
//   - 令牌缺失/无效/已吊销 → **401 JSON**（升级前完成，绝不 101）
//   - 协议版本不兼容 → 101 后回 error{device.protocol_mismatch} 并关闭（版本在 hello/ping 中才知道）
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.hub == nil || g.authenticate == nil {
		writeGatewayError(w, apperr.New(apperr.CodeDeviceDisabled, "设备功能未配置"))
		return
	}
	token := TokenFromRequest(r)
	if token == "" {
		writeGatewayError(w, apperr.New(apperr.CodeUnauthorized, "缺少设备令牌"))
		return
	}
	dev, err := g.authenticate(r.Context(), token)
	if err != nil {
		// 令牌无效/已吊销 → 401/401，均在 Upgrade 之前完成
		writeGatewayError(w, err)
		return
	}

	// 版本协商：端侧可在 query 声明 protocol_version（首帧 hello/ping 亦可）。
	clientVer := 0
	if v := r.URL.Query().Get("protocol_version"); v != "" {
		clientVer = atoiSafe(v)
	}

	conn, err := websocket.Accept(w, r, g.acceptOpts)
	if err != nil {
		// remote 必记：升级失败可能是同一客户端在密集重试（端侧连不上时就是这样），
		// 只有 device_id 时无法区分「一台设备偶发失败」与「同一来源疯狂重连」。
		g.log.Warn("WS 升级失败",
			"device_id", dev.ID, "remote", r.RemoteAddr, "err", err)
		return
	}
	conn.SetReadLimit(wsReadLimit)

	c := newConn(conn, dev, g, r.RemoteAddr)
	g.log.Info("设备长连接已建立",
		"device_id", dev.ID, "device_name", dev.Name, "remote", r.RemoteAddr,
		"protocol_version", clientVer)

	if clientVer != 0 {
		if vErr := CompatibleVersion(clientVer); vErr != nil {
			// 升级成功但版本不兼容：CloseWith 会先发一帧 fatal error 再关闭，
			// 避免端侧误以为连接可用（不静默降级执行）
			c.CloseWith(FrameCodeProtocolMismatch, apperr.From(vErr).Message)
			g.log.Warn("拒绝不兼容的端侧协议版本",
				"device_id", dev.ID, "client_v", clientVer,
				"supported", SupportedVersions())
			return
		}
	}

	g.serve(c)
}

// serve 驱动单连接的生命周期：注册 → welcome → 读循环 → 清理。
func (g *Gateway) serve(c *Conn) {
	defer c.CloseWith(FrameCodeServerClosing, "连接处理结束")

	g.hub.Register(c)
	connectedAt := time.Now()
	// exitReason 记录读循环为什么退出（由 readLoop 填写）。
	//
	// 🔴 为什么必须记：`onOffline` 有两个触发点，Sweep 那条自带「设备心跳超时 +
	// idle_s」日志，而 Unregister 这条**此前完全没有日志**。于是线上只能看到
	// 结果（「设备离线，进行中的对话已中断」），看不到原因（连接断了/读超时/正常关闭）。
	// 2026-12 实测事故就卡在这里：用户设备实际一直在线、两侧都没重启，
	// 却没有任何证据能解释「为什么判了离线」，只能靠反推。
	exitReason := "unknown"
	defer func() {
		// 🚨 只在**真正注销了当前连接**时记这条：被新连接顶替的旧连接 Unregister
		// 会返回 false（hub 有 cur != c 保护），若也记日志，重连风暴会刷出一堆
		// 误导性的「判定离线」，反而掩盖真问题。
		if g.hub.Unregister(c) {
			g.log.Warn("设备连接已注销，判定离线",
				"device_id", c.DeviceID(),
				"reason", exitReason,
				"remote", c.RemoteAddr(),
				"connected_for", time.Since(connectedAt).Round(time.Millisecond).String())
		} else {
			g.log.Info("旧连接已注销（当前连接已由新连接接管）",
				"device_id", c.DeviceID(), "reason", exitReason)
		}
	}()

	// 握手确认：下发心跳节奏与协议版本，端侧据此驱动 ping
	c.Send(MustEnvelope(MsgWelcome, "", WelcomePayload{
		DeviceID:        c.DeviceID(),
		ServerTime:      g.now().UnixMilli(),
		ProtocolVersion: CurrentProtocolVersion,
		HeartbeatS:      int(g.heartbeat.Seconds()),
		OfflineAfterS:   int(g.offlineAfter.Seconds()),
		Pending:         g.pending(c.DeviceID()),
	}))

	// 读循环阻塞直到连接关闭
	exitReason = g.readLoop(c)
}

// 读循环退出原因（写进日志的 reason 字段，便于直接定案）。
const (
	exitReasonNormalClose  = "normal_close"     // 对端正常关闭 / ctx 取消
	exitReasonPolicy       = "policy_violation" // 策略关闭
	exitReasonReadTimeout  = "read_timeout"     // 读超时：offlineAfter+heartbeat 内无任何帧
	exitReasonReadError    = "read_error"       // 底层读错误（网络断开 / 端侧进程退出）
	exitReasonCtxDone      = "ctx_done"         // 连接 ctx 已取消（服务端关闭）
	exitReasonFatalFrame   = "fatal_frame"      // 收到 fatal 帧后主动断开
	exitReasonServerClosed = "server_closing"   // 服务端正在关闭
)

// readLoop 单协程独占读取（coder/websocket 要求同一连接只有一个读协程）。
//
// 返回值为**退出原因**（见 exitReason* 常量），由 serve 记入离线日志。
func (g *Gateway) readLoop(c *Conn) string {
	ctx := c.ctx
	for {
		select {
		case <-ctx.Done():
			return exitReasonCtxDone
		default:
		}

		readTimeout := g.offlineAfter + g.heartbeat
		readCtx, cancel := context.WithTimeout(ctx, readTimeout)
		typ, data, err := c.ws.Read(readCtx)
		cancel()
		if err != nil {
			status := websocket.CloseStatus(err)
			switch {
			case errors.Is(err, context.Canceled), status == websocket.StatusNormalClosure,
				status == websocket.StatusGoingAway:
				g.log.Info("设备长连接正常关闭", "device_id", c.DeviceID())
				return exitReasonNormalClose
			case status == websocket.StatusPolicyViolation:
				g.log.Warn("设备长连接被策略关闭", "device_id", c.DeviceID(), "code", int(status))
				return exitReasonPolicy
			case errors.Is(err, context.DeadlineExceeded):
				// 读超时：在 offlineAfter+heartbeat 窗口内一帧都没收到。
				// 与 Sweep 的「心跳超时」区分：那是巡检主动判的，这是读阻塞到期。
				g.log.Warn("设备长连接读超时（窗口内无任何帧）",
					"device_id", c.DeviceID(), "window", readTimeout.String())
				return exitReasonReadTimeout
			default:
				// 非正常断连属故障，必须 Warn（原为 Info，会被 WARN 级别配置整段过滤）。
				g.log.Warn("设备长连接中断", "device_id", c.DeviceID(), "err", err)
				return exitReasonReadError
			}
		}
		if typ != websocket.MessageText {
			g.log.Debug("忽略非文本帧", "device_id", c.DeviceID(), "type", typ)
			continue
		}

		c.touch()

		var env Envelope
		if uErr := json.Unmarshal(data, &env); uErr != nil {
			c.Send(MustEnvelope(MsgError, "", ErrorPayload{
				Code:    FrameCodeBadFrame,
				Message: "帧不是合法 JSON",
			}))
			continue
		}
		if vErr := env.Validate(); vErr != nil {
			c.Send(MustEnvelope(MsgError, env.ID, ErrorPayload{
				Code:    FrameCodeBadFrame,
				Message: vErr.Error(),
			}))
			continue
		}

		fatal, hErr := g.handleFrame(c, env)
		if hErr != nil {
			ae := apperr.From(hErr)
			c.Send(MustEnvelope(MsgError, env.ID, ErrorPayload{
				Code:    string(ae.Code),
				Message: ae.Message,
				Fatal:   fatal,
			}))
		}
		if fatal {
			return exitReasonFatalFrame
		}
	}
}

// handleFrame 分发单个上行帧；返回 fatal 表示随后关闭连接。
func (g *Gateway) handleFrame(c *Conn, env Envelope) (fatal bool, err error) {
	// 帧级版本协商：每帧都可携带 v，不兼容立即终止（宽进严出）
	if vErr := CompatibleVersion(env.V); vErr != nil {
		return true, vErr
	}

	switch env.Type {
	case MsgPing:
		var p PingPayload
		if dErr := env.Decode(&p); dErr != nil {
			return false, dErr
		}
		if vErr := CompatibleVersion(p.ProtocolVersion); vErr != nil {
			return true, vErr
		}
		g.hub.Beat(c.DeviceID(), p.Load, p.CapabilitiesHash, p.ProtocolVersion)
		// 🚨 pong 发送失败必须可见（2026-12 补强）：
		//
		// 原实现丢弃 `c.Send` 的返回值。后果：pong 发不出去时服务端毫无感知，
		// 而端侧在 `read_timeout`（offline_after+interval，默认 60s）内收不到任何帧，
		// 会**主动断开并重连**——服务端日志里表现为「周期性 EOF」，却查不出原因
		// （2026-12 实测：设备每约 60 秒断连一次，端侧零日志）。
		//
		// 只记日志、不改变容错行为：读取循环继续，由读超时/断连自然收敛。
		if sErr := c.Send(MustEnvelope(MsgPong, env.ID, PongPayload{
			ServerTime:      g.now().UnixMilli(),
			Pending:         g.pending(c.DeviceID()),
			ProtocolVersion: CurrentProtocolVersion,
		})); sErr != nil {
			g.log.Warn("pong 发送失败（端侧将因收不到帧而超时重连）",
				"device_id", c.DeviceID(), "req_id", env.ID, "err", sErr)
		}
		return false, nil

	case MsgHello:
		var h HelloPayload
		if dErr := env.Decode(&h); dErr != nil {
			return false, dErr
		}
		if vErr := CompatibleVersion(h.ProtocolVersion); vErr != nil {
			return true, vErr
		}
		// 落库：心跳字段 + 端侧 hello 携带的**全量**已装清单（P0 投影修复）。
		// 之前这里只取 CapabilitiesHash、整份丢弃 Capabilities，导致运行期安装变化
		// 无法经握手同步到服务端投影。清单落库走 Hub 的 OnCapabilities 回调 → service
		// 的 Capabilities().Replace（全量覆盖，与投影语义一致）。
		g.hub.BeatWithCaps(c.DeviceID(), nil, h.CapabilitiesHash, h.ProtocolVersion, h.Capabilities)
		c.Send(MustEnvelope(MsgWelcome, env.ID, WelcomePayload{
			DeviceID:        c.DeviceID(),
			ServerTime:      g.now().UnixMilli(),
			ProtocolVersion: CurrentProtocolVersion,
			HeartbeatS:      int(g.heartbeat.Seconds()),
			OfflineAfterS:   int(g.offlineAfter.Seconds()),
			Pending:         g.pending(c.DeviceID()),
		}))
		return false, nil

	case MsgPong, MsgWelcome:
		// 端侧不应发送这两个方向相反的帧，但容忍（不视为错误，避免老端被踢）
		return false, nil

	case MsgTaskProgress, MsgTaskResult:
		if g.handler == nil {
			return false, apperr.New(apperr.CodeToolUnavailable, "服务端未启用端侧任务执行")
		}
		return g.handler(context.Background(), c, env)

	case MsgTaskDispatch, MsgLeaseRevoked:
		// 服→端方向的帧被端侧上行发送 → 协议误用
		return false, apperr.New(apperr.CodeInternal, "该帧类型不应由端侧发送")

	case MsgFsListResult:
		// 目录列举应答：按 req_id 配对投递给等待者。
		//
		// 无等待者是**正常**情况（请求已 3s 超时被清理，端侧迟到应答）——
		// 用户快速翻目录时这会频繁发生，绝不能记 warn 刷日志。
		var res FsListResultPayload
		if dErr := env.Decode(&res); dErr != nil {
			return false, dErr
		}
		if g.pathQuery != nil {
			g.pathQuery.Deliver(env.ID, res)
		}
		return false, nil

	case MsgFsList:
		// 服→端方向的帧被端侧上行发送 → 协议误用
		return false, apperr.New(apperr.CodeInternal, "该帧类型不应由端侧发送")

	case MsgWorkspaceInvokeResult:
		// 能力原语应答：按 req_id 配对投递给等待者（与 fs.list.result 同构）。
		//
		// 无等待者是**正常**情况（请求已超时被清理，端侧迟到应答）——
		// 一次工具调用可能连发多个原语，超时后的迟到应答不该刷日志。
		var res WorkspaceInvokeResultPayload
		if dErr := env.Decode(&res); dErr != nil {
			return false, dErr
		}
		if g.workspaceProxy != nil {
			g.workspaceProxy.Deliver(env.ID, res)
		}
		return false, nil

	case MsgWorkspaceInvoke:
		// 服→端方向的帧被端侧上行发送 → 协议误用
		return false, apperr.New(apperr.CodeInternal, "该帧类型不应由端侧发送")

	case MsgBrowserStream:
		// 端→服：浏览器会话事件流（**单向、无应答**）。
		//
		// 与上面所有 result 帧的区别：它没有请求方，因此不查等待者、不配对 req_id。
		// 直接交给 relay 按 session_id 路由到对应会话的 Hub。
		//
		// 注意：这里**绝不能**因为 relay 未装配就返回错误 —— 老服务端配置可能没有
		// 浏览器会话能力，而端侧（新版本）仍会推流；返回错误会触发端侧断连重连风暴。
		var sp BrowserStreamPayload
		if dErr := env.Decode(&sp); dErr != nil {
			// 单帧畸形：丢弃并继续（流式帧不值得因为一条坏帧断整条连接）。
			g.log.Warn("浏览器流帧解析失败（已丢弃该帧）",
				"device_id", c.DeviceID(), "err", dErr)
			return false, nil
		}
		if g.browserRelay != nil {
			g.browserRelay.DeliverStream(c.DeviceID(), sp)
		}
		return false, nil

	case MsgBrowserSessionResult:
		// 端→服：会话控制结果（req_id 配对投递）。
		//
		// 无等待者是**正常**情况（请求已超时被清理，端侧迟到应答）——
		// 与 fs.list.result / workspace.invoke.result 同口径，不记 warn。
		var res BrowserSessionResultPayload
		if dErr := env.Decode(&res); dErr != nil {
			return false, dErr
		}
		if g.browserRelay != nil {
			g.browserRelay.DeliverSessionResult(env.ID, res)
		}
		return false, nil

	case MsgBrowserInputResult:
		// 端→服：输入注入结果（req_id 配对投递）。
		var res BrowserInputResultPayload
		if dErr := env.Decode(&res); dErr != nil {
			return false, dErr
		}
		if g.browserRelay != nil {
			g.browserRelay.DeliverInputResult(env.ID, res)
		}
		return false, nil

	case MsgBrowserSession, MsgBrowserInput:
		// 服→端方向的帧被端侧上行发送 → 协议误用
		return false, apperr.New(apperr.CodeInternal, "该帧类型不应由端侧发送")

	case MsgError:
		// 端侧回报错误帧（无法产出业务应答时的通用拒绝通道）。
		//
		// 🚨 这里**必须**唤醒等待者，只打日志是不够的：
		//    非任务帧（fs.list / workspace.invoke）的请求-应答是「服务端发帧 → 阻塞等
		//    通道」的形态，通道只由对应的 *.result 帧投递。若 Error 帧只记日志，
		//    等待者会一直阻塞到超时（fs.list 3 秒 / workspace.invoke 10 秒），
		//    然后对外报「设备超时」——把「端侧毫秒级明确拒绝」谎报成「设备慢」，
		//    三种本质不同的故障（未实现能力 / 帧不合法 / 真挂死）被压成同一句文案，
		//    用户只会反复重试一个必然失败的请求（2026-12 实测：
		//    todo 写入报 fs.host_timeout，真实原因是端侧未装配能力）。
		//
		//    这与 harness_desktop `supervisor.rs` 的历史事故**同源而方向相反**：
		//    端侧那次是「收到非预期帧后不唤醒本地等待者，进程空转僵死」，
		//    本次是「收到 Error 帧后不唤醒服务端等待者，任务空等超时」。
		//    教训一致：**任何终结帧都必须有对应的唤醒动作**，否则超时掩盖真相。
		//
		// 配对依据：env.ID 是端侧逐字回显的 req_id（端侧 spawn_reply 用 &env.id
		// 构造信封，error_envelope 同样回显），因此能可靠配对。端侧主动上报的
		// 无主 Error 帧（ID 为空或与在途请求无关）会命中「无等待者」分支并静默。
		var ep ErrorPayload
		_ = env.Decode(&ep)
		g.log.Warn("端侧回报错误帧",
			"device_id", c.DeviceID(), "req_id", env.ID,
			"code", ep.Code, "msg", ep.Message)
		// 两个等待者池都试一次：Error 帧不带业务类型，服务端只能按 req_id 反查。
		// 先后顺序无关（req_id 全局唯一），命中者返回 true；两者都可能未装配（nil）。
		if g.pathQuery != nil {
			g.pathQuery.DeliverError(env.ID, ep.Code, ep.Message)
		}
		if g.workspaceProxy != nil {
			g.workspaceProxy.DeliverError(env.ID, ep.Code, ep.Message)
		}
		if g.browserRelay != nil {
			// 浏览器会话的两个等待者池都要唤醒（同 reqID 全局唯一，只会命中其一）。
			// 漏掉这一步会让「端侧毫秒级明确拒绝」被谎报成「端侧超时 15 秒」，
			// 与本函数头注释描述的事故完全同型。
			g.browserRelay.DeliverSessionResult(env.ID, BrowserSessionResultPayload{
				OK:    false,
				Error: nonEmpty(ep.Message, ep.Code),
			})
			g.browserRelay.DeliverInputResult(env.ID, BrowserInputResultPayload{
				OK:    false,
				Error: nonEmpty(ep.Message, ep.Code),
			})
		}
		return ep.Fatal, nil
	}

	// 未知类型（Validate 已拦，这里兜底前向兼容）
	return false, nil
}

// pending 待派发任务数。
func (g *Gateway) pending(deviceID string) int {
	if g.pendingCount == nil {
		return 0
	}
	return g.pendingCount(deviceID)
}

// ============ Conn：单连接抽象（实现 Connection + 串行写） ============

// Conn 已升级的 WS 连接。
//
// 并发约定：**所有写操作经 Send 串行化**（writeMu），读只由网关读循环发起。
type Conn struct {
	ws        *websocket.Conn
	device    *model.Device
	remote    string
	createdAt time.Time

	ctx    context.Context
	cancel context.CancelFunc

	writeMu  sync.Mutex
	lastSeen atomic.Int64 // ms 时间戳
	closed   atomic.Bool
}

// newConn 构造连接（ctx 从 background 派生，与 http.Request ctx 解耦：
// coder/websocket Accept 后 request ctx 不可再依赖）。
func newConn(ws *websocket.Conn, dev *model.Device, g *Gateway, remote string) *Conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Conn{
		ws:        ws,
		device:    dev,
		remote:    remote,
		createdAt: time.Now(),
		ctx:       ctx,
		cancel:    cancel,
	}
	c.touch()
	_ = g
	return c
}

// DeviceID 所属设备 ID。
func (c *Conn) DeviceID() string { return c.device.ID }

// Device 所属设备快照（升级时鉴权结果）。
func (c *Conn) Device() *model.Device { return c.device }

// RemoteAddr 端侧地址。
func (c *Conn) RemoteAddr() string { return c.remote }

// LastSeen 最近一次收到端侧帧的时间。
func (c *Conn) LastSeen() time.Time { return time.UnixMilli(c.lastSeen.Load()) }

// Closed 是否已关闭。
func (c *Conn) Closed() bool { return c.closed.Load() }

// touch 刷新最后活跃时间。
func (c *Conn) touch() { c.lastSeen.Store(time.Now().UnixMilli()) }

// Send 线程安全写出一个信封（写超时 + 已关闭短路）。
func (c *Conn) Send(env Envelope) error {
	if c.closed.Load() {
		return errConnClosed
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return errConnClosed
	}
	ctx, cancel := context.WithTimeout(c.ctx, wsWriteTimeout)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, raw)
}

// SendJSON 便捷方法：以 MustEnvelope 语义发送指定类型帧。
func (c *Conn) SendJSON(t MessageType, id string, payload any) error {
	return c.Send(MustEnvelope(t, id, payload))
}

// CloseWith 以指定错误码关闭连接（幂等；不阻塞读循环清理）。
//
// 顺序铁律：**先发错误帧 → 再 cancel → 最后关闭握手**。
// 若先 cancel，coder/websocket 会因读被取消而把连接标记为已失败，导致后续写直接报错，
// 端侧就收不到 device.replaced / device.revoked 这类关键原因码。
func (c *Conn) CloseWith(code, reason string) {
	if !c.closed.CompareAndSwap(false, true) {
		return
	}

	// ① 尽力发一帧错误说明（端侧据此决定是否重连）
	if code != "" && code != FrameCodeServerClosing {
		_ = c.sendBestEffort(MsgError, ErrorPayload{Code: code, Message: reason, Fatal: true})
	}

	// ② 取消连接上下文，通知读循环退出
	c.cancel()

	// ③ 关闭握手（coder/websocket 内部 5s 上限）
	status := websocket.StatusNormalClosure
	if code != "" && code != FrameCodeServerClosing {
		status = websocket.StatusPolicyViolation
	}
	_ = c.ws.Close(status, truncateReason(reason))
}

// sendBestEffort 用独立 ctx 写一帧（CloseWith 内部使用，无 closed 短路）。
func (c *Conn) sendBestEffort(t MessageType, payload any) error {
	raw, err := json.Marshal(MustEnvelope(t, "", payload))
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), wsWriteTimeout)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, raw)
}

var errConnClosed = errors.New("device: 连接已关闭")

// writeGatewayError 把 apperr 写成 JSON 错误响应（升级前，仍是普通 HTTP 语义）。
func writeGatewayError(w http.ResponseWriter, err error) {
	ae := apperr.From(err)
	if ae == nil {
		ae = apperr.New(apperr.CodeInternal, "服务内部错误")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(ae.Status())
	_ = json.NewEncoder(w).Encode(ae.Body())
}

// truncateReason WS 关闭原因上限 123 字节（RFC 6455），超出会握手失败。
func truncateReason(s string) string {
	const maxLen = 120
	if len(s) <= maxLen {
		return s
	}
	// 按 rune 边界截断，避免切碎 UTF-8
	b := []byte(s)[:maxLen]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}
