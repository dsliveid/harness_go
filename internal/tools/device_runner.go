package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"harness-go/internal/agent"
	"harness-go/internal/model"
	"harness-go/pkg/toolapi"
)

// ============ 执行面委派（阶段 C-5，多端协同 HALO） ============
//
// 职责边界（与 C-4 派发器严格分工，勿越界）：
//   - 本文件只做「**路由**」：能派端侧就派端侧，端侧不可用就**静默降级**本地执行
//   - 端侧不可用（无在线设备 / 断连 / 写帧失败）→ 立即降级本地，**绝不向用户报错**（不变量 5）
//   - 端侧真正执行过（含失败/超时）→ 结果按真实回报落地，**不重跑**（避免重复副作用）
//   - 端侧结果一律 `source_trust=untrusted`（不变量 4）：由派发器强制覆盖，本层不再放宽
//   - 本文件不碰存储、不写 tool_events（落库由引擎按 ToolRunResult 统一写，不变量 1）
//
// 依赖方向：本包只依赖 pkg/toolapi 与 internal/{agent,model}；
// 端侧派发器通过**本包定义的窄接口**注入（cmd 装配处适配 device.Dispatcher），
// 因此 internal/tools 不 import internal/device（保持工具内核可独立替换执行面）。

// DeviceTask 发往端侧的任务（本包窄视图，避免直接依赖 device 包的类型）。
type DeviceTask struct {
	// TaskID 任务 ID（恒等于 ToolEventID，端侧据此幂等）。
	TaskID string
	// RunID 所属 Run。
	RunID string
	// ToolEventID 工具事件 ID（= TaskID）。
	ToolEventID string
	// ToolName 工具名。
	ToolName string
	// Args 工具参数（原样透传到端侧）。
	Args json.RawMessage
	// DeviceID 指定执行设备（空 = 自动挑选在线设备）。
	DeviceID string
	// Timeout 覆盖默认派发超时（0 = 用派发器配置值）。
	Timeout time.Duration
	// WorkspaceRoot 会话工作区根（端侧机器上的绝对路径）。
	//
	// 仅作为端侧 glob/grep 的**默认扫描基准**（模型未传 path 时使用），
	// 🚨 不是授权：端侧 Policy 三闸仍独立判定归属，不可解析即丢弃告警。
	// 为空表示服务端未取到根（或解析器未装配），端侧行为与改造前一致。
	WorkspaceRoot string
	// SessionID 会话 ID（2026-12，截图资产化需要）。
	//
	// 端侧用它把浏览器截图等中间产物落到会话隔离域（artifacts），
	// 而不是用户项目目录。为空时端侧回落到 run_id 派生的临时键。
	// 🚨 不是授权：只决定缓存子目录，不参与任何白名单判定。
	SessionID string
	// OnProgress 进度回调（可选；端侧只产事件，不落库）。
	OnProgress func(chunk string)
}

// DeviceTaskResult 端侧任务终态（收敛后）。
type DeviceTaskResult struct {
	// DeviceID 实际执行设备。
	DeviceID string
	// Status 归一化后的工具事件状态（ok / error / timeout）。
	Status model.ToolEventStatus
	// Result 端侧返回的结果 JSON（成功时）。
	Result json.RawMessage
	// Error 失败原因。
	Error string
	// SourceTrust 来源可信度（端侧恒 untrusted）。
	SourceTrust model.TrustLevel
	// Degraded 端侧不可用，调用方应**静默降级**本地执行（不变量 5）。
	Degraded bool
	// ToolNotInstalled 端侧**明确报告没装该工具**（P3-3 派发闸门，2026-12）。
	//
	// 🚨 与 Degraded 语义**相反**，绝不可混用：
	//   - Degraded=true  = 端侧不可用（离线/写帧失败）→ 静默降级是安全的；
	//   - ToolNotInstalled=true = 端侧在线且**已明确拒绝**（设备就是没有该能力）。
	//     此时是否降级绝不能由本包决定，必须看工具契约：
	//       · `FallbackToServer` 声明为真（browser 类，两端语义等价）→ 允许回落服务端；
	//       · 否则（fs / run_command 类，两端语义不等价）→ 显式失败，绝不回落。
	//     若一律按 Degraded 处理，read_file 会在设备空间里静默读服务器磁盘。
	ToolNotInstalled bool
	// Timeout deadline 到期导致失败（**不降级**：端侧可能已产生副作用）。
	Timeout bool
}

// DeviceExecutor 端侧执行面（`device.Dispatcher` 经 cmd 适配实现；nil = 只用本地执行）。
//
// 返回约定：
//   - degraded=true 的返回值或 `ErrDeviceUnavailable` 错误 → 调用方静默降级本地
//   - 其它 error → 视为端侧异常，同样降级本地（端侧故障不得阻塞 Run）
type DeviceExecutor interface {
	// Execute 派发任务并等待终态。
	Execute(ctx context.Context, task DeviceTask) (DeviceTaskResult, error)
	// Online 当前在线设备数（0 = 端侧不可用，直接跳过远端请求）。
	Online() int
}

// ErrDeviceUnavailable 端侧不可用（本包语义：调用方静默降级本地执行）。
//
// 故意与 device.ErrDeviceUnavailable 区分：本包不感知 device 包，
// 适配层负责把 device 侧错误归一为本错误或 degraded 结果。
var ErrDeviceUnavailable = errors.New("tools: 端侧执行面不可用")

// ErrDeviceTaskInFlight 同一 task_id 已在端侧在途（**禁止**降级本地，否则会重复执行）。
//
// 正常路径不会出现（tool_event_id 每次调用唯一），属于防御性保护。
var ErrDeviceTaskInFlight = errors.New("tools: 端侧任务在途，禁止本地重跑")

// SetDeviceExecutor 注入端侧执行面（**仅装配期调用**；传 nil 等价于关闭端侧委派）。
//
// 之所以用 setter 而非构造函数参数：与既有后置注入范式一致（同 SetDisconnector /
// SetOverrides），且保证未接设备域的既有调用点（含测试）无需改动。
func (r *Runner) SetDeviceExecutor(d DeviceExecutor) { r.devices = d }

// DeviceExecutor 返回当前端侧执行面（未接线为 nil）。
func (r *Runner) DeviceExecutor() DeviceExecutor { return r.devices }

// wantsDevice 判定该工具是否**有可能**在端侧执行（executor ∈ {device, any}）。
//
// 注意：这里只看工具契约的归属，不看端侧是否在线——在线判定在 tryDevice 内做，
// 保证「无设备时零开销跳过」（不产生派发器调用）。
func wantsDevice(spec toolapi.Spec) bool {
	switch spec.Executor {
	case toolapi.ExecutorDevice, toolapi.ExecutorAny:
		return true
	default:
		return false
	}
}

// tryDevice 尝试端侧执行；ok=false 表示应**静默降级**本地执行（不向用户报错）。
//
// 🚨 执行面归属铁律（D7，2026-11 定案）：req.DeviceID 非空时**绝不静默降级**。
// 该设备离线/不可用必须返回明确的失败结果，原因有三：
//
//	① 会话绑定的是手机 A，用户预期命令在手机 A 上跑。静默降级到服务端本地
//	   等于「在错误的机器上执行」——用户完全无感，属最危险的失真；
//	② 端侧写文件会有真实的磁盘副作用，落到服务端 = 污染服务端工作区；
//	③ 失败即关闭（fail-closed）优于「看起来成功了」。
//
// 仅在 req.DeviceID 为空（服务端内置空间 / 未接入端侧的部署）时才保留旧的静默降级，
// 因为那时「本地执行」本就是正确的执行面。
func (r *Runner) tryDevice(ctx context.Context, spec toolapi.Spec, req agent.ToolRunRequest) (
	agent.ToolRunResult, bool,
) {
	// 🚨 判定顺序铁律（L3，2026-12 修正）：**先判执行面归属（req.DeviceID），再判工具契约**。
	//
	// 历史缺陷（勿回退）：`!wantsDevice(spec)` 的短路发生在 DeviceID 判定之前，于是
	// 「会话已绑定 device:X，但工具没声明 Executor=device/any」时照样 return false
	// → 调用方降级到服务端本地执行，即**在错误的机器上跑工具**（用户在桌面端空间里
	// 让 Agent 探查项目，结果读到的是服务端 CWD 下的 harness-go.exe / data/session.db）。
	// 这与下方 D7 铁律的注释自相矛盾：注释守住了、代码没守住。
	deviceID := strings.TrimSpace(req.DeviceID)

	// 情形 A：执行面已绑定具体设备 —— 任何路径都不得降级本地（fail-closed）。
	if deviceID != "" {
		if r.devices == nil {
			// 设备域未装配 ≠ 可以本地执行：装配缺失不能成为执行面失真的理由。
			return deviceFailure(deviceID, "服务端未接入设备域，无法在设备 "+deviceID+" 上执行"), true
		}
		if !wantsDevice(spec) {
			// 工具契约声明为服务端专属（Executor=server），却被要求在指定设备上执行。
			//
			// 🚨 D1 决策（2026-12）：这类工具分两种，必须区别对待。
			//
			//  ① **纯服务端状态类**（create_plan / todo / record_memory / decision_* /
			//     growth_* / subagent_* / skill_* / sop_* 等）：
			//     它们本就不碰设备磁盘，只在服务端状态上工作 —— 允许**回落服务端本地**。
			//     返回 ok=false 让调用方（Run 的②分支）走 runLocal，那条路径
			//     不碰 dispatcher，因此**绝不会改派其他在线设备**。
			//
			//     写 `.harness/` 的那几个工具落到哪台机器，由 ctx 里的
			//     CapabilityProxy 决定（workspace.invoke 通道）——
			//     回落只决定「逻辑在哪跑」，不改变「文件落在哪」。
			//
			//  ② **需要端侧独占资源的工具**（requires 含 process）：
			//     既不���落到本地（端侧才有进程），也不能悄悄改派端侧
			//     （越权执行），必须显式失败让模型知道重试无用。
			//
			// 判定细节与实测依据见 [canFallbackToServer] 的文件头注释。
			if canFallbackToServer(spec) {
				// 回落服务端本地：返回 ok=false，由 Run 走 runLocal。
				// 🔴 返回前记 debug 日志，让执行面归属可查——用户排障时
				//    必须能区分「跑在服务端」与「跑在端侧」。
				r.logFallbackToServer(spec.Name, deviceID)
				return agent.ToolRunResult{}, false
			}
			// 需要端侧资源却声明为 server：既不能落到本地（错误机器上执行），
			// 也不能悄悄改派端侧（越权执行）。返回可读的显式失败，
			// 让模型知道重试无用，不再反复调用。
			return deviceFailure(deviceID,
				"该工具（"+orDefault(spec.Name, req.ToolName)+"）需要设备 "+
					deviceID+" 的本地资源（如子进程），但未声明端侧执行能力"), true
		}
		return r.runOnDevice(ctx, spec, req, deviceID)
	}

	// 情形 B：未绑定设备（服务端内置空间 / 纯对话 / 未接入端侧的部署）——
	// 保留旧的「自动挑选 + 不可用即静默降级」语义，因为那本来就是正确的执行面。
	if r.devices == nil || !wantsDevice(spec) {
		return agent.ToolRunResult{}, false
	}
	// 无在线设备 → 立即降级，不发起派发（不变量 5：绝不让用户等 TTL）
	if r.devices.Online() <= 0 {
		return agent.ToolRunResult{}, false
	}

	res, err := r.devices.Execute(ctx, DeviceTask{
		TaskID:      req.ToolEventID,
		RunID:       req.RunID,
		ToolEventID: req.ToolEventID,
		ToolName:    req.ToolName,
		Args:        json.RawMessage(req.ArgsJSON),
		// 只在真正要派发端侧时才解析（上面的 Online() 闸已挡住无设备场景），
		// 避免纯本地执行时多打一次会话/工作空间查询。
		WorkspaceRoot: r.sessionWorkspaceRoot(ctx, req.SessionID),
		// 会话 ID：让端侧把截图等中间产物落到会话隔离域（不是用户项目目录）。
		SessionID: req.SessionID,
	})
	switch {
	case res.Degraded:
		// 端侧不可用：静默降级（派发器已记 warn 日志，用户侧无感）
		return agent.ToolRunResult{}, false
	case err != nil:
		if errors.Is(err, ErrDeviceTaskInFlight) {
			// 端侧在途：禁止降级本地重跑，明确报错（正常路径不应触发）
			return failure(model.ToolError, err.Error()), true
		}
		if errors.Is(err, ErrDeviceUnavailable) {
			return agent.ToolRunResult{}, false
		}
		if ctx.Err() != nil {
			// 上层取消/超时：按本地同名语义表达（不降级，避免二次副作用）
			return failureForCtx(ctx), true
		}
		// 端侧异常（协议错、帧错等）同样静默降级，保证 Run 不因端侧故障中断
		return agent.ToolRunResult{}, false
	}

	return deviceTaskResult(res)
}

// runOnDevice 在**指定设备**上执行工具，不可用即显式失败（D7 执行面归属铁律）。
//
// 与「自动挑选」路径的**唯一**差异在 ToolNotInstalled 分支（2026-12 新增，见下）；
// 其余失败一律显式失败，绝不返回 ok=false。
func (r *Runner) runOnDevice(ctx context.Context, spec toolapi.Spec, req agent.ToolRunRequest, deviceID string) (
	agent.ToolRunResult, bool,
) {
	res, err := r.devices.Execute(ctx, DeviceTask{
		TaskID:      req.ToolEventID,
		RunID:       req.RunID,
		ToolEventID: req.ToolEventID,
		ToolName:    req.ToolName,
		Args:        json.RawMessage(req.ArgsJSON),
		// 显式指定：派发器只认这台设备，离线即失败，绝不回退其他在线设备。
		DeviceID: deviceID,
		// 同 tryDevice：工作区根仅作端侧默认扫描基准，不是授权。
		WorkspaceRoot: r.sessionWorkspaceRoot(ctx, req.SessionID),
		// 同 tryDevice：会话 ID 仅用于端侧缓存目录隔离，不是授权。
		SessionID: req.SessionID,
	})
	switch {
	case errors.Is(err, ErrDeviceTaskInFlight):
		return failure(model.ToolError, "任务已在设备 "+deviceID+" 上执行中，未重复派发"), true
	case ctx.Err() != nil:
		return failureForCtx(ctx), true
	case res.ToolNotInstalled:
		// 🚨 唯一的「可以回落」出口（2026-12，勿轻易扩张）。
		//
		// 端侧**在线且明确报告没装该工具**，与「端侧不可用」是两件事：
		//   · 声明了 FallbackToServer（browser 6 个，两端语义等价）⇒ 回落服务端，
		//     否则升级期的旧端侧会直接失去原本可用的功能（功能回归）；
		//   · 未声明（fs / run_command 等，两端语义不等价）⇒ 落到下面的显式失败，
		//     绝不能回落（那会在错误的机器上读文件或产生副作用）。
		//
		// 返回 ok=false 让 Run 走 runLocal（保持「本地执行只有一个入口」）。
		// 回落的执行面必须留痕：用户排障时要能看出「这次跑在服务端，不是你的机器」。
		if canFallbackToServer(spec) {
			r.logFallbackToServer(spec.Name, deviceID)
			return agent.ToolRunResult{}, false
		}
		return deviceFailure(deviceID, "设备 "+deviceID+" 未安装工具 "+
			orDefault(spec.Name, req.ToolName)+"（该工具不支持回落到服务端执行）"), true
	case err != nil || res.Degraded:
		// 🚨 不降级：这是执行面归属的硬边界，必须让模型与用户都看到失败。
		reason := orDefault(res.Error, "设备不可用")
		if err != nil && strings.TrimSpace(res.Error) == "" {
			reason = err.Error()
		}
		// 显式构造而不用 failure()：后者固定标 Executor=server + trusted，
		// 会让审计误以为「服务端真的执行了」，掩盖执行面归属失败这一事实。
		return deviceFailure(deviceID, "工作空间绑定的设备 "+deviceID+" 当前不可用（"+reason+"）"), true
	}
	return deviceTaskResult(res)
}

// deviceFailure 构造「执行面归属失败」结果：归属必须标 device + untrusted。
//
// 显式构造而不用 failure()：后者固定标 Executor=server + trusted，
// 会让审计误以为「服务端真的执行了」，掩盖执行面归属失败这一事实。
// Error 文案统一补「未在服务端本地执行」，让模型明确知道重试/换机都无意义。
func deviceFailure(deviceID, reason string) agent.ToolRunResult {
	return agent.ToolRunResult{
		Status:      model.ToolError,
		Error:       reason + "，未在服务端本地执行",
		Executor:    model.ExecutorDevice,
		DeviceID:    deviceID,
		SourceTrust: model.TrustUntrusted,
	}
}

// deviceTaskResult 把端侧成功结果包装为引擎可消费的工具结果。
func deviceTaskResult(res DeviceTaskResult) (agent.ToolRunResult, bool) {
	// 端侧真实执行过：结果原样落地，**不重跑**（超时亦不降级，避免重复副作用）
	status := res.Status
	if status == "" {
		status = model.ToolError
	}
	if status != model.ToolOK {
		return agent.ToolRunResult{
			Status:      status,
			Error:       orDefault(res.Error, "端侧执行失败"),
			Executor:    model.ExecutorDevice,
			DeviceID:    res.DeviceID,
			SourceTrust: model.TrustUntrusted,
		}, true
	}

	// 🔴 端侧「执行成功但结果内容表示失败」→ 归一为 ToolError（2026-12 修复）。
	//
	// ## 真实缺陷（会话 5e0a0207 实测发现）
	//
	// 端侧 `Router::dispatch` 只要 executor 返回 `Ok` 就判 `status=success`。
	// 于是 `run_command` 跑出 `exit=3` 时，服务端这里看到的是 `status=ok`，
	// 工具事件落地为「成功」。而**服务端本地**执行同一命令时
	// `toolapi.Result.IsError=true` → `invoke.go:341` 走 `failure(ToolError)`。
	//
	// 后果：模型以为命令跑成功了（如以为测试通过，实际编译都失败），
	// 不会去修正。这比直接报错危险得多 —— 是一个**静默的假成功**。
	//
	// ## 为什么在这里判，而不是在 device_executor/cmd 层
	//
	// cmd 层只做「协议帧 → tools 域语义」的一对一翻译，不该解析业务载荷；
	// 而本函数正是「端侧结果 → 引擎可消费结果」的唯一汇聚点，
	// 与 `invoke.go` 里 `res.IsError` 的判定位置同层同职责。
	//
	// ## 只认 `is_error: true`，不做别的启发式
	//
	// 端侧明确的 `is_error` 是唯一信号。不去猜"content 里有 error 字样"这类
	// 启发式 —— 那会把正常输出里的 "error" 单词误判成失败（本仓禁用文案匹配）。
	if isError, ok := devicePayloadIsError(res.Result); ok && isError {
		return agent.ToolRunResult{
			Status:      model.ToolError,
			Error:       devicePayloadContent(res.Result),
			Executor:    model.ExecutorDevice,
			DeviceID:    res.DeviceID,
			SourceTrust: model.TrustUntrusted,
		}, true
	}

	raw, marshalErr := json.Marshal(devicePayload(res))
	if marshalErr != nil {
		return failure(model.ToolError, "端侧结果序列化失败: "+marshalErr.Error()), true
	}
	return agent.ToolRunResult{
		Status:      model.ToolOK,
		ResultJSON:  string(raw),
		Executor:    model.ExecutorDevice,
		DeviceID:    res.DeviceID,
		SourceTrust: model.TrustUntrusted, // 不变量 4：端侧结果一律不可信，供阶段 F 复检
	}, true
}

// devicePayloadIsError 读取端侧结果里的 `is_error` 标记。
//
// 返回 `(值, 是否存在)`：区分「显式 false」与「旧端侧根本没这个字段」。
// 旧端侧（`run_command` 未带该字段的版本）会走"不存在"分支，
// 行为与改造前逐字一致 —— 向后兼容不能靠"默认 false"这种含糊处理，
// 显式区分二者才能在排障时回答「这条结果是新端侧还是旧端侧给的」。
//
// 端侧结果可能有两层形状（历史包袱，见 `recordDeviceSnapshot` 的二次解信封）：
//   - 直接是业务 JSON：`{"content":..,"is_error":true,..}`
//   - 被信封包过一层：`{"content":"<内层JSON字符串>","meta":{..}}`
//
// 故两层都查，与快照元数据的解析口径保持一致。
func devicePayloadIsError(raw json.RawMessage) (bool, bool) {
	if len(raw) == 0 {
		return false, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false, false
	}
	if v, ok := obj["is_error"]; ok {
		// 🔴 必须显式排除 `null`：Go 的 `json.Unmarshal([]byte("null"), &b)`
		// **不报错也不改值**（对基本类型的 null 是 no-op），若不判断就会把
		// `"is_error":null` 当成"存在且为 false"，从而在排障时误导
		// （看起来端侧发了该字段，实际语义是"没给"）。
		if s := string(bytes.TrimSpace(v)); s == "null" {
			return false, false
		}
		var b bool
		if json.Unmarshal(v, &b) == nil {
			return b, true
		}
	}
	// 信封形态：content 是内层 JSON 字符串
	if c, ok := obj["content"]; ok {
		var inner string
		if json.Unmarshal(c, &inner) == nil && strings.HasPrefix(strings.TrimSpace(inner), "{") {
			return devicePayloadIsError(json.RawMessage(inner))
		}
	}
	return false, false
}

// devicePayloadContent 提取端侧结果的正文（用于失败时的 Error 文案）。
//
// 失败路径要把命令的 stdout/stderr 交给模型（它据此自我纠正），
// 故取正文而不是给一句笼统的"端侧执行失败"。
func devicePayloadContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "端侧执行失败"
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "端侧执行失败"
	}
	if c, ok := obj["content"]; ok {
		var s string
		if json.Unmarshal(c, &s) == nil {
			if strings.TrimSpace(s) == "" {
				return "端侧执行失败"
			}
			return s
		}
	}
	return strings.TrimSpace(string(raw))
}

// devicePayload 把端侧结果包装成与本地执行**同形状**的合法 JSON。
//
// 与本地路径一致使用 {"content","meta"}：ResultJSON 是 json.RawMessage，
// 直接塞端侧原始结构或纯文本都可能让事件序列化/前端渲染异常（历史踩坑）。
func devicePayload(res DeviceTaskResult) map[string]any {
	content := strings.TrimSpace(string(res.Result))
	if content == "" {
		content = "端侧执行成功（无返回内容）"
	}
	return map[string]any{
		"content": content,
		"meta": map[string]any{
			"executor":     string(model.ExecutorDevice),
			"device_id":    res.DeviceID,
			"source_trust": string(model.TrustUntrusted),
		},
	}
}

// failureForCtx 把 ctx 取消/超时翻译为工具结果（失败一律走 Status，不返回 error）。
//
// 🚨 文案纪律（2026-12 修正，勿回退）：**绝不把 `context canceled` 这类 Go sentinel
// 字符串抛给用户** —— 它既不含可行动信息，又会让同一件事在服务端各处措辞不一
// （历史实测：设备掉线时 todo 报「工作区能力调用被取消」、list_dir 报
// 「端侧执行被取消: context canceled」，用户看不出是同一个原因）。
//
// 取消的**主流成因是 R3 设备离线自动中断**（main.go 调 runSvc.CancelByDevice），
// 因此文案必须指向这个可行动事实：先确认设备在线，再重试整个操作。
func failureForCtx(ctx context.Context) agent.ToolRunResult {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return failure(model.ToolTimeout, "端侧执行超时（设备未在时限内应答，可稍后重试）")
	}
	return failure(model.ToolError, "端侧执行已中断（对话已取消，或设备已离线）")
}

// orDefault 空串兜底。
func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// logFallbackToServer 记录「服务端专属工具在设备空间回落服务端本地执行」。
//
// 为什么要记：回落是本项目里一个容易被误解的行为——用户在「桌面端空间」里
// 看到 `create_plan` 成功执行，很可能以为它跑在自己机器上，实际是服务端。
// 留一条可查的痕迹，排障时能立刻区分两侧执行面。
//
// 🚨 级别必须是 **debug**（F2.4）：回落是正常路径（39 个 server 工具在设备空间
// 每次调用都会走这里），用 info 会让日志面板被这条流水账刷满，反而淹没真正的
// 异常。排障时用 `PATCH /api/v1/logs/config {"level":"debug"}` 热调即可看到
// （slog.LevelVar 免重启，见 cmd/harness-go/main.go:179-180）。
//
// 字段固定为 `event` / `tool_name` / `device_id`：
//   - `tool_name`：知道是哪个工具回落的（区分 plan 与 memory 的写盘路径）；
//   - `device_id`：知道是**哪个设备空间**触发的（多设备排障必须能区分）；
//   - `event`：稳定的事件名，便于日志检索与后续聚合（不依赖中文文案匹配）。
func (r *Runner) logFallbackToServer(toolName, deviceID string) {
	if strings.TrimSpace(toolName) == "" {
		toolName = "<unknown>"
	}
	slog.Default().Debug("服务端专属工具在设备空间中回落服务端本地执行",
		"event", "tool_fallback_to_server",
		"tool_name", toolName,
		"device_id", deviceID,
	)
}
