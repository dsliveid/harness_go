package api

// 项目归属工作空间的 HTTP 契约验收（0016）。
//
// 缺陷背景（2026-12）：桌面端建的项目在桌面端显示正常，浏览器 web 端却全部显示为
// 「服务端项目」。根因是 POST /api/v1/projects 入参没有 workspace_id ——
// 归属只活在前端 localStorage，换个浏览器就蒸发。
//
// 本文件固定住 HTTP 契约，防止后续演进把字段又摘掉：
//  1. 带 workspace_id 创建 → 201 回包 + GET 列表都带该值；
//  2. 不带 workspace_id → 回落 ws-server（旧客户端兼容）；
//  3. 指向不存在空间 → 400，绝不静默降级；
//  4. PATCH 能迁移归属（存量数据自愈通道）。

import (
	"net/http"
	"testing"
)

// createWorkspaceForTest 通过 HTTP 建一个无设备归属的空间（device_id 留空即跳过配对校验）。
func createWorkspaceForTest(t *testing.T, baseURL, token, name string) string {
	t.Helper()
	var ws struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, baseURL+"/api/v1/workspaces", token,
		map[string]any{"name": name, "kind": "browser", "root_path": "/srv/proj"},
		http.StatusCreated, &ws)
	if ws.ID == "" {
		t.Fatal("创建工作空间返回空 id")
	}
	return ws.ID
}

func TestProjectWorkspaceIDContract(t *testing.T) {
	srv, token := newTestServer(t)
	wsID := createWorkspaceForTest(t, srv.URL, token, "我的桌面空间")

	// ① 带归属创建：回包必须带 workspace_id
	var created struct {
		ID          string `json:"id"`
		WorkspaceID string `json:"workspace_id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/projects", token,
		map[string]any{"name": "桌面项目", "path": `D:\desk`, "workspace_id": wsID},
		http.StatusCreated, &created)
	if created.WorkspaceID != wsID {
		t.Fatalf("回包 workspace_id 应为 %q，得到 %q", wsID, created.WorkspaceID)
	}

	// ② 列表读回：浏览器端 GET /projects 必须能看到同一个归属（跨端一致的核心）
	var list struct {
		Items []struct {
			ID          string `json:"id"`
			WorkspaceID string `json:"workspace_id"`
		} `json:"items"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/projects", token, nil, http.StatusOK, &list)
	found := false
	for _, it := range list.Items {
		if it.ID == created.ID {
			found = true
			if it.WorkspaceID != wsID {
				t.Fatalf("列表里 workspace_id 应为 %q，得到 %q（归属没落库，换端必丢）", wsID, it.WorkspaceID)
			}
		}
	}
	if !found {
		t.Fatalf("列表里找不到刚创建的项目 %s", created.ID)
	}

	// ③ 不带归属 → 回落 ws-server（旧客户端行为不变）
	var def struct {
		ID          string `json:"id"`
		WorkspaceID string `json:"workspace_id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/projects", token,
		map[string]any{"name": "旧客户端项目", "path": `D:\old`},
		http.StatusCreated, &def)
	if def.WorkspaceID != "ws-server" {
		t.Fatalf("缺省归属应回落 ws-server，得到 %q", def.WorkspaceID)
	}

	// ④ 指向不存在空间 → 400，绝不静默降级
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/projects", token,
		map[string]any{"name": "悬空项目", "path": `D:\dangling`, "workspace_id": "ws-not-exist"},
		http.StatusBadRequest, nil)

	// ⑤ PATCH 迁移归属：把缺省项目迁到真实空间（存量数据自愈通道）
	doJSON(t, http.MethodPatch, srv.URL+"/api/v1/projects/"+def.ID, token,
		map[string]any{"workspace_id": wsID}, http.StatusNoContent, nil)
	var moved struct {
		WorkspaceID string `json:"workspace_id"`
	}
	doJSON(t, http.MethodGet, srv.URL+"/api/v1/projects/"+def.ID, token, nil, http.StatusOK, &moved)
	if moved.WorkspaceID != wsID {
		t.Fatalf("PATCH 迁移后归属应为 %q，得到 %q", wsID, moved.WorkspaceID)
	}
}
