package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
	"harness-go/internal/store"
)

// SessionService 会话用例（列表/统计只读主库，绝不扫会话库）。
type SessionService struct {
	main     *store.MainStore
	sessions *store.SessionStore
	// onDeleted 可选钩子：删除会话后清理跨会话副产物（阶段 G：全局快照行）。
	onDeleted func(ctx context.Context, sessionID string)
}

// NewSessionService 创建会话用例。
func NewSessionService(main *store.MainStore, sessions *store.SessionStore) *SessionService {
	return &SessionService{main: main, sessions: sessions}
}

// SetDeletedHook 注入会话删除后的清理钩子（快照服务：ForgetSession + GC）。
func (s *SessionService) SetDeletedHook(fn func(ctx context.Context, sessionID string)) {
	s.onDeleted = fn
}

// CreateSessionInput 新建会话入参（集中默认值裁决，避免长参数列表继续膨胀）。
//
// ProjectID 非空表示会话归属某项目；AccessMode 留空即走「项目默认权限继承」。
type CreateSessionInput struct {
	Title    string
	ModelRef string
	// ProjectDir 项目目录（磁盘落盘路径）。原名 WorkspacePath（0013 更名）。
	ProjectDir string
	ProjectID  string
	// WorkspaceID 会话所属执行面（协议 §3.3）：空 = 纯对话（不允许工具）。
	// 能力天花板由它所指 Workspace 的 kind 决定，是权限判定的唯一依据。
	WorkspaceID string
	AccessMode  string
}

// Create 新建会话（**只写主库，不建会话库文件**；首次发消息时才建）。
//
// 归属裁决（协议 §3.3 / §5）：
//   - WorkspaceID 非空 → 校验 Workspace 存在，否则 400（不留悬空引用）；
//   - ProjectID 非空且 WorkspaceID 为空 → 从项目的 workspace_id 继承（缺省归属）；
//   - 两者都空 → 纯对话，能力天花板为「仅对话」（由 run_service.resolveToolPolicy 判定）。
//
// 术语：WorkspaceID = 工作空间（执行面）；ProjectDir = **项目目录**（磁盘落盘路径，原名 WorkspacePath）。
// 二者无关，权威定义见 docs/术语表-工作空间与项目目录.md。
//
// AccessMode 裁决链（顺序即优先级）：
//  1. 显式传入的 in.AccessMode 合法（confirm|full）→ 直接采用；非空但非法 → 400 拒绝；
//  2. 否则若 in.ProjectID 非空 → 继承项目 default_access_mode（**仅在新建这一刻快照一次**，
//     之后项目改默认值不影响已建会话）；项目不存在 → 400「项目不存在」；
//  3. 否则保持空串，交由 SessionRepo.Create 内部的 confirm 兜底（最后防线）。
func (s *SessionService) Create(ctx context.Context, in CreateSessionInput) (*model.Session, error) {
	mode := ""
	if raw := strings.TrimSpace(in.AccessMode); raw != "" {
		mode = normalizeAccessModeStrict(raw)
		if mode == "" {
			return nil, invalidArg("access_mode 必须是 confirm 或 full")
		}
	} else if pid := strings.TrimSpace(in.ProjectID); pid != "" {
		p, err := s.main.Projects().Get(ctx, pid)
		if err != nil {
			// 权衡：apperr 中暂无项目级错误码，且「引用了不存在的项目」本质是调用方入参错误，
			// 故就近用 invalidArg（400），避免误用 CodeSessionNotFound 混淆语义。
			if errors.Is(err, store.ErrNotFound) {
				return nil, invalidArg("项目不存在")
			}
			return nil, err
		}
		mode = normalizeAccessModeStrict(p.DefaultAccessMode)
		// 项目里若存了非法值（历史脏数据），一律回落空串走 confirm 兜底，绝不放大权限。
	}

	// 执行面归属：显式 workspace_id 优先，其次从项目继承，最后缺省绑服务端内置空间。
	//
	// 为什么必须校验存在性：能力判定靠 workspace.kind，悬空外键会让判定
	// 走 fail-closed 分支（按仅对话），用户会莫名其妙失去工具能力却查不到原因。
	//
	// 【R1 工作空间必填】会话**必须**有工作空间归属，纯对话也不例外：
	//   - 纯对话 = 绑服务端内置空间（ws-server）+ 无项目，能力天花板由 resolveToolPolicy
	//     细分判定（无项目 → readonly，见 R1b）；
	//   - 这样消除了「workspace_id 为空」这个特例分支，会话归属语义唯一。
	// 项目仍为可选：纯对话就是「有工作空间、但没有项目」。
	wsID := strings.TrimSpace(in.WorkspaceID)
	if wsID != "" {
		if _, err := s.main.Workspaces().Get(ctx, wsID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, invalidArg("工作空间不存在")
			}
			return nil, err
		}
	} else if pid := strings.TrimSpace(in.ProjectID); pid != "" {
		// 项目已在上方校验过存在性（AccessMode 分支），此处可安全读取。
		if p, err := s.main.Projects().Get(ctx, pid); err == nil {
			wsID = strings.TrimSpace(p.WorkspaceID)
		}
	}
	if wsID == "" {
		// 缺省归属：服务端内置空间。纯对话亦须绑定，不留空串。
		// 注意：项目本身没有 workspace_id（或未指定项目）时才会走到这里。
		wsID = store.BuiltinWorkspaceServerID
	}

	// 设备空间的 project_dir 只做**形态校验**（D3-C / F3.2，2026-12）。
	//
	// 为什么放在这一层而不是 api/handler.go：handler 拿不到最终归属 ——
	// workspace_id 可以从 project_id 继承（见上），也可能缺省成 ws-server。
	// 只有在这里 wsID 才是最终值，判定才不会与 execution_root.go 的口径漂移。
	//
	// 🚨 判据必须与 internal/service/execution_root.go::ResolveExecutionRoot 的
	// 设备空间判定**逐字一致**（wsID != "" && wsID != ws-server）。两处若各写一套，
	// 就会出现「这里按服务端校验、那里按设备空间跳过」的错位：服务端去 stat 一个
	// 设备磁盘路径 → 误拒；或相反方向 → 畸形值原样落库。
	//
	// 🚨 服务端空间（ws-server）与未绑定归属：**一行都不改**。
	// 它们的 project_dir 参与服务端执行根解析，校验全部在 execution_root.go
	// （绝对路径 / 存在性 / 白名单 / 软链逃逸），接口层与用例层绝不重复做，
	// 否则会把「白名单未开放 → 静默回落」这类既定语义变成建会话失败。
	if wsID != "" && wsID != store.BuiltinWorkspaceServerID {
		if err := validateDeviceProjectDirShape(in.ProjectDir); err != nil {
			return nil, err
		}
	}

	sess := &model.Session{
		ID:          newID(),
		Title:       in.Title,
		ModelRef:    in.ModelRef,
		ProjectDir:  in.ProjectDir,
		ProjectID:   strings.TrimSpace(in.ProjectID),
		WorkspaceID: wsID,
		AccessMode:  mode,
	}
	if sess.Title == "" {
		sess.Title = "新对话"
	}
	if err := s.main.Sessions().Create(ctx, sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// SetProject 调整会话归属项目（projectID 为空 = 移出项目，回纯对话）。
//
// 非空时先校验项目存在，避免写入悬空引用。
func (s *SessionService) SetProject(ctx context.Context, id, projectID string) error {
	pid := strings.TrimSpace(projectID)
	if pid != "" {
		if _, err := s.main.Projects().Get(ctx, pid); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return invalidArg("项目不存在")
			}
			return err
		}
	}
	return wrapStoreErr(s.main.Sessions().SetProject(ctx, id, pid), apperr.CodeSessionNotFound, "会话不存在")
}

// List 分页列出会话。
func (s *SessionService) List(ctx context.Context, limit, offset int) ([]model.Session, error) {
	list, err := s.main.Sessions().List(ctx, limit, offset)
	if err != nil {
		return nil, err
	}
	for i := range list {
		deriveUnread(&list[i])
	}
	return list, nil
}

// Get 取会话。
func (s *SessionService) Get(ctx context.Context, id string) (*model.Session, error) {
	sess, err := s.main.Sessions().Get(ctx, id)
	if err != nil {
		return nil, wrapStoreErr(err, apperr.CodeSessionNotFound, "会话不存在")
	}
	deriveUnread(sess)
	return sess, nil
}

// MarkRead 上报「该会话已读到此刻」。
//
// 语义：把已读游标推进到当前最后消息时间，随后该会话的 unread 立即变 false。
// 幂等（重复调用无副作用），已删除会话返回 not found。
func (s *SessionService) MarkRead(ctx context.Context, id string) error {
	return wrapStoreErr(s.main.Sessions().MarkRead(ctx, id), apperr.CodeSessionNotFound, "会话不存在")
}

// deriveUnread 派生未读标记（**唯一判定入口**，store 与 API 层都不得另写一套）。
//
// 口径：最后消息时间晚于已读游标 → 有未读。
//
// 边界处理：
//   - 无消息（LastMessageAt 为 nil）→ 不可能未读（空会话没有「新内容」）；
//   - 游标为 0（从未上报过已读，如新建会话）→ 一旦有消息即为未读，符合直觉；
//   - 严格大于：游标恰好等于最后消息时间（刚读完）→ 已读。
func deriveUnread(sess *model.Session) {
	if sess == nil || sess.LastMessageAt == nil {
		sess.Unread = false
		return
	}
	sess.Unread = *sess.LastMessageAt > sess.LastReadAt
}

// Rename 重命名。
func (s *SessionService) Rename(ctx context.Context, id, title string) error {
	if title == "" {
		return invalidArg("标题不能为空")
	}
	return wrapStoreErr(s.main.Sessions().Rename(ctx, id, title), apperr.CodeSessionNotFound, "会话不存在")
}

// UpdateModel 更新会话级模型引用（顶栏模型选择器持久化；空串 = 未选择）。
func (s *SessionService) UpdateModel(ctx context.Context, id, modelRef string) error {
	return wrapStoreErr(s.main.Sessions().UpdateModel(ctx, id, strings.TrimSpace(modelRef)), apperr.CodeSessionNotFound, "会话不存在")
}

// Archive 归档会话（归档中心可见，侧栏默认列表不再显示；状态落库，刷新/重启不丢）。
func (s *SessionService) Archive(ctx context.Context, id string) error {
	return wrapStoreErr(s.main.Sessions().Archive(ctx, id), apperr.CodeSessionNotFound, "会话不存在")
}

// Unarchive 取消归档（回到原分组；对未归档会话幂等）。
func (s *SessionService) Unarchive(ctx context.Context, id string) error {
	return wrapStoreErr(s.main.Sessions().Unarchive(ctx, id), apperr.CodeSessionNotFound, "会话不存在")
}

// SetAccessMode 更新会话访问模式（顶栏「变更前确认/完全访问」切换落库；
// 非法值 400，引擎每次审批实时重读该值，运行中切换立即生效）。
func (s *SessionService) SetAccessMode(ctx context.Context, id, mode string) error {
	m := normalizeAccessModeStrict(mode)
	if m == "" {
		return invalidArg("access_mode 必须是 confirm 或 full")
	}
	return wrapStoreErr(s.main.Sessions().UpdateAccessMode(ctx, id, m), apperr.CodeSessionNotFound, "会话不存在")
}

// Delete 删除会话：主库软删 → 删会话目录（失败只留痕，不改变删除结论）。
//
// 🚨 目录清理失败**绝不向上返回 error**（2026-12 实测缺陷）：
// 会话行此时已软删成功，列表里已经看不见了。若这里把 os.RemoveAll 的失败
// （Windows 上最常见的两个原因：DB 句柄未释放、被杀毒/索引器占用）包装成
// 500 抛给前端，就变成「界面已消失 + 服务端报错」的自相矛盾观感：
// 前端乐观删掉了会话，同时弹出「会话已删除」与「删除会话失败」两条互斥提示。
// 语义上删除早已完成，目录孤儿本就是可自愈的（启动清理兜底），
// 与 workspace_service.go 的级联删除口径保持一致（那里也是失败不回报）。
func (s *SessionService) Delete(ctx context.Context, id string) error {
	if err := s.main.Sessions().SoftDelete(ctx, id); err != nil {
		return wrapStoreErr(err, apperr.CodeSessionNotFound, "会话不存在")
	}
	if err := s.sessions.DeleteSessionDir(id); err != nil {
		// 留痕但不阻断：孤儿目录由启动清理兜底。
		slog.WarnContext(ctx, "会话行已删除，但目录清理失败（孤儿待启动清理）",
			"session_id", id, "err", err)
	}
	if s.onDeleted != nil {
		s.onDeleted(ctx, id)
	}
	return nil
}

// Messages 读取会话消息（增量分页）。先校验会话存在，避免为不存在的会话建库。
func (s *SessionService) Messages(ctx context.Context, id string, afterSeq int64, limit int) ([]model.Message, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	sdb, err := s.sessions.Acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	msgs, err := sdb.Messages().List(ctx, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	s.attachToolStatus(ctx, sdb, msgs)
	return msgs, nil
}

// attachToolStatus 把 tool_events.status 关联到对应的 tool 消息上（就地修改）。
//
// 为什么必须在读取路径补这个字段（2026-12 缺陷根治）：
// 前端历史回放要做工具卡片的成败渲染，而事实源 tool_events.status 一直没被下发，
// 只能靠 tool 消息正文猜（`startsWith('工具执行失败')`）——端侧失败回灌的是裸错误码
// （`timeout: 执行超时`），前缀恒不命中，于是 5 次失败在刷新后全部显示成绿色「成功」。
//
// 关联键：tool_events.message_id（execTool 已预分配消息 ID 并直接落库，精确一对一）。
//
// 为什么不做「按 tool_name + 顺序」的兜底猜测：tool 消息本身**不携带工具名**
// （只有 tool_call_id 指向 assistant 的 tool_calls），无法在消息侧安全配对；
// 猜错的代价是把 A 工具的失败挂到 B 工具上，比不填更坏。
// message_id 落地前的历史会话因此仍然拿不到 tool_status —— 前端此时回落到
// 「正文前缀」判定（见 web/src/lib/api.ts collectToolResults），行为不劣化。
//
// 失败语义：查询出错只记日志并放弃填充，绝不因此让整个消息接口失败——
// 拿不到状态时前端会保持 pending（不假装成功），比让对话加载不出来好得多。
func (s *SessionService) attachToolStatus(ctx context.Context, sdb *store.SessionDB, msgs []model.Message) {
	// 只处理 tool 消息；没有 tool 消息就完全不用查库（绝大多数分页是纯对话）。
	need := make(map[string]bool, len(msgs))
	for _, m := range msgs {
		if m.Role == model.RoleTool && m.RunID != "" && m.ID != "" {
			need[m.RunID] = true
		}
	}
	if len(need) == 0 {
		return
	}
	// run_id -> message_id -> status
	byMsg := make(map[string]map[string]model.ToolEventStatus, len(need))
	for runID := range need {
		evs, err := sdb.ToolEvents().ListByRun(ctx, runID)
		if err != nil {
			// 静默放弃：本方法纯属「锦上添花」的展示字段填充，绝不能因它让消息读取失败。
			// 拿不到状态时该消息无 tool_status，前端保持 pending（不假装成功）。
			continue
		}
		bucket := make(map[string]model.ToolEventStatus, len(evs))
		for _, ev := range evs {
			if ev.MessageID != "" {
				bucket[ev.MessageID] = ev.Status
			}
		}
		if len(bucket) > 0 {
			byMsg[runID] = bucket
		}
	}
	for i := range msgs {
		m := &msgs[i]
		if m.Role != model.RoleTool {
			continue
		}
		if bucket := byMsg[m.RunID]; bucket != nil {
			if st, hit := bucket[m.ID]; hit {
				m.ToolStatus = st
			}
		}
	}
}

// newID 生成 16 字节随机 ID。
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("id-%d", store.NowMillis())
	}
	return hex.EncodeToString(b[:])
}
