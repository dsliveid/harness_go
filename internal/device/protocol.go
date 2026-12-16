package device

import (
	"encoding/json"
	"fmt"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
)

// ============ 设备协议：信封 + 消息类型 + 版本协商（阶段 C-3） ============
//
// 设计铁律（docs/protocols.md §6 / 开发实施计划 v2.x「协议向后兼容」）：
//   - 所有帧共用**同一个信封** Envelope{v, type, id, ts, payload}，形状在 A 阶段冻结
//   - 后续只允许**新增字段**，禁止删除/改名；新增消息类型只能追加常量
//   - 端侧永不直写 DB（不变量 1）：本文件只做形状定义与校验，不含任何 IO

// 协议版本协商：服务端支持 N 与 N-1（N 为当前版本）。
const (
	// CurrentProtocolVersion 服务端当前设备协议版本（N）。
	CurrentProtocolVersion = model.DefaultDeviceProtocolVersion
	// MinProtocolVersion 服务端仍接受的最低版本。
	//
	// N=1 时最低版本即 1；将来升到 2 时这里保持 1（双代兼容一个版本），
	// 升到 3 时才随之上移到 2 —— 收敛节奏与 observ.ProtocolVersion 同步。
	MinProtocolVersion = 1
)

// MessageType 设备协议消息类型（字符串枚举，便于日志检索与前端直接消费）。
type MessageType string

// 消息类型常量（端→服 / 服→端）。
const (
	// MsgHello 端→服：连上后的首帧自述（可选；缺省时以配对本机记录为准）。
	MsgHello MessageType = "hello"
	// MsgWelcome 服→端：握手确认（携带服务端时间、心跳参数、协议版本）。
	MsgWelcome MessageType = "welcome"
	// MsgPing 端→服：每 15s 一次，携带负载/能力摘要/协议版本。
	MsgPing MessageType = "ping"
	// MsgPong 服→端：对 ping 的应答，携带服务端时间与待派发任务数。
	MsgPong MessageType = "pong"
	// MsgError 双向：错误帧（Fatal=true 表示随后断开）。
	MsgError MessageType = "error"
	// MsgTaskDispatch 服→端：任务派发（C-4 dispatcher 发出）。
	MsgTaskDispatch MessageType = "task.dispatch"
	// MsgTaskProgress 端→服：执行进度流式块（C-4）。
	MsgTaskProgress MessageType = "task.progress"
	// MsgTaskResult 端→服：任务终态结果（C-4）。
	MsgTaskResult MessageType = "task.result"
	// MsgLeaseRevoked 服→端：会话租约被其他端抢占（C-6）。
	MsgLeaseRevoked MessageType = "lease.revoked"
	// MsgFsList 服→端：目录列举请求（L1，工作区宿主目录选择）。
	//
	// 🚨 刻意**不**复用 task.dispatch：TaskRequest.TaskID/ToolEventID 是工具事件的
	// 幂等键（落库主键），而目录浏览是高频、非审计操作；走 task 链路会让每次点开
	// 目录都产生一条 tool_event，污染审计列表与日志统计，且会冲掉 dispatcher
	// 只保留 256 条/5 分钟的幂等缓存。见 docs/工作区宿主与目录选择对接约定.md §3.4。
	MsgFsList MessageType = "fs.list"
	// MsgFsListResult 端→服：目录列举结果（L1）。
	MsgFsListResult MessageType = "fs.list.result"

	// MsgWorkspaceInvoke 服→端：工作区能力原语调用（能力代理，2026-12）。
	//
	// 🚨 这是「工具逻辑留服务端、文件读写下沉端侧」的关键通道（见
	// docs/工具执行面与跨端能力分层决策.md §6）。与 fs.list 同属**非任务帧**，
	// 但复用同一套请求-应答机制（信封 ID 配对），因为二者的隔离理由完全相同：
	//  - 它是**工具内部的实现细节**，不是一次工具调用 → 落 tool_event 会让
	//    一次 record_memory 产生两条审计记录；
	//  - 权限已在工具级判定过，原语级不应重复套用；
	//  - 前端不该看到「内部原语调用」的进度块。
	MsgWorkspaceInvoke MessageType = "workspace.invoke"
	// MsgWorkspaceInvokeResult 端→服：能力原语调用结果（信封 ID 必须逐字回显）。
	MsgWorkspaceInvokeResult MessageType = "workspace.invoke.result"

	// ---------- 浏览器调试会话（方案 C 桌面端宿主，2026-12）----------
	//
	// 🚨 为什么必须新增一族帧，而不是复用 workspace.invoke：
	//
	// 现有所有通道都是**服务端发起 → 端侧应答**（按信封 ID 配对）。
	// 而画面帧是**端侧自主产生、持续推给服务端的单向流**，没有"请求方"也无从配对 ——
	// 硬塞进 workspace.invoke 会出现「服务端必须先发一个请求，端侧才能回一帧」，
	// 而 screencast 每秒数帧，等于每秒伪造一个请求，语义与资源双双失控。
	//
	// 因此 browser.stream 是**本协议中唯一的端侧主动单向推送帧**。

	// MsgBrowserStream 端→服：浏览器会话事件流（画面帧 / console / network / journal）。
	//
	// 单向、无 ID 配对（服务端不对它应答）。按 payload.session_id 路由到对应会话的 Hub。
	// 帧类事件可丢（最新值语义），事件类不可静默丢 —— 由服务端 Hub 分层处理。
	MsgBrowserStream MessageType = "browser.stream"

	// MsgBrowserSession 服→端：会话控制（start / close / snapshot）。
	MsgBrowserSession MessageType = "browser.session"
	// MsgBrowserSessionResult 端→服：会话控制结果。
	MsgBrowserSessionResult MessageType = "browser.session.result"

	// MsgBrowserInput 服→端：注入输入（点击 / 键入 / 按键 / 滚动）。
	MsgBrowserInput MessageType = "browser.input"
	// MsgBrowserInputResult 端→服：注入结果。
	MsgBrowserInputResult MessageType = "browser.input.result"
)

// 帧级错误码（信封 error.payload.code，与 apperr 的对外错误码区分：
// 这里是协议内部码，端侧按它决定是否重连/升级）。
const (
	// FrameCodeBadFrame 帧格式非法（可继续使用连接）。
	FrameCodeBadFrame = "device.bad_frame"
	// FrameCodeProtocolMismatch 协议版本不兼容（Fatal，端侧应提示升级）。
	FrameCodeProtocolMismatch = "device.protocol_mismatch"
	// FrameCodeTaskUnsupported 服务端未启用远端执行（C-4 之前）。
	FrameCodeTaskUnsupported = "device.task_unsupported"
	// FrameCodeReplaced 同一设备被新连接替换（旧连接被服务端关闭）。
	FrameCodeReplaced = "device.replaced"
	// FrameCodeOfflineTimeout 超时无帧，服务端判定离线并关闭。
	FrameCodeOfflineTimeout = "device.offline_timeout"
	// FrameCodeRevoked 设备已被吊销。
	FrameCodeRevoked = "device.revoked"
	// FrameCodeServerClosing 服务端关闭（进程退出/设备域停用）。
	FrameCodeServerClosing = "device.server_closing"
	// FrameCodeWriteFailed 服务端写失败（通常是端侧已断开）。
	FrameCodeWriteFailed = "device.write_failed"
)

// IsTaskFrame 是否为任务派发族的帧（由 C-4 dispatcher 消费）。
func (t MessageType) IsTaskFrame() bool {
	switch t {
	case MsgTaskDispatch, MsgTaskProgress, MsgTaskResult:
		return true
	}
	return false
}

// Valid 是否为已知消息类型。
//
// 🚨 **新增帧类型时必须同步本白名单**（2026-12 实测事故，勿重犯）：
// 曾经 `MsgWorkspaceInvoke` / `MsgWorkspaceInvokeResult` 两帧常量已定义、
// 收发两侧都实现好了，却**漏加在这里**。后果是一整条断连风暴：
//
//	① 端侧执行完能力原语 → 回 `workspace.invoke.result`；
//	② 服务端 `env.Validate()` → `Valid()` 返回 false → 回 `error{device.bad_frame}`；
//	③ 端侧把 error 帧当致命错误 → 断开重连；
//	④ 重连瞬间服务端判离线 → **R3 取消进行中的对话** → 工具报 `fs.invoke_cancelled`。
//
// 表现是「设备每 N 秒莫名断连一次」（实为每个走能力代理的工具调用触发一次），
// 排查了多轮才定位。`protocol_test.go` 有一条守护测试遍历所有常量断言 Valid()。
func (t MessageType) Valid() bool {
	switch t {
	case MsgHello, MsgWelcome, MsgPing, MsgPong, MsgError,
		MsgTaskDispatch, MsgTaskProgress, MsgTaskResult, MsgLeaseRevoked,
		MsgFsList, MsgFsListResult,
		// 能力代理原语（workspace.invoke 请求 / 应答）。
		// 漏掉这两个会让端侧的应答被当成未知帧，进而连锁触发断连 + R3 杀对话。
		MsgWorkspaceInvoke, MsgWorkspaceInvokeResult,
		// 浏览器调试会话族（2026-12 桌面端宿主）。
		// 🚨 五个必须**一次加全**：漏任何一个都会让该方向的帧被判未知帧
		// → 断连 → R3 杀对话（与上面 workspace.invoke 同款事故）。
		// 端侧 hd_protocol::MessageType 必须同步，且有逐项比对的测试守着。
		MsgBrowserStream, MsgBrowserSession, MsgBrowserSessionResult,
		MsgBrowserInput, MsgBrowserInputResult:
		return true
	}
	return false
}

// Envelope 统一帧信封（所有设备协议消息的唯一外形）。
type Envelope struct {
	// V 协议版本（缺省 0 视为「未声明」，按最低兼容版本处理）。
	V int `json:"v"`
	// Type 消息类型。
	Type MessageType `json:"type"`
	// ID 帧 ID（请求/应答配对与幂等用；任务族复用 tool_event_id）。
	ID string `json:"id,omitempty"`
	// RunID 关联 Run（任务族与租约族使用；其余为空）。
	RunID string `json:"run_id,omitempty"`
	// TS 发送端毫秒时间戳（仅观测用，不参与判定）。
	TS int64 `json:"ts,omitempty"`
	// Payload 具体负载（原始 JSON，按 Type 二次解码）。
	Payload json.RawMessage `json:"payload,omitempty"`
}

// NewEnvelope 构造带当前版本号与时间戳的信封（payload 可为 nil）。
func NewEnvelope(t MessageType, id string, payload any) (Envelope, error) {
	return newEnvelopeAt(t, id, payload, time.Now())
}

// newEnvelopeAt 以指定时间构造（测试注入时钟用，避免 time.Now 抖动）。
func newEnvelopeAt(t MessageType, id string, payload any, now time.Time) (Envelope, error) {
	env := Envelope{V: CurrentProtocolVersion, Type: t, ID: id, TS: now.UnixMilli()}
	if payload == nil {
		return env, nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Envelope{}, fmt.Errorf("device: 序列化 %s 帧负载失败: %w", t, err)
	}
	env.Payload = raw
	return env, nil
}

// MustEnvelope 构造信封，失败返回带错误帧的兜底信封（仅内部已知结构体使用）。
func MustEnvelope(t MessageType, id string, payload any) Envelope {
	env, err := NewEnvelope(t, id, payload)
	if err != nil {
		return Envelope{V: CurrentProtocolVersion, Type: MsgError, ID: id}
	}
	return env
}

// Decode 把 Payload 解码到 v（空负载时置零并返回 nil）。
func (e Envelope) Decode(v any) error {
	if len(e.Payload) == 0 {
		return nil
	}
	if err := json.Unmarshal(e.Payload, v); err != nil {
		return fmt.Errorf("device: 解析 %s 帧负载失败: %w", e.Type, err)
	}
	return nil
}

// Validate 校验帧基本合法性（类型必须已知；轮次版本由 CompatibleVersion 判定）。
func (e Envelope) Validate() error {
	if e.Type == "" {
		return fmt.Errorf("device: 帧缺少 type")
	}
	if !e.Type.Valid() {
		return fmt.Errorf("device: 未知帧类型 %q", e.Type)
	}
	return nil
}

// SupportedVersions 返回服务端接受的版本集合（N 与 N-1）。
func SupportedVersions() []int {
	cur := CurrentProtocolVersion
	if MinProtocolVersion >= cur {
		return []int{cur}
	}
	return []int{cur, cur - 1}
}

// CompatibleVersion 判定端侧声明的协议版本是否兼容。
//
// 语义（宽进严出）：
//   - v == 0：端侧未声明（老端/首帧省略）→ 按最低兼容版本接受
//   - MinProtocolVersion ≤ v ≤ CurrentProtocolVersion → 兼容
//   - 其余（过旧/超前）→ device.protocol_mismatch，端侧必须提示升级，**不得静默降级执行**
func CompatibleVersion(v int) error {
	if v == 0 {
		return nil
	}
	if v >= MinProtocolVersion && v <= CurrentProtocolVersion {
		return nil
	}
	return apperr.New(apperr.CodeDeviceProtocolMismatch,
		"端侧协议版本 %d 不受支持（服务端支持 %d~%d）", v, MinProtocolVersion, CurrentProtocolVersion)
}

// ============ 各帧负载（新增字段只能追加，禁止改语义） ============

// HelloPayload 端侧自述（首帧）。
type HelloPayload struct {
	Name             string             `json:"name,omitempty"`
	Platform         string             `json:"platform,omitempty"`
	AppVersion       string             `json:"app_version,omitempty"`
	CapabilitiesHash string             `json:"capabilities_hash,omitempty"`
	ProtocolVersion  int                `json:"protocol_version,omitempty"`
	Capabilities     []model.Capability `json:"capabilities,omitempty"`
}

// WelcomePayload 握手确认（服务端参数下发，端侧据此驱动心跳节奏）。
type WelcomePayload struct {
	DeviceID        string `json:"device_id"`
	ServerTime      int64  `json:"server_time"`
	ProtocolVersion int    `json:"protocol_version"`
	HeartbeatS      int    `json:"heartbeat_s"`
	OfflineAfterS   int    `json:"offline_after_s"`
	Pending         int    `json:"pending"`
	// LeaseEpoch 会话租约代次（C-6 填充；0 表示无租约信息）。
	LeaseEpoch int64 `json:"lease_epoch,omitempty"`
}

// PingPayload 端侧心跳（每 15s）。
type PingPayload struct {
	Load             json.RawMessage `json:"load,omitempty"`
	CapabilitiesHash string          `json:"capabilities_hash,omitempty"`
	ProtocolVersion  int             `json:"protocol_version,omitempty"`
}

// PongPayload 服务端心跳应答。
type PongPayload struct {
	ServerTime      int64 `json:"server_time"`
	Pending         int   `json:"pending"`
	ProtocolVersion int   `json:"protocol_version"`
}

// ErrorPayload 错误帧负载。
type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	// Fatal 为 true 时服务端在写出本帧后关闭连接。
	Fatal bool `json:"fatal,omitempty"`
}

// FsListPayload 目录列举请求（服→端，L1）。
//
// Path 为空串表示「未定位」：端侧应只返回 roots（盘符/挂载点/已声明的白名单根），
// 让用户从根开始浏览（对齐 fs_handler.go 的服务端语义与前端 DirectoryPicker）。
type FsListPayload struct {
	Path      string `json:"path"`
	WithRoots bool   `json:"with_roots,omitempty"`
}

// FsDirEntry 一个目录项。
//
// 只有 name 与 path，**刻意不含任何文件元数据**：这是目录选择器，不是文件浏览器，
// 多一个字段就会诱使前端把浏览动作升级成枚举动作（见对接约定 §3.3 第 1、2 条）。
type FsDirEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// FsListResultPayload 目录列举结果（端→服，L1）。
//
// 字段与 web/src/lib/workspaceHost.ts 的 DirListing 逐字对齐，
// 也对应桌面端 hd-core/src/executor/fs.rs 的 DirListing。
type FsListResultPayload struct {
	// Path 当前目录绝对路径（宿主本机口径）；空串 = 未定位（只有 roots）
	Path string `json:"path"`
	// Parent 上级目录；null 表示已在白名单根层级，**绝不返回 ".."**
	Parent *string `json:"parent"`
	// Separator 宿主路径分隔符（Windows `\`，POSIX `/`），前端据此切面包屑
	Separator string `json:"separator"`
	// Roots 可选根（仅在 Path 为空时给出）
	Roots []FsDirEntry `json:"roots,omitempty"`
	// Dirs 子目录（只含目录，永不含文件）
	Dirs []FsDirEntry `json:"dirs"`
	// Truncated 目录项过多被截断
	Truncated bool `json:"truncated,omitempty"`
	// Error 端侧拒绝/失败原因（非空表示本次列举失败，Code 用于映射对外错误码）
	Error string `json:"error,omitempty"`
	// Code 端侧错误码（如 path_denied / path_not_found），服务端据此映射 apperr
	Code string `json:"code,omitempty"`
}

// 能力原语操作名（workspace.invoke 的 op 字段取值）。
//
// 一期只做三个：它们覆盖 ADR §6A 第 2 类 22 个工具的 99% 调用
// （ReadFile / WriteFile / List 三个方法的实测调用点见该文档 §6A.4）。
const (
	// WorkspaceOpReadFile 读取文件，返回 base64 编码内容（二进制安全）。
	WorkspaceOpReadFile = "read_file"
	// WorkspaceOpWriteFile 写入文件（覆盖/创建），data 为 base64 编码内容。
	WorkspaceOpWriteFile = "write_file"
	// WorkspaceOpList 列举目录，只返回目录名（与 fs.list 语义一致）。
	WorkspaceOpList = "list"
	// WorkspaceOpRestoreSnapshot 恢复端侧快照（2026-12 阶段 B 跨端回滚）。
	//
	// 语义：按 snapshot_id 从端侧本地 CAS 取回内容，写回 path 指向的文件。
	//
	// 🚨 端侧必须过 Policy 写闸门（`SnapshotStore::restore_checked`）：
	// 快照的 meta.json 在用户机器上可被篡改，若直接信任其中记录的路径写盘，
	// 就等于给远程开了一个不经沙箱的写盘入口。
	WorkspaceOpRestoreSnapshot = "restore_snapshot"
	// WorkspaceOpSnapshotUsage 查询端侧快照仓库占用（2026-12 D-UI）。
	//
	// 语义：只读统计，端侧回 Size（总字节数）与 SnapshotCount（条数）。
	// 存在的原因：端侧快照目录在**用户机器**上，服务端无法 stat；
	// 用户界面上因此看不到"快照占了多少磁盘"，风险是静默占满且无人知晓。
	//
	// 🚨 端侧必须走只读路径（不建目录、不淘汰、不改文件）：
	// 一个查询接口把用户可回滚的内容删掉，是本模块最坏的方向。
	// 若设备未装配快照能力，端侧必须回 unsupported —— **绝不返回 0**，
	// 否则 UI 会显示"占用 0 字节"，用户以为一切正常。
	WorkspaceOpSnapshotUsage = "snapshot_usage"
)

// WorkspaceInvokePayload 能力原语调用请求（服→端）。
//
// 路径语义：Path 是**相对于端侧工作区根**的路径（不是绝对路径）。
// 端侧才持有真实根，沙箱判定因此不可外包——端侧收到后必须自己过
// `Policy::check_path` / `check_path_for_write`。
type WorkspaceInvokePayload struct {
	// Op 操作名（见 WorkspaceOp* 常量）。
	Op string `json:"op"`
	// Path 相对工作区根的路径（禁止绝对路径与 `..`，端侧会再校验一次）。
	Path string `json:"path,omitempty"`
	// Data base64 编码的写入内容（仅 write_file 使用）。
	//
	// 用 base64 而非裸字符串：写入可能是二进制（如 save_image），
	// JSON 字符串无法安全承载任意字节序列。
	Data string `json:"data,omitempty"`
	// WorkspaceRoot 会话工作区根：**端侧机器上的**绝对路径。
	//
	// 存在的理由（2026-12 实测缺陷）：能力代理只传相对路径（如 `.harness/todo.json`），
	// 端侧靠 `Policy::absolutize` 拼到基准上。若端侧此刻还没有 workspace_base
	// （首次调用、或 task.dispatch 尚未热更），就会回落到白名单首根 `C:\`，
	// 拼成 `C:\.harness\todo.json` → 必然 `path_not_found`。
	// 让每次原语调用自带基准，时序就不再依赖「之前是否跑过 task.dispatch」。
	//
	// 🚨 这**绝不是**端侧白名单授权：端侧仍用自己的 Policy 三闸判归属，
	//    该路径若不可 canonicalize 或落在 roots 外，端侧照样拒绝。
	//    它只影响「相对路径拼到哪儿」，不扩大任何可访问范围。
	WorkspaceRoot string `json:"workspace_root,omitempty"`
	// SnapshotID 要恢复的端侧快照 ID（仅 restore_snapshot 使用，2026-12 阶段 B）。
	//
	// 与 Path 配合使用：Path 是**期望恢复到的**相对路径，端侧会校验
	// 「快照 meta 里记录的路径」与 Path 一致才恢复。
	//
	// 🚨 为什么必须同时给 Path 而不是只给 ID：快照的 meta.json 在用户机器上
	// 可被篡改，若只按 ID 恢复，端侧就变成「按本地 meta 里的任意路径写盘」。
	// 带上期望路径后，篡改 meta 会被路径一致性校验拦下。
	SnapshotID string `json:"snapshot_id,omitempty"`
}

// WorkspaceInvokeResultPayload 能力原语调用结果（端→服）。
//
// 成功与失败用同一帧承载（对齐 FsListResultPayload 的 Error/Code 形态），
// 调用方按 OK 或 Code 判定，避免为失败单独定义一种帧。
type WorkspaceInvokeResultPayload struct {
	// Data base64 编码的读取内容（仅 read_file 成功时给出）。
	Data string `json:"data,omitempty"`
	// Entries 目录项名称（仅 list 成功时给出，只含名字不含类型）。
	Entries []string `json:"entries,omitempty"`
	// Size 写入/读取的字节数（便于服务端做上限与审计校验）。
	Size int64 `json:"size,omitempty"`
	// Snapshot 本次写入/删除在**端侧**落下的快照元数据（2026-12 阶段 A）。
	//
	// 为什么必须有它：端侧每次写盘都会在用户机器上落快照（用于回滚），
	// 但服务端原本对此**一无所知** —— 实测会话 d9763577 有 14 次成功端侧写操作，
	// 主库 snapshots 表该会话记录数 = 0，导致 UI 看不到、也无法回滚。
	//
	// 🚨 **只传元数据，不传内容**：内容留在用户机器（端侧 CAS），这里只带
	// id / path / kind / size。单文件可达 WRITE_MAX_BYTES，回传全量会让 WS 帧暴涨。
	//
	// 可选字段（omitempty）：旧端侧不发送时该键不出现，服务端按 nil 跳过，
	// 行为与改造前逐字一致。
	Snapshot *WorkspaceSnapshotMeta `json:"snapshot,omitempty"`
	// SnapshotCount 端侧快照仓库的**快照条数**（仅 snapshot_usage 成功时给出，2026-12 D-UI）。
	//
	// 为什么不复用 Size 一个字段装两个值：Size 在全链路已有明确语义
	// （读写字节数），塞条数进去会让调用方无法区分。条数与 Size（总字节数）
	// 共同回答「占了多大、多少条」。
	SnapshotCount int64 `json:"snapshot_count,omitempty"`
	// OK 是否成功。false 时必须带 Code 与 Error。
	OK bool `json:"ok"`
	// Code 端侧错误码（path_denied / path_not_found / bad_args / io / timeout），
	// 服务端据此映射 apperr，不得臆造。
	Code string `json:"code,omitempty"`
	// Error 可读错误文案（直接来自端侧 ExecError 的 Display）。
	Error string `json:"error,omitempty"`
}

// WorkspaceSnapshotMeta 端侧快照的**元数据**（不含内容）。
//
// 与服务端本地快照的差别：服务端快照的 Paths[].Hash 指向服务端 CAS 里的
// blob（内容可恢复）；端侧快照的 hash 为空 —— 内容留在用户机器上，
// 服务端只持有这行元数据，恢复必须经设备通道下发（阶段 B）。
type WorkspaceSnapshotMeta struct {
	// ID 端侧快照 ID（端侧 SnapshotStore 的目录名）。
	ID string `json:"id"`
	// Path 产生快照的**相对路径**（相对会话工作区根）。
	//
	// 用相对路径而非端侧绝对路径：服务端 CAS 与 UI 都以工作区相对路径为键，
	// 传绝对路径会让同一文件在不同机器上产生不同的键，无法比对与展示。
	Path string `json:"path"`
	// Kind 快照时序语义：before / after。
	Kind string `json:"kind,omitempty"`
	// Size 原文件字节数（新建文件时为 0）。
	Size int64 `json:"size,omitempty"`
}

// ---------- 浏览器调试会话 payload（方案 C 桌面端宿主，2026-12）----------

// BrowserSessionOp 会话控制操作名（MsgBrowserSession 的 Op 字段）。
const (
	// BrowserOpStart 拉起长驻浏览器并导航（端侧随后开始推 browser.stream）。
	BrowserOpStart = "start"
	// BrowserOpClose 关闭会话并杀浏览器子进程。
	BrowserOpClose = "close"
	// BrowserOpSnapshot 取即时调试快照（DOM / 最近事件）。
	BrowserOpSnapshot = "snapshot"
)

// BrowserStreamPayload 端→服：会话事件流单帧（MsgBrowserStream）。
//
// 🚨 这是本协议**唯一的端侧主动单向推送帧**：服务端不对它应答。
// 因此没有 OK/Code/Error 三件套，也不需要信封 ID 配对。
type BrowserStreamPayload struct {
	// SessionID 会话 ID（服务端生成、经 browser.session 下发给端侧）。
	//
	// 服务端按它路由到对应会话的 Hub。一台设备可同时跑多个会话，
	// 因此**不能按 device_id 路由**（否则多会话画面会串台）。
	SessionID string `json:"session_id"`
	// Seq 端侧会话内单调递增序号（服务端 Hub 会重新编号，此字段仅用于端侧自查与去乱序）。
	Seq int64 `json:"seq,omitempty"`
	// Kind 事件类型（见 BrowserEvent* 常量）。
	Kind string `json:"kind"`
	// At 事件发生时间（Unix 毫秒）。
	At int64 `json:"at,omitempty"`

	// ---- 帧（Kind = BrowserEventFrame）----
	// Data base64 编码的 JPEG 画面。
	Data string `json:"data,omitempty"`
	// W / H 帧宽高（面板做坐标映射用）。
	W int `json:"w,omitempty"`
	H int `json:"h,omitempty"`

	// ---- console（Kind = BrowserEventConsole）----
	// Level console 级别（log/warning/error/exception）。
	Level string `json:"level,omitempty"`
	// Text 日志文本或异常描述。
	Text string `json:"text,omitempty"`

	// ---- network（Kind = BrowserEventNetwork）----
	// Phase request / done。
	Phase string `json:"phase,omitempty"`
	// URL / Method 请求地址与方法。
	URL    string `json:"url,omitempty"`
	Method string `json:"method,omitempty"`
	// ReqID CDP requestId（配对 request 与 done）。
	ReqID string `json:"request_id,omitempty"`
	// NetOK 请求是否成功（仅 phase=done 有意义）。
	NetOK bool `json:"ok,omitempty"`
	// NetError 失败原因（仅 phase=done 且失败时）。
	NetError string `json:"error,omitempty"`
}

// 浏览器事件类型（BrowserStreamPayload.Kind 与 BrowserSessionResultPayload 的 Journal 共用）。
const (
	// BrowserEventFrame 画面帧（最新值语义，可丢）。
	BrowserEventFrame = "frame"
	// BrowserEventConsole console 日志 / 运行时异常。
	BrowserEventConsole = "console"
	// BrowserEventNetwork 网络请求事件。
	BrowserEventNetwork = "network"
	// BrowserEventJournal 动作流水（navigate / click / type / scroll）。
	BrowserEventJournal = "journal"
	// BrowserEventState 会话状态变更。
	BrowserEventState = "state"
)

// BrowserSessionPayload 服→端：会话控制请求（MsgBrowserSession）。
type BrowserSessionPayload struct {
	// SessionID 会话 ID（端侧据此命名内部会话，不自行生成）。
	SessionID string `json:"session_id"`
	// Op 操作（start / close / snapshot）。
	Op string `json:"op"`
	// URL 初始页面（仅 start 使用；可空 = about:blank）。
	URL string `json:"url,omitempty"`
}

// BrowserSessionResultPayload 端→服：会话控制结果（MsgBrowserSessionResult）。
type BrowserSessionResultPayload struct {
	// SessionID 会话 ID（逐字回显）。
	SessionID string `json:"session_id"`
	// Op 操作（逐字回显，便于服务端在乱序应答时核对）。
	Op string `json:"op,omitempty"`
	// OK 是否成功。false 时必须带 Error。
	OK bool `json:"ok"`
	// Error 可读错误文案（端侧 ExecError 的 Display）。
	Error string `json:"error,omitempty"`

	// ---- snapshot 结果 ----
	// URL / Title 当前页面。
	URL   string `json:"url,omitempty"`
	Title string `json:"title,omitempty"`
	// DOM 页面渲染后的可见文本。
	DOM string `json:"dom,omitempty"`
	// Console / Network / Journal 最近事件（有界，端侧只保留最近 N 条）。
	Console []BrowserStreamPayload `json:"console,omitempty"`
	Network []BrowserStreamPayload `json:"network,omitempty"`
	Journal []BrowserStreamPayload `json:"journal,omitempty"`
}

// BrowserInputPayload 服→端：注入输入（MsgBrowserInput）。
type BrowserInputPayload struct {
	// SessionID 目标会话。
	SessionID string `json:"session_id"`
	// Kind click / type / key / scroll / move。
	Kind string `json:"kind"`
	// X / Y 页面 CSS 像素坐标（**不是**截图缩放后的像素）。
	X float64 `json:"x,omitempty"`
	Y float64 `json:"y,omitempty"`
	// Text 输入文本（kind=type）。
	Text string `json:"text,omitempty"`
	// Selector 可选目标选择器。
	Selector string `json:"selector,omitempty"`
	// Key 按键名（kind=key）。
	Key string `json:"key,omitempty"`
	// DX / DY 滚动量（kind=scroll）。
	DX float64 `json:"dx,omitempty"`
	DY float64 `json:"dy,omitempty"`
}

// BrowserInputResultPayload 端→服：注入结果（MsgBrowserInputResult）。
type BrowserInputResultPayload struct {
	// SessionID 会话 ID（逐字回显）。
	SessionID string `json:"session_id"`
	// OK 是否成功。
	OK bool `json:"ok"`
	// Error 失败原因。
	Error string `json:"error,omitempty"`
}

// TaskDispatchPayload 任务派发（C-4；A 阶段冻结的必选形状 + v2 增量可选字段）。
//
// v2 增量（2026-12，阶段 C）：新增可选 workspace_root。**不是**破坏性变更——
// 端侧用 serde 反序列化，未知字段默认忽略；服务端用 omitempty，未取到根时该键
// 根本不出现在 JSON 里，旧端侧（不认识此字段）与旧服务端（不发送）双向兼容。
type TaskDispatchPayload struct {
	TaskID      string          `json:"task_id"` // = tool_event_id，端侧据此做幂等
	RunID       string          `json:"run_id"`
	ToolEventID string          `json:"tool_event_id"`
	ToolName    string          `json:"tool_name"`
	Args        json.RawMessage `json:"args,omitempty"`
	Deadline    int64           `json:"deadline"`          // 毫秒时间戳，超时端侧可放弃
	Attempt     int             `json:"attempt,omitempty"` // 重派次数（>=1）
	// WorkspaceRoot 会话工作区根：**端侧机器上的**绝对路径。
	//
	// 唯一用途：当模型未给 glob/grep 传 path 时，端侧以它作为**默认扫描基准**。
	// 之所以必须下发：否则端侧无会话根可用，只能回落到初始整机盘符白名单，
	// 对 "**/go.mod" 这类模式做全盘递归 → 必然 30s 超时（真实缺陷取证）。
	//
	// 🚨 这**绝不是**端侧白名单授权：
	//   - 端侧仍用自己的 Policy 三闸（参数闸/解析闸/最终路径闸）判归属；
	//   - 该路径若不在端侧 roots 内或无法 canonicalize，端侧**丢弃并告警**，
	//     绝不因服务端说了这句话就扩大文件访问面。
	//
	// 为空（omitempty 不出现）表示「服务端没有可下发的会话根」，端侧行为与改造前一致。
	WorkspaceRoot string `json:"workspace_root,omitempty"`
	// SessionID 会话 ID（2026-12，截图资产化需要）。
	//
	// 唯一用途：端侧把浏览器截图等**中间产物**落到「会话隔离域」
	// （`<data>/sessions/<session_id>/artifacts/...`），而不是用户项目目录。
	//
	// 为什么必须由服务端下发：端侧只认识 run_id / tool_event_id，二者都是
	// **一次性**标识（每次调用唯一），拿它们当目录名会让每张截图各占一个目录，
	// 配额淘汰（按会话滚动保留 N 张）完全失效。
	//
	// 🚨 与 WorkspaceRoot 一样，它**不是**授权：只决定「缓存文件落到哪个子目录」，
	// 不参与任何白名单判定；端侧必须对取值做严格校验（拒绝路径分隔符 / 上跳段），
	// 绝不允许服务端用这个字段把写入引出 artifacts 根。
	//
	// 为空（omitempty 不出现）表示旧服务端：端侧回落到以 run_id 派生的临时会话键，
	// 行为可降级但不报错（旧端侧亦忽略未知字段，双向兼容）。
	SessionID string `json:"session_id,omitempty"`
}

// TaskProgressPayload 执行进度（C-4；端侧只产事件，不落库）。
type TaskProgressPayload struct {
	TaskID      string `json:"task_id"`
	RunID       string `json:"run_id"`
	ToolEventID string `json:"tool_event_id"`
	Chunk       string `json:"chunk"`
}

// TaskResultPayload 任务终态（C-4）。端侧结果一律 source_trust=untrusted。
type TaskResultPayload struct {
	TaskID      string          `json:"task_id"`
	RunID       string          `json:"run_id"`
	ToolEventID string          `json:"tool_event_id"`
	Status      string          `json:"status"` // success | failed | cancelled
	Result      json.RawMessage `json:"result,omitempty"`
	Error       string          `json:"error,omitempty"`
	SourceTrust string          `json:"source_trust,omitempty"`
}

// LeaseRevokedPayload 租约被抢占通知（C-6）。
type LeaseRevokedPayload struct {
	SessionID string `json:"session_id"`
	Epoch     int64  `json:"epoch"`
	Reason    string `json:"reason,omitempty"`
}
