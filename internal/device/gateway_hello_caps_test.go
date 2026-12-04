package device

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"harness-go/internal/model"
)

// 本文件补 D-C 的**装配级**断言：真实 WS 连接上发送 hello（带 vendored 清单），
// 清单必须经 gateway.handleFrame(MsgHello) → hub.BeatWithCaps → OnCapabilities 送达。
//
// 为什么不止测 Hub：缺陷原本就在网关这一跳（h.Capabilities 被整份丢弃只取 hash），
// 只有拨号级测试才能证明这条链真的通了。

func TestGatewayHelloDeliversCapabilities(t *testing.T) {
	devices := newChainDeviceStore()
	token, err := NewDeviceToken()
	if err != nil {
		t.Fatalf("生成设备令牌失败: %v", err)
	}
	const deviceID = "dev-hello-1"
	devices.put(&model.Device{ID: deviceID, Name: "桌面端", Kind: model.DeviceKindDesktop}, token)

	var (
		mu         sync.Mutex
		gotCaps    []model.Capability
		gotHelloID string
		beatCount  int
	)
	hub := NewHub(HubOptions{
		OfflineAfter: 45 * time.Second,
		OnHeartbeat: func(context.Context, string, int64, json.RawMessage, string, int) {
			mu.Lock()
			beatCount++
			mu.Unlock()
		},
		OnCapabilities: func(_ context.Context, id string, caps []model.Capability) {
			mu.Lock()
			gotHelloID = id
			gotCaps = caps
			mu.Unlock()
		},
	})
	gw := NewGateway(GatewayOptions{
		Hub:          hub,
		Authenticate: devices.authenticate,
		Heartbeat:    15 * time.Second,
		OfflineAfter: 45 * time.Second,
	})
	srv := httptest.NewServer(http.HandlerFunc(gw.ServeHTTP))
	defer func() {
		srv.Close()
		hub.CloseAll("测试结束")
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, _, dErr := websocket.Dial(ctx, wsURL(srv.URL, token), nil)
	if dErr != nil {
		t.Fatalf("WS 升级失败: %v", dErr)
	}
	defer ws.CloseNow()

	// 首帧 welcome
	if env := readEnvelope(t, ctx, ws); env.Type != MsgWelcome {
		t.Fatalf("首帧应为 welcome，得到 %s", env.Type)
	}

	wantCaps := []model.Capability{
		{Name: "workspace.list", Version: "1.0"},
		{Name: "plugin:tool:read_file", Version: "0.2.0"},
	}
	hello := MustEnvelope(MsgHello, "f-hello-1", HelloPayload{
		Name:             "桌面端",
		CapabilitiesHash: "hash-hello",
		ProtocolVersion:  CurrentProtocolVersion,
		Capabilities:     wantCaps,
	})
	raw, err := json.Marshal(hello)
	if err != nil {
		t.Fatalf("编码 hello 帧失败: %v", err)
	}
	if wErr := ws.Write(ctx, websocket.MessageText, raw); wErr != nil {
		t.Fatalf("发送 hello 帧失败: %v", wErr)
	}

	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(gotCaps) > 0
	})

	mu.Lock()
	defer mu.Unlock()
	if gotHelloID != deviceID {
		t.Fatalf("清单回调的 device_id 不符：%q", gotHelloID)
	}
	if len(gotCaps) != len(wantCaps) {
		t.Fatalf("清单条数不符：got=%+v want=%+v", gotCaps, wantCaps)
	}
	for i := range wantCaps {
		if gotCaps[i].Name != wantCaps[i].Name || gotCaps[i].Version != wantCaps[i].Version {
			t.Fatalf("第 %d 项不符：got=%+v want=%+v", i, gotCaps[i], wantCaps[i])
		}
	}
	if beatCount == 0 {
		t.Fatal("hello 仍必须记录心跳（清单落库不能替代心跳）")
	}
}
