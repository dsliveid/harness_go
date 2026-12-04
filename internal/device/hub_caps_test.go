package device

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"harness-go/internal/model"
)

// 本文件锁定 hello 携带清单落库链路（D-C）：
//
//	gateway.handleFrame(MsgHello) → hub.BeatWithCaps → OnCapabilities 回调 → service 写投影
//
// 之所以单独测 Hub 而非仅测 service：D-C 的真正缺陷点在**网关到 Hub 的这一跳**
// （h.Capabilities 被整份丢弃，只取了 hash）。service 层落库正确也掩盖不了这一跳丢失。

// TestHubBeatWithCapsDeliversCapabilities 携带清单的 Beat 必须把清单交给回调。
func TestHubBeatWithCapsDeliversCapabilities(t *testing.T) {
	var (
		beats int
		got   []model.Capability
		gotID string
	)
	h := NewHub(HubOptions{
		OfflineAfter: time.Minute,
		OnHeartbeat:  func(context.Context, string, int64, json.RawMessage, string, int) { beats++ },
		OnCapabilities: func(_ context.Context, deviceID string, caps []model.Capability) {
			gotID = deviceID
			got = caps
		},
	})
	caps := []model.Capability{
		{Name: "workspace.list", Version: "1.0"},
		{Name: "plugin:tool:read_file", Version: "0.3.0"},
	}
	// 注意：BeatWithCaps 不要求该设备已注册连接（hello 帧可能在 Register 前后到达）
	h.BeatWithCaps("dev-hello", nil, "hash-x", 1, caps)

	if beats != 1 {
		t.Fatalf("心跳回调应被调用 1 次（清单不等于跳过心跳），实际 %d 次", beats)
	}
	if gotID != "dev-hello" {
		t.Fatalf("回调 device_id 不符：%q", gotID)
	}
	if len(got) != 2 || got[1].Name != "plugin:tool:read_file" || got[1].Version != "0.3.0" {
		t.Fatalf("清单必须原样透传给回调（含 Version），实际 %+v", got)
	}
}

// TestHubBeatWithCapsIgnoresEmptyCaps 空清单不得触发投影覆盖。
//
// 协议上 HelloPayload.Capabilities 是 omitempty：端侧**没上报**与**上报空**在 JSON
// 层面无法区分。宁可投影保持旧值，也不能因为一次省略字段的 hello 清空用户已装清单。
func TestHubBeatWithCapsIgnoresEmptyCaps(t *testing.T) {
	called := 0
	h := NewHub(HubOptions{
		OnCapabilities: func(context.Context, string, []model.Capability) { called++ },
	})
	h.BeatWithCaps("dev-hello", nil, "hash", 1, nil)
	if called != 0 {
		t.Fatalf("空清单不应触发投影覆盖，实际调用 %d 次", called)
	}
}

// TestHubBeatWithCapsNilCallbackIsSafe 未接线 OnCapabilities（测试/精简装配）时不得 panic。
func TestHubBeatWithCapsNilCallbackIsSafe(t *testing.T) {
	h := NewHub(HubOptions{})
	h.BeatWithCaps("dev-hello", nil, "hash", 1, []model.Capability{{Name: "plugin:tool:x"}})
}

// TestHubBeatUnchangedForPing 既有 Beat（ping 分支）签名与语义保持不变（向后兼容）。
func TestHubBeatUnchangedForPing(t *testing.T) {
	var beats, caps int
	h := NewHub(HubOptions{
		OnHeartbeat:    func(context.Context, string, int64, json.RawMessage, string, int) { beats++ },
		OnCapabilities: func(context.Context, string, []model.Capability) { caps++ },
	})
	h.Beat("dev-ping", json.RawMessage(`{"cpu":1}`), "hash", 1)
	if beats != 1 {
		t.Fatalf("Beat 应记录心跳 1 次，实际 %d", beats)
	}
	if caps != 0 {
		t.Fatalf("ping 不携带清单，OnCapabilities 不应被调用，实际 %d 次", caps)
	}
}
