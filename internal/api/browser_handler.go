// 浏览器调试会话的 HTTP 接口（多端可见的传输层）。
//
// # 端点设计
//
//	GET    /api/v1/browser/sessions               列出会话（面板左侧会话列表）
//	POST   /api/v1/browser/sessions               创建会话（拉起宿主浏览器）
//	GET    /api/v1/browser/sessions/{sid}         单个会话详情
//	DELETE /api/v1/browser/sessions/{sid}         关闭会话（释放 Chromium 进程）
//	GET    /api/v1/browser/sessions/{sid}/stream  SSE 事件流（帧 + console + network + journal）
//	POST   /api/v1/browser/sessions/{sid}/input   注入输入（移动端被服务端强制拒绝）
//	GET    /api/v1/browser/sessions/{sid}/snapshot 即时调试快照（分页按需拉）
//
// # 为什么下行用 SSE、上行用 POST（而不是 WebSocket）
//
// 服务端已有 internal/events + web/src/lib/sessionEvents.ts 的 SSE 全套底座与测试，
// 复用它的成本远低于重新设计一条带鉴权、连接治理的 WS 通道。
// 上行输入对往返延迟不敏感（几十 ms 完全可接受），普通 POST 足够。
//
// # 多端可见的判定口径（readonly 是**服务端强制**）
//
// 请求头 `X-Browser-View: readonly` 表示调用端自报只读（移动端）。
// 判定发生在**服务端**：只读端订阅 SSE 正常，但 POST /input 一律 403。
// 刻意不依赖前端隐藏按钮 —— 隐藏按钮只是 UI 礼貌，不是安全边界。
//
// 为什么用请求头而不是把 kind 写进会话：
// 同一会话要同时被 Web（可接管）与移动端（只读）看到，权限属于**调用端视角**而非会话属性。
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/browser/host"
	"harness-go/internal/browser/session"
	"harness-go/internal/browser/stream"
)

// BrowserSessions 浏览器会话注册中心（nil 时相关端点返回 503）。
//
// 与 DeviceTask / DeviceState 同口径：api 层只依赖"能力"，装配由 cmd 决定，
// 测试可注入假实现。
type BrowserSessions interface {
	Create(ctx context.Context, opts session.Options) (session.Session, error)
	Get(id string) (session.Session, error)
	List(owner string) []session.Session
	Close(ctx context.Context, id string) error
	Host(id, owner string) (host.Host, error)
	Touch(id string)
}

// BrowserStreams 会话流汇聚中心（nil 时 /stream 返回 unavailable）。
//
// 按 sessionID 取 Hub：一个会话一个 Hub，Hub 内多订阅端广播。
// 抽成接口的原因：Registry 与 Hub 的生命周期由 cmd 装配，
// 这里只声明"给我某个会话的 Hub"这一最小能力。
type BrowserStreams interface {
	// Hub 取该会话的事件汇聚中心（会话不存在时返回 error）。
	Hub(sessionID string) (*stream.Hub, error)
}

// browserViewHeader 调用端自报视角（"readonly" = 移动端只可查看）。
const browserViewHeader = "X-Browser-View"

// isReadOnlyCaller 判断调用端是否为只读视角。
//
// 只有显式声明 "readonly" 才降权；未声明/其他值一律按可交互处理（Web 默认）。
// 方向刻意选"显式降权"：若反过来（默认只读），所有旧客户端都会突然不能接管。
func isReadOnlyCaller(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get(browserViewHeader)), "readonly")
}

// browserSessions 列出会话：GET /api/v1/browser/sessions
func (h *handlers) browserSessions(w http.ResponseWriter, r *http.Request) {
	if h.d.BrowserSessions == nil {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "浏览器会话功能未装配"))
		return
	}
	list := h.d.BrowserSessions.List(UserID(r.Context()))
	// 显式标注 readonly：前端据此隐藏接管入口（服务端仍会强制校验，双重保险）。
	writeJSON(w, http.StatusOK, map[string]any{
		"items":    list,
		"readonly": isReadOnlyCaller(r),
	})
}

// createBrowserSession 创建会话：POST /api/v1/browser/sessions
func (h *handlers) createBrowserSession(w http.ResponseWriter, r *http.Request) {
	if h.d.BrowserSessions == nil {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "浏览器会话功能未装配"))
		return
	}
	// 只读端不得创建会话：创建等于"拉起浏览器并可能被接管"，
	// 移动端只可查看已有会话。这里必须拒绝而不是"创建后不给接管"。
	if isReadOnlyCaller(r) {
		writeError(w, r, apperr.New(apperr.CodeForbidden, "只读端（移动端）不可创建浏览器会话"))
		return
	}
	var req struct {
		URL          string `json:"url"`
		HostDeviceID string `json:"host_device_id"`
	}
	if r.ContentLength > 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, r, apperr.Wrap(err, apperr.CodeInvalidArgument, "请求体解析失败"))
			return
		}
	}
	sess, err := h.d.BrowserSessions.Create(r.Context(), session.Options{
		URL:          req.URL,
		HostDeviceID: req.HostDeviceID,
		Owner:        UserID(r.Context()),
	})
	if err != nil {
		writeError(w, r, mapBrowserSessionErr(err))
		return
	}
	writeJSON(w, http.StatusCreated, sess)
}

// getBrowserSession 会话详情：GET /api/v1/browser/sessions/{sid}
func (h *handlers) getBrowserSession(w http.ResponseWriter, r *http.Request) {
	sid, ok := h.browserSessionGuard(w, r)
	if !ok {
		return
	}
	sess, err := h.d.BrowserSessions.Get(sid)
	if err != nil {
		writeError(w, r, mapBrowserSessionErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session":  sess,
		"readonly": isReadOnlyCaller(r),
	})
}

// closeBrowserSession 关闭会话：DELETE /api/v1/browser/sessions/{sid}
func (h *handlers) closeBrowserSession(w http.ResponseWriter, r *http.Request) {
	sid, ok := h.browserSessionGuard(w, r)
	if !ok {
		return
	}
	// 只读端不得关闭会话：关闭会中断其他端的调试。
	if isReadOnlyCaller(r) {
		writeError(w, r, apperr.New(apperr.CodeForbidden, "只读端（移动端）不可关闭浏览器会话"))
		return
	}
	if err := h.d.BrowserSessions.Close(r.Context(), sid); err != nil {
		writeError(w, r, mapBrowserSessionErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"closed": true, "id": sid})
}

// browserStream 会话事件流（SSE）：GET /api/v1/browser/sessions/{sid}/stream
//
// 帧格式：
//
//	event: browser.frame
//	data: {"type":"browser.frame","seq":12,"at":1700000000000,"data":{"data":"<base64 jpeg>","w":1280,"h":800}}
//
//	event: browser.console / browser.network / browser.journal / browser.state
//	data: {...同构...}
//
// 首帧固定是一条 `browser.snapshot`（含最近一帧与最近事件），
// 这样面板重连后立刻有画面，而不是黑屏等下一次变化。
func (h *handlers) browserStream(w http.ResponseWriter, r *http.Request) {
	sid, ok := h.browserSessionGuard(w, r)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		// SSE 必须能逐帧 flush，否则所有事件堆到连接关闭才吐，"实时"彻底失效。
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "当前连接不支持流式推送"))
		return
	}
	hub, err := h.d.BrowserStreams.Hub(sid)
	if err != nil {
		writeError(w, r, mapBrowserSessionErr(err))
		return
	}

	frames, events, done := hub.Subscribe()
	defer hub.Unsubscribe(frames, events, done)

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // 反代禁用缓冲
	w.WriteHeader(http.StatusOK)

	// ① 首帧：补一张最近画面（避免重连黑屏）+ 声明调用端是否为只读。
	if last, has := hub.LatestFrame(); has {
		if err := writeBrowserSSE(w, last); err != nil {
			return
		}
	}
	hello := map[string]any{
		"type":     "browser.snapshot",
		"at":       time.Now().UnixMilli(),
		"readonly": isReadOnlyCaller(r),
		"session":  sid,
	}
	if err := writeBrowserSSEMap(w, "browser.snapshot", hello); err != nil {
		return
	}
	flusher.Flush()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case ev, open := <-frames:
			if !open {
				return
			}
			h.d.BrowserSessions.Touch(sid) // 有订阅者活跃 → 不参与空闲回收
			if err := writeBrowserSSE(w, ev); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-events:
			if !open {
				// 事件队列溢出被 Hub 断开：直接结束，由 EventSource 自动重连
				// 并重拿首帧快照（不静默丢日志，见 stream.Hub 的注释）。
				return
			}
			h.d.BrowserSessions.Touch(sid)
			if err := writeBrowserSSE(w, ev); err != nil {
				return
			}
			flusher.Flush()
		case <-done:
			// Hub 主动关闭（会话结束）。
			return
		case <-ticker.C:
			// SSE 注释行保活（不产生事件，只防中间设备超时断开）。
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// writeBrowserSSE 写一帧浏览器事件。
func writeBrowserSSE(w http.ResponseWriter, ev host.Event) error {
	data, err := json.Marshal(ev)
	if err != nil {
		// 序列化失败必须显式结束本次写入（不能给前端一个空对象，
		// 否则"面板为什么没数据"会变成玄学问题）。
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data)
	return err
}

// writeBrowserSSEMap 写一帧无强类型的事件（首帧 snapshot）。
func writeBrowserSSEMap(w http.ResponseWriter, event string, payload map[string]any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	return err
}

// browserInput 注入输入：POST /api/v1/browser/sessions/{sid}/input
//
// 🔴 只读端（移动端）在此被**服务端强制**拒绝 —— 这是本项目"多端可见但移动端只读"
// 的唯一权威边界。前端隐藏按钮只是礼貌，不是安全。
func (h *handlers) browserInput(w http.ResponseWriter, r *http.Request) {
	sid, ok := h.browserSessionGuard(w, r)
	if !ok {
		return
	}
	if isReadOnlyCaller(r) {
		writeError(w, r, apperr.New(apperr.CodeForbidden, "只读端（移动端）仅可查看，禁止注入输入"))
		return
	}
	var ev host.InputEvent
	if err := decodeJSON(r, &ev); err != nil {
		writeError(w, r, apperr.Wrap(err, apperr.CodeInvalidArgument, "输入参数解析失败"))
		return
	}
	hst, err := h.d.BrowserSessions.Host(sid, UserID(r.Context()))
	if err != nil {
		writeError(w, r, mapBrowserSessionErr(err))
		return
	}
	// 宿主自身也可能是只读的（ReadOnlyHost 装饰器）：此时同样拒绝。
	// 双层防护的理由：API 层判的是"调用端视角"，宿主层判的是"会话能力"，
	// 两者缺一都可能被绕过（例如未来新增 WS 入口只判其中一层）。
	if err := hst.Input(r.Context(), sid, ev); err != nil {
		writeError(w, r, mapBrowserSessionErr(err))
		return
	}
	h.d.BrowserSessions.Touch(sid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// browserSnapshot 即时快照：GET /api/v1/browser/sessions/{sid}/snapshot
func (h *handlers) browserSnapshot(w http.ResponseWriter, r *http.Request) {
	sid, ok := h.browserSessionGuard(w, r)
	if !ok {
		return
	}
	hst, err := h.d.BrowserSessions.Host(sid, UserID(r.Context()))
	if err != nil {
		writeError(w, r, mapBrowserSessionErr(err))
		return
	}
	snap, err := hst.Snapshot(r.Context(), sid)
	if err != nil {
		writeError(w, r, mapBrowserSessionErr(err))
		return
	}
	h.d.BrowserSessions.Touch(sid)
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot": snap,
		"readonly": isReadOnlyCaller(r),
	})
}

// browserSessionGuard 统一前置校验：装配检查 + 取 sid 参数。
func (h *handlers) browserSessionGuard(w http.ResponseWriter, r *http.Request) (string, bool) {
	if h.d.BrowserSessions == nil {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "浏览器会话功能未装配"))
		return "", false
	}
	sid := r.PathValue("sid")
	if sid == "" {
		writeError(w, r, apperr.New(apperr.CodeInvalidArgument, "缺少会话 ID"))
		return "", false
	}
	return sid, true
}

// mapBrowserSessionErr 把会话/宿主层错误映射成 HTTP 语义。
//
// 映射原则（与项目既有口径一致）：
//   - 「不存在」→ 404（但越权也归到这里，见 Registry.Host 的注释）
//   - 「只读」→ 403（移动端强制只读）
//   - 「装配缺失 / 宿主离线」→ 503（部署或环境问题，不是用户操作错误）
//   - 「未接线」→ 501（端侧通道待实现，用户看到"功能未接入"而非"浏览器坏了"）
func mapBrowserSessionErr(err error) error {
	var roErr host.ErrReadOnly
	switch {
	case errors.As(err, &roErr):
		return apperr.New(apperr.CodeForbidden, "%s", roErr.Error())
	case errors.Is(err, session.ErrNotFound):
		return apperr.New(apperr.CodeNotFound, "浏览器会话不存在或已被回收")
	case errors.Is(err, session.ErrNotReady):
		return apperr.New(apperr.CodeConflict, "浏览器会话当前不可用（启动中或已崩溃）")
	case errors.Is(err, session.ErrHostUnavailable):
		return apperr.New(apperr.CodeUnavailable, "%s", err.Error())
	case errors.Is(err, session.ErrDeviceHostMissing):
		return apperr.New(apperr.CodeUnavailable, "%s", err.Error())
	case errors.Is(err, host.ErrDeviceOffline):
		return apperr.New(apperr.CodeUnavailable, "%s", err.Error())
	case errors.Is(err, host.ErrDeviceHostUnimplemented):
		// 端侧通道待接入：归 unavailable（503）。
		// 刻意不新造 501 码 —— apperr 的 HTTP 映射表是稳定契约，
		// 为单一场景新增状态码会让前端错误处理多一条分支而收益极低。
		// 文案本身已明确告知「功能未接入」，用户不会误以为浏览器坏了。
		return apperr.New(apperr.CodeUnavailable, "%s", err.Error())
	case errors.Is(err, session.ErrIllegalTransition):
		return apperr.New(apperr.CodeConflict, "%s", err.Error())
	}
	// 🔴 兜底分支必须把**真实原因**带进消息（2026-12 实测发现的缺陷）：
	//
	// 原实现是 `apperr.Wrap(err, CodeInternal, "浏览器会话操作失败")` —— 用户只看到
	// 这句笼统文案，服务端日志里也只有 status=500，`err` 的原始内容（"CDP 超时"/"会话不存在"
	// /"参数非法"）全部丢失。实测时定位一次 input 500 只能靠读代码逐个分支猜。
	//
	// 带上 %v 之后：UI 与日志都能直接看到根因；仍归 internal（不改变对外错误码契约）。
	return apperr.Wrap(err, apperr.CodeInternal, "浏览器会话操作失败：%v", err)
}
