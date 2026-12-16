package host

// 服务端本地宿主：服务端自己起一个长驻 Chromium，产出画面帧与调试事件。
//
// # 与 plugins/browser 的关系
//
// plugins/browser 是**无状态一次性**执行器（每次调用起浏览器、干完即 Kill）；
// 本文件是**长驻会话**执行器。两者并存不冲突：
//   - 会话未建立时，既有 6 个 browser_* 工具仍走一次性路径（契约零变更）；
//   - 会话建立后，工具复用它（见 plugins/browser/session_bridge.go）。
//
// # 采集三件事（面板三大分页的数据来源）
//
//	① Page.startScreencast → browser.frame（JPEG，最新帧语义）
//	② Runtime.consoleAPICalled + Runtime.exceptionThrown → browser.console
//	③ Network.requestWillBeSent + LoadingFinished/Failed → browser.network
//
// screencast 必须 ack：CDP 在收到 Page.screencastFrameAck 之前**不会**推下一帧。
// 这是最容易踩的坑 —— 不 ack 的表现是"只收到第一帧然后永远静止"。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// sessionState 服务端宿主内部的单会话运行时。
type sessionState struct {
	sessionID string
	cmd       *exec.Cmd
	cdp       *cdpx
	cancel    context.CancelFunc // 停采集 goroutine
	// pumpDone 采集 goroutine 退出信号（Close 时等待，避免泄漏）。
	pumpDone chan struct{}

	// mu 保护下面的可变字段（Input/Snapshot 与采集 goroutine 并发访问）。
	mu      sync.Mutex
	url     string
	title   string
	console []Event
	network []Event
	journal []Event
}

// ServerHost 服务端本地宿主。
//
// 依赖注入 EventSink：宿主**不直接**依赖 stream.Hub（避免 host → stream 循环依赖），
// 只声明"我能把事件交给谁"。装配时传 Hub.Publish 即可。
type ServerHost struct {
	// ExecPath 浏览器可执行文件（空则探测）。
	ExecPath string
	// Sink 事件出口（nil 时事件被丢弃——仅测试/降级用）。
	Sink func(Event)
	// Headless 是否无头（默认 true）。跨端"看到画面"靠 screencast，不需要有头。
	Headless bool
	// Quality/MaxWidth screencast 参数（默认 70 / 1280）。
	Quality  int
	MaxWidth int

	mu       sync.Mutex
	sessions map[string]*sessionState
}

// NewServerHost 构造服务端宿主。
func NewServerHost(execPath string, sink func(Event)) *ServerHost {
	return &ServerHost{
		ExecPath: execPath,
		Sink:     sink,
		Headless: true,
		Quality:  70,
		MaxWidth: 1280,
		sessions: make(map[string]*sessionState),
	}
}

// Kind 服务端宿主可交互。
func (h *ServerHost) Kind() Kind { return KindInteractive }

// Start 拉起浏览器并导航。
func (h *ServerHost) Start(ctx context.Context, sessionID, pageURL string) error {
	if pageURL == "" {
		pageURL = "about:blank"
	}
	h.mu.Lock()
	if _, exists := h.sessions[sessionID]; exists {
		h.mu.Unlock()
		return fmt.Errorf("会话已启动: %s", sessionID) // 幂等保护：绝不共起两个浏览器
	}
	h.mu.Unlock()

	bin := h.ExecPath
	if bin == "" {
		var err error
		bin, err = ProbeExecutable()
		if err != nil {
			return err
		}
	}
	// 与一次性路径一致：--remote-debugging-port=0 由内核选端口并从 stderr 输出 ws URL。
	// 加 --window-size：screencast 输出尺寸跟随视口，默认 800x600 会让面板画面很小。
	args := []string{"--disable-gpu", "--no-first-run", "--remote-debugging-port=0",
		"--window-size=1280,800", "about:blank"}
	if h.Headless {
		args = append([]string{"--headless=new"}, args...)
	}
	cmd := exec.Command(bin, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动浏览器失败: %w", err)
	}

	browserWS, err := readDebugWSURL(stderr, 10*time.Second)
	if err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return err
	}
	port := extractPort(browserWS)
	pageWS, err := createPageTarget(ctx, port, pageURL)
	if err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return err
	}
	c, err := dialCDPx(ctx, pageWS)
	if err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return err
	}

	pumpCtx, cancel := context.WithCancel(context.Background())
	st := &sessionState{
		sessionID: sessionID,
		cmd:       cmd,
		cdp:       c,
		cancel:    cancel,
		pumpDone:  make(chan struct{}),
		url:       pageURL,
	}
	h.mu.Lock()
	h.sessions[sessionID] = st
	h.mu.Unlock()

	// 启采集（Page/Runtime/Network 域使能 + screencast + 事件泵）。
	go h.pump(pumpCtx, st)

	h.emit(Event{Type: EventState, Data: map[string]any{
		"session_id": sessionID, "state": "ready", "url": pageURL,
	}})
	h.journal(sessionID, "navigate", map[string]any{"url": pageURL})
	return nil
}

// pump 事件泵：使能域、启动 screencast、消费 CDP 事件。
func (h *ServerHost) pump(ctx context.Context, st *sessionState) {
	defer close(st.pumpDone)
	// 域使能失败不致命（某些域在旧内核不可用），但 screencast 失败意味着
	// 面板没有画面 —— 必须把原因记进 journal，避免"黑屏且无声"。
	domains := []string{"Page.enable", "Runtime.enable", "Network.enable"}
	for _, d := range domains {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := st.cdp.call(cctx, d, nil)
		cancel()
		if err != nil {
			h.journal(st.sessionID, "domain_unavailable", map[string]any{"domain": d, "error": err.Error()})
		}
	}
	quality := h.Quality
	if quality <= 0 {
		quality = 70
	}
	maxW := h.MaxWidth
	if maxW <= 0 {
		maxW = 1280
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, scErr := st.cdp.call(cctx, "Page.startScreencast", map[string]any{
		"format": "jpeg", "quality": quality, "maxWidth": maxW, "maxHeight": maxW,
		"everyNthFrame": 1,
	})
	cancel()
	if scErr != nil {
		h.journal(st.sessionID, "screencast_failed", map[string]any{"error": scErr.Error()})
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-st.cdp.closed:
			h.journal(st.sessionID, "cdp_closed", nil)
			return
		case ev, ok := <-st.cdp.events:
			if !ok {
				return
			}
			h.handleCDPEvent(ctx, st, ev)
		}
	}
}

// handleCDPEvent 把一条 CDP 事件翻译成对外 Event。
func (h *ServerHost) handleCDPEvent(ctx context.Context, st *sessionState, ev cdpEvent) {
	switch ev.Method {
	case "Page.screencastFrame":
		var p struct {
			Data      string `json:"data"`
			SessionID int64  `json:"sessionId"`
			Metadata  struct {
				W int `json:"deviceWidth"`
				H int `json:"deviceHeight"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(ev.Params, &p); err != nil {
			return
		}
		// 🔴 必须 ack，否则 CDP 不再推下一帧（表现为"画面卡在第一帧"）。
		// 用独立 ctx：ack 属于必须完成的小命令，不该被上层的短超时打断。
		ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_, _ = st.cdp.call(ackCtx, "Page.screencastFrameAck", map[string]any{"sessionId": p.SessionID})
		cancel()
		h.emit(Event{Type: EventFrame, Data: map[string]any{
			"session_id": st.sessionID,
			"format":     "jpeg",
			"data":       p.Data,
			"w":          p.Metadata.W,
			"h":          p.Metadata.H,
		}})
	case "Runtime.consoleAPICalled":
		var p struct {
			Type string `json:"type"`
			Args []struct {
				Value any    `json:"value"`
				Desc  string `json:"description"`
			} `json:"args"`
		}
		if err := json.Unmarshal(ev.Params, &p); err != nil {
			return
		}
		parts := make([]string, 0, len(p.Args))
		for _, a := range p.Args {
			if a.Desc != "" {
				parts = append(parts, a.Desc)
				continue
			}
			if a.Value != nil {
				b, _ := json.Marshal(a.Value)
				parts = append(parts, string(b))
			}
		}
		h.push(st, EventConsole, map[string]any{
			"level": p.Type, "text": strings.Join(parts, " "),
		})
	case "Runtime.exceptionThrown":
		var p struct {
			ExceptionDetails struct {
				Text      string `json:"text"`
				Exception struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if err := json.Unmarshal(ev.Params, &p); err != nil {
			return
		}
		text := p.ExceptionDetails.Exception.Description
		if text == "" {
			text = p.ExceptionDetails.Text
		}
		h.push(st, EventConsole, map[string]any{"level": "error", "text": text})
	case "Network.requestWillBeSent":
		var p struct {
			Request struct {
				URL    string `json:"url"`
				Method string `json:"method"`
			} `json:"request"`
		}
		if err := json.Unmarshal(ev.Params, &p); err != nil {
			return
		}
		h.push(st, EventNetwork, map[string]any{
			"phase": "request", "url": p.Request.URL, "method": p.Request.Method,
		})
	case "Network.loadingFinished", "Network.loadingFailed":
		ok := ev.Method == "Network.loadingFinished"
		var p struct {
			RequestID string `json:"requestId"`
			ErrorText string `json:"errorText"`
		}
		_ = json.Unmarshal(ev.Params, &p)
		h.push(st, EventNetwork, map[string]any{
			"phase": "done", "ok": ok, "request_id": p.RequestID, "error": p.ErrorText,
		})
	case "Page.frameNavigated":
		var p struct {
			Frame struct {
				URL string `json:"url"`
			} `json:"frame"`
		}
		if err := json.Unmarshal(ev.Params, &p); err != nil {
			return
		}
		st.mu.Lock()
		st.url = p.Frame.URL
		st.mu.Unlock()
		h.push(st, EventState, map[string]any{"session_id": st.sessionID, "state": "ready", "url": p.Frame.URL})
	case "Page.loadEventFired":
		// 标题只在加载完成时取一次（每次事件都取会平白增加 CDP 往返）。
		go h.refreshTitle(st)
	}
}

// refreshTitle 尽力采集页面标题（失败静默：标题不是关键数据）。
func (h *ServerHost) refreshTitle(st *sessionState) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := st.cdp.call(ctx, "Runtime.evaluate", map[string]any{
		"expression": "document.title", "returnByValue": true,
	})
	if err != nil {
		return
	}
	var out struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(res, &out) == nil && out.Result.Value != "" {
		st.mu.Lock()
		st.title = out.Result.Value
		st.mu.Unlock()
	}
}

// push 记录事件到会话缓冲并对外发布。
func (h *ServerHost) push(st *sessionState, typ EventType, data map[string]any) {
	data["session_id"] = st.sessionID
	ev := Event{Type: typ, At: time.Now().UnixMilli(), Data: data}
	st.mu.Lock()
	// 缓冲上限 200：面板切分页时能立刻看到"最近发生了什么"，
	// 又不至于让长会话把内存吃光（浏览器可以开一整天）。
	switch typ {
	case EventConsole:
		st.console = appendRing(st.console, ev, 200)
	case EventNetwork:
		st.network = appendRing(st.network, ev, 200)
	case EventJournal:
		st.journal = appendRing(st.journal, ev, 200)
	}
	st.mu.Unlock()
	if h.Sink != nil {
		h.Sink(ev)
	}
}

// journal 记一条动作流水（审计：模型说做过什么，这里必须有记录）。
func (h *ServerHost) journal(sessionID, action string, extra map[string]any) {
	data := map[string]any{"session_id": sessionID, "action": action}
	for k, v := range extra {
		data[k] = v
	}
	ev := Event{Type: EventJournal, At: time.Now().UnixMilli(), Data: data}
	if h.Sink != nil {
		h.Sink(ev)
	}
}

// emit 只发不存（帧、状态）。
func (h *ServerHost) emit(ev Event) {
	if h.Sink != nil {
		h.Sink(ev)
	}
}

// appendRing 有界追加（超限丢最旧）。
func appendRing(list []Event, ev Event, limit int) []Event {
	list = append(list, ev)
	if len(list) > limit {
		list = list[len(list)-limit:]
	}
	return list
}

// Attach 服务端宿主本身就持有会话，Attach 只做存在性校验。
//
// 为什么返回空 channel：事件由 Sink（stream.Hub）统一广播，
// 宿主不重复实现"每个订阅端一条流"的逻辑 —— 那是 Hub 的职责。
// API 层拿到 Host 后并不调用 Attach，而是订阅 Hub。
// 保留该方法是为了接口完整性（设备宿主需要它来做真订阅）。
func (h *ServerHost) Attach(_ context.Context, sessionID string) (<-chan Event, error) {
	h.mu.Lock()
	_, ok := h.sessions[sessionID]
	h.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("会话不存在: %s", sessionID)
	}
	return nil, nil
}

// Input 注入输入。服务端宿主可交互，全部放行。
func (h *ServerHost) Input(ctx context.Context, sessionID string, ev InputEvent) error {
	st, err := h.state(sessionID)
	if err != nil {
		return err
	}
	st.mu.Lock()
	pageURL := st.url
	st.mu.Unlock()
	switch ev.Kind {
	case InputClick:
		// 用 Input.dispatchMouseEvent 发真实鼠标事件（比 JS click() 更接近用户操作，
		// 能触发 mousedown/mouseup 与默认行为；很多前端组件只监听真实鼠标事件）。
		for _, typ := range []string{"mousePressed", "mouseReleased"} {
			if _, err := st.cdp.call(ctx, "Input.dispatchMouseEvent", map[string]any{
				"type": typ, "x": ev.X, "y": ev.Y, "button": "left", "clickCount": 1,
			}); err != nil {
				return err
			}
		}
		h.push(st, EventJournal, map[string]any{"session_id": sessionID, "action": "click",
			"x": ev.X, "y": ev.Y, "url": pageURL})
		// 🔴 必须显式 return nil（2026-12 实测发现的真实缺陷）：
		//
		// 该分支原先没有 return，控制流会**穿过 switch** 落到函数末尾的
		// `return fmt.Errorf("不支持的输入类型...")`。表现极其反直觉：
		// 点击实际已经成功执行（journal 里能看到 click 记录），接口却返回 500
		// 「不支持的输入类型: "click"（期望 "click"...）」—— 文案自相矛盾，
		// 让人以为是枚举值不匹配，实际只是缺一行 return。
		//
		// 诊断时更迷惑：日志里 ev.Kind == InputClick 判定为 true，却仍报不支持。
		return nil
	case InputMove:
		_, err := st.cdp.call(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseMoved", "x": ev.X, "y": ev.Y,
		})
		return err
	case InputKey:
		if ev.Key == "" {
			return errors.New("key 不能为空")
		}
		// rawKeyDown + char + keyUp：Enter/Tab 等需要完整序列才能触发默认行为。
		if _, err := st.cdp.call(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "keyDown", "key": ev.Key, "text": keyText(ev.Key),
		}); err != nil {
			return err
		}
		_, err := st.cdp.call(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "keyUp", "key": ev.Key,
		})
		h.push(st, EventJournal, map[string]any{"session_id": sessionID, "action": "key", "key": ev.Key})
		return err
	case InputType:
		// 优先用 insertText（不依赖 DOM 事件，能写入受控组件）。
		if ev.Text != "" {
			if _, err := st.cdp.call(ctx, "Input.insertText", map[string]any{"text": ev.Text}); err != nil {
				return err
			}
		}
		h.push(st, EventJournal, map[string]any{"session_id": sessionID, "action": "type",
			"text": ev.Text, "selector": ev.Selector})
		return nil
	case InputScroll:
		// 用 JS 滚动而非 Input.dispatchMouseEvent(wheel)：
		// wheel 事件在无头模式下对某些页面不生效（无可滚动容器焦点），
		// JS scrollBy 是确定性更强的选择。
		_, err := st.cdp.call(ctx, "Runtime.evaluate", map[string]any{
			"expression": fmt.Sprintf("window.scrollBy(%f,%f)", ev.DX, ev.DY),
		})
		h.push(st, EventJournal, map[string]any{"session_id": sessionID, "action": "scroll",
			"dx": ev.DX, "dy": ev.DY})
		return err
	}
	// 诊断信息（走事件总线而非 stderr：后台运行 stderr 不可见）。
	// 仅在想不出为什么走到了这里时才会触发 —— 正常情况下上面每个 case 都已 return。
	h.push(st, EventJournal, map[string]any{
		"session_id": sessionID,
		"action":     "input_rejected",
		"kind":       string(ev.Kind),
	})
	return fmt.Errorf("不支持的输入类型: %q（期望 %q/%q/%q/%q/%q）",
		string(ev.Kind), string(InputClick), string(InputType), string(InputKey), string(InputScroll), string(InputMove))
}

// keyText Enter/Tab 等特殊键需要 text 才能触发默认行为；其余返回空。
func keyText(key string) string {
	switch key {
	case "Enter":
		return "\r"
	case "Tab":
		return "\t"
	case "Backspace":
		return "\b"
	}
	return ""
}

// Snapshot 取即时快照。
func (h *ServerHost) Snapshot(ctx context.Context, sessionID string) (Snapshot, error) {
	st, err := h.state(sessionID)
	if err != nil {
		return Snapshot{}, err
	}
	var snap Snapshot
	st.mu.Lock()
	snap.URL = st.url
	snap.Title = st.title
	// 拷贝缓冲（避免把内部切片交给调用方后被并发修改）。
	snap.Console = append([]Event(nil), st.console...)
	snap.Network = append([]Event(nil), st.network...)
	snap.Journal = append([]Event(nil), st.journal...)
	st.mu.Unlock()

	// DOM 文本取一次（失败不致命：面板显示"取不到"好过整页报错）。
	if res, err := st.cdp.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    "document.body ? document.body.innerText : ''",
		"returnByValue": true,
	}); err == nil {
		var out struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		if json.Unmarshal(res, &out) == nil {
			snap.DOM = out.Result.Value
		}
	}
	return snap, nil
}

// state 取会话运行时（不存在则报错）。
func (h *ServerHost) state(sessionID string) (*sessionState, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.sessions[sessionID]
	if !ok {
		return nil, fmt.Errorf("会话不存在: %s", sessionID)
	}
	return st, nil
}

// Close 关闭会话并释放子进程（幂等）。
func (h *ServerHost) Close(ctx context.Context, sessionID string) error {
	h.mu.Lock()
	st, ok := h.sessions[sessionID]
	delete(h.sessions, sessionID)
	h.mu.Unlock()
	if !ok {
		return nil // 幂等
	}
	// 顺序铁律：先停采集再关连接再杀进程。
	// 反过来会出现"采集 goroutine 还在读已关闭的连接"的日志噪音。
	if st.cancel != nil {
		st.cancel()
	}
	select {
	case <-st.pumpDone:
	case <-time.After(3 * time.Second):
		// 采集 goroutine 卡住也不能阻止资源释放（Chromium 进程必须被杀掉）。
	}
	if st.cdp != nil {
		st.cdp.Close()
	}
	if st.cmd != nil && st.cmd.Process != nil {
		_ = st.cmd.Process.Kill()
		_, _ = st.cmd.Process.Wait()
	}
	h.emit(Event{Type: EventState, Data: map[string]any{
		"session_id": sessionID, "state": "closed",
	}})
	return nil
}

// ---------- 浏览器探测与 CDP 引导（与 plugins/browser 同口径，但不 import 它） ----------

// candidates 可执行文件候选（探测顺序）。
var candidates = []string{"chrome", "chromium", "msedge", "google-chrome", "chromium-browser"}

// commonPaths 常见安装路径。
var commonPaths = []string{
	`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
	`C:\Program Files\Google\Chrome\Application\chrome.exe`,
	`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
	"/usr/bin/chromium", "/usr/bin/chromium-browser", "/usr/bin/google-chrome",
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
}

// ProbeExecutable 探测本机可用的 Chromium 系浏览器。
//
// 刻意复制 plugins/browser 的探测逻辑而不 import：两者属于不同生命周期模型，
// 共享会让"改一个影响另一个"，而探测逻辑极稳定（半年不动一行）。
// 若未来要统一，应抽到独立小包而不是互相 import。
func ProbeExecutable() (string, error) {
	for _, name := range candidates {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	for _, p := range commonPaths {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("未检测到 Chromium 系浏览器（chrome/chromium/msedge）；请安装或配置 browser.executable")
}

// readDebugWSURL 从浏览器 stderr 中读取调试端点 ws URL。
func readDebugWSURL(stderr interface{ Read([]byte) (int, error) }, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	sc := bufio.NewScanner(stderr)
	for sc.Scan() && time.Now().Before(deadline) {
		line := sc.Text()
		if i := strings.Index(line, "ws://"); i >= 0 {
			return strings.TrimSpace(line[i:]), nil
		}
	}
	return "", errors.New("读取调试端口失败（浏览器未输出 ws URL）")
}

// extractPort 从 ws URL 提取端口。
func extractPort(wsURL string) string {
	rest := strings.TrimPrefix(wsURL, "ws://")
	i := strings.Index(rest, "/")
	host := rest
	if i >= 0 {
		host = rest[:i]
	}
	if j := strings.LastIndex(host, ":"); j >= 0 {
		return host[j+1:]
	}
	return "9222"
}

// createPageTarget 经 HTTP /json/new 创建页面 target。
//
// 新版 Chromium 的 /json/new 仅接受 PUT（GET 返回纯文本错误），此处沿用该口径。
func createPageTarget(ctx context.Context, port, pageURL string) (string, error) {
	target := "http://127.0.0.1:" + port + "/json/new?" + url.QueryEscape(pageURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, nil)
	if err != nil {
		return "", err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("创建页面 target 失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("解析 target 失败: %w", err)
	}
	if out.WebSocketDebuggerURL == "" {
		return "", errors.New("target 未返回 webSocketDebuggerUrl")
	}
	return out.WebSocketDebuggerURL, nil
}
