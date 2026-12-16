package api

// 浏览器会话端点的契约测试。
//
// 重点三条（每条都对应一个历史踩过的坑）：
//  ① 只读端（移动端）**必须**在服务端被拒绝 —— 不能靠前端隐藏按钮；
//  ② SSE 首帧必须补「最近画面」—— 否则重连黑屏；
//  ③ 未装配时返回 503 可读错误，而不是挂起一个永远不来数据的连接。

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"harness-go/internal/browser/host"
	"harness-go/internal/browser/session"
	"harness-go/internal/browser/stream"
)

// ---------- 测试替身 ----------

// stubHost 可交互宿主桩：输入被调用时记数，便于断言"是否真的被拦住"。
type stubHost struct {
	inputCalls int
	inputErr   error
}

func (s *stubHost) Kind() host.Kind                            { return host.KindInteractive }
func (s *stubHost) Start(context.Context, string, string) error { return nil }
func (s *stubHost) Attach(context.Context, string) (<-chan host.Event, error) {
	return nil, nil
}
func (s *stubHost) Input(context.Context, string, host.InputEvent) error {
	s.inputCalls++
	return s.inputErr
}
func (s *stubHost) Snapshot(context.Context, string) (host.Snapshot, error) {
	return host.Snapshot{URL: "https://example.com", Title: "示例"}, nil
}
func (s *stubHost) Close(context.Context, string) error { return nil }

// stubSessions BrowserSessions 的测试替身。
type stubSessions struct {
	sess        session.Session
	createErr   error
	closeErr    error
	hostErr     error
	hst         host.Host
	list        []session.Session
	createCalls int
	closeCalls  int
	touchCalls  int
}

func (s *stubSessions) Create(context.Context, session.Options) (session.Session, error) {
	s.createCalls++
	return s.sess, s.createErr
}
func (s *stubSessions) Get(string) (session.Session, error) {
	if s.createErr != nil {
		return session.Session{}, s.createErr
	}
	return s.sess, nil
}
func (s *stubSessions) List(string) []session.Session { return s.list }
func (s *stubSessions) Close(context.Context, string) error {
	s.closeCalls++
	return s.closeErr
}
func (s *stubSessions) Host(string, string) (host.Host, error) {
	if s.hostErr != nil {
		return nil, s.hostErr
	}
	return s.hst, nil
}
func (s *stubSessions) Touch(string) { s.touchCalls++ }

// stubStreams BrowserStreams 的测试替身。
type stubStreams struct {
	hub *stream.Hub
	err error
}

func (s *stubStreams) Hub(string) (*stream.Hub, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.hub, nil
}

// newBrowserServer 起一个只挂浏览器端点的测试服务器（不走完整 router，
// 鉴权由 router_test 覆盖；本文件关心的是会话/只读/SSE 语义）。
func newBrowserServer(t *testing.T, d Deps) *httptest.Server {
	t.Helper()
	h := &handlers{d: d}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/browser/sessions", h.browserSessions)
	mux.HandleFunc("POST /api/v1/browser/sessions", h.createBrowserSession)
	mux.HandleFunc("GET /api/v1/browser/sessions/{sid}", h.getBrowserSession)
	mux.HandleFunc("DELETE /api/v1/browser/sessions/{sid}", h.closeBrowserSession)
	mux.HandleFunc("GET /api/v1/browser/sessions/{sid}/stream", h.browserStream)
	mux.HandleFunc("POST /api/v1/browser/sessions/{sid}/input", h.browserInput)
	mux.HandleFunc("GET /api/v1/browser/sessions/{sid}/snapshot", h.browserSnapshot)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// ---------- 只读边界（移动端） ----------

// TestBrowserInput_ReadOnlyCallerForbidden 只读端注入输入必须 403，
// 且**绝不能**触达宿主（服务端强制，非 UI 隐藏）。
func TestBrowserInput_ReadOnlyCallerForbidden(t *testing.T) {
	hst := &stubHost{}
	srv := newBrowserServer(t, Deps{
		BrowserSessions: &stubSessions{hst: hst},
		BrowserStreams:  &stubStreams{hub: stream.NewHub(10)},
	})

	body := `{"kind":"click","x":10,"y":20}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/browser/sessions/b_1/input",
		strings.NewReader(body))
	req.Header.Set(browserViewHeader, "readonly")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("只读端应为 403，实际 %d", resp.StatusCode)
	}
	if hst.inputCalls != 0 {
		t.Fatal("只读端输入绝不允许触达宿主（服务端强制边界被绕过）")
	}
}

// TestBrowserInput_InteractiveCallerAllowed 未声明只读的调用端（Web）可注入输入。
func TestBrowserInput_InteractiveCallerAllowed(t *testing.T) {
	hst := &stubHost{}
	srv := newBrowserServer(t, Deps{
		BrowserSessions: &stubSessions{hst: hst},
		BrowserStreams:  &stubStreams{hub: stream.NewHub(10)},
	})

	body := `{"kind":"click","x":10,"y":20}`
	resp, err := http.Post(srv.URL+"/api/v1/browser/sessions/b_1/input",
		"application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("可交互端应 200，实际 %d", resp.StatusCode)
	}
	if hst.inputCalls != 1 {
		t.Fatalf("输入应触达宿主 1 次，实际 %d", hst.inputCalls)
	}
}

// TestBrowserInput_HostReadOnlyPropagates 宿主自身只读时同样 403（双层防护）。
func TestBrowserInput_HostReadOnlyPropagates(t *testing.T) {
	// 用 ReadOnlyHost 包装：模拟"调用端没声明只读，但会话能力只读"的情形。
	ro := host.ReadOnlyHost{Inner: &stubHost{}}
	srv := newBrowserServer(t, Deps{
		BrowserSessions: &stubSessions{hst: ro},
		BrowserStreams:  &stubStreams{hub: stream.NewHub(10)},
	})

	body := `{"kind":"click","x":1,"y":2}`
	resp, err := http.Post(srv.URL+"/api/v1/browser/sessions/b_1/input",
		"application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("宿主只读应映射 403，实际 %d", resp.StatusCode)
	}
}

// TestCreateBrowserSession_ReadOnlyForbidden 只读端不得创建会话。
func TestCreateBrowserSession_ReadOnlyForbidden(t *testing.T) {
	sessions := &stubSessions{}
	srv := newBrowserServer(t, Deps{
		BrowserSessions: sessions,
		BrowserStreams:  &stubStreams{hub: stream.NewHub(10)},
	})

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/browser/sessions",
		strings.NewReader(`{}`))
	req.Header.Set(browserViewHeader, "readonly")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("只读端创建会话应 403，实际 %d", resp.StatusCode)
	}
	if sessions.createCalls != 0 {
		t.Fatal("只读端创建会话不得触达注册中心")
	}
}

// TestCloseBrowserSession_ReadOnlyForbidden 只读端不得关闭会话（会中断其他端调试）。
func TestCloseBrowserSession_ReadOnlyForbidden(t *testing.T) {
	sessions := &stubSessions{}
	srv := newBrowserServer(t, Deps{
		BrowserSessions: sessions,
		BrowserStreams:  &stubStreams{hub: stream.NewHub(10)},
	})

	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/v1/browser/sessions/b_1", nil)
	req.Header.Set(browserViewHeader, "readonly")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("只读端关闭会话应 403，实际 %d", resp.StatusCode)
	}
	if sessions.closeCalls != 0 {
		t.Fatal("只读端关闭会话不得触达注册中心")
	}
}

// TestBrowserSessions_ReadOnlyFlagInList 列表响应必须带 readonly 标记（前端据此隐藏接管）。
func TestBrowserSessions_ReadOnlyFlagInList(t *testing.T) {
	srv := newBrowserServer(t, Deps{
		BrowserSessions: &stubSessions{list: []session.Session{{ID: "b_1"}}},
		BrowserStreams:  &stubStreams{hub: stream.NewHub(10)},
	})

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/browser/sessions", nil)
	req.Header.Set(browserViewHeader, "readonly")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	var out struct {
		Items    []session.Session `json:"items"`
		ReadOnly bool              `json:"readonly"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.ReadOnly {
		t.Fatal("只读端列表响应必须带 readonly=true")
	}
	if len(out.Items) != 1 {
		t.Fatalf("会话列表条数不符: %d", len(out.Items))
	}
}

// ---------- 装配缺失 ----------

// TestBrowserSessions_Unassembled 未装配时返回 503 可读错误（不是空列表冒充"没有会话"）。
func TestBrowserSessions_Unassembled(t *testing.T) {
	srv := newBrowserServer(t, Deps{})
	resp, err := http.Get(srv.URL + "/api/v1/browser/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("未装配应 503，实际 %d", resp.StatusCode)
	}
}

// TestBrowserStream_Unassembled 未装配时 /stream 也必须给出可读错误而非挂起。
func TestBrowserStream_Unassembled(t *testing.T) {
	srv := newBrowserServer(t, Deps{})
	resp, err := http.Get(srv.URL + "/api/v1/browser/sessions/b_1/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("未装配应 503，实际 %d", resp.StatusCode)
	}
}

// ---------- SSE 语义 ----------

// TestBrowserStream_FirstFrameIsSnapshotAndLatestFrame 首帧必须补最近画面 + snapshot 声明。
//
// 这是"重连不黑屏"的保证：面板 EventSource 重连后若没有新帧，
// 服务端要主动补一张最后一次看到的画面。
func TestBrowserStream_FirstFrameIsSnapshotAndLatestFrame(t *testing.T) {
	hub := stream.NewHub(10)
	// 先放一帧进去（模拟"用户在面板关闭期间浏览器已经渲染过"）。
	hub.Publish(host.Event{Type: host.EventFrame, Data: map[string]any{"data": "BASE64", "w": 1280, "h": 800}})

	srv := newBrowserServer(t, Deps{
		BrowserSessions: &stubSessions{hst: &stubHost{}},
		BrowserStreams:  &stubStreams{hub: hub},
	})

	br, cancel := openBrowserSSE(t, srv.URL+"/api/v1/browser/sessions/b_1/stream")
	defer cancel()

	frames := readFrames(t, br, 2, 3*time.Second)
	if frames[0].Event != string(host.EventFrame) {
		t.Fatalf("首帧应为最近画面（%s），实际 %q", host.EventFrame, frames[0].Event)
	}
	if !strings.Contains(frames[0].Data, "BASE64") {
		t.Fatalf("首帧应携带最近一帧内容，实际 %q", frames[0].Data)
	}
	if frames[1].Event != "browser.snapshot" {
		t.Fatalf("第二帧应为 browser.snapshot 声明，实际 %q", frames[1].Event)
	}
}

// TestBrowserStream_ReadOnlyDeclaredInSnapshot 首帧 snapshot 必须声明 readonly，
// 移动端据此隐藏接管入口（服务端仍会强制校验）。
func TestBrowserStream_ReadOnlyDeclaredInSnapshot(t *testing.T) {
	srv := newBrowserServer(t, Deps{
		BrowserSessions: &stubSessions{hst: &stubHost{}},
		BrowserStreams:  &stubStreams{hub: stream.NewHub(10)},
	})

	br, cancel := openBrowserSSEWithHeader(t, srv.URL+"/api/v1/browser/sessions/b_1/stream", "readonly")
	defer cancel()

	frames := readFrames(t, br, 1, 3*time.Second)
	var payload struct {
		ReadOnly bool `json:"readonly"`
	}
	if err := json.Unmarshal([]byte(frames[0].Data), &payload); err != nil {
		t.Fatalf("首帧解析失败: %v（原始 %q）", err, frames[0].Data)
	}
	if !payload.ReadOnly {
		t.Fatal("只读端首帧 snapshot 必须声明 readonly=true")
	}
}

// TestBrowserStream_DeliversEvents 发布的事件必须被 SSE 推给订阅端（多端可见的底座）。
func TestBrowserStream_DeliversEvents(t *testing.T) {
	hub := stream.NewHub(10)
	srv := newBrowserServer(t, Deps{
		BrowserSessions: &stubSessions{hst: &stubHost{}},
		BrowserStreams:  &stubStreams{hub: hub},
	})

	br, cancel := openBrowserSSE(t, srv.URL+"/api/v1/browser/sessions/b_1/stream")
	defer cancel()

	// 先吃掉首帧 snapshot（无最近画面时只有它一帧）。
	_ = readFrames(t, br, 1, 3*time.Second)

	hub.Publish(host.Event{Type: host.EventJournal, Data: map[string]any{"action": "click"}})
	frames := readFrames(t, br, 1, 3*time.Second)
	if frames[0].Event != string(host.EventJournal) {
		t.Fatalf("应收到 journal 事件，实际 %q", frames[0].Event)
	}
}

// openBrowserSSE 建立 SSE 连接（无额外请求头）。
func openBrowserSSE(t *testing.T, url string) (*bufio.Reader, context.CancelFunc) {
	t.Helper()
	return openBrowserSSEWithHeader(t, url, "")
}

// openBrowserSSEWithHeader 建立带指定 view 头的 SSE 连接。
func openBrowserSSEWithHeader(t *testing.T, url, view string) (*bufio.Reader, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		t.Fatalf("构造请求失败：%v", err)
	}
	if view != "" {
		req.Header.Set(browserViewHeader, view)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("建立 SSE 连接失败：%v", err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("SSE 应返回 200，得到 %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		cancel()
		t.Fatalf("Content-Type 应为 text/event-stream，得到 %q", ct)
	}
	// 连接关闭交给 cancel（cancel 会让服务端 r.Context() 结束）。
	t.Cleanup(func() { _ = resp.Body.Close() })
	return bufio.NewReader(resp.Body), cancel
}

// TestIsReadOnlyCaller_ExplicitOnly 只有显式 "readonly" 才降权（方向不可反）。
//
// 若反过来（默认只读），所有旧客户端都会突然不能接管 —— 这是兼容性红线。
func TestIsReadOnlyCaller_ExplicitOnly(t *testing.T) {
	cases := map[string]bool{
		"":           false,
		"interactive": false,
		"readonly":   true,
		"READONLY":   true,
		" readonly ": true,
		"writer":     false,
	}
	for header, want := range cases {
		req, _ := http.NewRequest(http.MethodGet, "/", nil)
		if header != "" {
			req.Header.Set(browserViewHeader, header)
		}
		if got := isReadOnlyCaller(req); got != want {
			t.Fatalf("header=%q 应判定 readonly=%v，实际 %v", header, want, got)
		}
	}
}
