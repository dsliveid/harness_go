package api

import (
	"net/http"
	"testing"
)

// TestWorkspaceReleaseThenRepairClaim 端到端守护「设备解绑自动释放空间归属 → 重新配对时认领原空间」。
//
// 这条链路的每个环节都曾经是缺口（历史行为）：
//   - 解绑只置 revoked_at，空间仍指向旧 device_id → 前端显示「需解绑归属后重新配对」；
//   - 重新配对生成新 device_id，自动建出 ws-<新ID>，原空间既删不掉也绑不回。
//
// HTTP 层断言（不只测 service，确保 handler 的 workspace_id 透传没断）：
//  1. 配对 → 自动建空间，归属指向设备；
//  2. 吊销设备 → 空间 device_id 变空（归属已释放），空间仍存在；
//  3. 签发配对码时带 workspace_id → 响应回带该空间；
//  4. 新设备配对成功 → 原空间归属改为新设备，且没有多出重复空间。
func TestWorkspaceReleaseThenRepairClaim(t *testing.T) {
	srv, token := newTestServer(t)

	// ① 第一轮配对。
	var code1 struct {
		Code string `json:"code"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/devices/pair-codes", token,
		map[string]any{"name": "旧机", "kind": "desktop"}, http.StatusCreated, &code1)

	var paired1 struct {
		DeviceID string `json:"device_id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/devices/pair", "",
		map[string]any{"code": code1.Code, "name": "旧机", "kind": "desktop"}, http.StatusCreated, &paired1)
	if paired1.DeviceID == "" {
		t.Fatal("配对应返回 device_id")
	}
	wsID := "ws-" + paired1.DeviceID

	// 空间必须已归属该设备。
	var wsView struct {
		ID           string `json:"id"`
		DeviceID     string `json:"device_id"`
		DeviceRevoked bool  `json:"device_revoked"`
		Bound        bool   `json:"bound"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/workspaces/"+wsID, token, nil, http.StatusOK, &wsView)
	if wsView.DeviceID != paired1.DeviceID || !wsView.Bound {
		t.Fatalf("配对后空间应绑到设备：%+v", wsView)
	}

	// ② 吊销设备（= 管理端「解除绑定」）：归属必须自动释放。
	doJSON(t, http.MethodDelete, srv.URL+"/api/v1/devices/"+paired1.DeviceID, token, nil, http.StatusNoContent, nil)

	doJSON(t, http.MethodGet, srv.URL+"/api/v1/workspaces/"+wsID, token, nil, http.StatusOK, &wsView)
	if wsView.DeviceID != "" {
		t.Fatalf("设备解绑后空间归属应被自动释放，仍为 %q", wsView.DeviceID)
	}
	if wsView.Bound {
		t.Fatal("归属已释放的空间不应再显示为 bound")
	}

	// ③ 第二轮：签发配对码时显式选择该空间。
	var code2 struct {
		Code        string `json:"code"`
		WorkspaceID string `json:"workspace_id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/devices/pair-codes", token,
		map[string]any{"name": "新机", "kind": "desktop", "workspace_id": wsID}, http.StatusCreated, &code2)
	if code2.WorkspaceID != wsID {
		t.Fatalf("签发响应应回带目标空间 %s，得到 %q", wsID, code2.WorkspaceID)
	}

	// ④ 新设备配对 → 认领原空间（复用而非新建）。
	var paired2 struct {
		DeviceID string `json:"device_id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/devices/pair", "",
		map[string]any{"code": code2.Code, "name": "新机", "kind": "desktop"}, http.StatusCreated, &paired2)
	if paired2.DeviceID == "" || paired2.DeviceID == paired1.DeviceID {
		t.Fatalf("重配对必须是新 device_id（旧 ID 不复用），得到 %q vs %q", paired2.DeviceID, paired1.DeviceID)
	}

	doJSON(t, http.MethodGet, srv.URL+"/api/v1/workspaces/"+wsID, token, nil, http.StatusOK, &wsView)
	if wsView.DeviceID != paired2.DeviceID {
		t.Fatalf("原空间应认领给新设备 %s，得到 %q", paired2.DeviceID, wsView.DeviceID)
	}

	// 且没有为这台新设备另建一个空间（列表里指向该设备的空间必须是同一个）。
	var list struct {
		Items []struct {
			ID       string `json:"id"`
			DeviceID string `json:"device_id"`
		} `json:"items"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/workspaces", token, nil, http.StatusOK, &list)
	var owned []string
	for _, w := range list.Items {
		if w.DeviceID == paired2.DeviceID {
			owned = append(owned, w.ID)
		}
	}
	if len(owned) != 1 || owned[0] != wsID {
		t.Fatalf("认领后新设备名下应恰好只有原空间 %s，实际 %v", wsID, owned)
	}
}

// TestPairCodeRejectsBoundWorkspaceOverHTTP 目标空间已被占用时签发必须 409（不允许抢占）。
//
// HTTP 层再验一次：前端会按「未绑定」筛候选，但前端筛选不是安全边界。
func TestPairCodeRejectsBoundWorkspaceOverHTTP(t *testing.T) {
	srv, token := newTestServer(t)

	var code struct {
		Code string `json:"code"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/devices/pair-codes", token,
		map[string]any{"name": "在役机", "kind": "desktop"}, http.StatusCreated, &code)
	var paired struct {
		DeviceID string `json:"device_id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/devices/pair", "",
		map[string]any{"code": code.Code, "name": "在役机", "kind": "desktop"}, http.StatusCreated, &paired)

	// 指向一台仍有设备的空间 → 409。
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/devices/pair-codes", token,
		map[string]any{"kind": "desktop", "workspace_id": "ws-" + paired.DeviceID},
		http.StatusConflict, nil)
}
