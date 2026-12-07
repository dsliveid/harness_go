package api

// 设备空间创建会话时 project_dir 的校验边界（D3-C / F3.2 + F3.5）。
//
// 核心不变量（三端协同 + 跨机部署的前提，勿回退）：
//  ① 设备空间（workspace_id != ws-server）：服务端**不 stat、不查白名单**——
//     它碰不到设备磁盘，校验只会误拒「用户在设备上选对了路径」的请求；
//  ② 但**形态校验仍生效**：相对路径 / 含 `..` 段 / 含 NUL 字节一律 400，
//     省掉无效的设备往返，也避免畸形值原样落库；
//  ③ 服务端空间（ws-server）与未绑定归属：**行为零变化** —— project_dir
//     仍原样落库（文件系统校验在 execution_root.go 的执行根解析里做，
//     不属于建会话这一步，故此处**不能**出现任何新的拒绝）。
//
// 为什么用 HTTP 层断言而不是直接调 service：本条链路的归属判定跨越
// 「请求体 → service.Create 的 wsID 决议（显式 / 从项目继承 / 缺省 ws-server）」
// 两层，只有端到端才覆盖得到「继承来的设备归属也要走形态校验」这一段。
//
// 为什么 ③ 断言的是「仍然 201 而不是 400」：历史上这里的 project_dir 从来没有
// 做过校验（`resolveFSRoots` 全仓不存在）。有人若为了「统一」而在接口层补一道
// stat/白名单，就会把「白名单未开放 → 静默回落」的既定语义变成建会话失败 ——
// 这正是本测试要挡住的反向回归。

import (
	"context"
	"net/http"
	"testing"

	"harness-go/internal/model"
	"harness-go/internal/store"
)

// seedDeviceWorkspace 直接在库里造一个设备空间（kind=desktop，绑 dev-d3c）。
//
// 绕开 HTTP 是因为 POST /workspaces 带 device_id 时要求设备已配对（不存在即 400），
// 而本测试只关心「设备空间」这个归属事实，与配对流程无关。
func seedDeviceWorkspace(t *testing.T, main *store.MainStore, id, deviceID string) {
	t.Helper()
	ctx := context.Background()
	ws := &model.Workspace{ID: id, Name: id, Kind: model.WorkspaceKindDesktop, DeviceID: deviceID}
	if err := main.Workspaces().Create(ctx, ws); err != nil {
		t.Fatalf("预置设备工作空间失败: %v", err)
	}
}

// sessionResp 创建会话的回包里本测试关心的字段。
type sessionResp struct {
	ID          string `json:"id"`
	ProjectDir  string `json:"project_dir"`
	WorkspaceID string `json:"workspace_id"`
}

// ① 设备空间 + **服务端不存在**的设备侧路径 → 201（证明服务端没有 stat）。
//
// 若哪天有人「顺手」在接口层或 service 层加回 os.Stat，这条会变成 400 而红。
func TestCreateSessionDeviceWorkspaceSkipsStat(t *testing.T) {
	srv, _, main, token := newSessionEventsEnv(t)
	seedDeviceWorkspace(t, main, "ws-dev-d3c", "dev-d3c")

	// 故意选一个服务端必然不存在的路径（Windows 盘符形态，跨平台都不会碰巧存在）。
	const deviceDir = `D:\Users\someone\projects\demo`
	var sess sessionResp
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token, map[string]any{
		"title":        "设备空间会话",
		"workspace_id": "ws-dev-d3c",
		"project_dir":  deviceDir,
	}, http.StatusCreated, &sess)

	if sess.WorkspaceID != "ws-dev-d3c" {
		t.Fatalf("会话归属应为设备空间 ws-dev-d3c，得到 %q", sess.WorkspaceID)
	}
	if sess.ProjectDir != deviceDir {
		t.Fatalf("设备侧路径应**原样**保存（不 clean、不改写），期望 %q，得到 %q", deviceDir, sess.ProjectDir)
	}
}

// ② 设备空间 + 畸形路径 → 400（形态校验生效）。
//
// 分成表驱动：NUL / 相对路径 / `..` 段 / 反向斜杠的穿越段各一条。
func TestCreateSessionDeviceWorkspaceValidatesShape(t *testing.T) {
	srv, _, main, token := newSessionEventsEnv(t)
	seedDeviceWorkspace(t, main, "ws-dev-shape", "dev-shape")

	cases := []struct {
		name string
		dir  string
	}{
		{"相对路径", "projects/demo"},
		{"仅文件名", "demo"},
		{"含 .. 段（POSIX）", "/Users/me/projects/../../etc"},
		{"含 .. 段（Windows 反斜杠）", `C:\work\..\Windows`},
		{"含 NUL 字节", "D:\\work\x00\\evil"},
		{"空盘符相对形态", "C:work\\demo"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token, map[string]any{
				"title":        "畸形路径",
				"workspace_id": "ws-dev-shape",
				"project_dir":  c.dir,
			}, http.StatusBadRequest, nil)
		})
	}

	// 反向：`..foo` 这类**合法文件名**不能被误伤（段级判断，而非字符串包含）。
	const legit = `/home/me/..hidden/demo`
	var ok sessionResp
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token, map[string]any{
		"title":        "含 .. 前缀的合法目录名",
		"workspace_id": "ws-dev-shape",
		"project_dir":  legit,
	}, http.StatusCreated, &ok)
	if ok.ProjectDir != legit {
		t.Fatalf("合法路径应原样保存，期望 %q，得到 %q", legit, ok.ProjectDir)
	}
}

// ③ 设备空间不传 project_dir 也合法（本字段在设备空间不生效，不是必填）。
func TestCreateSessionDeviceWorkspaceAllowsEmptyProjectDir(t *testing.T) {
	srv, _, main, token := newSessionEventsEnv(t)
	seedDeviceWorkspace(t, main, "ws-dev-empty", "dev-empty")

	var sess sessionResp
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token, map[string]any{
		"title":        "设备空间不指定目录",
		"workspace_id": "ws-dev-empty",
	}, http.StatusCreated, &sess)
	if sess.ProjectDir != "" {
		t.Fatalf("未传 project_dir 时应落空串，得到 %q", sess.ProjectDir)
	}
}

// ④ 回归门禁：ws-server 与未绑定归属的行为**零变化**。
//
// 两者都允许任意（甚至相对、甚至不存在的）project_dir 落库：
// 服务端侧的真实校验发生在 execution_root.go 的**工具执行时**，
// 不在建会话时。一旦此条变红，说明有人把校验提前到了建会话路径上。
func TestCreateSessionServerWorkspaceKeepsExistingBehavior(t *testing.T) {
	srv, _, _, token := newSessionEventsEnv(t)

	// ④-1 显式 ws-server + 服务端不存在的绝对路径 → 仍 201（不在建会话时 stat）。
	var srvSess sessionResp
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token, map[string]any{
		"title":        "服务端空间会话",
		"workspace_id": store.BuiltinWorkspaceServerID,
		"project_dir":  "/nonexistent/d3c/server/dir",
	}, http.StatusCreated, &srvSess)
	if srvSess.WorkspaceID != store.BuiltinWorkspaceServerID {
		t.Fatalf("归属应为 %q，得到 %q", store.BuiltinWorkspaceServerID, srvSess.WorkspaceID)
	}
	if srvSess.ProjectDir != "/nonexistent/d3c/server/dir" {
		t.Fatalf("服务端空间路径应原样保存，得到 %q", srvSess.ProjectDir)
	}

	// ④-2 不传 workspace_id（缺省归属 ws-server）+ 相对路径 → 仍 201。
	// 这是最容易被「顺手加校验」破坏的一条：接口层从不校验 project_dir。
	var defSess sessionResp
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token, map[string]any{
		"title":       "缺省归属会话",
		"project_dir": "relative/dir/is/fine/here",
	}, http.StatusCreated, &defSess)
	if defSess.WorkspaceID != store.BuiltinWorkspaceServerID {
		t.Fatalf("缺省归属应回落 ws-server，得到 %q", defSess.WorkspaceID)
	}
	if defSess.ProjectDir != "relative/dir/is/fine/here" {
		t.Fatalf("缺省归属下路径应原样保存，得到 %q", defSess.ProjectDir)
	}
}

// ⑤ 归属来自**项目继承**时，形态校验同样生效（覆盖 wsID 决议的继承分支）。
//
// 这是最容易漏的一条：请求体里没有 workspace_id，看不出是设备空间，
// 若把校验写在 handler（只看请求体）就会整条漏掉。
func TestCreateSessionInheritedDeviceWorkspaceValidatesShape(t *testing.T) {
	srv, _, main, token := newSessionEventsEnv(t)
	seedDeviceWorkspace(t, main, "ws-dev-proj", "dev-proj")

	var proj struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/projects", token, map[string]any{
		"name": "设备侧项目", "path": `D:\proj\demo`, "workspace_id": "ws-dev-proj",
	}, http.StatusCreated, &proj)

	// ① 继承到设备空间 + 畸形路径 → 400
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token, map[string]any{
		"title":       "继承设备归属（畸形）",
		"project_id":  proj.ID,
		"project_dir": `D:\proj\..\..\Windows`,
	}, http.StatusBadRequest, nil)

	// ② 继承到设备空间 + 合法设备路径（服务端不存在）→ 201
	var sess sessionResp
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token, map[string]any{
		"title":       "继承设备归属（合法）",
		"project_id":  proj.ID,
		"project_dir": `D:\proj\demo`,
	}, http.StatusCreated, &sess)
	if sess.WorkspaceID != "ws-dev-proj" {
		t.Fatalf("会话应从项目继承设备空间归属，得到 %q", sess.WorkspaceID)
	}
	if sess.ProjectDir != `D:\proj\demo` {
		t.Fatalf("路径应原样保存，得到 %q", sess.ProjectDir)
	}
}
