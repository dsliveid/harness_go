package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/device"
	"harness-go/internal/model"
	"harness-go/internal/store"
)

// DeviceWSPath 设备长连接（出站 WS）端点路径，配对成功时下发给端侧。
const DeviceWSPath = "/api/v1/devices/ws"

// devicePairAttemptLimit 同一来源的**配对失败**次数上限（防暴力枚举 6 位码）。
//
// 只统计失败：成功不影响后续配对；成功后即清零，避免正常联调被误伤。
const devicePairAttemptLimit = 6

// DeviceServiceOptions DeviceService 依赖与配置（由 cmd 从 config.Devices 段映射）。
type DeviceServiceOptions struct {
	Main *store.MainStore

	Enabled        bool          // 设备域总开关（false 时端点返回 device.disabled）
	PairTTL        time.Duration // 配对码有效期，默认 120s
	Heartbeat      time.Duration // 端侧 ping 间隔
	OfflineAfter   time.Duration // 无帧判离线阈值
	TaskTTL        time.Duration // 任务派发超时
	StrictApproval bool          // 高风险审批是否仅限执行端设备确认

	// Disconnector 吊销设备时主动断开其长连接（C-3 网关实现；未接线为 nil）。
	Disconnector DeviceDisconnector

	// Leases 会话租约管理器（C-6）。可为 nil：设备域关闭时引擎不做跨端租约，
	// 仅保留本地 mutex（行为与 C 阶段之前完全一致）。
	Leases *device.LeaseManager
}

// DeviceDisconnector 由 WS 网关注入的断连能力（窄接口，避免 service 依赖 gateway 细节）。
type DeviceDisconnector interface {
	CloseDevice(deviceID, reason string)
}

// DeviceService 设备用例（阶段 C-2）：配对、列表、吊销。
//
// 铁律：
//   - 设备表全在主库 → 与配对码消费同库，天然无跨库事务
//   - 令牌明文**永不出栈**（List/Get 一律清空 TokenHash，仅配对成功返回一次明文）
//   - 配对失败统一 apperr.CodeDevicePairCodeInvalid（不存在/已消费/已过期同码，防枚举）
type DeviceService struct {
	main          *store.MainStore
	pairCodes     *device.PairCodeIssuer
	enabled       bool
	heartbeat     time.Duration
	offlineAfter  time.Duration
	taskTTL       time.Duration
	strictApprove bool
	disconnector  DeviceDisconnector
	leases        *device.LeaseManager
	limiter       *attemptLimiter
	// revokedHook 设备被吊销后的通知钩子（解绑双向收敛）。
	//
	// 为什么用后置注入而不是构造参数：service 不能 import internal/device 的
	// StateBus（依赖方向是 device → service 的观察回调，反过来会成环），
	// 与既有 SetDisconnector 同一手法。
	//
	// 用途：把「吊销」这件事广播到观察面（SSE device.revoked），
	// 否则管理端吊销后 Web 列表只能等用户手动点刷新才消失。
	revokedHook func(ctx context.Context, deviceID string)
}

// NewDeviceService 创建设备用例；会话/维护任务通过其方法访问配对与租约信息。
func NewDeviceService(opts DeviceServiceOptions) *DeviceService {
	ttl := opts.PairTTL
	if ttl <= 0 {
		ttl = device.DefaultPairTTL
	}
	heartbeat := opts.Heartbeat
	if heartbeat <= 0 {
		heartbeat = 15 * time.Second
	}
	offline := opts.OfflineAfter
	if offline <= 0 {
		offline = 3 * heartbeat
	}
	taskTTL := opts.TaskTTL
	if taskTTL <= 0 {
		taskTTL = 600 * time.Second
	}
	return &DeviceService{
		main:          opts.Main,
		pairCodes:     device.NewPairCodeIssuer(opts.Main.PairCodes(), ttl),
		enabled:       opts.Enabled,
		heartbeat:     heartbeat,
		offlineAfter:  offline,
		taskTTL:       taskTTL,
		strictApprove: opts.StrictApproval,
		disconnector:  opts.Disconnector,
		leases:        opts.Leases,
		limiter:       newAttemptLimiter(devicePairAttemptLimit, time.Minute),
	}
}

// Enabled 设备域是否启用。
func (s *DeviceService) Enabled() bool { return s.enabled }

// PairTTL 配对码有效期（端点回显用）。
func (s *DeviceService) PairTTL() time.Duration { return s.pairCodes.TTL() }

// Heartbeat 心跳间隔（C-3 网关与前端提示用）。
func (s *DeviceService) Heartbeat() time.Duration { return s.heartbeat }

// OfflineAfter 无帧判离线阈值。
func (s *DeviceService) OfflineAfter() time.Duration { return s.offlineAfter }

// TaskTTL 任务派发超时。
func (s *DeviceService) TaskTTL() time.Duration { return s.taskTTL }

// StrictApprovalDevice 高风险审批是否仅限执行端设备确认。
func (s *DeviceService) StrictApprovalDevice() bool { return s.strictApprove }

// SetPairClock 注入时钟（测试用）。
func (s *DeviceService) SetPairClock(fn func() time.Time) { s.pairCodes.SetClock(fn) }

// SetDisconnector 注入断连能力（cmd 装配时用：WS 网关注册后回填）。
//
// 之所以后置注入：DeviceService 与 device.Gateway 相互引用（网关鉴权调 service），
// 用窄接口 + 后置 setter 打破构造期循环依赖。
func (s *DeviceService) SetDisconnector(d DeviceDisconnector) { s.disconnector = d }

// SetRevokedHook 注入「吊销后通知观察面」的钩子（cmd 装配时用：StateBus 建好后回填）。
//
// 与 SetDisconnector 同一取向后置注入：service 不 import device 包，
// 由装配方把 service.Revoke 与 StateBus.Remove 组合起来。
func (s *DeviceService) SetRevokedHook(fn func(ctx context.Context, deviceID string)) {
	s.revokedHook = fn
}

// notifyRevoked 吊销成功后的统一后置动作：断开长连接 + 广播观察面。
//
// 两件事都**不允许阻断**吊销本身：吊销已经落库生效，断连/广播失败只是
// 观察面滞后（SSE 会在下次重连快照时收敛），绝不能因此让 API 报错。
func (s *DeviceService) notifyRevoked(ctx context.Context, deviceID string) {
	if s.disconnector != nil {
		s.disconnector.CloseDevice(deviceID, "device.revoked")
	}
	if s.revokedHook != nil {
		s.revokedHook(ctx, deviceID)
	}
}

// ============ 在线状态落库（C-3 网关回调，错误只记日志不阻断连接） ============
//
// 三者都是 Hub 的持久化钩子：网关/hub 只管在线状态，落库一律经这里；
// 同一主库、单条 UPDATE，天然无跨库事务。

// MarkOnline 标记设备上线（WS 注册成功时）。
func (s *DeviceService) MarkOnline(ctx context.Context, deviceID string) {
	if err := s.main.Devices().MarkOnline(ctx, deviceID, nowMillis()); err != nil {
		// 设备可能刚被吊销（终态），属正常竞态，不阻断
		logDeviceWarn("标记设备在线失败", deviceID, err)
	}
}

// MarkOffline 标记设备离线（断线或心跳超时）。
func (s *DeviceService) MarkOffline(ctx context.Context, deviceID string) {
	if err := s.main.Devices().MarkOffline(ctx, deviceID, nowMillis()); err != nil {
		logDeviceWarn("标记设备离线失败", deviceID, err)
	}
}

// RecordHeartbeat 刷新心跳与负载快照（ping / hello 帧）。
func (s *DeviceService) RecordHeartbeat(ctx context.Context, deviceID string, at int64,
	load json.RawMessage, capsHash string, proto int) {
	if at <= 0 {
		at = nowMillis()
	}
	if err := s.main.Devices().UpdateHeartbeat(ctx, deviceID, at, load, capsHash, proto); err != nil {
		logDeviceWarn("刷新设备心跳失败", deviceID, err)
	}
}

// nowMillis 当前毫秒时间戳。
func nowMillis() int64 { return time.Now().UnixMilli() }

// ReplaceCapabilitiesFromHello 用端侧 hello 上报的**全量**清单重建该设备的能力投影
// （P0 投影修复；由 device.Hub 的 OnCapabilities 回调注入）。
//
// 为什么在 service 层落库而不是在 gateway 直接调 store：网关铁律是「端侧只产事件，
// 永不直写 DB」（gateway.go 头注释），落库一律经 Hub 回调 → service。
//
// 语义：
//   - 整份覆盖设备能力（Capabilities().Replace 先删后插），不做增量拼接：
//     hello 的 capabilities 就是端侧当前全量能力（协议能力 + plugin: 项），
//     只有全量覆盖才能让「端侧删掉的能力」在投影上真正消失。
//   - 空清单直接跳过（Hub 层已挡一次；这里再兜一次，避免把投影误清空）。
func (s *DeviceService) ReplaceCapabilitiesFromHello(ctx context.Context, deviceID string, caps []model.Capability) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" || len(caps) == 0 || s.main == nil {
		return
	}
	next := normalizeCapabilities(caps, deviceID)
	if err := s.main.Capabilities().Replace(ctx, deviceID, next); err != nil {
		logDeviceWarn("hello 上报的能力清单落库失败（工具投影可能过期）", deviceID, err)
		return
	}
	if !hasPluginCapability(next) {
		logDeviceWarn("hello 未携带本地已装工具清单（plugin: 项缺失），工具投影可能不完整", deviceID, nil)
	}
	if !hasNonPluginCapability(next) {
		// 协议能力（workspace.list / fs.list 等）被全量覆盖抹掉会导致桌面端选目录立刻报
		// 「该设备未申报目录列举能力」—— 线上级故障，但 hello 全量覆盖是对的不该擅自兜底，
		// 所以只 warn 让运维可观测：端侧 hello 必须带完整 capabilities（含协议能力）。
		logDeviceWarn("hello 上报的清单不含任何协议能力（非 plugin: 项），目录列举等能力协商可能失效", deviceID, nil)
	}
}

// logDeviceWarn 设备域非致命错误日志（slog 默认 logger，避免把 logger 注入每处）。
func logDeviceWarn(msg, deviceID string, err error) {
	slog.Default().Warn(msg, "device_id", deviceID, "err", err)
}

// ============ 配对码 ============

// PairCodeView 配对码签发结果（管理端展示，TTL 120s）。
type PairCodeView struct {
	Code       string           `json:"code"`
	ExpiresAt  int64            `json:"expires_at"`
	TTLSec     int              `json:"ttl_s"`
	DeviceName string           `json:"device_name,omitempty"`
	DeviceKind model.DeviceKind `json:"device_kind,omitempty"`
	// WorkspaceID 本码兑换后要绑定的工作空间（空 = 不指定，配对后自动新建）。
	//
	// 回传给前端是为了让管理端在码卡片上显示「配对后将绑定到 X」——用户需要
	// 在端侧输码之前确认这件事，否则只能事后去工作空间面板猜发生了什么。
	WorkspaceID string `json:"workspace_id,omitempty"`
	// ServerNow 服务端签发时刻（Unix 毫秒）。
	//
	// 为什么必须下发：`expires_at` 是**服务端时钟**，而控制台倒计时用的是浏览器
	// 的 `Date.now()`（客户端时钟）。两者基准不同，客户端快几十秒就会把仍在有效期的
	// 码显示成「已过期」，慢几十秒则会显示「还有 Ns」而端侧其实已经换不了码。
	// 前端据此估算时钟偏移（服务端时间 - 本机时间），倒计时在服务端时间轴上算，
	// 从而与 status 判定严格同一基准。
	//
	// 🚨 时间源必须是 s.pairCodes.Now()（与 status 判定同源，见 device/paircode.go:161-164），
	// **不得**改用 time.Now()/nowMillis()：一旦测试注入时钟或 TTL 逻辑换时钟，
	// 两者就会漂移出「status=pending 却已过 expires_at」的自相矛盾。
	ServerNow int64 `json:"server_now"`
}

// IssuePairCode 生成 6 位配对码（TTL 120s，一次性消费）。
//
// userID 是授权者（签发配对码时的登录账号）。它由**需鉴权**的 handler 传入，
// 是「配对成功后免二次登录」的唯一身份来源：兑换时据此签发对应用户会话。
// 传空串合法（不携带授权身份），此时端侧配对后仍需登录。
//
// workspaceID 非空表示「配对成功后把该工作空间绑定给新设备」。校验放在签发时
// （而不是等配对时才发现不能用）：此刻有登录态、有空间列表，能立刻给出可读错误；
// 端侧配对只有 6 位码，报「空间不合法」对用户毫无意义。
func (s *DeviceService) IssuePairCode(ctx context.Context, userID, deviceName string, kind model.DeviceKind, workspaceID string) (*PairCodeView, error) {
	if !s.enabled {
		return nil, apperr.New(apperr.CodeDeviceDisabled, "设备配对功能未启用")
	}
	wsID := strings.TrimSpace(workspaceID)
	if wsID != "" {
		if err := s.validatePairTargetWorkspace(ctx, wsID, kind); err != nil {
			return nil, err
		}
	}
	pc, err := s.pairCodes.Issue(ctx, deviceName, kind, userID)
	if err != nil {
		return nil, err
	}
	pc.WorkspaceID = wsID
	// Issue 已把行写进库（workspace_id 为空串），这里补写目标空间。
	// 之所以直接走仓储而不是给 PairCodeIssuer.Issue 加参数：
	// 签发的语义是「生成一个随机码」，而「码要绑定哪个空间」是业务选择，
	// 且校验已在本方法上半段完成 —— 让它保持窄接口（PairCodeStore）零扩张。
	if wsID != "" {
		if err := s.main.PairCodes().SetWorkspace(ctx, pc.Code, wsID); err != nil {
			return nil, err
		}
	}
	return &PairCodeView{
		Code:        pc.Code,
		ExpiresAt:   pc.ExpiresAt,
		TTLSec:      int(s.pairCodes.TTL() / time.Second),
		DeviceName:  pc.DeviceName,
		DeviceKind:  pc.DeviceKind,
		WorkspaceID: wsID,
		// 与 status 判定同一时间源（见字段注释的 🚨）。
		ServerNow: s.pairCodes.Now(),
	}, nil
}

// validatePairTargetWorkspace 校验配对码指定的目标工作空间可用（签发时一次性把关）。
//
// 三条判据（缺一不可，全部在签发时给出可读错误）：
//   - 空间存在：不存在 → 404（用户可能在另一个标签页删了它）；
//   - 空间未绑定：已绑定 → 409。**不能**允许抢占：那会把另一台正在用的设备挤掉；
//   - 形态匹配：kind 不一致 → 400，复用 checkKindMatchesDevice（提权防线，不另写一套）。
//
// deviceName / kind 都为空时（端侧自行上报形态）跳过形态校验：此时还不知道
// 端侧会报什么 kind，配对时 Pair 会用真实的 Device.Kind 再校验一次，
// 那一次才是权威（本方法只是「尽量早点告诉用户」，不是安全边界）。
func (s *DeviceService) validatePairTargetWorkspace(ctx context.Context, workspaceID string, kind model.DeviceKind) error {
	if s.main == nil {
		return nil
	}
	ws, err := s.main.Workspaces().Get(ctx, workspaceID)
	if err != nil {
		return wrapStoreErr(err, apperr.CodeNotFound, "指定的工作空间不存在")
	}
	if strings.TrimSpace(ws.DeviceID) != "" {
		return apperr.New(apperr.CodeConflict, "工作空间 %s 已绑定设备 %s，请先解绑归属", workspaceID, ws.DeviceID)
	}
	if kind.Valid() {
		if want, ok := workspaceKindForDevice(kind); ok && want != ws.Kind {
			return invalidArg("工作空间 %s 的类型是 %s，与设备类型 %s 不匹配（该设备需要 %s 空间）",
				workspaceID, ws.Kind, kind, want)
		}
	}
	return nil
}

// 配对码状态三态（服务端唯一真源，前端不做任何启发式推断）。
const (
	// PairCodeStatusPending 仍在有效期内且未被兑换。
	PairCodeStatusPending = "pending"
	// PairCodeStatusConsumed 已被兑换（Consume 写入了 consumed_at）——码即时失效。
	PairCodeStatusConsumed = "consumed"
	// PairCodeStatusExpired 未被兑换但已过 TTL。
	PairCodeStatusExpired = "expired"
)

// PairCodeStatusView 单个配对码的当前状态（管理端轮询用）。
//
// 存在的理由：`Consume` 是原子 UPDATE，码被兑换的那一瞬间就再也查不出「为什么不能用了」，
// 而管理端只拿到签发时的 {code, expires_at, ttl_s}，只能靠本地倒计时猜 ——
// 于是「端侧配对成功、服务端仍显示还有 100s 可用」成为必然现象。
type PairCodeStatusView struct {
	Code      string `json:"code"`
	Status    string `json:"status"` // pending / consumed / expired
	TTLSec    int    `json:"ttl_s"`
	ExpiresAt int64  `json:"expires_at"`
	// ServerNow 服务端**判定本次 status 时**所用的时刻（Unix 毫秒）。
	//
	// 与 status 同源同刻：它取的就是 PairCodeStatus 里那个用于比较 expires_at 的
	// `now`，因此前端可无条件信任「server_now < expires_at ⇒ 此刻确实未过期」。
	// 客户端时钟偏移不再污染结论 —— 这正是「本机时钟快 → 界面误报已过期」的修法。
	ServerNow int64 `json:"server_now"`
	// ConsumedAt 兑换时刻（Unix 毫秒），仅 status=consumed 时出现。
	ConsumedAt *int64 `json:"consumed_at,omitempty"`
}

// PairCodeStatus 查询配对码当前状态（只读，不产生任何副作用）。
//
// 鉴权语义（防枚举，必须与 Pair 保持同一错误码）：
//   - 码形状非法 / 不存在 / **不属于调用者** → 一律 apperr.CodeDevicePairCodeInvalid。
//     之所以不区分，是因为本端点若不设防，就等于给 6 位码空间开了一个不限流的探测口。
//   - 历史码（user_id 为空串）同样视为「不属于任何人」→ invalid：它没有可校验的归属，
//     若放行则任意登录用户都能读走别人窗口内的码（虽然读到码本身也换不了设备，
//     但会泄露"某人正在配对新设备"这一事实，且无收益，故一律拒绝）。
//
// 状态推导：consumed_at 非空 → consumed；否则 expires_at <= now → expired；否则 pending。
// 三个分支互斥且穷尽，判定只发生在这里，前端仅消费结果。
func (s *DeviceService) PairCodeStatus(ctx context.Context, userID, code string) (*PairCodeStatusView, error) {
	if !s.enabled {
		return nil, apperr.New(apperr.CodeDeviceDisabled, "设备配对功能未启用")
	}
	owner := strings.TrimSpace(userID)
	pc, err := s.pairCodes.Status(ctx, code)
	if err != nil {
		if errors.Is(err, device.ErrPairCodeInvalid) || errors.Is(err, store.ErrNotFound) {
			return nil, apperr.New(apperr.CodeDevicePairCodeInvalid, "配对码无效或已过期")
		}
		return nil, err
	}
	if owner == "" || pc.UserID != owner {
		return nil, apperr.New(apperr.CodeDevicePairCodeInvalid, "配对码无效或已过期")
	}

	now := s.pairCodes.Now()
	status := PairCodeStatusPending
	var consumedAt *int64
	switch {
	case pc.ConsumedAt != nil:
		status = PairCodeStatusConsumed
		consumedAt = pc.ConsumedAt
	case pc.ExpiresAt <= now:
		status = PairCodeStatusExpired
	}
	return &PairCodeStatusView{
		Code:      pc.Code,
		Status:    status,
		TTLSec:    int(s.pairCodes.TTL() / time.Second),
		ExpiresAt: pc.ExpiresAt,
		// 复用上面判定 status 用的同一个 now，绝不二次取时：
		// 否则会出现「status=pending 而 server_now 已越过 expires_at」的自相矛盾。
		ServerNow:  now,
		ConsumedAt: consumedAt,
	}, nil
}

// PairRequest 端侧配对请求。
type PairRequest struct {
	Code         string             `json:"code"`
	Name         string             `json:"name"`
	Kind         model.DeviceKind   `json:"kind"`
	Platform     string             `json:"platform"`
	AppVersion   string             `json:"app_version"`
	Capabilities []model.Capability `json:"capabilities"`
}

// PairResult 配对成功结果：device_token 明文**仅此一次**返回。
type PairResult struct {
	DeviceID        string `json:"device_id"`
	DeviceToken     string `json:"device_token"`
	WSPath          string `json:"ws_path"`
	ProtocolVersion int    `json:"protocol_version"`

	// OwnerUserID 配对码携带的授权用户（生成配对码时的登录账号）。
	//
	// 刻意 `json:"-"`：它是**服务端内部凭据**，供 api 层据此顺带签发用户会话，
	// 绝不随配对响应裸奔（客户端需要的是签发结果 user_token，不是"谁的 id"）。
	// 为空表示本次配对不携带授权身份（历史码 / 未登录签发），端侧回落登录页。
	OwnerUserID string `json:"-"`
}

// Pair 端侧凭码配对：原子消费码 → 创建设备 → 落能力项 → 返回令牌明文。
//
// 失败一律返回 apperr.CodeDevicePairCodeInvalid（防枚举）；失败计入来源限流（6 次/分钟）。
func (s *DeviceService) Pair(ctx context.Context, clientKey string, req PairRequest) (*PairResult, error) {
	if !s.enabled {
		return nil, apperr.New(apperr.CodeDeviceDisabled, "设备配对功能未启用")
	}
	key := strings.TrimSpace(clientKey)
	if s.limiter.exceeded(key) {
		return nil, apperr.New(apperr.CodeRateLimited, "配对失败次数过多，请稍后再试")
	}

	pc, err := s.pairCodes.Redeem(ctx, req.Code)
	if err != nil {
		if errors.Is(err, device.ErrPairCodeInvalid) {
			s.limiter.fail(key)
			return nil, apperr.New(apperr.CodeDevicePairCodeInvalid, "配对码无效或已过期")
		}
		return nil, err
	}

	kind := req.Kind
	if !kind.Valid() {
		kind = pc.DeviceKind
	}
	if !kind.Valid() {
		kind = model.DeviceKindDesktop
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = pc.DeviceName
	}
	if name == "" {
		name = string(kind)
	}

	plain, err := device.NewDeviceToken()
	if err != nil {
		return nil, err
	}
	caps := normalizeCapabilities(req.Capabilities, "")
	d := &model.Device{
		ID:               newID(),
		Name:             name,
		Kind:             kind,
		Platform:         strings.TrimSpace(req.Platform),
		Status:           model.DeviceOffline, // 配对完成≠已连上，等 WS 上线再置 online
		CapabilitiesHash: device.CapabilitiesHash(caps),
		ProtocolVersion:  model.DefaultDeviceProtocolVersion,
		AppVersion:       strings.TrimSpace(req.AppVersion),
		TokenHash:        device.HashDeviceToken(plain),
		// 归属落库：这是「设备与账号持久绑定」的写入点。
		// 配对码已被消费，此后设备归属只能从这里读；为空则是历史/无授权者配对，
		// 语义见 model.Device.UserID 的注释（/devices/session 会对它返回 owner_unknown）。
		UserID: strings.TrimSpace(pc.UserID),
	}
	if err := s.main.Devices().Create(ctx, d); err != nil {
		return nil, err
	}
	caps = normalizeCapabilities(req.Capabilities, d.ID)
	if err := s.main.Capabilities().Replace(ctx, d.ID, caps); err != nil {
		// 补偿删除：避免留下没有能力项的半成品设备（同一主库，无需跨库事务）
		_ = s.main.Devices().Delete(ctx, d.ID)
		return nil, err
	}
	// 投影完整性自检（P0 投影修复）：重配对会生成**新 device_id**、旧记录被删，
	// 旧设备的能力投影随之消失；重建投影的**唯一**路径是客户端在配对请求里带全量清单。
	// 客户端没带 → 投影落空，但配对本身必须成功（端点行为与既有测试不能破），故只记 warn，
	// 让运维能从日志区分「端侧一项都没装」与「端侧根本没上报清单」。
	if !hasPluginCapability(req.Capabilities) {
		logDeviceWarn("客户端配对时未上报本地已装工具清单（plugin: 项缺失），工具投影可能不完整",
			d.ID, nil)
	}
	s.limiter.reset(key)
	// 认领配对码指定的工作空间（若有）：这一跳必须在自动建空间**之前**。
	//
	// 为什么必须在前面：ensureWorkspaceForDevice 的任务是「保证本设备有空间」，
	// 一旦它先跑了就会建出 ws-<新deviceID>，随后认领会因为「新设备已有空间」而
	// 语义冲突。所以顺序是「先按用户选择改绑 → 没选成就保证有空间」。
	//
	// 认领失败（空间已被别的设备抢占 / 已删除 / kind 不匹配）一律**降级为自动新建**，
	// 绝不阻断配对：配对是主链路，用户可以在管理端事后重新绑定。
	claimed := s.claimPairCodeWorkspace(ctx, d, pc.WorkspaceID)
	if !claimed {
		s.ensureWorkspaceForDevice(ctx, d)
	}
	return &PairResult{
		DeviceID:        d.ID,
		DeviceToken:     plain,
		WSPath:          DeviceWSPath,
		ProtocolVersion: d.ProtocolVersion,
		OwnerUserID:     pc.UserID,
	}, nil
}

// claimPairCodeWorkspace 把配对码指定的工作空间改绑到刚配对的设备（成功返回 true）。
//
// 这是「设备解绑 → 重新配对时保住原空间的会话/项目」的唯一实现路径。
// 全部失败情形都返回 false 且不返回错误 —— 调用方据此降级为自动新建空间：
//   - workspaceID 为空：本次配对没指定空间（历史行为）；
//   - 空间不存在 / 已被删除：用户可能在签发码之后把空间删了；
//   - kind 形态不匹配：**提权防线**，desktop 空间绝不能落到 mobile 设备上
//     （反之亦然），宁可新建也绝不越界；
//   - 空间已被别的设备占用：AssignDeviceIfUnbound 的条件 UPDATE 在库层原子裁决。
func (s *DeviceService) claimPairCodeWorkspace(ctx context.Context, d *model.Device, workspaceID string) bool {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" || d == nil || s.main == nil {
		return false
	}
	ws, err := s.main.Workspaces().Get(ctx, workspaceID)
	if err != nil || ws == nil {
		logDeviceWarn("配对码指定的工作空间不存在，降级为自动建空间", d.ID, nil)
		return false
	}
	// 🚨 与手工绑定共用同一道形态校验（workspace_service.checkKindMatchesDevice 的
	// 判据由 workspaceKindForDevice 提供）。此处**不得**另写一套映射：
	// 两套映射一旦漂移，就会出现「手工绑定拒绝、配对认领放行」的提权缺口。
	if want, ok := workspaceKindForDevice(d.Kind); ok && want != ws.Kind {
		logDeviceWarn("配对码指定的工作空间形态与设备不匹配，降级为自动建空间", d.ID, nil)
		return false
	}
	claimed, err := s.main.Workspaces().AssignDeviceIfUnbound(ctx, workspaceID, d.ID)
	if err != nil {
		logDeviceWarn("认领工作空间归属失败，降级为自动建空间", d.ID, err)
		return false
	}
	if !claimed {
		logDeviceWarn("配对码指定的工作空间已被占用，降级为自动建空间", d.ID, nil)
	}
	return claimed
}

// releaseWorkspaceOfDevice 设备解绑时自动释放其工作空间归属（「解绑即释放」）。
//
// 为什么必须做：工作空间的 device_id 指向的是**配对时生成**的设备 ID，而重新配对
// 必然产生新 ID（Pair 内 newID()）。若不释放，旧空间会永久停在「绑定的设备已解绑」
// 状态：既删不掉（已绑定）、又绑不回来（旧 ID 不复用），用户只剩手工删空间一条路。
//
// 失败只记日志**不阻断吊销**：解绑是主链路（令牌必须立刻失效），空间释放可以
// 由管理端手工「解绑归属」兜底。
func (s *DeviceService) releaseWorkspaceOfDevice(ctx context.Context, deviceID string) {
	if s.main == nil || strings.TrimSpace(deviceID) == "" {
		return
	}
	n, err := s.main.Workspaces().ReleaseByDeviceID(ctx, deviceID)
	if err != nil {
		logDeviceWarn("设备解绑后释放工作空间归属失败（可手工解绑兜底）", deviceID, err)
		return
	}
	if n > 0 {
		logDeviceWarn(fmt.Sprintf("设备解绑：已自动释放 %d 个工作空间的归属", n), deviceID, nil)
	}
}

// ensureWorkspaceForDevice 配对后为设备创建对应工作空间（幂等，失败不阻断）。
func (s *DeviceService) ensureWorkspaceForDevice(ctx context.Context, d *model.Device) {
	if d == nil || s.main == nil {
		return
	}
	var kind model.WorkspaceKind
	switch d.Kind {
	case model.DeviceKindMobile:
		kind = model.WorkspaceKindMobile
	case model.DeviceKindDesktop:
		kind = model.WorkspaceKindDesktop
	default:
		// tablet / cli / browser：无对应 WorkspaceKind，不自动创建（协议 §2.4.4）。
		return
	}
	// 幂等：已有则复用，绝不重复建。
	if existing, err := s.main.Workspaces().GetByDeviceID(ctx, d.ID); err == nil && existing != nil {
		return
	}
	now := nowMillis()
	ws := &model.Workspace{
		ID:        "ws-" + d.ID,
		Name:      d.Name,
		Kind:      kind,
		DeviceID:  d.ID,
		RootPath:  "",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.main.Workspaces().Create(ctx, ws); err != nil {
		// 并发配对可能撞主键：再查一次确认确实存在，否则仅记日志。
		if _, getErr := s.main.Workspaces().GetByDeviceID(ctx, d.ID); getErr != nil {
			logDeviceWarn("配对后自动创建工作空间失败", d.ID, err)
		}
	}
}

// ============ 设备列表与吊销 ============

// List 列出设备（默认只含**未吊销**，按配对时间倒序填充能力项）。
//
// includeRevoked=true 时包含已吊销设备（审计/运维用）。
//
// 为什么默认排除已吊销：设备的「已吊销」在业务上等同于「已解除绑定」——
// 管理端点了「解除绑定」、或端侧主动解约、或服务端吊销后，用户期望它从
// 设备列表里**消失**，而不是变成一张灰掉的红标卡片（那会被读成「解绑没生效」）。
// 绑定关系的真源是 devices 表的 revoked_at，列表只是它的投影。
//
// 令牌摘要永不出栈（model.Device 的 TokenHash 已标注 json:"-"）；此处再显式清空，
// 防止将来有人给它加回 JSON 标签导致泄露。
func (s *DeviceService) List(ctx context.Context, includeRevoked bool) ([]model.Device, error) {
	var (
		list []model.Device
		err  error
	)
	if includeRevoked {
		list, err = s.main.Devices().ListAll(ctx)
	} else {
		list, err = s.main.Devices().List(ctx)
	}
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].TokenHash = ""
		caps, err := s.main.Capabilities().ListByDevice(ctx, list[i].ID)
		if err != nil {
			return nil, err
		}
		list[i].Capabilities = caps
	}
	return list, nil
}

// Get 取单个设备（含能力项）。
func (s *DeviceService) Get(ctx context.Context, deviceID string) (*model.Device, error) {
	d, err := s.main.Devices().Get(ctx, deviceID)
	if err != nil {
		return nil, wrapStoreErr(err, apperr.CodeDeviceNotFound, "设备不存在")
	}
	d.TokenHash = ""
	if caps, err := s.main.Capabilities().ListByDevice(ctx, d.ID); err == nil {
		d.Capabilities = caps
	}
	return d, nil
}

// ============ 客户端插件安装清单（plugin: 命名空间） ============
//
// ## 为什么复用 capabilities 表而不是新建表
// `capabilities` 的仓储语义就是「按设备维度**全量替换**」（repo_device.go:378 Replace
// 先删后插），天然适合「清单下发」这种幂等写入；而设备的目录列举能力协商
// （internal/api/fs_handler.go:342 hasFsListCapability）只精确比对 `workspace.list`
// 与旧名 `fs.list`，**不带任何前缀通配**，因此 plugin: 命名空间与协议能力零交集 ——
// 这是本设计唯一的安全红线，改动此处前必须先复核该方法。
//
// ## key 口径
// 与前端 web/src/stores/pluginStore.ts 的 KEY_PREFIX 逐字对齐：
//
//	plugin:tool:<name>    内置工具
//	plugin:mcp:<server>   MCP Server
//	plugin:skill:<name>   技能
//
// 写入时统一补 `plugin:` 前缀；读出时剥掉前缀返回给前端（前端只认裸 key）。

// pluginCapabilityPrefix 客户端插件安装清单的能力名前缀（协议能力不得使用该前缀）。
const pluginCapabilityPrefix = "plugin:"

// partitionPluginKeys 从设备能力清单中挑出插件项并剥掉 `plugin:` 前缀（纯函数）。
//
// 抽成纯函数是为了可测：端到端测 PluginKeys 需要真库 + 真设备，抖动大；
// 而这段逻辑才是「哪些算已装」的唯一判据。
func partitionPluginKeys(caps []model.Capability) []string {
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		if strings.HasPrefix(c.Name, pluginCapabilityPrefix) {
			out = append(out, strings.TrimPrefix(c.Name, pluginCapabilityPrefix))
		}
	}
	return out
}

// mergePluginCaps 把新插件清单**追加**进既有能力集合（纯函数，**保留协议能力与既有插件项**）。
//
// 语义边界（重要，勿与 replacePluginCaps 混淆）：
//   - 这是**增量合并**：既有 `plugin:` 项全部保留，本次 keys 去重后追加；
//   - 协议能力（workspace.list / fs.list 等）原样保留；
//   - 仅用于「客户端只上报本次新增项」的历史场景；**服务端投影的推荐入口是全量覆盖**，
//     见 ReplacePluginKeys / replacePluginCaps。
//
// 为什么必须显式分成两个函数：此前的实现把「合并」写成了「旧 plugin: 项整体作废」，
// 即名字叫 merge 而语义是 replace —— 隐式默认的后果是客户端**批量安装**时只上报本次新增
// 的几项，之前装的全被抹掉，投影与端侧真实清单永久分叉。语义必须由调用方显式选择。
//
// 三条边界必须守住：
//   - 入参自带 `plugin:` 前缀 → 不重复加前缀（幂等，容忍调用方口径漂移）；
//   - 重复 key → 去重（capabilities 表 (device_id,name) 唯一，重复插入会事务失败）；
//   - 空串 / 纯空白 → 跳过（避免写出 name=” 的脏行）。
//
// 返回：待写回的全量能力项（协议能力原样 + 既有插件项 + 本次插件项）与本次写入的裸 key 列表。
func mergePluginCaps(existing []model.Capability, keys []string) ([]model.Capability, []string) {
	next := make([]model.Capability, 0, len(existing)+len(keys))
	// 既有项（含既有 plugin: 项）全部保留：合并语义不丢任何已装项。
	seen := make(map[string]struct{}, len(existing)+len(keys))
	for _, c := range existing {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		next = append(next, c)
	}
	written := make([]string, 0, len(keys))
	for _, raw := range keys {
		k := strings.TrimPrefix(strings.TrimSpace(raw), pluginCapabilityPrefix)
		if k == "" {
			continue
		}
		full := pluginCapabilityPrefix + k
		if _, dup := seen[full]; dup {
			continue // 已装（既有或本次重复）→ 幂等跳过，但**不算本次新写入**
		}
		seen[full] = struct{}{}
		written = append(written, k)
		next = append(next, model.Capability{Name: full})
	}
	return next, written
}

// replacePluginCaps 用本次 keys **整份覆盖**插件清单（纯函数，**保留协议能力**）。
//
// 语义边界（重要，勿与 mergePluginCaps 混淆）：
//   - 既有 `plugin:` 项**全部丢弃**，最终插件清单 == 本次 keys（去重后）；
//   - 协议能力（workspace.list / fs.list 等）**原样保留**，绝不被本函数抹掉；
//   - 这是「客户端本地是真源、服务端只做投影」的落点：投影是当前状态的函数，
//     客户端每次上报全量清单，服务端整份覆盖。
//
// 返回：待写回的全量能力项与写入的裸 key 列表。
func replacePluginCaps(existing []model.Capability, keys []string) ([]model.Capability, []string) {
	next := make([]model.Capability, 0, len(existing)+len(keys))
	for _, c := range existing {
		if strings.HasPrefix(strings.TrimSpace(c.Name), pluginCapabilityPrefix) {
			continue // 旧插件清单整体作废（全量覆盖语义）
		}
		next = append(next, c)
	}
	seen := make(map[string]struct{}, len(keys))
	written := make([]string, 0, len(keys))
	for _, raw := range keys {
		k := strings.TrimPrefix(strings.TrimSpace(raw), pluginCapabilityPrefix)
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		written = append(written, k)
		next = append(next, model.Capability{Name: pluginCapabilityPrefix + k})
	}
	return next, written
}

// hasPluginCapability 判断能力清单里是否存在客户端上报的 `plugin:` 项（纯函数）。
//
// 用途：配对 / hello 落库前的**投影完整性校验** —— 客户端没上报清单时不能静默写空，
// 必须让运维能从日志看出「投影为空是因为端侧没报」，而不是「端侧真的一项都没装」。
func hasPluginCapability(caps []model.Capability) bool {
	for _, c := range caps {
		if strings.HasPrefix(strings.TrimSpace(c.Name), pluginCapabilityPrefix) {
			return true
		}
	}
	return false
}

// hasNonPluginCapability 判断清单里是否存在非 `plugin:` 项（即协议能力）。
//
// 与 hasFsListCapability 一样只做「存在性」判断，**绝不**给 plugin: 做前缀通配匹配，
// 因此不会污染目录列举能力协商（安全红线：plugin: 与协议能力命名空间零交集）。
func hasNonPluginCapability(caps []model.Capability) bool {
	for _, c := range caps {
		name := strings.TrimSpace(c.Name)
		if name != "" && !strings.HasPrefix(name, pluginCapabilityPrefix) {
			return true
		}
	}
	return false
}

// PluginKeys 读取某设备的插件安装清单（返回**裸 key**，即已剥掉 plugin: 前缀）。
//
// 设备不存在/已吊销同样返回错误（由调用方决定是否降级成空清单）——
// 绝不把「设备不存在」与「设备没装插件」混为一谈。
func (s *DeviceService) PluginKeys(ctx context.Context, deviceID string) ([]string, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return nil, invalidArg("设备 ID 不能为空")
	}
	if _, err := s.Get(ctx, deviceID); err != nil {
		return nil, err
	}
	caps, err := s.main.Capabilities().ListByDevice(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	return partitionPluginKeys(caps), nil
}

// SetPluginKeys **增量合并**插件安装清单（保留既有协议能力与既有已装项）。
//
// ⚠️ 语义已澄清（P0 投影修复）：本方法是**合并**语义，不是全量替换 ——
// 既有 `plugin:` 项全部保留，本次 keys 去重后追加。名字里的 Set 是历史包袱，
// 真正的「全量覆盖」入口是 ReplacePluginKeys。
//
// 保留原因：既有调用方（如只上报本次新增项的批量安装流程）依赖增量语义，
// 直接改成覆盖会让「本次只装了 1 个工具」把另外 9 个已装项抹掉。
//
// 语义：
//   - 入参是**裸 key**（可带或不带 plugin: 前缀，两处都容错）；
//   - 读出现有能力 → 保留协议能力与既有插件项 → 追加去重后的新清单 → 一次性 Replace 写回；
//   - 协议能力（workspace.list / fs.list 等）**原样保留**，绝不被本方法抹掉。
//
// 返回本次**新写入**的裸 key 清单（服务端为准，前端不做乐观推算）。
func (s *DeviceService) SetPluginKeys(ctx context.Context, deviceID string, keys []string) ([]string, error) {
	return s.writePluginKeys(ctx, deviceID, keys, mergePluginCaps)
}

// ReplacePluginKeys **全量覆盖**插件安装清单（保留既有协议能力）。
//
// ✅ 这是「客户端本地是真源、服务端 capabilities 表只是投影」的**推荐入口**：
// 客户端每次上报**全量**已装清单，服务端整份覆盖（旧 plugin: 项全清 + 写入本次清单）。
//
// 为什么强调全量：投影是「当前状态」的函数，只有全量上报才能让卸载/回滚
// 也在投影上体现；若客户端只上报增量，服务端无从得知「端侧删掉了哪个」。
func (s *DeviceService) ReplacePluginKeys(ctx context.Context, deviceID string, keys []string) ([]string, error) {
	return s.writePluginKeys(ctx, deviceID, keys, replacePluginCaps)
}

// writePluginKeys 两条入口的共同实现（仅语义函数不同）。
//
// 抽出来是为了让「设备校验 / 读现状 / 一次性 Replace 写回」这三步只有一份实现，
// 避免两个入口在空 ID、设备不存在等边界上悄悄分叉。
func (s *DeviceService) writePluginKeys(ctx context.Context, deviceID string, keys []string,
	apply func(existing []model.Capability, keys []string) ([]model.Capability, []string),
) ([]string, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return nil, invalidArg("设备 ID 不能为空")
	}
	if _, err := s.Get(ctx, deviceID); err != nil {
		return nil, err
	}
	existing, err := s.main.Capabilities().ListByDevice(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	next, written := apply(existing, keys)
	if err := s.main.Capabilities().Replace(ctx, deviceID, next); err != nil {
		return nil, err
	}
	return written, nil
}

// Revoke 吊销设备：置 revoked（令牌立即失效）+ 主动断开其长连接 + 广播观察面。
//
// 幂等：设备不存在返回 device.not_found；已吊销的设备重复吊销同样返回 not_found
// （仓储 Revoke 的条件是 revoked_at IS NULL）。
func (s *DeviceService) Revoke(ctx context.Context, deviceID string) error {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return invalidArg("设备 ID 不能为空")
	}
	if err := s.main.Devices().Revoke(ctx, deviceID, store.NowMillis()); err != nil {
		return wrapStoreErr(err, apperr.CodeDeviceNotFound, "设备不存在或已吊销")
	}
	// 「解绑即释放归属」：先释放空间，再广播（否则观察面拿到的仍是旧归属）。
	//
	// 顺序在此处不重要（两者互不依赖），但显式写在广播前更符合直觉：
	// 订阅者收到 device.revoked 后立刻拉 /workspaces，必须看到已释放的状态。
	s.releaseWorkspaceOfDevice(ctx, deviceID)
	s.notifyRevoked(ctx, deviceID)
	return nil
}

// RevokeSelf 端侧自我解约：凭 device_token 吊销**自己**。
//
// 解决的问题（双向解绑的另一半）：端侧「解除本机绑定」过去只清本地凭据，
// 服务端 devices 记录原封不动 → 管理端仍显示这台设备、令牌仍然有效。
// 根因不是客户端忘了调 DELETE /devices/{did}，而是那个端点走用户令牌中间件，
// 而端侧解绑时手里只有 device_token（user_token 可能已过期 7 天）。
//
// 安全边界：
//   - **只认令牌，不接受 deviceID** —— 目标由令牌哈希反查，物理上无法删别人；
//   - 令牌无效/设备不存在/已吊销一律按幂等成功返回 nil（目标状态已达成），
//     只有令牌缺失才报 401（那是调用方的编程错误，不是"已经解绑"）。
func (s *DeviceService) RevokeSelf(ctx context.Context, plainToken string) error {
	if !s.enabled {
		return apperr.New(apperr.CodeDeviceDisabled, "设备配对功能未启用")
	}
	token := strings.TrimSpace(plainToken)
	if token == "" {
		return apperr.New(apperr.CodeUnauthorized, "缺少设备令牌")
	}
	id, affected, err := s.main.Devices().RevokeByTokenHash(ctx, device.HashDeviceToken(token), store.NowMillis())
	if err != nil {
		return err
	}
	if !affected {
		// 令牌不存在或早已吊销：目标状态（本机不再绑定）已达成。
		return nil
	}
	// 端侧自我解约同样释放空间归属：这是「双向解绑」里最常走的一条路径，
	// 若此处不释放，用户从桌面端点「解除本机绑定」后仍会看到僵尸工作空间。
	s.releaseWorkspaceOfDevice(ctx, id)
	s.notifyRevoked(ctx, id)
	return nil
}

// Authenticate 用设备令牌换取设备（WS 升级前鉴权；已吊销/不存在均返回 unauthorized）。
func (s *DeviceService) Authenticate(ctx context.Context, token string) (*model.Device, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, apperr.New(apperr.CodeUnauthorized, "缺少设备令牌")
	}
	d, err := s.main.Devices().GetByTokenHash(ctx, device.HashDeviceToken(token))
	if err != nil {
		// 不存在与已吊销同码（GetByTokenHash 已排除 revoked）→ 不可区分，防枚举
		return nil, wrapStoreErr(err, apperr.CodeUnauthorized, "设备令牌无效")
	}
	d.TokenHash = ""
	return d, nil
}

// Close 释放资源（配对码签发器无后台协程，当前为空实现，保持与其他用例一致的生命周期）。
func (s *DeviceService) Close() {}

// DeviceSessionGrant 凭设备令牌换取用户会话的结果（api 层据此签发令牌）。
//
// 只带"该给谁签发"的身份事实，**不含令牌本身** —— 签发动作留在 api 层，
// 让 service 不依赖 auth（与 PairResult.OwnerUserID 同一取向）。
type DeviceSessionGrant struct {
	// UserID 设备归属账号（devices.user_id）。空串不可能出现在本结构里：
	// IssueSessionForDevice 在归属为空时已返回 device.owner_unknown。
	UserID string
	// DeviceID 用于日志与审计（不对外暴露）。
	DeviceID string
}

// IssueSessionForDevice 凭设备令牌换取该设备归属账号的用户会话身份。
//
// 解决的问题：user_token 过期（默认 7 天）后，端侧只剩 device_token，而设备令牌
// 通不过 /api/** 的用户令牌中间件。有了持久归属，服务端就能回答"该给谁续一张新会话"，
// 从而让"绑定即免登录"从一次性授权变成持久关系。
//
// 安全性（这是本方法最需要被审视的地方）：
//   - 它把 device_token 从"只能连 WS 执行面"提升为"可换取业务会话"。这不是新增
//     攻击面而是补齐已有能力 —— 持有 device_token 本就等同于在宿主上获得执行权
//     （可收 task.dispatch 执行 fs.* / exec），相对而言换取业务会话不是质变。
//   - 缓解：签发的会话由 api 层统一取 kind=web_session / scope=write（不授 admin）；
//     设备被吊销后 GetByTokenHash 立即查不到，本方法随之失效。
//   - 归属为空一律拒绝，绝不猜一个默认账号。
func (s *DeviceService) IssueSessionForDevice(ctx context.Context, plainToken string) (*DeviceSessionGrant, error) {
	if !s.enabled {
		return nil, apperr.New(apperr.CodeDeviceDisabled, "设备配对功能未启用")
	}
	// Authenticate 已完成：令牌非空校验 + 未吊销校验 + 清空 TokenHash（不外泄）。
	d, err := s.Authenticate(ctx, plainToken)
	if err != nil {
		return nil, err
	}
	owner := strings.TrimSpace(d.UserID)
	if owner == "" {
		// 历史设备（0011 之前配对）：令牌有效但归属未知，无法签发会话。
		// 这是**可解释的**降级，不是内部错误 —— 端侧应引导重新配对。
		return nil, apperr.New(apperr.CodeDeviceOwnerUnknown,
			"该设备的归属账号未知，请重新配对后再试")
	}
	return &DeviceSessionGrant{UserID: owner, DeviceID: d.ID}, nil
}

// normalizeCapabilities 清洗能力项：丢弃空名、去重（同名保留首个）、填充 device_id。
func normalizeCapabilities(in []model.Capability, deviceID string) []model.Capability {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]model.Capability, 0, len(in))
	for _, c := range in {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, model.Capability{
			DeviceID: deviceID,
			Name:     name,
			Version:  strings.TrimSpace(c.Version),
		})
	}
	return out
}

// ============ 失败限流（进程内滑动窗口，仅用于配对入口） ============

// attemptLimiter 按来源键统计**失败**次数的滑动窗口限流器。
type attemptLimiter struct {
	limit  int
	window time.Duration
	mu     sync.Mutex
	now    func() time.Time
	hits   map[string][]time.Time
}

func newAttemptLimiter(limit int, window time.Duration) *attemptLimiter {
	if limit <= 0 {
		limit = devicePairAttemptLimit
	}
	if window <= 0 {
		window = time.Minute
	}
	return &attemptLimiter{limit: limit, window: window, now: time.Now, hits: make(map[string][]time.Time)}
}

// exceeded 判断该来源是否已达失败上限（只判定，不记录）。
func (l *attemptLimiter) exceeded(key string) bool {
	if key == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.keep(key)) >= l.limit
}

// fail 记录一次失败。
func (l *attemptLimiter) fail(key string) {
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits[key] = append(l.keep(key), l.now())
}

// reset 成功一次即清零（正常联调不被误伤）。
func (l *attemptLimiter) reset(key string) {
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, key)
}

// keep 淘汰窗口外的历史命中（调用方必须持锁）。
func (l *attemptLimiter) keep(key string) []time.Time {
	cutoff := l.now().Add(-l.window)
	kept := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}
