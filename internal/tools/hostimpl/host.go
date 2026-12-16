// Package hostimpl 提供 toolapi.Host 的内核实现（插件唯一受控能力入口）。
//
// A 阶段实现策略：
//   - Workspace / Config / Events 完整实现（沙箱与只读视图）；
//   - Exec / LLM / Blobs 由 main 注入具体实现，未注入时返回 ErrNotImplemented；
//   - Spawn / Tasks / Snapshots 为协议占位桩（阶段 F/G 填实），调用即返回 ErrNotImplemented。
package hostimpl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"harness-go/pkg/toolapi"
)

// Options Host 依赖（nil 项表示未接线，调用时返回 ErrNotImplemented）。
type Options struct {
	// WorkDir 工作区绝对根路径（固定项目级，不做会话级动态根）。
	WorkDir string
	// Settings 只读配置快照（可为 nil）。
	Settings map[string]any
	// Commands 子进程执行（受审批约束）。
	Commands toolapi.CommandRunner
	// Models 模型调用（受配额约束）。
	Models toolapi.LLM
	// Blobs 会话级 CAS（需按会话注入，A 阶段由调用方决定）。
	Blobs toolapi.Blobs
	// Events 事件发布（per-Run）。
	Events toolapi.Events
	// ChildRunner 嵌套 Run 派生器（F：subagent/collaborator；后置注入打破构造环）。
	ChildRunner toolapi.ChildRunner
	// Tasks 长任务状态机（G：long-task；SetTasks 注入）。
	Tasks toolapi.TaskManager
	// Snapshots 快照存储（G：fs 写入前/后登记；SetSnapshots 注入）。
	Snapshots toolapi.SnapshotStore
	// Bundles 会话导出包（G：session-bundle；SetBundles 注入）。
	Bundles toolapi.BundleStore
	// Artifacts 会话视觉资产（2026-12：browser_screenshot 中间产物；SetArtifacts 注入）。
	//
	// 可选能力：未注入时 Artifacts() 返回 nil，插件据此走显式 path 或诚实报错。
	Artifacts toolapi.ArtifactStore
	// BrowserSessions 浏览器会话控制器（browser_open/attach/close 的宿主；SetBrowserSessions 注入）。
	//
	// 用 any 而非强类型接口的原因：hostimpl 不应反向依赖 internal/plugins/browser
	// （那会形成 tools → plugins → tools 的循环）。插件侧用类型断言取自己需要的能力
	// （见 plugins/browser/session_tools.go 的 managerOf），与本包无编译期耦合。
	BrowserSessions any
	// ToolSpecsFn 工具规格读取源（lookup_tool 的 schema 真源；SetToolSpecs 注入）。
	// 接 registry.Specs —— 直接读注册表，不另建副本。
	ToolSpecsFn func() []toolapi.Spec
	// SessionToolSpecsFn 会话级工具规格投影源（lookup_tool 名录按会话可见集投影）。
	//
	// 返回 (specs, ok)：ok=false 表示「无法判定本次会话的可见集」（无 CallInfo 会话、
	// 会话查询失败、设备归属解析失败）。装配层必须据此 fail-closed，
	// 绝不可回落 ToolSpecsFn 的全量 —— 那正是事故里模型看到 run_command 的原因。
	SessionToolSpecsFn func(ctx context.Context) ([]toolapi.Spec, bool)
	// MemoryIndexFn 记忆写后索引同步（memory 插件的 IndexMemoryer 端口；SetMemoryIndexer 注入）。
	MemoryIndexFn func(ctx context.Context, layer, fileName string) (bool, string)
	// Images 图像能力（D：generate_image / recognize_image；SetImages 注入）。
	// 为可选能力：未注入时 Images() 返回 nil，插件据此返回「图像能力未启用」的诚实错误。
	Images toolapi.ImageProvider
	// CommandEnvWhitelist 子进程继承的宿主环境变量键。
	CommandEnvWhitelist []string
}

// Host toolapi.Host 实现。
type Host struct {
	opts Options
	ws   *workspace
	cfg  *config
}

// New 创建 Host（工作目录为空时取进程当前目录）。
func New(opts Options) *Host {
	root := opts.WorkDir
	if root == "" {
		root, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return &Host{
		opts: opts,
		ws:   &workspace{root: root},
		cfg:  &config{values: opts.Settings},
	}
}

// Workspace 实现 toolapi.Host。
func (h *Host) Workspace() toolapi.Workspace { return h.ws }

// Exec 实现 toolapi.Host。
func (h *Host) Exec() toolapi.CommandRunner {
	if h.opts.Commands == nil {
		return commandStub{}
	}
	return h.opts.Commands
}

// LLM 实现 toolapi.Host。
func (h *Host) LLM() toolapi.LLM {
	if h.opts.Models == nil {
		return llmStub{}
	}
	return h.opts.Models
}

// Blobs 实现 toolapi.Host。
func (h *Host) Blobs() toolapi.Blobs {
	if h.opts.Blobs == nil {
		return blobsStub{}
	}
	return h.opts.Blobs
}

// Events 实现 toolapi.Host。
func (h *Host) Events() toolapi.Events {
	if h.opts.Events == nil {
		return eventsStub{}
	}
	return h.opts.Events
}

// Config 实现 toolapi.Host。
func (h *Host) Config() toolapi.Config { return h.cfg }

// Spawn 实现 toolapi.ChildRunner（阶段 F 填实；未注入时诚实报错）。
func (h *Host) Spawn() toolapi.ChildRunner {
	if h.opts.ChildRunner == nil {
		return childRunnerStub{}
	}
	return h.opts.ChildRunner
}

// SetChildRunner 后置注入嵌套 Run 派生器（构造环：host → registry → engine → host）。
func (h *Host) SetChildRunner(cr toolapi.ChildRunner) { h.opts.ChildRunner = cr }

// SetCommandRunner 后置注入命令执行器（阶段 F）。
func (h *Host) SetCommandRunner(cr toolapi.CommandRunner) { h.opts.Commands = cr }

// SetLLM 后置注入模型调用（阶段 F）。
func (h *Host) SetLLM(l toolapi.LLM) { h.opts.Models = l }

// SetEvents 后置注入事件发布（阶段 F）。
func (h *Host) SetEvents(e toolapi.Events) { h.opts.Events = e }

// Images 可选图像能力（阶段 D：generate_image / recognize_image）。
// 未注入时返回 nil —— 这是**诚实的缺失信号**，插件据此返回「图像能力未启用」。
// 注意：本方法不在 toolapi.Host 接口内，通过 toolapi.ImageHost 类型断言获取。
func (h *Host) Images() toolapi.ImageProvider { return h.opts.Images }

// SetImages 后置注入图像能力（阶段 D）。
func (h *Host) SetImages(p toolapi.ImageProvider) { h.opts.Images = p }

// Tasks 实现 toolapi.Host（阶段 G 填实；未注入时诚实报错）。
func (h *Host) Tasks() toolapi.TaskManager {
	if h.opts.Tasks == nil {
		return taskManagerStub{}
	}
	return h.opts.Tasks
}

// SetTasks 后置注入长任务状态机（阶段 G）。
func (h *Host) SetTasks(m toolapi.TaskManager) { h.opts.Tasks = m }

// Snapshots 实现 toolapi.Host（阶段 G 填实；未注入时诚实报错）。
func (h *Host) Snapshots() toolapi.SnapshotStore {
	if h.opts.Snapshots == nil {
		return snapshotStoreStub{}
	}
	return h.opts.Snapshots
}

// SetSnapshots 后置注入快照存储（阶段 G）。
func (h *Host) SetSnapshots(st toolapi.SnapshotStore) { h.opts.Snapshots = st }

// SetBundles 后置注入会话导出包（阶段 G）。
func (h *Host) SetBundles(st toolapi.BundleStore) { h.opts.Bundles = st }

// SetArtifacts 后置注入会话视觉资产存储（2026-12：browser_screenshot 中间产物）。
//
// 刻意允许 nil（未注入时 Artifacts() 返回 nil）：资产化是**增强**而非必需能力，
// 未接线时 browser_screenshot 退化为「必须显式传 path」，不会静默改写工作区。
func (h *Host) SetArtifacts(st toolapi.ArtifactStore) { h.opts.Artifacts = st }

// Artifacts 实现 toolapi.Host。
//
// 与 Snapshots/Bundles 不同，未注入时返回 **nil 而非 stub**：
// 插件据此分支（nil = 该部署没有资产化能力），比调用一个必然失败的方法更清晰。
func (h *Host) Artifacts() toolapi.ArtifactStore { return h.opts.Artifacts }

// SetBrowserSessions 后置注入浏览器会话控制器（browser_open/attach/close）。
//
// 后置注入的原因：Manager 需要读 config 的 browser.executable，
// 而 Host 在更早处构造；两者在同一装配函数内不同段落才就绪。
func (h *Host) SetBrowserSessions(c any) { h.opts.BrowserSessions = c }

// BrowserSessions 返回浏览器会话控制器（未注入时返回 nil）。
//
// 返回 nil 的语义是「本部署没有浏览器会话能力」，插件据此**明确报错**，
// 而不是伪装成"会话不存在"（后者会让排查方向完全跑偏）。
func (h *Host) BrowserSessions() any { return h.opts.BrowserSessions }

// Bundles 实现 toolapi.Host（阶段 G 填实；未注入时诚实报错）。
func (h *Host) Bundles() toolapi.BundleStore {
	if h.opts.Bundles == nil {
		return bundlesStub{}
	}
	return h.opts.Bundles
}

// ToolSpecs 实现 toolapi.ToolCatalogHost：返回全部已注册工具规格。
//
// 这是 lookup_tool 的**唯一 schema 真源**——直接读注册表快照，不另建副本，
// 避免"目录与注册表各存一份、逐步漂移"。
//
// 未注入时返回 nil：lookup_tool 会据此如实报「注册表为空」，
// 而不是伪造一份空目录让调用方以为"工具本来就没有"。
func (h *Host) ToolSpecs() []toolapi.Spec {
	if h.opts.ToolSpecsFn == nil {
		return nil
	}
	return h.opts.ToolSpecsFn()
}

// SetToolSpecs 后置注入工具规格读取源（装配点接 registry.Specs）。
func (h *Host) SetToolSpecs(fn func() []toolapi.Spec) { h.opts.ToolSpecsFn = fn }

// ToolSpecsForSession 实现 toolapi.SessionToolCatalogHost：返回本次会话实际可用的工具规格。
//
// 为什么与 ToolSpecs 分开：ToolSpecs 是「注册表全量」（schema 真源，随改档即时生效），
// 而本方法是「按会话归属设备 capabilities 投影后的可见集」。lookup_tool 的名录必须用后者，
// 否则会把本设备没装的工具列成可用（端侧硬闸 device_tool_not_installed，调用必失败）。
//
// 🚨 fail-closed：未注入投影源、或无会话上下文（CallInfo.SessionID 为空）、
// 或投影源自己判不出（ok=false）时一律返回 ok=false。
// 调用方（lookup_tool）据此**少给**（显式告知无法判定），绝不回落全量。
func (h *Host) ToolSpecsForSession(ctx context.Context) ([]toolapi.Spec, bool) {
	if h.opts.SessionToolSpecsFn == nil {
		return nil, false
	}
	if ctx == nil {
		return nil, false
	}
	// 无会话锚点的调用（如测试直调、后台任务）无法投影 —— 老实说"判不了"。
	if toolapi.CallInfoFrom(ctx).SessionID == "" {
		return nil, false
	}
	return h.opts.SessionToolSpecsFn(ctx)
}

// SetToolSpecsForSession 后置注入会话级工具规格投影源（装配点接 ToolView 投影闭包）。
func (h *Host) SetToolSpecsForSession(fn func(ctx context.Context) ([]toolapi.Spec, bool)) {
	h.opts.SessionToolSpecsFn = fn
}

// IndexMemoryFile 实现 toolapi.MemoryIndexer：写后同步单条记忆进检索索引。
//
// 只同步索引、不碰注入：注入快照在 Run 边界冻结（见 toolapi.MemoryIndexer 注释）。
func (h *Host) IndexMemoryFile(ctx context.Context, layer, fileName string) (bool, string) {
	if h.opts.MemoryIndexFn == nil {
		// 未接线：如实告知"仅落盘"，绝不假装已进索引。
		return false, "索引同步能力未接线（本条已落盘，将在下次启动时同步）"
	}
	ok, msg := h.opts.MemoryIndexFn(ctx, layer, fileName)
	return ok, msg
}

// SetMemoryIndexer 后置注入记忆索引同步器（装配点接 MemorySyncer）。
func (h *Host) SetMemoryIndexer(fn func(ctx context.Context, layer, fileName string) (bool, string)) {
	h.opts.MemoryIndexFn = fn
}

// ============ Workspace（沙箱实现） ============

// workspace 受沙箱约束的文件访问实现。
//
// 双根设计（2026-11 目录选择放开）：
//   - root：**进程级默认根**（main.go 注入的启动目录）。无 ctx 根时一律用它，
//     保证所有既有调用点（未接会话上下文的测试、后台任务）行为完全不变；
//   - ctx 根：由 tools.Runner 按会话 project_dir 注入（toolapi.WithWorkspaceRoot）。
//     带 ctx 的方法优先采用它，从而让「用户选的目录」真正成为执行根。
//
// 🚨 安全铁律：无论用哪个根，绝对路径拒绝 + `..` 上跳拒绝 + 前缀归属校验三道
// 防护必须原样保留。ctx 根只改变沙箱基准，绝不扩大授权范围。
type workspace struct{ root string }

// Root 实现 toolapi.Workspace。
//
// 注意：本方法无 ctx 参数，只能返回**进程级默认根**。需要会话根的场景请用
// RootFor(ctx)（见 ContextWorkspace 接口），fs 插件的 glob/grep 已按此切换。
func (w *workspace) Root() string { return w.root }

// RootFor 返回本次调用实际生效的执行根（ctx 有会话根则用它，否则回落进程根）。
func (w *workspace) RootFor(ctx context.Context) string {
	if r, ok := toolapi.WorkspaceRootFrom(ctx); ok {
		return r
	}
	return w.root
}

// Resolve 实现 toolapi.Workspace：拒绝绝对路径与越界路径。
func (w *workspace) Resolve(rel string) (string, error) {
	return w.resolveIn(w.root, rel)
}

// ResolveFor 同 Resolve，但按 ctx 会话根解析。
func (w *workspace) ResolveFor(ctx context.Context, rel string) (string, error) {
	return w.resolveIn(w.RootFor(ctx), rel)
}

// resolveIn 在有根 base 下解析 rel（三道沙箱防护的唯一实现）。
func (w *workspace) resolveIn(base, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" || rel == "." {
		return base, nil
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: 不允许绝对路径 %q", toolapi.ErrInvalidArgs, rel)
	}
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: 路径越界 %q", toolapi.ErrInvalidArgs, rel)
	}
	abs := filepath.Join(base, clean)
	baseWithSep := base + string(filepath.Separator)
	if abs != base && !strings.HasPrefix(abs, baseWithSep) {
		return "", fmt.Errorf("%w: 路径越界 %q", toolapi.ErrInvalidArgs, rel)
	}
	return abs, nil
}

// ReadFile 实现 toolapi.Workspace。
//
// 🔴 能力代理（2026-12）：ctx 带 CapabilityProxy 时转发到端侧执行
// （见 proxy_ctx.go 的三条规则）。未注入时行为与本改造前**逐字一致**。
func (w *workspace) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	if proxy, ok := CapabilityProxyFrom(ctx); ok {
		return proxy.ReadFile(ctx, rel)
	}
	abs, err := w.ResolveFor(ctx, rel)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(abs)
}

// WriteFile 实现 toolapi.Workspace。
//
// 🔴 能力代理：ctx 带 CapabilityProxy 时转发到端侧执行。
// 这是「知识索引留服务端、文件内容落用户机器」的关键一跳。
func (w *workspace) WriteFile(ctx context.Context, rel string, data []byte, perm fs.FileMode) error {
	if proxy, ok := CapabilityProxyFrom(ctx); ok {
		return proxy.WriteFile(ctx, rel, data)
	}
	abs, err := w.ResolveFor(ctx, rel)
	if err != nil {
		return err
	}
	if perm == 0 {
		perm = 0o644
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	return os.WriteFile(abs, data, perm)
}

// List 实现 toolapi.Workspace。
//
// 🔴 能力代理：ctx 带 CapabilityProxy 时转发到端侧执行。
// 代理只返回名字，本处补齐 toolapi.Entry 的其余字段（服务端无法得知
// 端侧文件的真实大小/时间，故留零值而不是伪造——伪造会让模型误判）。
func (w *workspace) List(ctx context.Context, rel string) ([]toolapi.Entry, error) {
	if proxy, ok := CapabilityProxyFrom(ctx); ok {
		names, err := proxy.List(ctx, rel)
		if err != nil {
			return nil, err
		}
		out := make([]toolapi.Entry, 0, len(names))
		for _, name := range names {
			out = append(out, toolapi.Entry{
				Path: filepath.ToSlash(filepath.Join(filepath.Clean(rel), name)),
				// IsDir 保守置 false：远端原语只回名字。需要判断时上层用 Stat。
				IsDir: false,
			})
		}
		return out, nil
	}
	abs, err := w.ResolveFor(ctx, rel)
	if err != nil {
		return nil, err
	}
	items, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	out := make([]toolapi.Entry, 0, len(items))
	for _, it := range items {
		info, iErr := it.Info()
		if iErr != nil {
			continue
		}
		out = append(out, toolapi.Entry{
			Path:    filepath.ToSlash(filepath.Join(filepath.Clean(rel), it.Name())),
			IsDir:   it.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Mode:    info.Mode(),
		})
	}
	return out, nil
}

// Stat 实现 toolapi.Workspace。
func (w *workspace) Stat(ctx context.Context, rel string) (toolapi.Entry, error) {
	abs, err := w.ResolveFor(ctx, rel)
	if err != nil {
		return toolapi.Entry{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return toolapi.Entry{}, err
	}
	return toolapi.Entry{
		Path:    filepath.ToSlash(filepath.Clean(rel)),
		IsDir:   info.IsDir(),
		Size:    info.Size(),
		ModTime: info.ModTime(),
		Mode:    info.Mode(),
	}, nil
}

// Remove 实现 toolapi.Workspace。
func (w *workspace) Remove(ctx context.Context, rel string) error {
	base := w.RootFor(ctx)
	abs, err := w.resolveIn(base, rel)
	if err != nil {
		return err
	}
	if abs == base {
		return fmt.Errorf("%w: 不允许删除工作区根", toolapi.ErrInvalidArgs)
	}
	return os.RemoveAll(abs)
}

// Exists 实现 toolapi.Workspace。
func (w *workspace) Exists(ctx context.Context, rel string) (bool, error) {
	abs, err := w.ResolveFor(ctx, rel)
	if err != nil {
		return false, err
	}
	_, sErr := os.Stat(abs)
	if sErr == nil {
		return true, nil
	}
	if os.IsNotExist(sErr) {
		return false, nil
	}
	return false, sErr
}

// 编译期断言：支持 ctx 感知的执行根（供 fs 插件 glob/grep 使用）。
var _ toolapi.ContextWorkspace = (*workspace)(nil)

// ============ Config（只读视图） ============

type config struct{ values map[string]any }

// Get 实现 toolapi.Config。
func (c *config) Get(key string) (json.RawMessage, bool) {
	v, ok := c.values[key]
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return json.RawMessage(b), true
}

// String 实现 toolapi.Config。
func (c *config) String(key, def string) string {
	if v, ok := c.values[key]; ok {
		if s, isStr := v.(string); isStr {
			return s
		}
		return fmt.Sprint(v)
	}
	return def
}

// Bool 实现 toolapi.Config。
func (c *config) Bool(key string, def bool) bool {
	switch v := c.values[key].(type) {
	case bool:
		return v
	case string:
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

// Int 实现 toolapi.Config。
func (c *config) Int(key string, def int) int {
	switch v := c.values[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// Snapshot 实现 toolapi.Config。
func (c *config) Snapshot() map[string]any {
	out := make(map[string]any, len(c.values))
	for k, v := range c.values {
		out[k] = v
	}
	return out
}

// ============ 未接线 / 占位桩 ============

type commandStub struct{}

func (commandStub) Run(context.Context, toolapi.CommandRequest) (toolapi.CommandResult, error) {
	return toolapi.CommandResult{}, fmt.Errorf("%w: 子进程执行未接线（阶段 F）", toolapi.ErrNotImplemented)
}

type llmStub struct{}

func (llmStub) Chat(context.Context, toolapi.LLMRequest) (toolapi.LLMResponse, error) {
	return toolapi.LLMResponse{}, fmt.Errorf("%w: 模型调用未接线（阶段 F）", toolapi.ErrNotImplemented)
}

type blobsStub struct{}

func (blobsStub) Put(context.Context, string, io.Reader) (toolapi.BlobRef, error) {
	return toolapi.BlobRef{}, fmt.Errorf("%w: blob 存储未接线（阶段 F）", toolapi.ErrNotImplemented)
}

func (blobsStub) Open(context.Context, string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("%w: blob 存储未接线（阶段 F）", toolapi.ErrNotImplemented)
}

func (blobsStub) Stat(context.Context, string) (toolapi.BlobInfo, error) {
	return toolapi.BlobInfo{}, fmt.Errorf("%w: blob 存储未接线（阶段 F）", toolapi.ErrNotImplemented)
}

type eventsStub struct{}

func (eventsStub) Publish(context.Context, string, string, any) error {
	return fmt.Errorf("%w: 事件发布未接线（阶段 F）", toolapi.ErrNotImplemented)
}

type childRunnerStub struct{}

func (childRunnerStub) Spawn(context.Context, toolapi.SpawnRequest) (toolapi.ChildRun, error) {
	return nil, fmt.Errorf("%w: 嵌套 Run 未接线（subagent 不可用）", toolapi.ErrNotImplemented)
}

func (childRunnerStub) Get(string) (toolapi.ChildRun, bool) { return nil, false }

type taskManagerStub struct{}

func (taskManagerStub) Start(context.Context, toolapi.TaskSpec) (toolapi.Task, error) {
	return nil, fmt.Errorf("%w: 长任务（Host.Tasks）阶段 G 填实", toolapi.ErrNotImplemented)
}

func (taskManagerStub) Get(string) (toolapi.Task, bool) { return nil, false }

func (taskManagerStub) List() []toolapi.Task { return nil }

func (taskManagerStub) Checkpoint(context.Context, string) (toolapi.TaskCheckpoint, error) {
	return toolapi.TaskCheckpoint{}, fmt.Errorf("%w: 长任务检查点（Host.Tasks）阶段 G 填实", toolapi.ErrNotImplemented)
}

type snapshotStoreStub struct{}

func (snapshotStoreStub) Create(context.Context, []string) (toolapi.SnapshotRef, error) {
	return toolapi.SnapshotRef{}, fmt.Errorf("%w: 快照（Host.Snapshots）阶段 G 填实", toolapi.ErrNotImplemented)
}

func (snapshotStoreStub) Restore(context.Context, toolapi.SnapshotRef) error {
	return fmt.Errorf("%w: 快照回滚（Host.Snapshots）阶段 G 填实", toolapi.ErrNotImplemented)
}

func (snapshotStoreStub) List(context.Context) ([]toolapi.SnapshotRef, error) {
	return nil, nil
}

type bundlesStub struct{}

func (bundlesStub) Export(context.Context, string) (toolapi.BundleInfo, error) {
	return toolapi.BundleInfo{}, fmt.Errorf("%w: 会话导出（Host.Bundles）阶段 G 填实", toolapi.ErrNotImplemented)
}

func (bundlesStub) Import(context.Context, string) (toolapi.BundleInfo, error) {
	return toolapi.BundleInfo{}, fmt.Errorf("%w: 会话导入（Host.Bundles）阶段 G 填实", toolapi.ErrNotImplemented)
}

func (bundlesStub) List(context.Context, string) ([]toolapi.BundleInfo, error) {
	return nil, nil
}

// 保证编译期接口对齐（防止契约漂移）。
var (
	_ toolapi.Host      = (*Host)(nil)
	_ toolapi.Workspace = (*workspace)(nil)
	_ toolapi.Config    = (*config)(nil)
)

// 避免未使用导入（time 供 BlobInfo / Entry 使用已在其他文件）。
var _ = time.Time{}
