package service

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"harness-go/internal/store"
)

// ============ ResolveWorkspaceRoot：语义工作区根（阶段 C，2026-12）============
//
// 本文件锁死「与 ResolveExecutionRoot 语义相反」这件事。任意一条被回退，
// 阶段 C 的缺陷（端侧无默认扫描基准 → 整机盘符递归 → 30s 超时）就会原样复现：
//   ① 设备空间**必须**返回 project_dir（执行根那边恰恰返回空串）；
//   ② 绝不 os.Stat：端侧机器上的路径在服务端当然不存在，stat 就必然判「无根」；
//   ③ 形状不合法（相对 / 含 ..）→ 返回 error，调用方据此不下发该字段。

// ① 设备空间会话 + project_dir 指向服务端根本不存在的路径 → 仍返回该路径。
//
// 这是本方法存在的唯一理由：ResolveExecutionRoot 在此返回 ("", nil)，
// 若这里也返回空串，端侧永远拿不到默认基准，缺陷完全没修。
func TestResolveWorkspaceRootReturnsProjectDirForDeviceWorkspace(t *testing.T) {
	main, ctx, inside, _ := newExecRootEnv(t)
	newDeviceWorkspace(t, main, ctx, "ws-wr-dev-1")
	// 刻意选一个**服务端不存在**的绝对路径：模拟「端侧机器上的目录」。
	deviceSide := filepath.Join(inside, "device-side-only-dir")
	addSessWithWorkspace(t, main, ctx, "s-wr-dev-1", deviceSide, "ws-wr-dev-1")

	r := NewExecutionRootResolver(main, []string{inside}, true, nil)
	got, err := r.ResolveWorkspaceRoot(ctx, "s-wr-dev-1")
	if err != nil {
		t.Fatalf("设备空间不应因服务端 stat 判失败而报错（本方法绝不 os.Stat）: %v", err)
	}
	if filepath.Clean(got) != filepath.Clean(deviceSide) {
		t.Fatalf("设备空间应返回 project_dir %q，得到 %q", deviceSide, got)
	}
}

// ② 对照断言：同一会话，执行根为空、工作区根非空 —— 证明两者语义相反。
func TestResolveWorkspaceRootOppositeOfExecutionRoot(t *testing.T) {
	main, ctx, inside, _ := newExecRootEnv(t)
	newDeviceWorkspace(t, main, ctx, "ws-wr-dev-2")
	addSessWithWorkspace(t, main, ctx, "s-wr-dev-2", filepath.Join(inside, "dev-proj"), "ws-wr-dev-2")

	r := NewExecutionRootResolver(main, []string{inside}, false, nil)
	execRoot, eErr := r.ResolveExecutionRoot(ctx, "s-wr-dev-2")
	if eErr != nil {
		t.Fatalf("执行根不应报错: %v", eErr)
	}
	if execRoot != "" {
		t.Fatalf("D3-A：设备空间的执行根必须为空，得到 %q", execRoot)
	}
	wsRoot, wErr := r.ResolveWorkspaceRoot(ctx, "s-wr-dev-2")
	if wErr != nil {
		t.Fatalf("工作区根不应报错: %v", wErr)
	}
	if wsRoot == "" {
		t.Fatal("设备空间的工作区根必须有值——否则端侧无默认扫描基准，缺陷未修")
	}
}

// ③ 服务端空间会话同样返回 project_dir（不区分空间类型，本方法只做形状校验）。
func TestResolveWorkspaceRootReturnsProjectDirForServerWorkspace(t *testing.T) {
	main, ctx, inside, _ := newExecRootEnv(t)
	addSessWithWorkspace(t, main, ctx, "s-wr-srv-1", inside, store.BuiltinWorkspaceServerID)

	r := NewExecutionRootResolver(main, []string{inside}, true, nil)
	got, err := r.ResolveWorkspaceRoot(ctx, "s-wr-srv-1")
	if err != nil {
		t.Fatalf("服务端空间不应报错: %v", err)
	}
	if filepath.Clean(got) != filepath.Clean(inside) {
		t.Fatalf("服务端空间应返回 project_dir %q，得到 %q", inside, got)
	}
}

// ④ project_dir 为空 → ("", nil)：没有根是正常状态（纯对话/老数据），不是错误。
func TestResolveWorkspaceRootEmptyProjectDir(t *testing.T) {
	main, ctx, _, _ := newExecRootEnv(t)
	addSessWithWorkspace(t, main, ctx, "s-wr-empty", "", store.BuiltinWorkspaceServerID)

	r := NewExecutionRootResolver(main, nil, true, nil)
	got, err := r.ResolveWorkspaceRoot(ctx, "s-wr-empty")
	if err != nil {
		t.Fatalf("空 project_dir 不应报错: %v", err)
	}
	if got != "" {
		t.Fatalf("空 project_dir 应返回空串，得到 %q", got)
	}
}

// ⑤ 相对路径 → error（端侧语义依赖端侧 CWD，不可控）。
func TestResolveWorkspaceRootRejectsRelativePath(t *testing.T) {
	main, ctx, _, _ := newExecRootEnv(t)
	addSessWithWorkspace(t, main, ctx, "s-wr-rel", "relative/proj", store.BuiltinWorkspaceServerID)

	r := NewExecutionRootResolver(main, nil, true, nil)
	got, err := r.ResolveWorkspaceRoot(ctx, "s-wr-rel")
	if err == nil {
		t.Fatalf("相对路径必须报错（否则端侧按自己 CWD 解析，执行面失真），实际返回 %q", got)
	}
	if got != "" {
		t.Fatalf("报错时必须返回空串，得到 %q", got)
	}
}

// ⑥ 清洗后残留 ".." 段 → error（防止端侧把它拼进越界路径）。
//
// 注意 Windows/Linux 通用写法：`<abs>/a/../..` 的 Clean 结果会跨到父目录，
// 这里用 Clean **之后仍有 .. 段**的形式（盘符/根下多级 ..）来构造。
func TestResolveWorkspaceRootRejectsDotDotSegment(t *testing.T) {
	main, ctx, _, _ := newExecRootEnv(t)
	// 从白名单根一路向上两级：Clean 只有在越过卷根时才会保留 ".."，故手工构造。
	dotdot := strings.Repeat(".."+string(filepath.Separator), 8)
	addSessWithWorkspace(t, main, ctx, "s-wr-dotdot", dotdot, store.BuiltinWorkspaceServerID)

	r := NewExecutionRootResolver(main, nil, true, nil)
	got, err := r.ResolveWorkspaceRoot(ctx, "s-wr-dotdot")
	// 该路径不是绝对路径 → 应在绝对性校验就被拒；无论如何必须不返回它。
	if err == nil && got != "" {
		t.Fatalf("含 .. 的路径必须被拒绝，实际返回 %q", got)
	}
}

// ⑦ 会话不存在 → ("", nil)：正常状态（不产生告警噪音）。
func TestResolveWorkspaceRootUnknownSession(t *testing.T) {
	main, ctx, _, _ := newExecRootEnv(t)
	r := NewExecutionRootResolver(main, nil, true, nil)
	got, err := r.ResolveWorkspaceRoot(ctx, "s-not-exist")
	if err != nil {
		t.Fatalf("会话不存在不应报错: %v", err)
	}
	if got != "" {
		t.Fatalf("会话不存在应返回空串，得到 %q", got)
	}
}

// ⑧ 未装配主库（部分部署形态）→ ("", nil)，不 panic。
func TestResolveWorkspaceRootNilMain(t *testing.T) {
	r := NewExecutionRootResolver(nil, nil, true, nil)
	got, err := r.ResolveWorkspaceRoot(context.Background(), "s-any")
	if err != nil || got != "" {
		t.Fatalf("未装配主库应返回空串且不报错，得到 (%q, %v)", got, err)
	}
}
