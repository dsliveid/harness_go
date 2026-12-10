package device

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"harness-go/internal/apperr"
)

// ============ 工作区能力原语代理 RPC（能力代理，2026-12） ============
//
// ## 这个文件解决什么问题
//
// `docs/工具执行面与跨端能力分层决策.md` §6A 第 2 类有 22 个工具
// （record_memory / create_plan / todo / skill / decision / growth / sop / subagent），
// 它们**逻辑依赖服务端状态**（检索索引、DB），但**落盘目标是用户项目里的
// `.harness/` 文件**。此前它们无法在客户端空间执行，原因有二：
//  1. manifest 未声明 executor → 默认 server → 派发层显式拒绝（看得见调不了）；
//  2. 即便在服务端执行，`execution_root.go` 用服务端磁盘校验设备路径，
//     跨机必然失败并**静默回落服务端进程根**（写错位置且不报错）。
//
// 本 RPC 让这些工具的 Go 逻辑留在服务端，把 `Workspace.ReadFile/WriteFile/List`
// 三个原语下沉到端侧执行——「知识索引在服务端、文件内容在用户机器」。
//
// ## 为什么复用 fs.list 的 RPC 形态而不是新建一套
//
// `pathquery.go` 已经把「非任务帧的请求-应答」做对了，且其三条铁律对
// 能力代理**逐条适用**：
//   - 非审计：原语是工具内部实现细节，落 tool_event 会让一次 record_memory
//     产生两条审计记录；
//   - 高频轻量：一次工具调用可能触发多次原语调用（如 memory 的 list+read）；
//   - 不需要重派：原语是幂等的读写，失败让上层工具返回错误即可。
//
// 因此这里只实现配对与超时，**不碰** dispatcher 的 history / 记账 / 重派。
//
// ## 三条铁律（与 pathquery 同源，但第 B 条更严格）
//
//	A. 强制指定 deviceID：绝不「换一台在线设备试试」——那等于把 A 机器的文件
//	   写到 B 机器上。
//	B. 设备不可用必须**显式失败**，绝不回落服务端本地执行。这一条比 pathquery
//	   更关键：pathquery 回落的后果是「看到错目录」，本处回落的后果是
//	   **把知识文件静默写进服务器硬盘**，且用户以为在自己机器上。
//	C. 不落库：本文件不 import store / engine。

// workspaceInvokeTimeout 单次原语调用超时。
//
// 取 10 秒（比 fs.list 的 3 秒宽松）：能力代理可能承载文件读写，涉及磁盘
// IO 与 fsync，尤其写入路径比目录列举重得多。但仍必须有上限——挂死的设备
// 不能把工具调用永久卡住（工具侧本身还有自己的超时）。
const workspaceInvokeTimeout = 10 * time.Second

// workspaceInvokeMaxPending 同时在途的原语调用上限（防堆积）。
const workspaceInvokeMaxPending = 128

// workspaceInvokeMaxData 单次原语传输的原始字节上限（base64 前的口径）。
//
// 8 MiB：对齐端侧 `WRITE_MAX_BYTES`（4 MiB）留一倍余量给 base64 膨胀，
// 同时防止一个畸形请求把连接缓冲撑爆。
const workspaceInvokeMaxData = 8 << 20

// workspaceInvokeSeq 请求 ID 的进程级递增值（消除同纳秒碰撞）。
var workspaceInvokeSeq atomic.Uint64

// workspaceInvokeWaiter 一个在途等待者。
type workspaceInvokeWaiter struct {
	ch        chan WorkspaceInvokeResultPayload
	deviceID  string
	createdAt time.Time
}

// WorkspaceProxy 工作区能力原语代理。
//
// 零值不可用：必须经 [`NewWorkspaceProxy`] 构造。
type WorkspaceProxy struct {
	hub *Hub
	log *slog.Logger

	mu      sync.Mutex
	waiters map[string]*workspaceInvokeWaiter // reqID → 等待者
}

// NewWorkspaceProxy 创建代理。hub 为 nil 时所有请求都会明确失败（不放行）。
func NewWorkspaceProxy(hub *Hub, log *slog.Logger) *WorkspaceProxy {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &WorkspaceProxy{
		hub:     hub,
		log:     log,
		waiters: make(map[string]*workspaceInvokeWaiter),
	}
}

// Invoke 向指定设备发起一次能力原语调用。
//
// 返回值语义（调用方据 error 判定，不得自行猜）：
//   - 设备不在线 / 无连接   → apperr.CodeFSHostOffline
//   - 超时 / ctx 取消        → apperr.CodeFSHostTimeout
//   - 端侧拒绝（越界/不存在）→ 原样透出端侧 code 对应的 apperr
//
// 🚨 **绝不**在设备不可用时回落到服务端本地执行：调用方拿到 error 就应当
// 让外层工具失败，让用户看到「文件没写成功」而不是「写到了别处」。
func (p *WorkspaceProxy) Invoke(
	ctx context.Context,
	deviceID string,
	req WorkspaceInvokePayload,
) (WorkspaceInvokeResultPayload, error) {
	if p == nil || p.hub == nil {
		return WorkspaceInvokeResultPayload{}, apperr.New(
			apperr.CodeFSHostUnsupported, "服务端未启用设备域，无法调用客户端工作区能力")
	}
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		// 铁律 A：绝不靠「挑一台在线设备」满足请求。
		return WorkspaceInvokeResultPayload{}, apperr.New(
			apperr.CodeFSHostUnsupported, "必须指定目标设备，不允许改选其他设备")
	}
	if err := validateInvokeRequest(req); err != nil {
		return WorkspaceInvokeResultPayload{}, err
	}

	c, ok := p.hub.Get(deviceID)
	if !ok || c == nil {
		return WorkspaceInvokeResultPayload{}, apperr.New(
			apperr.CodeFSHostOffline, "该设备当前不在线，无法调用其工作区能力").WithDetails(map[string]any{
			"device_id": deviceID,
		})
	}

	reqID := newWorkspaceInvokeID()
	ch := make(chan WorkspaceInvokeResultPayload, 1)
	if err := p.register(reqID, ch, deviceID); err != nil {
		return WorkspaceInvokeResultPayload{}, err
	}
	defer p.unregister(reqID)

	if err := c.Send(MustEnvelope(MsgWorkspaceInvoke, reqID, req)); err != nil {
		p.log.Warn("下发工作区能力调用失败",
			"device_id", deviceID, "req_id", reqID, "op", req.Op, "err", err)
		return WorkspaceInvokeResultPayload{}, apperr.New(
			apperr.CodeFSHostOffline, "向该设备下发工作区能力调用失败，请确认设备连接状态").
			WithDetails(map[string]any{"device_id": deviceID})
	}

	start := time.Now()
	timer := time.NewTimer(workspaceInvokeTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res, translateInvokeResult(res, deviceID, req.Op)
	case <-timer.C:
		// 日志必须可归因（2026-12 实测：todo 写入报 fs.host_timeout，排障时
		// 只有「超时了」这一条事实，无法判断是端侧没回、还是端侧回了 Error 帧
		// 而服务端没唤醒等待者）。因此补齐三项：
		//   - elapsed：从发帧到超时的实际耗时（正常应≈timeout；若远小于 timeout
		//     说明是时钟/定时器异常，而不是「端侧慢」）；
		//   - pending：此刻在途等待者数量（>1 说明该设备面上有并发堆积，
		//     可能是端侧串行处理不过来，而不是单次调用有问题）；
		//   - 沿用 req_id/op，便于按 req_id 与端侧日志对账。
		// ⚠️ Pending() 内部要拿 p.mu，此处**没有**持锁（等待期间锁早已释放），
		// 直接调用不会死锁。
		p.log.Warn("工作区能力调用超时",
			"device_id", deviceID, "req_id", reqID, "op", req.Op,
			"timeout", workspaceInvokeTimeout.String(),
			"elapsed", time.Since(start).String(),
			"pending", p.Pending())
		return WorkspaceInvokeResultPayload{}, apperr.New(
			apperr.CodeFSHostTimeout, "该设备的工作区能力调用超时，请稍后重试").
			WithDetails(map[string]any{"device_id": deviceID, "req_id": reqID})
	case <-ctx.Done():
		// 🚨 必须按 ctx.Err() 分档，**绝不能**一律报超时（2026-12 实测缺陷，勿回退）：
		//
		//   - DeadlineExceeded = 真的等太久了 → fs.host_timeout，前端给「重试一次」是对的；
		//   - Canceled = 用户停止或 R3 设备离线自动中断 → 这次调用**已确定不做**，
		//     重试必然再次失败。若也报 fs.host_timeout，前端会渲染重试按钮，
		//     诱导用户对必然失败的请求反复点击（实测：设备掉线时 `todo` 报
		//     「fs.host_timeout: 请稍后重试」，而真实原因是对话已被中断）。
		//
		// 该分支同样要打日志：否则「设备掉线中断」在服务端日志里只剩 main.go 那条
		// 「设备离线，进行中的对话已中断」，看不出究竟是哪个原语、哪台设备上的哪次调用被中断。
		elapsed := time.Since(start)
		cancelled := !errors.Is(ctx.Err(), context.DeadlineExceeded)
		if cancelled {
			p.log.Warn("工作区能力调用被中断",
				"device_id", deviceID, "req_id", reqID, "op", req.Op,
				"elapsed", elapsed.String(), "cause", "ctx_canceled",
				"err", ctx.Err().Error())
		} else {
			p.log.Warn("工作区能力调用超时",
				"device_id", deviceID, "req_id", reqID, "op", req.Op,
				"elapsed", elapsed.String(), "cause", "ctx_deadline",
				"pending", p.Pending())
		}
		return WorkspaceInvokeResultPayload{}, invokeCtxFailure(ctx.Err()).
			WithDetails(map[string]any{"device_id": deviceID, "req_id": reqID})
	}
}

// invokeCtxFailure 把 ctx 终止原因翻译为对外 apperr（超时 / 已中断分档）。
//
// 抽成独立函数而非内联：这是「取消 vs 超时」的唯一判定点，单测直接针对它断言，
// 避免测试复制一份判据后与实现悄悄分叉。
func invokeCtxFailure(ctxErr error) *apperr.Error {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return apperr.New(apperr.CodeFSHostTimeout, "该设备的工作区能力调用超时，请稍后重试")
	}
	return apperr.New(apperr.CodeFSInvokeCancelled,
		"工作区能力调用已中断（对话已取消或设备离线）")
}

// invokeCtxFailureCode 仅返回分档后的错误码（单测用，避免断言整条错误）。
func invokeCtxFailureCode(ctx context.Context) apperr.Code {
	return invokeCtxFailure(ctx.Err()).Code
}

// Deliver 由网关在收到 workspace.invoke.result 帧时调用（reqID 配对）。
//
// 返回 false 表示没有等待者（端侧迟到的应答，或请求已超时被清理）。
// 这不是错误，静默丢弃即可——但**不升级为日志噪音**：用户连续操作时
// 超时后的迟到应答是常态（与 pathquery.Deliver 同口径）。
func (p *WorkspaceProxy) Deliver(reqID string, payload WorkspaceInvokeResultPayload) bool {
	if p == nil || reqID == "" {
		return false
	}
	p.mu.Lock()
	w, ok := p.waiters[reqID]
	p.mu.Unlock()
	if !ok {
		return false
	}
	// 非阻塞投递：通道容量 1 且只投一次；重复应答丢弃后者。
	select {
	case w.ch <- payload:
		return true
	default:
		return false
	}
}

// DeliverError 把端侧回报的 Error 帧翻译为等待者结果并唤醒它。
//
// 存在理由：端侧无法产出业务应答时回 MsgError，若不据此唤醒，调用方只能吃满
// workspaceInvokeTimeout 并把「端侧当场拒绝」误报成「设备超时」（2026-12 实测：
// todo 写入报 fs.host_timeout，真实原因可能是端侧未装配能力/帧不合法）。
//
// 返回 false = 无等待者（请求已超时被清理，或迟到帧）—— 静默丢弃，不刷日志。
//
// ⚠️ 这里只投递「结果」而不直接构造 apperr：翻译统一由 Invoke 里的
// translateInvokeResult 完成，保证「正常应答」与「Error 帧唤醒」两条路径的
// 错误码口径永远只有一份（两处各写一套必然漂移）。
func (p *WorkspaceProxy) DeliverError(reqID, code, message string) bool {
	if p == nil || reqID == "" {
		return false
	}
	p.mu.Lock()
	w, ok := p.waiters[reqID]
	p.mu.Unlock()
	if !ok {
		// 迟到的 Error 帧（请求已超时被清理）：静默。用户连续操作时这是常态。
		return false
	}
	payload := WorkspaceInvokeResultPayload{
		OK:    false,
		Code:  workspaceErrorResultCode(code),
		Error: workspaceErrorMessage(code, message),
	}
	// 非阻塞投递：与 Deliver 完全同构（容量 1，重复应答丢弃后者）。
	select {
	case w.ch <- payload:
		return true
	default:
		return false
	}
}

// workspaceErrorResultCode 把端侧 Error 帧的协议码映射为工作区原语结果码。
//
// 分档理由（关键：**绝不允许退化成 "timeout"**，否则又绕回「端侧当场拒绝
// 被误报成设备超时」的原缺陷）：
//   - `device.bad_frame`（FrameCodeBadFrame）→ "bad_args"。
//     帧不合法意味着「端侧根本没看懂这次请求」：可能是端侧老版本不认该帧类型，
//     也可能是字段形状不符。语义上是「这次调用本身有问题」，不是设备慢，
//     因此归到参数类，调用方/用户能立刻据文案改动作（升级端侧或修正参数）。
//   - 已知原语码（bad_args / unsupported / path_denied / path_not_found）→ 原样透传。
//     端侧已经按契约给出了精确原因，服务端再做二次猜测只会丢信息。
//   - 其它未知码 → "unsupported"。
//     兜底选「不支持」而非「内部错误」：Error 帧的真实主流场景就是端侧没装配
//     该能力（manifest 未申报 / 版本过低）。而 "unsupported" 在
//     translateInvokeResult 里映射为 fs.host_unsupported（不可重试），
//     比 fs.host_timeout（引导用户反复重试）更接近事实。
func workspaceErrorResultCode(code string) string {
	switch code {
	case FrameCodeBadFrame:
		return "bad_args"
	case "bad_args", "unsupported", "path_denied", "path_not_found":
		return code
	default:
		return "unsupported"
	}
}

// workspaceErrorMessage 拼接端侧原始 code 与 message，保证归因信息不丢。
//
// 必须保留原始 code：结果码被分档归一后（如 bad_frame → bad_args），
// 若不留原文就无法反查端侧到底回了什么，日志与前端提示会同时失去线索。
func workspaceErrorMessage(code, message string) string {
	message = strings.TrimSpace(message)
	switch {
	case code == "" && message == "":
		return "该设备无法处理本次工作区能力调用（端侧返回 Error 帧，未给出原因）"
	case message == "":
		return fmt.Sprintf("该设备无法处理本次工作区能力调用（端侧错误码：%s）", code)
	case code == "":
		return message
	default:
		return fmt.Sprintf("%s（端侧错误码：%s）", message, code)
	}
}

// Pending 当前在途请求数（测试与运维观测用）。
func (p *WorkspaceProxy) Pending() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.waiters)
}

// register 登记等待者（含在途上限与陈旧条目清理）。
func (p *WorkspaceProxy) register(
	reqID string,
	ch chan WorkspaceInvokeResultPayload,
	deviceID string,
) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	// 惰性清理：只在写入点顺手清，不起 GC 协程（与 pathquery 同风格）。
	// 正常情况下 defer unregister 会清掉，这里的兜底针对「ctx 被外部取消且
	// 调用方未走到 defer」的极端路径。
	now := time.Now()
	for id, w := range p.waiters {
		if now.Sub(w.createdAt) > 2*workspaceInvokeTimeout {
			delete(p.waiters, id)
		}
	}
	if len(p.waiters) >= workspaceInvokeMaxPending {
		return apperr.New(apperr.CodeFSHostTimeout, "工作区能力调用请求过多，请稍后重试")
	}
	p.waiters[reqID] = &workspaceInvokeWaiter{
		ch:        ch,
		deviceID:  deviceID,
		createdAt: now,
	}
	return nil
}

// unregister 清理等待者（幂等）。
func (p *WorkspaceProxy) unregister(reqID string) {
	p.mu.Lock()
	delete(p.waiters, reqID)
	p.mu.Unlock()
}

// validateInvokeRequest 在触达网络之前拒绝畸形请求。
//
// 校验放在服务端而非只依赖端侧：畸形请求不该占用一次往返，
// 且端侧校验是安全边界（不可外包），服务端校验是效率边界（早失败）。
func validateInvokeRequest(req WorkspaceInvokePayload) error {
	switch req.Op {
	case WorkspaceOpReadFile, WorkspaceOpWriteFile, WorkspaceOpList, WorkspaceOpRestoreSnapshot:
	default:
		return apperr.New(apperr.CodeInternal, "未知的工作区能力操作: %q", req.Op)
	}
	if strings.TrimSpace(req.Path) == "" && req.Op != WorkspaceOpList {
		return apperr.New(apperr.CodeInternal, "工作区能力调用缺少 path")
	}
	// restore_snapshot 必须同时给 path 与 snapshot_id：
	// 只有 ID 时端侧只能按本地 meta 的路径写盘，那是可被篡改的输入。
	if req.Op == WorkspaceOpRestoreSnapshot && strings.TrimSpace(req.SnapshotID) == "" {
		return apperr.New(apperr.CodeInternal, "恢复快照缺少 snapshot_id")
	}
	if req.Op == WorkspaceOpWriteFile {
		// base64 后长度约为原始的 4/3，这里按原始口径的 2 倍留余量。
		if len(req.Data) > workspaceInvokeMaxData*2 {
			return apperr.New(apperr.CodeInternal,
				"工作区写入数据过大（%d 字节），已拒绝", len(req.Data))
		}
	}
	return nil
}

// translateInvokeResult 把端侧结果翻译为「结果或错误」。
//
// 端侧拒绝必须如实透出，**绝不**降级成「空内容/成功」：让上层误以为
// 写成功是最坏的失败方向（用户会以为文件在自己机器上）。
func translateInvokeResult(
	res WorkspaceInvokeResultPayload,
	deviceID, op string,
) error {
	if res.OK {
		return nil
	}
	msg := res.Error
	if msg == "" {
		msg = "该设备拒绝了工作区能力调用"
	}
	// 🚨 必须用 "%s" 而非直接把 msg 当格式串：端侧文案可能含 %（如 "50% 完成"），
	// 直接透传会让 Sprintf 解析出 %!(NOVERB)。
	var code apperr.Code
	switch res.Code {
	case "path_not_found":
		code = apperr.CodeFSPathNotFound
	case "path_denied":
		code = apperr.CodeFSPathDenied
	case "timeout":
		code = apperr.CodeFSHostTimeout
	case "unsupported":
		// 端侧明确声明「不具备该能力」（含 Error 帧按 workspaceErrorResultCode
		// 兜底归一的情形）。必须映射为 fs.host_unsupported 而非 CodeInternal：
		// 前者对外是「不可重试，请升级端侧」，与事实一致；若落到 CodeInternal，
		// 用户会以为是服务端 bug 并反复重试（2026-12 todo 写入事故的同型误导）。
		code = apperr.CodeFSHostUnsupported
	default:
		// 端侧没给可映射码（io / bad_args）：用内部错误码，绝不臆造成路径类码
		// ——否则前端会按错误码引导用户「换个目录试试」，而真实原因是 IO 故障。
		code = apperr.CodeInternal
	}
	return apperr.New(code, "%s", msg).WithDetails(map[string]any{
		"device_id":  deviceID,
		"op":         op,
		"error_kind": res.Code,
		"error":      msg,
	})
}

// newWorkspaceInvokeID 生成请求 ID。
//
// 格式 `wi-<纳秒>-<序号>`：纳秒保证跨进程唯一性，序号消除同纳秒碰撞。
func newWorkspaceInvokeID() string {
	seq := workspaceInvokeSeq.Add(1)
	return fmt.Sprintf("wi-%d-%d", time.Now().UnixNano(), seq)
}
