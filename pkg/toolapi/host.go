package toolapi

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"time"
)

// Host 内核注入给插件的**受控能力集合**（共 9 项，D13 定稿）。
//
// 铁律：插件拿不到 *sql.DB、拿不到原始 llm.Provider、拿不到 os 级任意文件访问；
// 一切能力都必须经此接口，从而统一施加沙箱、审批与配额约束。
//
// A 阶段 Spawn/Tasks/Snapshots 返回 ErrNotImplemented 的桩实现（协议占位，阶段 F/G 填实）。
type Host interface {
	// Workspace 受沙箱约束的工作区文件访问（根固定为项目级，不做会话级动态根）。
	Workspace() Workspace
	// Exec 受审批约束的子进程执行。
	Exec() CommandRunner
	// LLM 受配额约束的模型调用。
	LLM() LLM
	// Blobs 会话级大对象存储（CAS）。
	Blobs() Blobs
	// Events 向当前 Run 的事件流发布里程碑事件。
	Events() Events
	// Config 只读配置视图。
	Config() Config
	// Spawn 派生嵌套 Run（subagent / collaborator），受 max_depth 与配额约束。
	Spawn() ChildRunner
	// Tasks 长任务状态机（start/pause/resume/cancel/checkpoint）。
	Tasks() TaskManager
	// Snapshots 文件快照与回滚引用。
	Snapshots() SnapshotStore
	// Artifacts 会话视觉资产（browser_screenshot 等中间产物的落点，2026-12）。
	//
	// 未接线时返回 nil：插件必须据此走显式 path 或返回可归因错误，
	// 绝不可静默把中间产物写进用户工作区。
	Artifacts() ArtifactStore
	// Bundles 会话导出包（session-bundle 插件入口；内核执行体在 service 层）。
	Bundles() BundleStore
}

// Entry 工作区条目。
type Entry struct {
	Path    string      `json:"path"`
	IsDir   bool        `json:"is_dir"`
	Size    int64       `json:"size"`
	ModTime time.Time   `json:"mod_time"`
	Mode    fs.FileMode `json:"mode"`
}

// ToolCatalogHost 可选的「工具目录」能力（由 Host 额外实现）。
//
// # 为什么需要它
//
// 提示词把工具分成三档注入（core 全量 / deferred 只给名字 / on_demand 零注入）。
// 后两档的模型**看不到 schema**，而索引段又明确写着「可按需调用的工具」——
// 若没有任何取 schema 的手段，这句话就是空头承诺：模型只能盲猜参数。
//
// 本端口为 lookup_tool 提供**唯一的 schema 真源**（直接读注册表，不另建副本），
// 让 deferred / on_demand 真正"可自举"。
//
// 🚨 刻意保持**可选**（与 ContextWorkspace 同一手法）：只实现 Host 的桩
// （测试、第三方）依旧编译通过；断言失败时 lookup_tool 返回明确的
// "能力未接线"，而不是崩溃或假装成功（渐进增强，非硬切换）。
type ToolCatalogHost interface {
	// ToolSpecs 返回全部已注册工具规格（含 tier / risk / schema）。
	ToolSpecs() []Spec
}

// SessionToolCatalogHost 可选的「按会话投影的工具目录」能力（由 Host 额外实现）。
//
// # 为什么必须有它（2026-12 事故取证）
//
// ToolCatalogHost.ToolSpecs 返回的是**全局注册表全量**。而真正注入给模型的工具集
// 走的是按会话归属设备 capabilities 的投影（service.ToolView.RefsForSession）。
// 两者不一致时，lookup_tool 会把「本设备根本没装」的工具列成可用 —— 模型照着名录
// 调用必然被端侧硬闸拒绝（device_tool_not_installed，不可重试、不降级、不改派），
// 事故会话 d9763577 就是这样把 run_command 当成可调用工具的。
//
// 本端口让 lookup_tool 拿到的名录**反映本次会话真实可用的工具集**。
//
// 🚨 fail-closed 契约：ok=false 表示「投影不可得」（无会话上下文 / 会话查询失败 /
// 设备归属解析失败）。调用方必须据此**少给**（明确告知无法判定），
// 绝不允许在投影失败时回落成全量注册表 —— 那正是被修复的误导来源。
//
// 刻意与 ToolCatalogHost 分离（同一手法见 ContextWorkspace）：只实现全量目录的
// 宿主（测试桩、第三方）依旧编译通过并有既有行为。
type SessionToolCatalogHost interface {
	// ToolSpecsForSession 返回该次调用所属会话**实际可用**的工具规格。
	//
	// ok=false ⇒ 无法判定（调用方必须 fail-closed，不得回落全量）。
	ToolSpecsForSession(ctx context.Context) ([]Spec, bool)
}

// MemoryIndexer 可选的「记忆索引同步」能力（由 Host 额外实现）。
//
// # 为什么写侧插件需要它
//
// 记忆的文件是唯一真源，检索索引由内核维护。改造前索引只在**进程启动时**
// 同步一次，于是会话中新写的记忆要等重启才能被召回 —— "边读边记"在
// 单次对话内实际不生效，而使用者只会觉得"记了却没记住"。
//
// 本端口让写侧在落盘成功后立刻把这一条推进索引。
//
// 🚨 铁律：只同步**索引**（可见性），绝不触发**注入**。
// 注入快照在 Run 边界冻结，本轮不会因新写入而改变 —— 否则会把模型刚写的
// 内容再喂回给它（自我重复），且 MemoryCore 变动会击穿 provider 前缀缓存。
//
// 刻意保持可选（与 ContextWorkspace / ToolCatalogHost 同一手法）：
// 未实现时写侧应回落到"仅落盘"并如实告知回执，绝不假装已进索引。
type MemoryIndexer interface {
	// IndexMemoryFile 把一个已落盘的记忆文件推进检索索引。
	// layer 为记忆层目录名（core / project / notes / archive），fileName 为文件名。
	// 返回 (是否已进索引, 说明信息)。
	IndexMemoryFile(ctx context.Context, layer, fileName string) (bool, string)
}

// Workspace 工作区文件访问（所有路径均为相对工作区根，越界即拒绝）。
type Workspace interface {
	// Root 返回工作区绝对根路径（只读，插件不得据此绕过沙箱）。
	Root() string
	// Resolve 把相对路径解析为绝对路径，越界返回错误。
	Resolve(rel string) (string, error)
	// ReadFile 读取文件。
	ReadFile(ctx context.Context, rel string) ([]byte, error)
	// WriteFile 写入文件（父目录不存在时创建）。
	WriteFile(ctx context.Context, rel string, data []byte, perm fs.FileMode) error
	// List 列出目录条目。
	List(ctx context.Context, rel string) ([]Entry, error)
	// Stat 查看条目信息。
	Stat(ctx context.Context, rel string) (Entry, error)
	// Remove 删除文件或目录。
	Remove(ctx context.Context, rel string) error
	// Exists 判断路径是否存在。
	Exists(ctx context.Context, rel string) (bool, error)
}

// ContextWorkspace 可选能力：**ctx 感知的执行根**（2026-11 目录选择放开）。
//
// 背景：Workspace 的 Root()/Resolve() 都没有 ctx 参数，无法感知「本次调用属于
// 哪个会话、该会话绑定了哪个项目目录」。而全局只有一个进程级根（启动目录），
// 于是用户在下拉里选了 F:\Other\proj，工具实际仍在启动目录里读写。
//
// 解法：不改 Workspace（破坏性 ABI），而是声明这个**可选接口**；
// 载体（hostimpl.workspace）实现它，需要会话根的插件用类型断言取用：
//
//	if cw, ok := host.Workspace().(toolapi.ContextWorkspace); ok {
//	    root := cw.RootFor(ctx)          // 会话根，无 ctx 根时自动回落进程根
//	}
//
// 🚨 刻意保持"可选"：任何只实现 Workspace 的桩（测试、第三方）依旧编译通过，
// 断言失败时插件应回落 Root()，行为与改造前完全一致（渐进增强，非硬切换）。
type ContextWorkspace interface {
	Workspace
	// RootFor 返回本次调用实际生效的执行根（ctx 有会话根则用它，否则进程根）。
	RootFor(ctx context.Context) string
	// ResolveFor 同 Resolve，但基于 ctx 会话根解析（沙箱防护与 Resolve 完全一致）。
	ResolveFor(ctx context.Context, rel string) (string, error)
}

// CommandRequest 命令执行请求。
type CommandRequest struct {
	Cmd     string            `json:"cmd"`
	Args    []string          `json:"args,omitempty"`
	Dir     string            `json:"dir,omitempty"` // 相对工作区根
	Env     map[string]string `json:"env,omitempty"`
	Timeout time.Duration     `json:"timeout,omitempty"`
	// ToolEventID 关联的 tool_events 主键（进度事件回传用；向后兼容新增字段）。
	ToolEventID string `json:"tool_event_id,omitempty"`
	// Progress 实时输出回调（stdout/stderr 合并行，节流由实现方负责；nil = 不需要流式）。
	// 需求 §10-4「执行命令（实时输出）」：实现方应把增量输出经 Events 以
	// tool.progress 事件推给前端。
	Progress func(chunk string) `json:"-"`
}

// CommandResult 命令执行结果。
type CommandResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	// TimedOut 命令因超时被终止（超时是结果，不是执行器故障）。
	TimedOut bool `json:"timed_out,omitempty"`
	// Cancelled 命令因上层取消（用户停止 / 设备离线 / 请求断开）被终止。
	//
	// 必须与 TimedOut 分开：二者对模型的行为引导完全相反——
	// 超时暗示「换个更快的做法或缩小范围」，取消暗示「用户不要这个结果了，
	// 别再重试同样的命令」。混在一起会让模型反复重跑已被用户中止的操作。
	Cancelled bool `json:"cancelled,omitempty"`
}

// CommandRunner 子进程执行（必须经审批闸门，危险命令需确认）。
type CommandRunner interface {
	Run(ctx context.Context, req CommandRequest) (CommandResult, error)
}

// LLMMessage 简化消息（插件层不依赖内核 llm 包）。
type LLMMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// LLMRequest 模型调用请求。
type LLMRequest struct {
	ModelRef    string       `json:"model_ref"`
	System      string       `json:"system,omitempty"`
	Messages    []LLMMessage `json:"messages"`
	MaxTokens   int          `json:"max_tokens,omitempty"`
	Temperature *float64     `json:"temperature,omitempty"`
}

// TokenUsage 用量。
type TokenUsage struct {
	PromptTokens     int  `json:"prompt_tokens"`
	CompletionTokens int  `json:"completion_tokens"`
	TotalTokens      int  `json:"total_tokens"`
	Estimated        bool `json:"estimated"`
}

// LLMResponse 模型回复。
type LLMResponse struct {
	Content string     `json:"content"`
	Usage   TokenUsage `json:"usage"`
}

// LLM 模型调用（受 provider 配额与并发约束）。
type LLM interface {
	Chat(ctx context.Context, req LLMRequest) (LLMResponse, error)
}

// BlobRef 大对象引用。
type BlobRef struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
	MIME string `json:"mime"`
}

// BlobInfo 大对象元信息。
type BlobInfo struct {
	BlobRef
	CreatedAt time.Time `json:"created_at"`
}

// Blobs 会话级 CAS 存储（单会话内去重，删会话即回收）。
type Blobs interface {
	Put(ctx context.Context, mime string, r io.Reader) (BlobRef, error)
	Open(ctx context.Context, hash string) (io.ReadCloser, error)
	Stat(ctx context.Context, hash string) (BlobInfo, error)
}

// Events 事件发布（允许的 type 见 docs/protocols.md §2）。
type Events interface {
	Publish(ctx context.Context, runID string, typ string, payload any) error
}

// Config 只读配置视图（写配置必须走 HTTP API，避免多实例不一致）。
type Config interface {
	Get(key string) (json.RawMessage, bool)
	String(key, def string) string
	Bool(key string, def bool) bool
	Int(key string, def int) int
	Snapshot() map[string]any
}

// ChildStatus 子 Run 状态（**必须显式返回终态**，禁止用「没在跑」推断成功）。
type ChildStatus string

const (
	// ChildPending 排队中。
	ChildPending ChildStatus = "pending"
	// ChildRunning 执行中。
	ChildRunning ChildStatus = "running"
	// ChildWaitingApproval 等待审批。
	ChildWaitingApproval ChildStatus = "waiting_approval"
	// ChildCompleted 成功终态。
	ChildCompleted ChildStatus = "completed"
	// ChildFailed 失败终态。
	ChildFailed ChildStatus = "failed"
	// ChildCancelled 取消终态。
	ChildCancelled ChildStatus = "cancelled"
	// ChildInterrupted 进程重启导致的终态。
	ChildInterrupted ChildStatus = "interrupted"
)

// Terminal 判断是否为终态。
func (s ChildStatus) Terminal() bool {
	switch s {
	case ChildCompleted, ChildFailed, ChildCancelled, ChildInterrupted:
		return true
	}
	return false
}

// SpawnRequest 派生嵌套 Run 的请求。
type SpawnRequest struct {
	ParentRunID string         `json:"parent_run_id"`
	SessionID   string         `json:"session_id"`
	AgentRole   string         `json:"agent_role"`
	Input       string         `json:"input"`
	ModelRef    string         `json:"model_ref,omitempty"`
	MaxSteps    int            `json:"max_steps,omitempty"`
	Meta        map[string]any `json:"meta,omitempty"`
}

// ChildResult 子 Run 结果。
type ChildResult struct {
	RunID  string      `json:"run_id"`
	Status ChildStatus `json:"status"`
	Output string      `json:"output,omitempty"`
	Error  string      `json:"error,omitempty"`
	Usage  TokenUsage  `json:"usage"`
}

// ChildRun 子 Run 句柄。
type ChildRun interface {
	ID() string
	Status() ChildStatus
	Wait(ctx context.Context) (ChildResult, error)
	Cancel() error
}

// ChildRunner 嵌套 Run 派生器（禁递归：max_depth 由内核强制）。
type ChildRunner interface {
	Spawn(ctx context.Context, req SpawnRequest) (ChildRun, error)
	Get(runID string) (ChildRun, bool)
}

// TaskState 长任务状态。
type TaskState string

const (
	// TaskPending 待开始。
	TaskPending TaskState = "pending"
	// TaskRunning 执行中。
	TaskRunning TaskState = "running"
	// TaskPaused 已暂停。
	TaskPaused TaskState = "paused"
	// TaskCompleted 成功终态。
	TaskCompleted TaskState = "completed"
	// TaskFailed 失败终态。
	TaskFailed TaskState = "failed"
	// TaskCancelled 取消终态。
	TaskCancelled TaskState = "cancelled"
)

// TaskStep 长任务步骤。
type TaskStep struct {
	ID     string    `json:"id"`
	Title  string    `json:"title"`
	Status TaskState `json:"status"`
	Note   string    `json:"note,omitempty"`
}

// TaskSpec 长任务定义。
type TaskSpec struct {
	ID        string         `json:"id"`
	RunID     string         `json:"run_id"`
	SessionID string         `json:"session_id"`
	Title     string         `json:"title"`
	Steps     []TaskStep     `json:"steps"`
	Meta      map[string]any `json:"meta,omitempty"`
}

// TaskCheckpoint 检查点（Run + 快照引用的原子登记）。
type TaskCheckpoint struct {
	TaskID     string    `json:"task_id"`
	RunID      string    `json:"run_id"`
	SnapshotID string    `json:"snapshot_id"`
	Note       string    `json:"note,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Task 长任务句柄。
type Task interface {
	ID() string
	State() TaskState
	Steps() []TaskStep
	Pause() error
	Resume() error
	Cancel() error
}

// TaskManager 长任务状态机（阶段 G 填实）。
type TaskManager interface {
	Start(ctx context.Context, spec TaskSpec) (Task, error)
	Get(id string) (Task, bool)
	List() []Task
	Checkpoint(ctx context.Context, id string) (TaskCheckpoint, error)
}

// TaskSummary 长任务摘要（跨进程重启后的持久态视图，ListSession 用）。
type TaskSummary struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	State     TaskState `json:"state"`
	RunID     string    `json:"run_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// 以下为**可选扩展接口**（阶段 G 新增，向后兼容：内核实装可选支持，插件按需断言）。

// TaskNoteCheckpointer 支持带备注的检查点（未实装时插件退回 Checkpoint）。
type TaskNoteCheckpointer interface {
	CheckpointNote(ctx context.Context, id, note string) (TaskCheckpoint, error)
}

// TaskLister 支持按会话列出任务（含重启后从库中恢复的持久态）。
type TaskLister interface {
	ListSession(ctx context.Context, sessionID string) ([]TaskSummary, error)
}

// TaskCheckpointReader 支持读取任务的历史检查点（rollback 前先列出）。
type TaskCheckpointReader interface {
	Checkpoints(ctx context.Context, taskID string) ([]TaskCheckpoint, error)
}

// TaskFinisher 支持把任务推进到终态（completed / failed；long-task 插件的
// complete_long_task 动作用）。
type TaskFinisher interface {
	Finish(ctx context.Context, id string, to TaskState, note string) error
}

// SnapshotRef 快照引用（全局 CAS，跨会话去重）。
type SnapshotRef struct {
	ID        string    `json:"id"`
	Paths     []string  `json:"paths"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// SnapshotStore 文件快照与回滚（阶段 G 填实）。
type SnapshotStore interface {
	Create(ctx context.Context, paths []string) (SnapshotRef, error)
	Restore(ctx context.Context, ref SnapshotRef) error
	List(ctx context.Context) ([]SnapshotRef, error)
}

// SnapshotOpt 锚点快照的登记语义（SnapshotRegistrar 用）。
type SnapshotOpt struct {
	// Kind 快照语义：before（写入前）/ after（写入后）/ checkpoint（长任务检查点）。
	// 空值按 before 处理（保守：可回滚的方向优先）。
	Kind string
	// TaskID 长任务检查点来源（kind=checkpoint 时由 TaskManager 填写）。
	TaskID string
}

// SnapshotRegistrar 锚点快照登记（SnapshotStore 的可选扩展）。
//
// fs 插件 write_file/edit_file **必须**先登记 before 快照再落盘（插件体系设计
// §10.1：与文件写事务一致）；写入成功后再登记 after 快照，revert & reapply
// 才有两个方向可走。内核实装同时实现 SnapshotStore 与本接口。
type SnapshotRegistrar interface {
	CreateAnchored(ctx context.Context, paths []string, opt SnapshotOpt) (SnapshotRef, error)
}

// ============ 会话视觉资产（2026-12，参照 harness_mini artifacts）============

// Artifact 一张会话级视觉资产的元数据。
//
// 字段口径逐字对齐老版本 `harness_mini/src-tauri/src/artifacts/types.rs` 的
// `SessionArtifact`：Agent 侧只拿**路径**（不拿图片字节），因此这里不提供
// 读取方法——需要看内容时走 recognize_image。
type Artifact struct {
	// ID 资产唯一标识（一次写入一个）。
	ID string
	// SessionID 归属会话。
	SessionID string
	// Hash 全量 SHA-256（内容寻址指纹，同内容恒同 hash）。
	Hash string
	// FileName 语义化展示名（如 browser_0af81c9b.png）。
	FileName string
	// OriginalPath 原图**绝对路径**。
	OriginalPath string
	// ThumbnailPath 缩略图绝对路径（生成失败时为空串）。
	ThumbnailPath string
	// MimeType 如 image/png。
	MimeType string
	// ByteSize 原始字节大小。
	ByteSize int64
	// CreatedAt 创建时间（毫秒时间戳）。
	CreatedAt int64
}

// ArtifactStore 会话视觉资产存储（browser_screenshot 等**中间产物**的落点）。
//
// ## 为什么需要它（而不是直接写工作区）
//
// 截图是 Agent「自己看一眼页面」的中间产物，不是用户要交付的代码。写进工作区会：
//   - 污染用户仓库（用户下次 git status 看到一堆没写过的 PNG）；
//   - 被 Agent 自己的 glob/grep 扫回来（`shots` 不在剪枝表里）→ 白吃 token；
//   - 无限增长（没有配额治理）。
//
// ## 契约要点（与老版本一致，勿单方面简化）
//
//   - **会话隔离域**：`<data>/sessions/<sid>/artifacts/`，绝不落在工作区；
//   - **CAS 去重**：同内容只占一份磁盘，重复写入不改 mtime；
//   - **缩略图**旁路生成，失败**不得**导致截图失败；
//   - **滚动配额**：每会话默认保留 20 张，超出按 mtime 淘汰最早的。
//
// 未注入（nil）= 该部署不支持资产化：插件必须返回可归因错误或退化到显式 path，
// 绝不可静默改写工作区。
type ArtifactStore interface {
	// StoreScreenshot 存储一张截图并返回元数据。
	//
	// stepTag 是语义化前缀（如 "browser"），用于展示名；空值按 "shot"。
	StoreScreenshot(ctx context.Context, sessionID string, data []byte, stepTag string) (Artifact, error)
	// PurgeSession 会话删除/归档时清空其资产目录。
	PurgeSession(ctx context.Context, sessionID string) error
}

// BundleInfo 会话导出包信息。
type BundleInfo struct {
	SessionID string    `json:"session_id"`
	Title     string    `json:"title,omitempty"`
	Path      string    `json:"path"`
	Size      int64     `json:"size"`
	Messages  int       `json:"messages"`
	CreatedAt time.Time `json:"created_at"`
}

// BundleStore 会话导出包（session-bundle 插件的内核执行体）。
//
// Export 生成 `data/sessions/<sid>/bundle/` 下的 zip（manifest + messages/runs/
// tool_events + blobs）；Import 从导出包恢复为**新会话**（ID 重新生成，原
// run_id/message_id 保留，blob 按内容哈希原样落新会话 CAS）。
type BundleStore interface {
	Export(ctx context.Context, sessionID string) (BundleInfo, error)
	Import(ctx context.Context, zipPath string) (BundleInfo, error)
	List(ctx context.Context, sessionID string) ([]BundleInfo, error)
}

// ============ 可选能力：图像（generate_image / recognize_image） ============
//
// 设计要点（零破坏扩展）：**不往 Host 接口里加方法**。Host 有两个实现
// （internal/tools/hostimpl、internal/pluginkit/plugintest），加方法会强制全部
// 同步改动并牵连大量测试。因此图像能力以**独立可选接口 ImageHost** 暴露，
// 宿主按需额外实现，插件侧用类型断言获取：
//
//	if ih, ok := host.(toolapi.ImageHost); ok && ih.Images() != nil { ... }
//
// 未实现 / 未注入 provider 时，插件必须返回诚实错误（不得 panic、不得静默成功）。

// ImageGenRequest 图像生成请求。
type ImageGenRequest struct {
	Prompt   string `json:"prompt"`
	Size     string `json:"size,omitempty"` // 如 1024x1024
	ModelRef string `json:"model_ref,omitempty"`
	N        int    `json:"n,omitempty"`
}

// ImageGenResult 图像生成结果（二进制 + MIME，由插件负责落盘）。
type ImageGenResult struct {
	Data  []byte `json:"-"`
	MIME  string `json:"mime"`
	Model string `json:"model,omitempty"`
}

// ImageUnderstandRequest 图像理解（识别/描述）请求。
type ImageUnderstandRequest struct {
	Image    []byte `json:"-"`
	MIME     string `json:"mime"`
	Question string `json:"question"`
	ModelRef string `json:"model_ref,omitempty"`
}

// ImageProvider 图像能力（生成 + 理解）。
type ImageProvider interface {
	Generate(ctx context.Context, req ImageGenRequest) (ImageGenResult, error)
	Describe(ctx context.Context, req ImageUnderstandRequest) (string, error)
}

// ImageHost 可选图像能力宿主（Host 实现可按需额外实现本接口）。
type ImageHost interface {
	Images() ImageProvider
}
