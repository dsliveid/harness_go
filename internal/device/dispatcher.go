package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
)

// ============ 任务派发器（阶段 C-4） ============
//
// 职责边界（严格遵守既定不变量，勿扩展）：
//   - 只做「派发 → 进度 → 终态收敛」，**绝不落库**（tool_events 由引擎写；
//     端侧永不直写 DB = 不变量 1）
//   - `task_id` 恒等于 `tool_event_id`：端侧据此做幂等去重，服务端据此收敛结果
//     （断线重派、结果重复上报都安全）
//   - 端侧结果一律 `source_trust=untrusted`（不变量 4）：端侧自述的 trusted 被强制覆盖，
//     供阶段 F 复检
//   - 端侧不在线 / 写失败 → **立即**返回 Degraded 结果，绝不等 deadline（不变量 5：
//     静默降级，不向用户报错）
//   - deadline 到期 → Status=timeout，绝不悬空等待
//   - 任务族帧（progress / result）由本文件作为网关 FrameHandler 消费

// 端侧任务终态字符串（TaskResultPayload.Status 的冻结取值，禁止扩展语义）。
const (
	// TaskStatusSuccess 端侧执行成功。
	TaskStatusSuccess = "success"
	// TaskStatusFailed 端侧执行失败。
	TaskStatusFailed = "failed"
	// TaskStatusCancelled 端侧主动取消（端侧被用户中断）。
	TaskStatusCancelled = "cancelled"
)

// 派发失败原因（写入 TaskResult.Error，便于审计与前端提示；不含用户可见措辞）。
const (
	// TaskErrorUnavailable 无在线执行设备（调用方应静默降级本地执行）。
	TaskErrorUnavailable = "device_unavailable"
	// TaskErrorOffline 派发后设备离线/断连。
	TaskErrorOffline = "device_offline"
	// TaskErrorTimeout 超过 deadline 未回终态。
	TaskErrorTimeout = "device_timeout"
	// TaskErrorSendFailed 帧写出失败（通常是端侧已断开）。
	TaskErrorSendFailed = "device_send_failed"
	// TaskErrorMalformed 端侧回报的终态不完整。
	TaskErrorMalformed = "device_bad_result"
	// TaskErrorToolNotInstalled 目标设备未安装该工具（**不可重试**，且**绝不降级/换设备**）。
	TaskErrorToolNotInstalled = "device_tool_not_installed"
)

// 派发默认参数。
const (
	// DefaultTaskTTL 任务派发默认超时（对齐 config.devices.task_ttl_s 缺省值 600s）。
	DefaultTaskTTL = 600 * time.Second
	// dispatchHistoryLimit 幂等缓存条目上限（超出按最旧淘汰）。
	dispatchHistoryLimit = 256
	// dispatchHistoryTTL 幂等缓存存活时长（到期自动失效，允许同 task_id 重派）。
	dispatchHistoryTTL = 5 * time.Minute
	// pendingProgressLimit 单任务保留的进度块上限（防止长任务内存膨胀）。
	pendingProgressLimit = 32
)

// ErrDeviceUnavailable 无可用在线执行设备（调用方据此静默降级本地执行，不向用户报错）。
var ErrDeviceUnavailable = errors.New("device: 无在线执行设备")

// ErrTaskInFlight 同一 task_id 正在执行中（服务端幂等保护，避免重复执行）。
var ErrTaskInFlight = errors.New("device: 同一 task_id 正在执行")

// ErrToolNotInstalled 目标设备未安装要派发的工具（**不可重试**：重派/换设备都无意义）。
//
// 🚨 必须与 ErrDeviceUnavailable 严格区分（P3-3 派发闸门铁律）：
//   - ErrDeviceUnavailable = 端侧不可用 → 调用方**静默降级**本地执行（不变量 5）；
//   - ErrToolNotInstalled  = 设备是好的，只是没装这个工具 → **禁止**降级本地
//     （等于在错误的机器上执行），也**禁止**改派其他设备（等于越权改派）。
//
// 若不区分的后果：模型调了一个端侧未装的工具，服务端"好心"降级到本地执行，
// 用户在手机空间里让 Agent 改文件，结果动的却是服务端工作区（执行面失真）。
var ErrToolNotInstalled = errors.New("device: 目标设备未安装该工具")

// TaskRequest 任务派发请求（由执行面路由 tools/device_runner 构造）。
type TaskRequest struct {
	// TaskID 任务 ID，**必须等于 ToolEventID**（为空时从 ToolEventID 推导）。
	TaskID string
	// RunID 所属 Run。
	RunID string
	// ToolEventID 工具事件 ID（幂等键，落库主键）。
	ToolEventID string
	// ToolName 工具名（端侧据此分发实现）。
	ToolName string
	// Args 工具参数（原样透传，合法性在此校验）。
	Args json.RawMessage
	// DeviceID 指定执行设备（空 = 自动挑选在线设备）。
	DeviceID string
	// Timeout 覆盖默认 TaskTTL（0 = 用 Dispatcher 配置值）。
	Timeout time.Duration
	// WorkspaceRoot 会话工作区根（**端侧机器上的**绝对路径，由执行面路由解析后透传）。
	//
	// 仅作为端侧 glob/grep 的**默认扫描基准**（模型未显式传 path 时使用），
	// 🚨 绝不是端侧白名单授权：归属判定仍由端侧 Policy 三闸负责，
	// 服务端只保证形状合法（绝对路径、无 ".." 段），绝不跨机 stat。
	// 为空 = 不下发（omitempty 使旧端侧可原样解析）。
	WorkspaceRoot string
	// SessionID 会话 ID（2026-12，截图资产化需要）。
	//
	// 仅用于端侧把中间产物落到**会话隔离域**（artifacts），而不是用户项目目录。
	// 🚨 不是授权：不参与任何白名单判定，端侧负责校验取值形状。
	// 为空 = 不下发（旧端侧忽略，端侧回落 run_id 派生的临时键）。
	SessionID string
	// OnProgress 进度回调（可选；为 nil 时用 Dispatcher 级回调）。
	OnProgress func(TaskProgressPayload)
}

// normalized 补全幂等键（task_id 与 tool_event_id 互为兜底）。
func (r TaskRequest) normalized() TaskRequest {
	if r.TaskID == "" {
		r.TaskID = strings.TrimSpace(r.ToolEventID)
	}
	if r.ToolEventID == "" {
		r.ToolEventID = r.TaskID
	}
	return r
}

// TaskResult 任务终态收敛结果。
type TaskResult struct {
	// TaskID 任务 ID（= tool_event_id）。
	TaskID string
	// DeviceID 实际执行设备（降级时为空）。
	DeviceID string
	// Status 归一化后的工具事件状态（ok / error / timeout）。
	Status model.ToolEventStatus
	// Result 端侧返回的结果 JSON（成功时）。
	Result json.RawMessage
	// Error 失败原因（TaskError* 或端侧自报原因）。
	Error string
	// SourceTrust 来源可信度：端侧结果恒 untrusted，降级时亦为 untrusted（无结果可比）。
	SourceTrust model.TrustLevel
	// Degraded 端侧不可用，调用方应静默降级本地执行（不变量 5）。
	Degraded bool
	// Timeout 是否因 deadline 到期而失败。
	Timeout bool
	// Attempt 实际派发次数（>=1；选中设备写失败会换设备重试）。
	Attempt int
	// Duration 端侧实际耗时（从派发到收敛）。
	Duration time.Duration
}

// DevicePickFunc 选择执行设备的策略（C-5 会按能力/负载实现；nil 时取首个在线设备）。
//
// 返回 ok=false 表示「无可派发设备」；返回的设备若已离线，派发器会继续尝试其它在线设备。
type DevicePickFunc func(ctx context.Context, req TaskRequest) (deviceID string, ok bool)

// DeviceToolsFunc 查询「某设备已安装了哪些工具」的回调（P3-3 派发闸门）。
//
// 返回该设备的**已装工具名清单**（裸名，如 "read_file"；服务端会同时兼容 "tool:read_file"）。
// 与 service.DeviceService.PluginKeys 同源：dispatcher 是纯协议层，**绝不直接查库**，
// 数据来源由装配点（cmd/harness-go）注入。
//
// 返回 error 表示「查不清」——派发器据此按「未确认安装」处理（fail-closed，宁可拒绝派发）。
type DeviceToolsFunc func(ctx context.Context, deviceID string) ([]string, error)

// DispatcherOptions 派发器依赖。
type DispatcherOptions struct {
	Log *slog.Logger
	// Hub 在线连接注册表（必填）。
	Hub *Hub
	// TaskTTL 默认派发超时（<=0 回退 DefaultTaskTTL）。
	TaskTTL time.Duration
	// Pick 设备选择策略（nil = 取首个在线设备，按 ID 排序保证稳定）。
	Pick DevicePickFunc
	// OnProgress 进度回调（兜底 TaskRequest.OnProgress；C-5 接事件总线）。
	OnProgress func(ctx context.Context, deviceID string, p TaskProgressPayload)
	// Now 时钟注入（测试用；缺省 time.Now）。
	Now func() time.Time
	// DeviceTools 查询设备已装工具清单（P3-3 派发闸门；nil = **不过滤**，保持改造前行为）。
	//
	// 🚨 向后兼容铁律：为 nil 时**必须**完全保持改造前语义（只看在线，不看装没装）。
	// 大量既有测试与 device-e2e 不注入它；改动这个默认行为会造成大面积回归。
	DeviceTools DeviceToolsFunc
}

// Dispatcher 端侧任务派发器（实现网关 FrameHandler 与待派发计数）。
type Dispatcher struct {
	log         *slog.Logger
	hub         *Hub
	taskTTL     time.Duration
	pick        DevicePickFunc
	onProgress  func(ctx context.Context, deviceID string, p TaskProgressPayload)
	now         func() time.Time
	deviceTools DeviceToolsFunc

	mu      sync.Mutex
	pending map[string]*pendingTask
	history map[string]historyEntry
	closed  bool
}

// pendingTask 在途任务的收敛状态（ch 缓冲 1，终态只写一次）。
type pendingTask struct {
	taskID      string
	runID       string
	toolEventID string
	deviceID    string
	attempt     int
	started     time.Time
	deadline    time.Time
	onProgress  func(TaskProgressPayload)

	progress []TaskProgressPayload

	once sync.Once
	ch   chan TaskResult
}

// finish 收敛终态（幂等：重复调用只有首次生效）；返回本次写入的结果，
// 若已被更早的结果抢先收敛，则返回零值 TaskResult（TaskID 为空）。
func (t *pendingTask) finish(res TaskResult) TaskResult {
	var out TaskResult
	t.once.Do(func() {
		out = res
		select {
		case t.ch <- res:
		default:
			// ch 容量 1 且只会写一次，理论不可达；兜底避免阻塞
		}
	})
	return out
}

// historyEntry 幂等缓存条目。
type historyEntry struct {
	res TaskResult
	at  time.Time
}

// NewDispatcher 创建派发器。
func NewDispatcher(opts DispatcherOptions) *Dispatcher {
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ttl := opts.TaskTTL
	if ttl <= 0 {
		ttl = DefaultTaskTTL
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Dispatcher{
		log:         log,
		hub:         opts.Hub,
		taskTTL:     ttl,
		pick:        opts.Pick,
		onProgress:  opts.OnProgress,
		now:         now,
		deviceTools: opts.DeviceTools,
		pending:     make(map[string]*pendingTask),
		history:     make(map[string]historyEntry),
	}
}

// TaskTTL 默认派发超时。
func (d *Dispatcher) TaskTTL() time.Duration { return d.taskTTL }

// Dispatch 派发任务并等待终态。
//
// 返回约定（调用方据此实现静默降级，勿在 UI 暴露错误）：
//   - 成功派发 → (TaskResult, nil)；Status ∈ {ok, error, timeout}
//   - 无在线设备 / 全部写失败 → (TaskResult{Degraded:true}, ErrDeviceUnavailable)
//   - 同一 task_id 在途 → (TaskResult{}, ErrTaskInFlight)
//   - ctx 取消 → (TaskResult{}, ctx.Err())
//   - 参数非法 → apperr（CodeInvalidArgument / CodeToolBadArgs）
func (d *Dispatcher) Dispatch(ctx context.Context, req TaskRequest) (TaskResult, error) {
	req = req.normalized()
	if req.TaskID == "" {
		return TaskResult{}, apperr.New(apperr.CodeInvalidArgument, "任务缺少 task_id")
	}
	if len(req.Args) > 0 && !json.Valid(req.Args) {
		return TaskResult{}, apperr.New(apperr.CodeToolBadArgs, "工具参数不是合法 JSON")
	}
	// 幂等：已收敛过的同一 task_id 直接复用终态，不再派发（断线重派安全）
	if res, ok := d.cached(req.TaskID); ok {
		return res, nil
	}
	if d.isClosed() {
		return TaskResult{TaskID: req.TaskID, Degraded: true, Error: TaskErrorUnavailable},
			ErrDeviceUnavailable
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = d.taskTTL
	}
	now := d.now()
	task := &pendingTask{
		taskID:      req.TaskID,
		runID:       req.RunID,
		toolEventID: req.ToolEventID,
		started:     now,
		deadline:    now.Add(timeout),
		onProgress:  req.OnProgress,
		ch:          make(chan TaskResult, 1),
	}
	if err := d.register(task); err != nil {
		return TaskResult{}, err
	}
	defer d.removePending(req.TaskID)

	// P3-3 派发闸门：candidates 为空时会带回「为什么没有候选」（ErrToolNotInstalled / nil）
	sent, lastErr := d.sendToCandidates(ctx, task, req)
	if !sent {
		// 🚨 P3-3 派发闸门：设备在线但**没装该工具** → 明确失败。
		// 绝不降级本地（= 在错误的机器上执行），绝不改派其他设备（= 越权改派），
		// 也绝不标 Degraded（那会让上游静默降级）。文案含「未安装」+ 工具名 + 设备 ID，
		// 让模型理解重试无用，不再反复调用。
		if errors.Is(lastErr, ErrToolNotInstalled) {
			d.log.Warn("目标设备未安装该工具，拒绝派发（不可重试，不降级不改派）",
				"task_id", req.TaskID, "run_id", req.RunID,
				"tool", req.ToolName, "device_id", strings.TrimSpace(req.DeviceID))
			return TaskResult{
				TaskID:      req.TaskID,
				DeviceID:    strings.TrimSpace(req.DeviceID),
				Status:      model.ToolError,
				Error:       lastErr.Error(),
				SourceTrust: model.TrustUntrusted,
				Degraded:    false,
				Attempt:     task.attempt,
			}, lastErr
		}
		reason := TaskErrorSendFailed
		if lastErr == nil {
			reason = TaskErrorUnavailable
		}
		d.log.Warn("端侧任务派发失败，转静默降级",
			"task_id", req.TaskID, "run_id", req.RunID, "tool", req.ToolName, "reason", reason)
		return TaskResult{
			TaskID:      req.TaskID,
			DeviceID:    task.deviceID,
			Status:      model.ToolError,
			Error:       reason,
			SourceTrust: model.TrustUntrusted,
			Degraded:    true,
			Attempt:     task.attempt,
		}, ErrDeviceUnavailable
	}

	remaining := task.deadline.Sub(d.now())
	if remaining < 0 {
		remaining = 0
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()

	select {
	case res := <-task.ch:
		d.record(res)
		return res, nil
	case <-timer.C:
		return d.concludeTimeout(task), nil
	case <-ctx.Done():
		// 上层 Run 被取消：不判端侧失败，交由执行面按 cancelled 处理
		return TaskResult{}, ctx.Err()
	}
}

// sendToCandidates 依次尝试候选设备，返回是否成功写出派发帧。
//
// 第二个返回值在**没有候选**时可能是 ErrToolNotInstalled（P3-3 派发闸门），
// 由 Dispatch 据此判定「不可重试的明确失败」。
func (d *Dispatcher) sendToCandidates(ctx context.Context, task *pendingTask, req TaskRequest) (bool, error) {
	cands, candErr := d.candidates(ctx, req)
	if len(cands) == 0 {
		return false, candErr
	}
	var lastErr error
	attempt := 0
	for _, devID := range cands {
		conn, ok := d.hub.Get(devID)
		if !ok {
			// 刚离线：立即换下一台，不等 deadline（不变量 5）
			continue
		}
		attempt++
		env := MustEnvelope(MsgTaskDispatch, req.TaskID, TaskDispatchPayload{
			TaskID:      req.TaskID,
			RunID:       req.RunID,
			ToolEventID: req.ToolEventID,
			ToolName:    req.ToolName,
			Args:        req.Args,
			Deadline:    task.deadline.UnixMilli(),
			Attempt:     attempt,
			// 会话工作区根按原样透传（已由执行面路由做过形状校验），
			// 为空则 omitempty 不出现该键 → 旧端侧/旧服务端双向兼容。
			WorkspaceRoot: req.WorkspaceRoot,
			// 会话 ID 同理：仅用于端侧缓存目录隔离（截图等中间产物），不是授权。
			SessionID: req.SessionID,
		})
		// 信封层也带 run_id（协议形状已冻结，两处冗余便于端侧路由）
		env.RunID = req.RunID

		d.mu.Lock()
		task.deviceID = devID
		task.attempt = attempt
		d.mu.Unlock()

		if err := conn.Send(env); err != nil {
			lastErr = err
			d.log.Warn("任务派发帧写出失败，尝试下一台设备",
				"task_id", req.TaskID, "device_id", devID, "err", err)
			continue
		}
		return true, nil
	}
	return false, lastErr
}

// candidates 计算候选设备列表（稳定顺序：指定设备优先，其次按 ID 排序的在线设备）。
//
// 🚨 指定设备严格化（D7 执行面归属铁律）：显式传了 DeviceID 就**只认这台**，
// 离线时返回空集（→ 派发失败 → 上层明确报错），绝不回退到其他在线设备。
//
// 注意本函数自身一直是严格的；真正的归属断裂在**上游**：tools.DeviceRunner
// 构造 DeviceTask 时未填 DeviceID，导致这里 req.DeviceID 恒为空 → 走下面的
// `hub.IDs()` 分支（全部在线设备按 ID 排序取首个）。已在 device_runner.go
// 的 runOnDevice 里修好，本函数的严格语义是那条链路成立的前提。
//
// 🚨 P3-3 派发闸门：d.deviceTools 注入后，「设备是否装了该工具」也参与候选判定。
// 为什么必须做：注入侧（service.ToolView）已经只给模型看该设备真实装了的工具，
// 但模型仍可能凭历史上下文/猜测调一个未装的工具；若派发侧不拦住，就会被派出去，
// 端侧只能回「未实现该工具」，模型再反复重试 —— 白白烧掉多轮对话。
//
// 前提说明（服务端专属工具，如 spawn_subagent）：派发侧**不**做服务端专属判定，
// 因为调用方（tools.DeviceRunner）本就不会为其填 DeviceID（见 service.ToolView 的
// serverOnlyNote 机制）。若真有人给服务端专属工具指定了设备，这里会因「该设备没装
// 它」而明确失败 —— 方向是安全的（拒绝而非越权执行）。
//
// 第二个返回值仅在有候选但被闸门拒掉时非 nil（ErrToolNotInstalled）；
// 其它「没候选」的情形（未注入 / 设备离线）保持 nil，与改造前语义完全一致。
func (d *Dispatcher) candidates(ctx context.Context, req TaskRequest) ([]string, error) {
	if d.hub == nil {
		return nil, nil
	}
	if id := strings.TrimSpace(req.DeviceID); id != "" {
		if d.hub.Online(id) {
			// 指定设备在线：注入后还要确认「它装了该工具」。
			if !d.filterByTool(req) {
				return []string{id}, nil
			}
			installed, err := d.deviceHasTool(ctx, id, req.ToolName)
			if err != nil {
				// fail-closed：查不清就当没装（宁可拒绝派发，也不要在未确认的设备上执行）。
				return nil, fmt.Errorf("%w: 无法确认设备 %s 是否安装了工具 %s（%v）",
					ErrToolNotInstalled, id, req.ToolName, err)
			}
			if !installed {
				// 🚨 绝不改派其他设备：用户/会话指定的是这台，换机 = 执行面失真。
				return nil, fmt.Errorf("%w: 该工具（%s）未在设备 %s 上安装，未执行"+
					"（不可重试：请换用该设备已安装的工具，或先在设备上安装它；服务端不会改派其他设备）",
					ErrToolNotInstalled, req.ToolName, id)
			}
			return []string{id}, nil
		}
		// 指定设备离线：**不**回退到其他设备，返回空集让派发明确失败。
		d.log.Debug("指定执行设备不在线，拒绝回退其他设备",
			"task_id", req.TaskID, "device_id", id)
		return nil, nil
	}
	if !d.filterByTool(req) {
		// 未注入 DeviceTools（或无法判定工具名）→ 完全保持改造前行为。
		if d.pick != nil {
			if id, ok := d.pick(ctx, req); ok {
				if d.hub.Online(id) {
					return []string{id}, nil
				}
				// 策略选中的设备已离线：退化为「任一在线设备」，避免把可派发任务误降级
				d.log.Debug("策略选中的设备已离线，回退到其他在线设备",
					"task_id", req.TaskID, "picked", id)
			}
		}
		ids := d.hub.IDs()
		sort.Strings(ids)
		return ids, nil
	}

	// 自动挑选 + 闸门：在「策略首选 + 全量在线」里，只保留**装了该工具**的设备。
	//
	// 为什么允许在这里换设备（而指定设备时禁止）：自动挑选本就无归属，
	// 挑一台装了该工具的机器是正确的执行面；反过来「随便取一台在线的」才是失真。
	var cands []string
	seen := make(map[string]struct{}, 4)
	push := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		if !d.hub.Online(id) {
			return
		}
		installed, err := d.deviceHasTool(ctx, id, req.ToolName)
		if err != nil {
			d.log.Warn("自动挑选：无法确认设备是否安装该工具，跳过该设备（fail-closed）",
				"task_id", req.TaskID, "device_id", id, "tool", req.ToolName, "err", err)
			return
		}
		if !installed {
			d.log.Debug("自动挑选：设备未安装该工具，跳过",
				"task_id", req.TaskID, "device_id", id, "tool", req.ToolName)
			return
		}
		seen[id] = struct{}{}
		cands = append(cands, id)
	}
	if d.pick != nil {
		if id, ok := d.pick(ctx, req); ok {
			push(id)
		}
	}
	ids := d.hub.IDs()
	sort.Strings(ids)
	for _, id := range ids {
		push(id)
	}
	if len(cands) == 0 {
		// 明确报「没有已安装该工具的在线设备」，绝不回退到「随便取一个在线的」。
		return nil, fmt.Errorf("%w: 没有已安装工具（%s）的在线设备，未派发"+
			"（不可重试：请先在设备上安装该工具）", ErrToolNotInstalled, req.ToolName)
	}
	return cands, nil
}

// filterByTool 是否需要按「已装工具」过滤（P3-3）。
//
// 两个前置条件缺一不可：注入了 DeviceTools、工具名非空。任一缺失都**不过滤**，
// 保证改造前行为 100% 不变（大量既有测试与 device-e2e 不注入 DeviceTools）。
func (d *Dispatcher) filterByTool(req TaskRequest) bool {
	return d.deviceTools != nil && strings.TrimSpace(req.ToolName) != ""
}

// deviceHasTool 判定某设备是否安装了指定工具（唯一判据实现，不重复前缀剥离逻辑）。
//
// 兼容两种清单口径（与 service.installedSet.hasTool 一致）：
//   - 裸名 `read_file`            —— DeviceService.PluginKeys 的返回口径
//   - `tool:read_file`            —— capabilities 表里剥掉 plugin: 后的写入口径
//   - `plugin:tool:read_file`     —— 未剥前缀的原始能力名（容错）
func (d *Dispatcher) deviceHasTool(ctx context.Context, deviceID, toolName string) (bool, error) {
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return true, nil
	}
	keys, err := d.deviceTools(ctx, deviceID)
	if err != nil {
		return false, err
	}
	want := []string{toolName, "tool:" + toolName, "plugin:tool:" + toolName}
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		for _, w := range want {
			if k == w {
				return true, nil
			}
		}
	}
	return false, nil
}

// concludeTimeout deadline 到期收敛为失败（若真实结果已抢先收敛，以真实结果为准）。
func (d *Dispatcher) concludeTimeout(task *pendingTask) TaskResult {
	timeoutRes := TaskResult{
		TaskID:      task.taskID,
		Status:      model.ToolTimeout,
		Error:       TaskErrorTimeout,
		SourceTrust: model.TrustUntrusted,
		Timeout:     true,
	}
	d.mu.Lock()
	deviceID, attempt, started := task.deviceID, task.attempt, task.started
	d.mu.Unlock()
	timeoutRes.DeviceID = deviceID
	timeoutRes.Attempt = attempt
	timeoutRes.Duration = d.now().Sub(started)

	res := task.finish(timeoutRes)
	if res.TaskID == "" {
		// 端侧结果已在此之前收敛：以端侧结果为准（时序竞态下不丢成功结果）
		select {
		case r := <-task.ch:
			res = r
		default:
			res = timeoutRes
		}
	}
	d.log.Warn("端侧任务超过 deadline，判定失败",
		"task_id", task.taskID, "run_id", task.runID, "device_id", res.DeviceID,
		"timeout_ms", int(d.taskTTL/time.Millisecond))
	d.record(res)
	return res
}

// HandleFrame 实现网关 FrameHandler：消费 task.progress / task.result 上行帧。
//
// 幂等铁律：未知 task_id 的迟到结果**静默忽略**（端侧重放/断线重派后的迟到帧），
// 绝不因未知任务返回错误帧打断连接。
func (d *Dispatcher) HandleFrame(_ context.Context, c *Conn, env Envelope) (fatal bool, err error) {
	switch env.Type {
	case MsgTaskProgress:
		var p TaskProgressPayload
		if dErr := env.Decode(&p); dErr != nil {
			return false, apperr.New(apperr.CodeInvalidArgument, "task.progress 帧负载非法: %s", dErr.Error())
		}
		d.applyProgress(frameDeviceID(c), p)
		return false, nil

	case MsgTaskResult:
		var p TaskResultPayload
		if dErr := env.Decode(&p); dErr != nil {
			return false, apperr.New(apperr.CodeInvalidArgument, "task.result 帧负载非法: %s", dErr.Error())
		}
		d.applyResult(frameDeviceID(c), p)
		return false, nil
	}
	return false, apperr.New(apperr.CodeInvalidArgument, "非任务族帧不应交给派发器：%s", env.Type)
}

// frameDeviceID 从连接取设备 ID（c 为 nil 时返回空，便于单测直接构造帧）。
func frameDeviceID(c *Conn) string {
	if c == nil {
		return ""
	}
	return c.DeviceID()
}

// applyProgress 记录进度并回调（端侧只产事件，不落库）。
func (d *Dispatcher) applyProgress(deviceID string, p TaskProgressPayload) {
	taskID := strings.TrimSpace(p.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(p.ToolEventID)
	}
	d.mu.Lock()
	task, ok := d.pending[taskID]
	var cb func(TaskProgressPayload)
	if ok {
		if len(task.progress) < pendingProgressLimit {
			task.progress = append(task.progress, p)
		}
		cb = task.onProgress
	}
	d.mu.Unlock()

	if !ok {
		// 迟到进度：忽略（不视为错误）
		d.log.Debug("收到已完成任务的迟到进度，忽略", "device_id", deviceID, "task_id", taskID)
		return
	}
	if cb != nil {
		cb(p)
		return
	}
	if d.onProgress != nil {
		d.onProgress(context.Background(), deviceID, p)
	}
}

// applyResult 收敛终态（端侧结果强制 untrusted）。
func (d *Dispatcher) applyResult(deviceID string, p TaskResultPayload) {
	taskID := strings.TrimSpace(p.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(p.ToolEventID)
	}
	d.mu.Lock()
	task, ok := d.pending[taskID]
	var expected string
	var attempt int
	var started time.Time
	if ok {
		expected, attempt, started = task.deviceID, task.attempt, task.started
	}
	d.mu.Unlock()

	if !ok {
		// 幂等：重复上报 / 迟到结果一律忽略（服务端已收敛的终态为准）
		d.log.Debug("收到已完成任务的迟到结果，忽略（幂等）",
			"device_id", deviceID, "task_id", taskID)
		return
	}
	if expected != "" && deviceID != "" && expected != deviceID {
		d.log.Warn("任务结果来自非派发设备，已拒绝",
			"task_id", taskID, "expected", expected, "got", deviceID)
		return
	}

	res := TaskResult{
		TaskID:   taskID,
		DeviceID: deviceID,
		Attempt:  attempt,
		// 端侧结果一律不可信（不变量 4）：即使端侧声称 trusted 也强制覆盖
		SourceTrust: model.TrustUntrusted,
		Duration:    d.now().Sub(started),
	}
	switch p.Status {
	case TaskStatusSuccess:
		res.Status = model.ToolOK
		res.Result = p.Result
	case TaskStatusCancelled:
		res.Status = model.ToolError
		res.Error = "cancelled"
		if p.Error != "" {
			res.Error = "cancelled: " + p.Error
		}
	case TaskStatusFailed:
		res.Status = model.ToolError
		res.Error = p.Error
	default:
		res.Status = model.ToolError
		res.Error = TaskErrorMalformed
		if p.Error != "" {
			res.Error = TaskErrorMalformed + ": " + p.Error
		}
	}
	if res.Status == model.ToolError && res.Error == "" {
		res.Error = "端侧返回失败但未给出原因"
	}

	final := task.finish(res)
	if final.TaskID == "" {
		// 已被 timeout 抢先收敛：端侧结果丢弃，但仍记录日志便于排查
		d.log.Warn("任务已超时收敛，丢弃迟到的端侧结果",
			"task_id", taskID, "device_id", deviceID, "status", p.Status)
		return
	}
	d.record(final)
	d.log.Info("端侧任务已收敛",
		"task_id", taskID, "device_id", deviceID, "status", final.Status,
		"duration_ms", int(final.Duration/time.Millisecond), "trust", final.SourceTrust)
}

// FailDevice 设备离线时立即收敛其全部在途任务（离线立即降级，不等 deadline）。
//
// 返回受影响任务数。由 cmd 装配成 Hub.OnOffline 的组合回调调用。
func (d *Dispatcher) FailDevice(deviceID, reason string) int {
	if deviceID == "" {
		return 0
	}
	if reason == "" {
		reason = TaskErrorOffline
	}
	d.mu.Lock()
	var victims []*pendingTask
	for _, task := range d.pending {
		if task.deviceID == deviceID {
			victims = append(victims, task)
		}
	}
	d.mu.Unlock()

	for _, task := range victims {
		res := task.finish(TaskResult{
			TaskID:      task.taskID,
			DeviceID:    deviceID,
			Status:      model.ToolError,
			Error:       reason,
			SourceTrust: model.TrustUntrusted,
			Degraded:    true,
			Attempt:     task.attempt,
			Duration:    d.now().Sub(task.started),
		})
		if res.TaskID == "" {
			continue
		}
		d.record(res)
		d.log.Warn("设备离线，在途任务立即降级",
			"task_id", res.TaskID, "device_id", deviceID, "reason", reason)
	}
	return len(victims)
}

// PendingCount 待派发任务数（deviceID 为空时统计全部；填充 pong.pending）。
func (d *Dispatcher) PendingCount(deviceID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if deviceID == "" {
		return len(d.pending)
	}
	n := 0
	for _, task := range d.pending {
		if task.deviceID == deviceID {
			n++
		}
	}
	return n
}

// Close 关闭派发器：在途任务全部以失败收敛（服务端关闭，端侧不再回结果）。
func (d *Dispatcher) Close(reason string) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	tasks := make([]*pendingTask, 0, len(d.pending))
	for _, task := range d.pending {
		tasks = append(tasks, task)
	}
	d.mu.Unlock()

	if reason == "" {
		reason = FrameCodeServerClosing
	}
	for _, task := range tasks {
		task.finish(TaskResult{
			TaskID:      task.taskID,
			DeviceID:    task.deviceID,
			Status:      model.ToolError,
			Error:       reason,
			SourceTrust: model.TrustUntrusted,
			Degraded:    true,
			Attempt:     task.attempt,
		})
	}
}

// ============ 内部状态管理 ============

// register 登记在途任务（同一 task_id 重复登记 → ErrTaskInFlight）。
func (d *Dispatcher) register(task *pendingTask) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrDeviceUnavailable
	}
	if _, ok := d.pending[task.taskID]; ok {
		return ErrTaskInFlight
	}
	d.pending[task.taskID] = task
	return nil
}

// removePending 摘除在途任务（不影响已写入 ch 的终态）。
func (d *Dispatcher) removePending(taskID string) {
	d.mu.Lock()
	delete(d.pending, taskID)
	d.mu.Unlock()
}

// isClosed 是否已关闭。
func (d *Dispatcher) isClosed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed
}

// record 写入幂等缓存（带过期清理，容量上限按最旧淘汰）。
func (d *Dispatcher) record(res TaskResult) {
	if res.TaskID == "" {
		return
	}
	// 降级结果不入幂等缓存：端侧恢复后同一 task_id 必须可以重新派发
	if res.Degraded {
		return
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, e := range d.history {
		if now.Sub(e.at) > dispatchHistoryTTL {
			delete(d.history, id)
		}
	}
	if len(d.history) >= dispatchHistoryLimit {
		oldestID := ""
		var oldest time.Time
		for id, e := range d.history {
			if oldestID == "" || e.at.Before(oldest) {
				oldestID, oldest = id, e.at
			}
		}
		if oldestID != "" {
			delete(d.history, oldestID)
		}
	}
	d.history[res.TaskID] = historyEntry{res: res, at: now}
}

// cached 命中幂等缓存（仅成功收敛的终态才缓存；降级结果允许重派）。
func (d *Dispatcher) cached(taskID string) (TaskResult, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.history[taskID]
	if !ok {
		return TaskResult{}, false
	}
	if d.now().Sub(e.at) > dispatchHistoryTTL {
		delete(d.history, taskID)
		return TaskResult{}, false
	}
	return e.res, true
}
