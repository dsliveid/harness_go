package service

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"harness-go/internal/store"
)

// ============ 会话执行根解析（2026-11 目录选择放开） ============
//
// 背景：改造前工具执行根是**进程级固定**的（main.go 的 os.Getwd()），而用户在
// 目录选择器里选的路径只写进了 session.ProjectDir —— 结果就是"选了也没用"，
// 工具仍然只在启动目录里读写，甚至提示词还宣称"相对路径以 project_dir 为根"，
// 形成静默的行为偏差。
//
// 本文件把 project_dir 变成**真实执行根**，同时保持三道防线：
//  1. 绝对路径 + 存在性 + 是目录：不合法一律不注入（回落进程根）；
//  2. 白名单归属：必须落在服务端已开放的根内（FSRoots）；
//  3. 软链防护：解析真实路径后再校验一次，防「白名单内的软链指向白名单外」。
//
// 🚨 缺任何一道，放开执行根就等价于把整盘读写交给任何登录用户。

// ExecutionRootResolver 会话执行根解析器（实现 tools.ExecutionRootResolver）。
//
// 依赖面刻意收窄为「主库 + 白名单 + 日志」三者，仓库不存在时返回空根而非报错，
// 便于测试与「设备域/存储未装配」的部分部署形态。
type ExecutionRootResolver struct {
	main  *store.MainStore
	roots []string
	// enforce 是否强制白名单。false 时跳过归属校验（仅保留绝对/存在/是目录校验），
	// 供「单机自用、项目目录可任意选」的场景显式关闭。
	enforce bool
	log     *slog.Logger
}

// NewExecutionRootResolver 创建解析器。
//
// roots 为空表示「未开放任何执行根」：此时所有会话一律回落进程根，
// 与改造前行为一致（失败即关闭）。
//
// enforce=false 会跳过白名单归属校验，属**显式降级**：调用方（main）必须已在
// 启动日志里打印该状态，让运维知道主机文件读写面已放开。
func NewExecutionRootResolver(main *store.MainStore, roots []string, enforce bool, log *slog.Logger) *ExecutionRootResolver {
	return &ExecutionRootResolver{
		main:    main,
		roots:   normalizeRoots(roots),
		enforce: enforce,
		log:     log,
	}
}

// normalizeRoots 归一化白名单根（Abs + Clean + 去重）。
func normalizeRoots(roots []string) []string {
	out := make([]string, 0, len(roots))
	seen := make(map[string]struct{}, len(roots))
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		abs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		key := rootKey(abs)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, abs)
	}
	return out
}

// rootKey 路径比较键（Windows 大小写不敏感）。
func rootKey(p string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

// ResolveExecutionRoot 实现 tools.ExecutionRootResolver。
//
// 返回 ("", nil)：该会话没有绑定项目目录（纯对话）或 main 未装配 —— 正常状态，
// 调用方回落进程根，**不是错误**。
//
// 返回 error：目录越界/不存在/非目录 —— 调用方必须回落进程根并告警。
func (r *ExecutionRootResolver) ResolveExecutionRoot(ctx context.Context, sessionID string) (string, error) {
	if r == nil || r.main == nil || strings.TrimSpace(sessionID) == "" {
		return "", nil
	}
	sess, err := r.main.Sessions().Get(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		// 主库读取失败：不阻断开工具调用，回落进程根（记录告警便于排查）。
		r.warn("读取会话失败，工具回落进程根", sessionID, err)
		return "", nil
	}
	// ⓪ 执行面归属判定（D3-A，2026-12）：必须发生在读取 ProjectDir **之前**。
	//
	// 🚨 先记住一个正交事实（勿删，历史上被误读多次）：
	//   - WorkspaceID = 读写落到**哪台机器**（执行面归属）；
	//   - ProjectDir  = 在**哪个目录**执行（服务端磁盘上的路径）。
	//   二者都带 "workspace" 前缀纯属历史事故：project_dir 原名 workspace_path
	//   （0013 迁移改名），语义上与工作空间**毫无关系**。见
	//   docs/术语表-工作空间与项目目录.md 与
	//   docs/D1-D3-执行面归属与项目目录实施方案.md §1.3。
	//
	// 为什么设备空间要在这里提前返回空根（而不是继续 stat 后报错）：
	//  1. 设备空间的沙箱根来自端侧宿主经 reload_policy **本地下发**
	//     （crates/hd-runner/src/cli.rs），服务端 project_dir 根本传不到端侧；
	//  2. 能力代理只传**相对路径**，由端侧用自己的 roots 解析（workspace_invoke.rs）；
	//  3. 若继续在服务端磁盘 os.Stat 设备路径，跨机部署时必然失败 → 返回 error
	//     → 调用方回落服务端进程根 → `.harness/` 静默写进服务器 CWD
	//     （ADR §5.3，最坏形态：不报错、结果错）。
	//
	// 为什么返回 ("", nil) 而不是 error：这是**设计如此，不是异常**。
	// 空根 = "该会话在服务端没有执行根"，调用方据此正常回落而不产生告警噪音；
	// 返回 error 会把一个既定语义变成需要人介入的告警，等于把噪音刷成常态。
	//
	// 🚨 悬空工作空间必须 fail-closed：workspace_id 指向已删除的工作空间时，
	// 我们**无法确定执行面归属**，既不能当设备空间放行（那等于放行了未知归属），
	// 也不能当服务端空间（那等于在服务端磁盘上校验一个来源不明的路径）。
	// 故返回 error 让调用方告警并回落（与既有悬空外键口径一致）。
	//
	// wsID 为空（应用层已不再产生的历史异常态）或等于 BuiltinWorkspaceServerID
	// 时，**下面全体逻辑逐字保持不变**：绝对路径 / os.Stat 存在性 / 白名单归属 /
	// 软链逃逸四道校验一道都不放松。
	if wsID := strings.TrimSpace(sess.WorkspaceID); wsID != "" && wsID != store.BuiltinWorkspaceServerID {
		ws, wsErr := r.main.Workspaces().Get(ctx, wsID)
		if wsErr != nil {
			if errors.Is(wsErr, store.ErrNotFound) {
				r.warn("会话所属工作空间不存在（悬空归属），拒绝作为执行根", sessionID, wsErr)
				return "", errors.New("会话所属工作空间不存在，无法确定执行面")
			}
			r.warn("读取会话所属工作空间失败，拒绝作为执行根", sessionID, wsErr)
			return "", errors.New("读取会话所属工作空间失败，无法确定执行面")
		}
		if ws.ID != store.BuiltinWorkspaceServerID {
			// 设备空间：没有服务端执行根，且不 stat、不报错、不产生告警。
			return "", nil
		}
	}

	dir := strings.TrimSpace(sess.ProjectDir)
	if dir == "" {
		return "", nil
	}

	// ① 必须是绝对路径（相对路径语义依赖进程 CWD，不可控）
	if !filepath.IsAbs(dir) {
		r.warn("会话项目目录不是绝对路径，拒绝作为执行根", sessionID, errors.New(dir))
		return "", errors.New("项目目录必须是绝对路径")
	}
	abs := filepath.Clean(dir)

	// ② 必须是真实存在的目录
	st, statErr := os.Stat(abs)
	if statErr != nil || !st.IsDir() {
		r.warn("会话项目目录不存在或不是目录，拒绝作为执行根", sessionID, statErr)
		return "", errors.New("项目目录不存在或不是目录")
	}

	// ③ 白名单归属（真实路径再校验一次，防软链逃逸）
	if !r.enforce {
		// 显式关闭白名单（单机自用形态）：只保留绝对/存在/是目录三项校验。
		return abs, nil
	}
	if len(r.roots) == 0 {
		// 未开放任何根：等价于「不启用会话执行根」，静默回落（非错误）。
		return "", nil
	}
	if !r.within(abs) {
		r.warn("会话项目目录不在已开放范围内，拒绝作为执行根", sessionID, errors.New(abs))
		return "", errors.New("项目目录不在已开放的目录范围内")
	}
	if real, realErr := filepath.EvalSymlinks(abs); realErr == nil {
		if !r.within(real) {
			r.warn("会话项目目录的真实路径越界（软链），拒绝作为执行根", sessionID, errors.New(real))
			return "", errors.New("项目目录真实路径越界")
		}
	}

	return abs, nil
}

// ResolveWorkspaceRoot 实现 tools.WorkspaceRootResolver：解析「会话的语义工作区根」。
//
// 🚨 与 ResolveExecutionRoot 语义**完全相反**，因此绝不能合并成一个方法：
//   - ResolveExecutionRoot 回答「工具在**服务端哪块磁盘**上跑」，设备空间必须返回空
//     （D3-A：服务端 project_dir 传不到端侧，跨机 stat 必失败）；
//   - ResolveWorkspaceRoot  回答「用户在**端侧哪台机器/哪个目录**工作」，设备空间
//     **恰恰才有值**（session.project_dir 就是用户在端侧选的目录）。
//
// 合并的话只能二选一：保留设备空间返回空 → 阶段 C 的问题原样复现；
// 去掉早返回 → 服务端本地执行链路会拿端侧路径去 os.Stat，跨机部署必失败。
//
// 校验口径（刻意比执行根松得多）：
//  1. 非空；
//  2. 必须是绝对路径（相对路径在端侧语义依赖端侧 CWD，不可控）；
//  3. filepath.Clean 后不得残留 ".." 段（防止端侧把它拼进越界路径）。
//
// 🚨 **绝不 os.Stat、绝不判白名单归属**：
// 该路径在端侧机器上，服务端 stat 必然失败；一旦失败就判成「无根」，
// 缺陷完全复现（端侧继续回落整机盘符递归 → 30s 超时）。
// 归属判定由端侧 Policy::new 的 canonicalize 负责：端侧不可解析就丢弃并告警。
//
// 返回 error（形状不合法）而非静默空串：与「失败即关闭」口径一致——
// 调用方（tools.sessionWorkspaceRoot）会把 error 转成空串不下发，且不阻断工具调用；
// 这里回 error 是为了让悬空/畸形数据在日志里可见，而不是无声消失。
func (r *ExecutionRootResolver) ResolveWorkspaceRoot(ctx context.Context, sessionID string) (string, error) {
	if r == nil || r.main == nil || strings.TrimSpace(sessionID) == "" {
		return "", nil
	}
	sess, err := r.main.Sessions().Get(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// 会话不存在 = 没有语义工作区根（正常状态，不下发）。
			return "", nil
		}
		r.warn("读取会话失败，不下发会话工作区根", sessionID, err)
		return "", nil
	}

	// 刻意**不做**执行面归属判定：设备空间也必须返回 project_dir，否则毫无意义。
	dir := strings.TrimSpace(sess.ProjectDir)
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) {
		r.warn("会话项目目录不是绝对路径，不下发为工作区根", sessionID, errors.New(dir))
		return "", errors.New("项目目录必须是绝对路径")
	}
	clean := filepath.Clean(dir)
	for _, seg := range strings.FieldsFunc(clean, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			r.warn("会话项目目录含 .. 段，拒绝下发为工作区根", sessionID, errors.New(clean))
			return "", errors.New("项目目录不得包含 .. 段")
		}
	}
	return clean, nil
}

// within 判断 target 是否落在任一白名单根内（或恰为根本身）。
func (r *ExecutionRootResolver) within(target string) bool {
	target = filepath.Clean(target)
	for _, root := range r.roots {
		rel, err := filepath.Rel(root, target)
		if err != nil {
			continue
		}
		if rel == "." {
			return true
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return true
	}
	return false
}

// warn 记录一条告警（logger 为 nil 时静默，便于测试）。
func (r *ExecutionRootResolver) warn(msg, sessionID string, err error) {
	if r.log == nil {
		return
	}
	detail := ""
	if err != nil {
		detail = err.Error()
	}
	r.log.Warn(msg, "session_id", sessionID, "detail", detail)
}

// Roots 返回归一化后的白名单（只读副本，供启动期日志/调试）。
func (r *ExecutionRootResolver) Roots() []string {
	if r == nil {
		return nil
	}
	out := make([]string, len(r.roots))
	copy(out, r.roots)
	return out
}
