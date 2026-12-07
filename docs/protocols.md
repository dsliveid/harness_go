# 协议清单与形状冻结（v1，阶段 A 出口）

> 本文件是阶段 A-10 的产物：**7 类协议的形状定义 + fixture 位置 + 冻结规则**。
> 阶段 A 出口第 ⑤ 道门要求「7 类协议形状冻结 + 各有 1 个 fixture 生效」，本文件即该门的验收依据。
>
> 冻结规则（铁律）：形状一旦冻结，**只允许向后兼容地新增字段**（新增可选字段 + 明确默认值）。
> 破坏性变更必须走三步：改 `api/openapi.yaml` → 重新生成/校对 `web/src/lib/apiTypes.ts` → 双端同步。
> 公共版本号：`observ.ProtocolVersion`（HTTP/健康检查暴露）与 `events.ProtocolVersion`（事件 `v` 字段）当前均为 `1`。

---

## 0. 总览

| # | 协议 | 定义位置 | fixture（可执行证据） | 状态 |
| --- | --- | --- | --- | --- |
| 1 | 工具契约 | `pkg/toolapi` | `internal/plugins/echo` + `internal/api/tools_integration_test.go` | ✅ 冻结 |
| 2 | Run 事件协议 | `internal/events` | `internal/events/bus_test.go`（回放/背压/补发） | ✅ 冻结 |
| 3 | HTTP API 契约 | `api/openapi.yaml` → `web/src/lib/apiTypes.ts` | `internal/api/integration_test.go` + 路径一对一校验 | ✅ 冻结 |
| 4 | SSE 传输协议（**3 条流**：Run 事件 / 设备状态 / 会话列表） | 本文件 §4 + `internal/api/sse.go`、`device_events_handler.go`、`session_events_handler.go` | `TestEndToEndChatFlow`（续传补发）+ `internal/api/device_events_test.go` + `internal/api/session_events_test.go` + `domain_events_test.go` | ✅ 冻结（③ 含未读与领域信号，2026-11 补齐） |
| 5 | 审批协议 | `internal/approval` | `internal/approval/gate_test.go` + `TestEchoToolInvokedAndRecorded` | ✅ 冻结（跨端仲裁 C-7 已实现，见 §6.4） |
| 6 | 设备协议 | 本文件 §6（`internal/device` + `internal/service/device_service.go`） | `internal/device/gateway_chain_test.go`（全链）+ `dev/e2e-c.ps1`（真实二进制 + 真 `cmd/fake-runner`） | ✅ 已实现（C 阶段收口） |
| 7 | 插件协议 | `pkg/toolapi.Manifest` + 本文件 §7 | `internal/plugins/echo`（内置形态）+ `registry_test.go`；外部形态见 `internal/mcp/*_test.go`、`internal/market/format_test.go` | ✅ 冻结（MCP 三传输 / HTTP manifest / 本地工具包均已落地，见 §7.2） |

---

## 1. 工具契约协议（Tool Contract）

### 1.1 定义（`pkg/toolapi`，零内核依赖，可被第三方 import）

```go
type Spec struct {
    Name         string
    Namespace    string          // builtin | mcp:<server> | pkg:<id>
    Description  string
    SchemaJSON   json.RawMessage // JSON Schema（全额计入注入成本）
    Tier         Tier            // core | deferred | on_demand
    Executor     Executor        // server | device | any
    Capabilities []string        // workspace.list / workspace.read / workspace.write / process / network / llm / device
    CostTokens   int             // 单条注入成本（估算，>0）
    Risk         Risk            // readonly | write | command | danger
    Requires     []string        // 运行期依赖（chromium、git …）
    Version      string
}

type Tool interface {
    Spec() Spec
    Invoke(ctx context.Context, call *Call) (*Result, error)
}

type Call struct { CallID, RunID, SessionID, ToolEventID, Name string; Args json.RawMessage; AccessMode string }

type Result struct { Content string; IsError bool; BlobRef string; CostTokens int; Meta map[string]any }
```

### 1.2 三条硬约定

1. **结果必须是合法 JSON**：内核把 `Result` 封装为 `{"content": ..., "meta"?: ..., "cost_tokens"?: ...}` 写入
   `tool_events.result`（列类型为 `json.RawMessage`）。直接塞纯文本会让事件序列化失败
   （曾导致 `GET /tool-events` 返回 **200 + 空响应体**，已在 `internal/tools/invoke.go` 修复并有测试守护）。
2. **失败不返回 error**：`IsError=true` + `Content` 写「给模型看的失败原因」，由引擎回灌模型继续；
   `error` 只用于真实故障（仍会翻译成 `tool_events.status=error`）。这样保证 `tool_events` 只落一次。
3. **能力必须经 `Host`**：`Host` 共 9 项 —— `Workspace / Exec / LLM / Blobs / Events / Config / Spawn / Tasks / Snapshots`。
   `Spawn`（嵌套 Run）、`Tasks`（长任务）、`Snapshots`（快照）在阶段 A 是**协议占位**，调用返回
   `toolapi.ErrNotImplemented`，阶段 F/G 填实。插件拿不到 `*sql.DB`、拿不到原始 `llm.Provider`。

### 1.3 注入分层（D11）与软上限

| Tier | 注入内容 | 单条成本 | 软上限 |
| --- | --- | --- | --- |
| `core` | 全量定义进 `tools` 数组 | ~250–320 token | `tools.core_soft_limit`（默认 8） |
| `deferred` | 仅「名称 + 一行描述」进 system 索引 | ~18 token | `tools.deferred_soft_limit`（默认 60） |
| `on_demand` | 零注入 | 0 | 不限 |

- **软上限只告警、绝不阻断启动**；档位覆盖优先级：插件声明 `default_tier` < 主库 `settings.tools.tiers` <
  会话级 `session_settings`（阶段 D）。
- **宽进严出**：tier 只决定注入深度，不决定能否执行；未注入的已注册工具仍可被显式调用。

### 1.4 fixture

`internal/plugins/echo`：`manifest.json`（`//go:embed`）+ `factory.go`，`echo` 工具为 `core` / `server` /
`readonly`，参数 `{"text": "..."}` → 结果 `echo: <text>`。
验收测试 `TestEchoToolInvokedAndRecorded` 断言：模型发起 tool_call → 审批闸门（readonly 自动放行）→
执行 → `tool_events` 落 `status=ok / risk=readonly / executor=server / result.content=echo: hello` →
消息序列含 `tool` 消息与最终 `assistant` 消息。

---

## 2. Run 事件协议

```go
type Event struct {
    V       int             `json:"v"`      // 协议版本（当前 1）
    RunID   string          `json:"run_id"`
    Seq     int64           `json:"seq"`    // per-Run 单调递增
    Type    Type            `json:"type"`
    Payload json.RawMessage `json:"payload"`
}
```

| type | payload 关键字段 | 落库 |
| --- | --- | --- |
| `run.status` | `status`, `stop_reason`, `error_code`, `error_message` | 是（runs） |
| `message.start` | `message_id`, `role`, `seq` | 里程碑 |
| `message.delta` | `message_id`, `delta` | **否（仅预览）** |
| `message.end` | `message_id`, `content`, `token_count` | 是（messages） |
| `tool.started` | `tool_event_id`, `tool_name`, `args`, `risk` | 是（tool_events） |
| `tool.progress` | `tool_event_id`, `chunk` | 否 |
| `tool.result` | `tool_event_id`, `status`, `result`, `truncated` | 是 |
| `approval.request` | `approval_id`, `tool_event_id`, `tool_name`, `risk`, `reason` | 是（approvals） |
| `approval.decision` | `approval_id`, `decision`, `reason` | 是 |
| `resync` | `last_seq`, `message_count`, `run_status`, `close_reason` | 否 |
| `error` | `code`, `message` | 否（非致命，Run 可继续） |

**铁律**：`delta` 不落库，**消息最终内容以 DB 为准**；流式 delta 只是预览。

背压：per-Run 环形缓冲 500 + 每订阅 channel 256；缓冲满即**主动断开慢消费者**（绝不阻塞 Run）。
订阅 `fromSeq >= 0` 一律补发 `seq > fromSeq` 的历史事件（`-1` 表示只要新事件）。

fixture：`internal/events/bus_test.go` 覆盖「环形缓冲裁剪 / 慢消费者不断流 Publish / fromSeq 精确补发 / 多订阅者」。

---

## 3. HTTP API 契约

- 单一真源：`api/openapi.yaml`（22 条 path）。类型镜像：`web/src/lib/apiTypes.ts`。
- 错误体统一：`{"error":{"code","message","trace_id","details"}}`；`trace_id` 与日志一致。
- 鉴权：`Authorization: Bearer <token>` 优先，其次 Cookie `hg_sess`（HttpOnly / SameSite=Lax）。
  免鉴权路径仅 `/healthz`、`/api/v1/auth/login`、`/api/v1/auth/sso`。
- 时间戳一律 Unix 毫秒；分页统一 `{"items","limit","offset"}`；响应 `Cache-Control: no-store`。
- `tool_events.result` 与 `messages.tool_calls` 等「结构化列」必须合法 JSON（见 §1.2 第 1 条）。

**阶段 A 工具三端点**（本包新增）：

| 端点 | 语义 |
| --- | --- |
| `GET /api/v1/tools` | 注册表快照：`total` / `core[]` / `deferred[]` / `on_demand[]` / `cost_*` / `limits` / `warnings` / `plugins[]` / `overrides` |
| `GET /api/v1/tools/injection` | 注入预算明细：`core` 全量、`deferred_index[]`（每条 ~18 token）、`on_demand`、`deferred_hidden[]`、`cost_core/cost_index/cost_total` |
| `PATCH /api/v1/tools/tiers` | 写主库 `settings.tools.tiers`，内存立即生效，**下一轮对话生效**（校验：未知工具/非法档位 → 400） |

零漂移校验：`apiTypes.ts` 的 `API_PATHS` 与 `openapi.yaml` 的 `paths` 必须一一对应（见 `make check` 说明与 A-10 验收脚本）。

---

## 4. SSE 传输协议

本服务共 **3 条互不相同的 SSE 流**。它们的续传语义、帧结构与底层总线都不同，**严禁混用或合并**。

### 4.0 三条流对照（先读这张表再选端点）

| 维度 | ① Run 事件流 | ② 设备状态 | ③ 会话列表 |
| --- | --- | --- | --- |
| 端点 | `GET /api/v1/sessions/{sid}/runs/{rid}/events` | `GET /api/v1/devices/events` | `GET /api/v1/sessions/events` |
| 观测对象 | 单个 Run 的**事件历史** | 设备**当前态** | 会话**列表**的变更 |
| 含序号 | ✅ per-Run 单调 `seq` | ❌ | ❌ |
| 续传 | ✅ `Last-Event-ID` 补发 | ❌ 重连重拿快照 | ❌ 重连重拿快照 |
| 首帧 | 无（直接接事件） | `snapshot` | `snapshot` |
| 底层总线 | `events.Bus`（per-Run） | `device.StateBus` | `sessionbus.Bus` |
| 典型用途 | 对话内容流式渲染 | 设备在线/离线卡片 | 左侧对话列表 + 红点 |

**为什么不能合成一条**：`events.Bus` 的序号是 **per-Run** 的，而设备状态与会话列表变更**与任何 Run 都无关**。硬塞进去只能用假 runID，会污染序号空间并让续传语义彻底混乱（详见 `internal/device/state_bus.go` 与 `internal/sessionbus/bus.go` 的文件头注释）。

### 4.1 Run 事件流（①，含续传）

- 端点：`GET /api/v1/sessions/{sid}/runs/{rid}/events`
- 帧格式：`id: <seq>\nevent: <type>\ndata: <json>\n\n`；心跳 `: ping` 每 15s。
- 续传：请求头 `Last-Event-ID: <seq>` → 只补发 `seq > <seq>`。
- 终态对齐：Run 终态或慢消费者断开后，服务端发 `resync` 事件（含 `last_seq` / `run_status` / `close_reason`）再关闭连接；
  客户端据此重拉 `/messages` 快照，实现「DB 为准」的对齐。
- 反代要求：`X-Accel-Buffering: no`；服务端 `WriteTimeout=0`（SSE 长连接）。
- 客户端状态机（B-1 `lib/sse.ts`）：`idle → connecting → open → backoff → resync`；`visibilitychange` 回前台立即重连。

### 4.2 设备状态（②，当前态）

- 端点：`GET /api/v1/devices/events`；设备域未装配时返回 **503 `device.disabled`**（不会挂一个永不来数据的连接）。
- 帧格式：`event: <type>\ndata: <json>\n\n`（**无 `id:` 行**）；心跳 `: ping` 每 15s。
- 首帧固定 `snapshot`（全量），随后增量：

  ```
  event: snapshot
  data: {"type":"snapshot","all":[<DeviceState>...],"at":<ms>}

  event: device.online | device.offline
  data: {"type":"device.online","device":{...},"at":<ms>}

  event: device.revoked
  data: {"type":"device.revoked","device":{"device_id":"..."},"at":<ms>}
  ```

- `device.offline` 与 `device.revoked` **语义必须分开**：前者是「暂时连不上，仍在绑定关系中」（卡片保留、标灰），后者是「绑定终止」（**必须从列表移除**）。混用会导致「解绑后设备只变灰而没消失」。
- 不做续传：断线期间错过 3 次上下线，重连后只需知道「现在谁在线」；重放中间过程反而会让 UI 先闪 offline 再闪 online。

### 4.3 会话列表（③，列表 + 状态 + 未读）

- 端点：`GET /api/v1/sessions/events`；总线未装配时返回 **503**。
- 帧格式同 ②（无 `id:` 行）；心跳 `: ping` 每 15s。
- 首帧固定 `snapshot`（全量，上限 **200 条**），随后增量：

  ```
  event: snapshot
  data: {"type":"snapshot","items":[<Session>...],"at":<ms>}

  event: session.updated
  data: {"type":"session.updated","session":{<Session>},"at":<ms>}

  event: session.removed
  data: {"type":"session.removed","session_id":"s-1","at":<ms>}

  event: projects.changed
  data: {"type":"projects.changed","at":<ms>}

  event: workspaces.changed
  data: {"type":"workspaces.changed","at":<ms>}
  ```

- **`session.updated` 的内容是服务端回查 DB 后的权威视图**，客户端拿到即可直接按 `id` upsert，无需二次请求。
- `session.updated` 统一承担：新建 / 改名 / 归档 / Run 状态跃迁 / token 与消息数变化 / **已读**。
  - 归档只改变 `archived_at`，**不发 `session.removed`** —— 归档会话在「归档中心」仍可见，是否从活跃列表移出由客户端的分区规则决定。
  - `session.removed` 仅用于**真删除**。
- `projects.changed` / `workspaces.changed` 是**纯信号帧**（只有 `type` + `at`，**不带任何数据**）：客户端收到后自行整表重拉 `GET /projects` / `GET /workspaces`。
  - 为什么不推数据：项目实体含**客户端独有字段**（如 Web 端的 `workspaceId` 分组），服务端视图不足以独立重建本地状态，强推全量会覆盖掉这些字段；且这两个列表变更频率极低，多一次列表请求的开销可忽略。
  - 服务端处理这两个事件时**不回查 DB**，所以不存在「实体刚被删除导致静默丢帧」的竞态。
- 服务端做了 **1 秒合并窗口**：一次 Run 内几十次 token 累加最终只会产生 1 帧 `session.updated`。客户端无须自行去抖。
- `unread` 是**派生字段**（`last_message_at > last_read_at`），客户端应直接透传而**不得自行重算**——两套判定必然漂移。
  已读上报端点：`POST /api/v1/sessions/{sid}/read`（幂等，服务端把游标推进到当时的 `last_message_at` 并广播 `session.updated`）。

### 4.4 所有客户端接入必守（三条流的共同要求）

1. **必须等首份列表/快照落地后再建连**。以③为例：若在首屏 `GET /sessions` 之前建连，快照帧与首屏结果会交错覆盖（首屏的「无会话则自动建一条」会把快照里的会话挤掉）。Web 端的做法是用 `sessionsReady` 门控。
2. **增量帧必须幂等落位**（按 id upsert / 按 device_id 覆盖）。重连后可能收到与快照重复的内容，重复是正常的，丢弃才是错误。
3. **畸形帧必须静默跳过**，绝不能让一条坏帧使整个订阅崩溃（否则界面从此不再更新，用户只能手动刷新）。
4. **`dispose` 必须移除 `visibilitychange` 监听**；否则组件卸载后监听器泄漏，回前台时会复活已废弃的连接。
5. **`visibilitychange` 回前台立即重连**：移动端锁屏后连接必然已断，等浏览器自身的退避可能要十几秒，用户看到的就是「一直不更新」。
6. **`withCredentials: true`**（同源 Cookie 鉴权）。禁止把 token 拼进 URL —— 三条流都不接受 URL 携带凭据。
7. **慢消费者会被服务端主动断开**（缓冲满即断，绝不阻塞写路径）。客户端应视为普通断线，走退避重连并重拿快照，**不要**假定可以无限重试同一条连接。

---

## 5. 审批协议

```go
type Request struct { ApprovalID, RunID, ToolEventID, ToolName string; Risk model.Risk; ArgsJSON string; AccessMode AccessMode; Rules []Rule }
type Verdict struct { Auto Decision; NeedApproval bool; Reason string }
```

判定顺序：**风险级 → 会话规则（`approval_rules`）→ 访问模式（readonly/confirm/full）→ danger 强制审批**。
`readonly` 一律自动放行；`allow_session` 决策会写入会话级规则（仅本会话生效）。

等待语义：`chan + ctx + 5min 超时`；**超时/cancel 一律视为拒绝**，拒绝原因回传模型（Run 不中断）。
决策取值：`allow` / `allow_session` / `deny`。

fixture：`internal/approval/gate_test.go`（超时拒绝 / ctx 取消拒绝 / 未知审批拒绝 / readonly 放行 / 会话规则生效）。

---

## 6. 设备协议（C 阶段已全量实现：配对 / 长连接 / 派发 / 租约 / 审批跨端）

| 环节 | 形状 | 状态 |
| --- | --- | --- |
| 配对 | 6 位码，TTL 120s，一次性；配对成功返回 `device_id` + `device_token`（明文仅此一次，库内只存 sha256） | ✅ C-2 |
| 长连接 | WS 出站（端 → 服），`ping{load, capabilities_hash, protocol_version}` 间隔 15s | ✅ C-3 |
| 任务派发 | `task.dispatch{run_id, tool_event_id, tool_name, args, deadline}` → `task.progress{...chunk}` → `task.result{status, result, error}` | ✅ C-4 |
| 租约 | `session_leases`（session_id, device_id, epoch, expires_at）+ `lease.revoked` 推送；与本地 mutex **并存** | ✅ C-6 |
| 正式审批跨端 | `approvals.requested_by_device` / `decided_by_device`；`RequiredDeviceID` + `strict_approval_device` | ✅ C-7 |
| 端侧结果 | 一律 `source_trust=untrusted`（服务端必须复检高风险结果） | ✅ C-4 强制覆盖；C-5 落库 |
| 降级 | 端侧不可用时降级 `executor=server`（不变量 5），不向用户报错 | ✅ C-4 派发器即时降级；C-5 执行面接线 |
| 调试派发端点 | `POST /api/v1/devices/tasks`（需用户令牌）：审批**同步**判定只放行只读工具；`degraded` 显式 5xx（**不**静默降级） | ✅ P0（docs/Agent自驱动联调CLI实施计划.md §3） |

**C-4 派发铁律（`internal/device/dispatcher.go`，已由 `dispatcher_test.go` + `dev/e2e-c4.ps1` 断言）**：
- `task_id` **恒等于 `tool_event_id`**（幂等键）；端侧缓存已完成 task_id，断线重派只回放结果不重复执行。
- 服务端幂等：同一 task_id 已收敛则直接复用终态（256 条 / 5min 缓存），**降级结果不入缓存**（端侧恢复后允许重派）。
- deadline 到期 → `status=timeout` / `error=device_timeout`；超时与真实结果竞态由 `sync.Once` 收口，真实结果抢先即以其为准。
- 无在线设备 / 写帧失败 / 设备离线 → **立即**返回 `Degraded=true`（不等 TTL），由执行面静默走 `executor=server`。
- 端侧上报 `source_trust` 一律被**强制覆盖为 untrusted**（不变量 4）。
- 未知 task_id 的迟到 `progress`/`result` 静默忽略，绝不打断连接；结果来自非派发设备则拒绝。
- 派发器**不落库**（不变量 1）：`tool_events` 只由引擎写；`pong.pending` 接 `Dispatcher.PendingCount`。
- 假 Runner：`go run ./cmd/fake-runner -server <url> -code <6位码>`（或 `-token hgd_*` 重连复用），
  幂等回放、`source_trust=untrusted`、被 `device.replaced/revoked` 关闭后不再重连。

**C-2 端点契约**（详见 `api/openapi.yaml` 设备段）：

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| POST | `/api/v1/devices/pair-codes` | 需用户令牌（签发 6 位码，`ttl_s=120`） |
| POST | `/api/v1/devices/pair` | **免令牌**（凭码即凭据）→ `{device_id, device_token(hgd_*), ws_path, protocol_version}` |
| GET | `/api/v1/devices` | 需用户令牌（含能力项；回显 `pair_ttl_s/heartbeat_s/offline_after_s`） |
| DELETE | `/api/v1/devices/{did}` | 需用户令牌（204；重复吊销 404 `device.not_found`） |
| POST | `/api/v1/devices/tasks` | 需用户令牌（调试/联调派发：无 Run、无会话；审批同步判定只放行只读工具，写类 403 `device.approval_required`；`degraded=true` → 503 `device.no_online_device`，**绝不 200**） |

**防枚举铁律（已由 `internal/device/paircode_test.go` + `dev/e2e-c2.ps1` 断言）**：
码不存在 / 已消费 / 已过期 / 格式非法 → 一律 401 `device.pair_code_invalid`（不可区分）；
同一来源失败 6 次/分钟 → 429 `rate_limited`；成功一次即清零。
消费为仓储单条 `UPDATE ... WHERE consumed_at IS NULL AND expires_at > now`，命中行数即结论（无先查后改竞态）。

数据库迁移 `0002` 新增 `devices` / `device_pair_codes` / `capabilities` / `session_leases` 四表；
**字段已预埋**：`runs.executor`、`runs.device_id`、`tool_events.executor`、`tool_events.device_id`、`tool_events.source_trust`。

### 6.1 WS 长连接（C-3 已实现，`internal/device/{protocol,hub,gateway}.go`）

**端点**：`GET /api/v1/devices/ws?token=<device_token>[&protocol_version=N]`

**信封（A 阶段冻结形状，只允许新增字段）**：

```json
{ "v": 1, "type": "ping", "id": "帧ID", "run_id": "", "ts": 1700000000000, "payload": { } }
```

| 方向 | type | 语义 |
| --- | --- | --- |
| 端→服 | `hello` | 首帧自述（可选；带 capabilities_hash / protocol_version） |
| 服→端 | `welcome` | 握手确认：`device_id` / `server_time` / `protocol_version` / `heartbeat_s` / `offline_after_s` / `pending` |
| 端→服 | `ping` | 每 15s：`load` / `capabilities_hash` / `protocol_version` |
| 服→端 | `pong` | `server_time` / `pending` / `protocol_version`，并刷新 `devices.last_seen_at` 与 `capabilities_hash` |
| 双向 | `error` | `{code, message, fatal}`；`fatal=true` 后服务端关闭连接 |
| 服→端 | `task.dispatch` / 端→服 `task.progress` / `task.result` | C-4 实现（信封与负载形状已冻结） |
| 服→端 | `lease.revoked` | C-6 实现 |

**帧级错误码**：`device.bad_frame`（非致命，连接保持）· `device.protocol_mismatch`（致命）·
`device.replaced`（同设备新连接接管）· `device.offline_timeout`（45s 无帧）· `device.revoked`（吊销）·
`device.server_closing`（进程退出）· `device.task_unsupported`（服务端未启用端侧执行，C-4 前）。

**三条铁律（已由测试断言）**：

1. **鉴权在升级前**：`device_token` → `devices.token_hash` + 未吊销；失败返回 **401 JSON**，
   绝不返回 101。令牌经 query 传入（WS 无法自定义请求头），access log 的 query 白名单不含
   `token` / `device_token`，故**令牌永不落日志**（`observ.RedactQuery`）。
2. **版本协商 N / N-1**：`v=0`（未声明）按最低兼容处理；`MinProtocolVersion ≤ v ≤ CurrentProtocolVersion`
   兼容；过高/过旧 → 101 后回 `device.protocol_mismatch` 并关闭，**不静默降级执行**。
3. **单设备单连接**：同设备新连接接管，旧连接收 `device.replaced` 并被关闭；
   旧连接的 `Unregister` 不会误删新连接（仅当自身仍是当前连接才生效）。

**心跳与离线判定**：端每 15s 发 `ping`；服务端每 `offline_after_s/3`（默认 15s）巡检一次，
`now - lastSeen > 45s` → 关连接（`device.offline_timeout`）+ 落库 `status=offline` + 回调离线钩子。
断线立即收敛（读循环退出 → `Unregister` → offline），拔网重连即重新 `online`（`last_seen_at` 刷新）。

**落库边界（不变量 1 + 零跨库事务）**：网关与 hub **不碰 DB**，在线状态一律经 `Hub.OnOnline /
OnHeartbeat / OnOffline` 回调交给 `service.DeviceService`（`devices` 表在主库，单条 UPDATE）。

**fixture**：`internal/device/gateway_test.go`（信封形状 / 版本协商 / 鉴权在升级前 / welcome+ping-pong /
bad_frame / protocol_mismatch / replaced / 45s 离线巡检 / 拔网重连收敛）+
`internal/api/device_ws_integration_test.go`（走真实路由与中间件链的端到端）+ `dev/e2e-c3.ps1`（真实二进制）。

> ⚠️ 中间件坑：`statusRecorder` 必须实现 `Unwrap() http.ResponseWriter`，
> 否则 coder/websocket 通过 `Unwrap` 找不到 `http.Hijacker`，升级失败返回 **501**。

### 6.2 执行面路由与降级（C-5，`internal/tools/device_runner.go`）

```
tools.Runner.Run(req)
  → reg.Resolve 得 spec
  → spec.Executor ∈ {device, any} 且 hub 有在线设备 → DeviceExecutor.Execute（派发器）
        成功：ToolRunResult{Executor:device, DeviceID:x, SourceTrust:untrusted}
        端侧不可用/写帧失败 → **静默降级** 本地执行：Executor:server / SourceTrust:trusted（不报错）
        端侧**真实执行过**（error/timeout）→ 采信端侧终态，**不重跑本地**（避免二次副作用）
  → spec.Executor == server → 本地执行（trusted）
```

- 端口为 `tools.DeviceExecutor`（在**使用方包**定义窄接口），经 `SetDeviceExecutor` 后置注入；
  nil 时行为与 C 阶段前**完全一致**（既有调用点与测试零改动）。
- **派发闸门（P3-3）**：上图中的「静默降级」只覆盖 `ErrDeviceUnavailable`（端侧不可用）。
  若设备在线但**未安装该工具**，派发器返回 `ErrToolNotInstalled` 且 `Degraded=false`，
  **禁止降级本地执行、禁止改派其他设备**——语义见 §7.3。
- 落库：`tool_events.executor` / `device_id` / `source_trust`（端侧恒 `untrusted`，供阶段 F 复检）。
- fixture：`internal/tools/device_runner_test.go`（9 测试：success / 无设备降级 / `Degraded` 降级 /
  写帧失败降级 / 端侧真实失败不重跑 / server 工具永不触端 / nil 端口保持旧行为 / 降级仍走本地 router）。

### 6.3 会话租约（C-6，`internal/device/lease.go` + `service/lease_adapter.go`）

| 语义 | 行为 |
| --- | --- |
| 首次建立 | `epoch = 1` |
| 同持有者且未过期 | 纯续期，`epoch` **不变**（`Renew` 即此路径） |
| 换持有者 / 过期后接管 | `epoch = 旧 + 1`，并向旧端推 `lease.revoked`（`reason = superseded / expired / released`） |
| 服务端本地执行面 | `device_id = 空串`（与 `SessionLease.DeviceID` 语义一致，用**等值比较**而非 NULL） |
| 查询端点 | `GET /api/v1/sessions/{sid}/lease` → `{session_id, holder, holder_kind, epoch, active, expires_at, heartbeat_at}`；**无租约不是 404**（`active=true / epoch=0 / holder=""`，语义为「服务端本地可写」） |

铁律：租约与**本地 mutex 并存**（mutex 保证进程内同会话串行），租约只提供「跨端可见 + 抢占语义」；
租约读/写失败**绝不阻断 Run**（只发非致命事件 `agent.lease_acquire_failed` / `agent.lease_renew_failed`）。
引擎时序：`Execute` 前 `Acquire` → 每步 `Renew` → `defer Release`（用 `context.WithoutCancel` + 5s 超时尽力释放）。

### 6.4 审批跨端仲裁（C-7，`internal/approval/gate.go`）

- `approval.Request` 增 `RequestedByDevice` / `RequiredDeviceID`；会话库 `0002_approval_audit.sql`
  落 `approvals.requested_by_device` / `decided_by_device`（只 `ADD COLUMN`，向后兼容）。
- 高风险（`danger`，含 exec/high）且执行端为 device → `RequiredDeviceID` 填充；
  `devices.strict_approval_device` 默认 **false**（只审计，不阻断浏览器端审批，避免把用户锁死）；
  开启后非该设备决策 → **403 `approval.device_mismatch`**。
- fixture：`internal/approval/gate_test.go`、`internal/agent/engine_approval_device_test.go`、
  `internal/service/approval_service_test.go`、`internal/store/repo_approval_test.go`。

### 6.5 C 阶段出口 fixture 一览（可执行证据，非描述性文字）

| 判据（多端协同 §9） | fixture |
| --- | --- |
| 配对 → 连上 → 派发 → 回流 → 降级 → 拔网重连（**单测试全链**） | `internal/device/gateway_chain_test.go::TestGatewayFullChainPairDispatchDegradeReconnect` |
| 派发幂等 / deadline 超时 / 离线立即降级 / 迟到帧忽略 | `internal/device/dispatcher_test.go`（9 测试） |
| 拔网重连收敛（`online=2 / offline=1`） | 同上 + `gateway_test.go::TestGatewayReconnectAfterNetworkDrop` |
| 双端同时输入只允许一个写者（`epoch+1` + `lease.revoked`） | `internal/device/lease_test.go`（9 测试）、`agent/engine_lease_test.go` |
| 端侧缺席自动降级、无用户可见错误 | `internal/tools/device_runner_test.go`、`dev/e2e-c.ps1`（无设备时 Run 仍 `completed`） |
| 端侧结果不可信 | `dispatcher_test.go`（谎称 trusted 被强制覆盖）、`engine_test.go::TestEngineToolEventExecutorPersisted` |
| 配对安全（一次性 + 防枚举 + 限流） | `internal/device/paircode_test.go`（7 测试）、`dev/e2e-c2.ps1`、`dev/e2e-c.ps1` |
| 协议版本协商 | `gateway_test.go::TestGatewayRejectsIncompatibleProtocol`、`dev/e2e-c3.ps1` |
| 零跨库事务（设备四表在主库，会话库仅审批审计列） | `internal/store/repo_device_test.go`（6 测试，含 v1→v2 增量升级） |
| 真实二进制 + 真 `cmd/fake-runner` 联调 | `dev/e2e-c.ps1`（43 断言 `E2E_C_RESULT PASS`） |

> ⚠️ 范围说明：当前内置工具仅 `echo`（`executor=server`），离线 fake provider 也不产 `tool_call`，
> 故**真实二进制无法触发 `task.dispatch`**。派发/回流/降级由 `gateway_chain_test.go` 以真实 WS 网关
> in-process 断言（脚本头已注明）。阶段 F 接入 device 可执行工具后应把 dispatch 断言补进 `dev/e2e-c.ps1`。

---

## 7. 插件协议

```go
type Manifest struct {
    ID, Name, Version string
    Kind            Kind            // builtin | mcp | http | package | wasm（wasm 一期预留）
    DefaultTier     Tier
    ProtocolVersion int             // 当前 1
    Signature       string          // 市场包签名（内置为空）
    Requires        []string
    Tools           []Spec
}

type Factory interface { Manifest() Manifest; New(host Host, cfg Config) (Plugin, error) }
type Plugin  interface { Start(ctx) error; Stop(ctx) error; Tools() []Tool; Health() Health }
```

- **唯一一套 Manifest**：内置插件（`//go:embed manifest.json`）、市场包、MCP 转换、HTTP 插件复用同一结构。
- **生命周期**：`registered → validating → available / degraded / unavailable`（`Health.Status`）。
- **装配点唯一**：`cmd/harness-go/plugins.go` 的 `builtinFactories`（新增插件只加一行）。
- **分层守护**（depguard）：`internal/plugins/...` 与 `pkg/toolapi` **禁止** import
  `internal/{store,llm,agent,api,service}`。
- 阶段 E 状态（**已落地**，2026-12 回填；本节只登记已实现的形状，不做未来规划）：
  - `MCP 三传输`：stdio / SSE / HTTP 已实现于 `internal/mcp/client.go::connect`（`TransportStdio` / `TransportSSE` / `TransportHTTP` 三分支，分别对应 `sdkmcp.CommandTransport` / `SSEClientTransport` / `StreamableClientTransport`）。
  - `HTTP manifest 发现`：`internal/mcp/httpplugin.go`，固定路径常量 `HTTPManifestEndpoint = "/manifest.json"`、`HTTPToolCallEndpoint = "/tools/call"`；远端 manifest 与内置插件 `//go:embed`、本地包内 `manifest.json` **完全同构**（唯一一套 Manifest）。
  - `本地工具包`：`internal/market/{format,pack}.go`。包格式 = `manifest.json` + `DIGESTS`（sha256 逐文件）+ `SIGNATURE`（ed25519 对 DIGESTS 原始字节）+ `bin/<goos>_<goarch>/<binary>`；安装后仍走「子进程 + stdio JSON-RPC」，**复用 `internal/mcp` 的 stdio 代码路径**，包来源差异只在 `internal/market` 处理。
  - `信任分级`：`market.Trust` 三值 `builtin` / `signed` / `unsigned`。`signed` = 对受信公钥校验通过；`unsigned` 默认**拒绝安装**（须显式 `allow_unsigned`）；**签名存在但校验失败一律硬拒**（防篡改优先于策略放行）。
  - `安装/卸载/回滚`：`/api/v1/packages` 系列端点见 §7.4；**端侧**安装器流水线见 §7.4 末注（`harness_desktop` 的 `hd-runner/src/installer`），服务端只负责「登记目录 + 计算差量 + 收清单」。

### 7.1 制品目录 `artifacts`（发布侧）与 `tool_packages`（安装侧）

> 🔴 **两表不可合并**（`internal/store/migrations/main/0016_artifacts.sql` 头注释已明确写死该铁律）。

| 维度 | `artifacts`（发布侧目录，主库 0016） | `tool_packages`（安装侧状态，主库 0004） |
| --- | --- | --- |
| 语义 | **可发布制品目录**：有哪些东西可以被下发 | **本机已安装状态**：这台服务端当前装了什么 |
| 粒度 | `(kind, name, version)`，`UNIQUE(kind, name, version)`（`idx_artifacts_kind_name_version`） | 一包一行，只存**当前启用版本** + `previous_version` 回滚指针 |
| 多版本 | ✅ 天然并存——客户端可能停在旧版，必须能下载历史版本 | ❌ 只存当前生效版本 |
| 数量示例 | 某工具发布 1.0/1.1/1.2 → **3 行** | 本机装 1.1 → **1 行** |
| 关键列 | `kind` / `name` / `version` / `risk` / `install_mode` / `deps_json` / `entrypoint` / `content_hash` / `signature` / `origin` / `min_host_version` | `id` / `version` / `previous_version` / `trust` / `namespace` / `install_path` / `binary_rel_path` / `manifest_json` / `signature` / `enabled` |
| 数据流向 | 包产物（`internal/market` 的 pkg.zip）→ **登记进本表**（单向派生） | 安装器落盘后写入；`previous_version` 供回滚 |

**职责边界（写进文档即为约束）**：
- `artifacts` **不参与**「本机装了什么」的判定。判断「装了哪些」只看 `capabilities` 的 `plugin:` 命名空间投影（服务端）与端侧注册表（客户端），绝不查 `artifacts`。
- `tool_packages` **不参与**「有哪些版本可下载」的判定。要算差量（upgrade / skip / blocked），必须同时读两表：以 `artifacts` 取「全部可发布版本」、以设备已装投影取「当前版本」，再交给 `service.PlanInstall` 纯函数计算。
- 合并两表的后果（原文照抄迁移注释）：要么丢失「可下载的历史版本」，要么丢失「回滚指针」。

**读取路径（已实现）**：`internal/service/artifact_catalog_service.go` —— `List`（按 kind 列目录）/ `ListVersions`（按 `(kind,name)` 列全部版本）/ `Get` / `Register`（重复版本 → 409 `conflict`）/ `Annotate`（用 `PlanInstall` 为目录行标注该设备的 `install` / `upgrade` / `skip` / `blocked`）。

**登记入口守卫（唯一入口，不可绕过）**：`Register` 在落库前校验 `risk` 与 `signature` **均非空**，任一为空即返回 `invalid_argument` 拒绝登记。

- 为什么必须落在这个唯一入口、而不是某一条调用路径（如 `ArtifactRegistry.registerOne`）：后续新增人工导入、扩展市场等登记来源只要走 `Register` 就天然被拦住，不会把已修好的 P0 重新打开。
- 为什么不能放过空值：端侧 `parse_risk("")` 返回 `BadManifest`，而 `list_pending` 按条消费，**一条空 risk 就会让整批安装 0 成功**；空 `signature` 则必然 `MissingSignature`。且响应体的 `signature` 带 `json:"signature,omitempty"`，空值会让字段**整个消失**，排查时看不到「字段在但为空」，定位成本更高。
- 口径：**宁可不在列表里，也不下发一条必然装不上的制品。**

**签名信任模型（跨端唯一口径）**：

| 环节 | 主体 | 事实 |
|---|---|---|
| 产出 | 发布方 | 包内生成 `DIGESTS`（首行 `SHA256`，逐行 `<包内相对路径>:<sha256hex>`，见 `internal/market/format.go::BuildDigests`）与 `SIGNATURE`（对 **DIGESTS 原始字节**的 ed25519 签名 hex，见 `internal/market/format.go::Sign`） |
| 转发 | 服务端 | **仅原样转发**包内 `SIGNATURE` 到 `artifacts.signature` 与列表响应；**不重新签名、不持有私钥** |
| 验签 | 端侧 | 以 `DIGESTS + SIGNATURE` 为**信任根**：对 DIGESTS 原始字节做 ed25519 校验；包内缺 `DIGESTS` → `MissingDigests`，缺 `SIGNATURE` → `MissingSignature` |
| 绑定 | 端侧 | 验签通过后，再用 `content_hash`（**整包 `pkg.zip` 的 sha256**）把「服务端元数据」与「实际下载到的包」绑定 |

顺序不可颠倒：摘要只能证明「内容与清单一致」，**不能证明清单本身可信**（攻击者可同时篡改制件与清单里的 `content_hash`）；只有先验签，摘要比对才有意义。`DIGESTS` 覆盖包内 `manifest.json` 与每个 bin 的 sha256，因此验签通过即同时钉死了清单与二进制的完整性。

⚠️ 曾存在的跨端错位（已修复，勿回归）：端侧旧实现用自造载荷 `hd-artifact-v1\n<kind>\n<name>\n<version>\n<content_hash>` 验签，而服务端从未按该语义签过任何东西，导致任何服务端 `market` 产出的真实制品在端侧必然 `BadSignature`。现端侧已对齐服务端语义（`DIGESTS` 字节为载荷），旧载荷定义仅作反例保留、**禁止用于验签**。

**制品 fixture 的回归方式（CI 门禁已落地）**：

两侧单测各自全绿也无法发现上述错位——因为每一侧都只在跟自己的假设对齐。唯一可靠判据是「用服务端当前实现重新生成 fixture，再比字节」。

| 环节 | 位置 / 命令 |
|---|---|
| 生成侧 | `scripts/gen-artifact-fixture.go`：调用真实 `market.BuildPackage`，用固定种子派生 ed25519 密钥，产出 `pkg.zip` + `public_key.txt` + `expect.json`（逐字节可复现） |
| 本地重跑 | `.\scripts\gen-artifact-fixture.ps1`（Windows）或 `./scripts/gen-artifact-fixture.sh` |
| 消费侧 | `harness_desktop/crates/hd-runner/tests/artifact_cross_lang.rs`（6 条：正向必过 + 篡改包 / 错 content_hash / 空信任库 / 错公钥四条必失败 + fixture 自检） |
| CI 弱校验 | `protocol-gate` 的「校验 fixtures 改动须有 protocol-sync 标签」把 `crates/hd-runner/tests/fixtures/artifact/` 列入 `GUARDED`——手改 fixture 必须带 `protocol-sync` 标签 |
| CI 强校验 | 配置 `HARNESS_GO_TOKEN` 时，`protocol-gate` 会真正重新生成制品 fixture 并 `git diff --exit-code`，不一致即失败 |
| CI 测试 | `cargo test -p hd-runner --test artifact_cross_lang --locked` |

**何时必须重新生成制品 fixture**：改动 `internal/market/format.go`（`BuildDigests` / `Sign` / 摘要格式）、`internal/market/pack.go`（`pkg.zip` 包结构）、或端侧 `installer/verify.rs` 的验签载荷语义。

**完整安装流水线测试（E-07，防「零件全绿、整机不通」）**：

本节交付发生过的两次事故（P0 空 risk、R1 签名载荷漂移）根因完全相同——**两侧单测各自全绿，串联即断**。原因是缺一条「跑完整条流水线」的测试。现由两侧配对覆盖：

```mermaid
graph LR
    A["Go 服务端半段<br/>internal/api/artifact_pipeline_test.go"] -->|验证产出的响应契约| B["客户端假设的契约"]
    B --> C["Rust 客户端半段<br/>hd-runner/tests/install_pipeline_e2e.rs"]
    C -->|真实 HTTP + 验签 + 落盘 + 注册| D["Router.tool_names() 可查"]
    style D fill:#d8f0d8
```

| 环节 | 文件 | 断言要点 |
|---|---|---|
| 服务端半段 | `internal/api/artifact_pipeline_test.go` | 列表响应 `checked=true`；`risk`/`signature`/`content_hash`/`entrypoint`/`download_path` **均非空**；下载字节与磁盘 `pkg.zip` **逐字节相等**；含 `../` 的恶意 id 被拒且不触发 500 |
| 客户端半段 | `crates/hd-runner/tests/install_pipeline_e2e.rs` | 真实 HTTP `list_pending` → 真实 HTTP `download` → 验签 → 落盘 → 注册；**总判据 = `Router` 中能查到该工具名** |
| 客户端反向 | 同上（4 条） | 篡改包 / 错公钥 / 空信任库 / 空 `risk` 均被拒，且**已装记录不被污染**；与内置工具同名时注册被显式拒绝 |

🔑 **总判据为什么是 `Router` 可查，而不是 `InstallStatus == Installed`**：后者可能是「落盘了但没注册」的假成功——工具不在 Router 里，服务端却以为可派发，实际每次调用必然失败。`entrypoint` 为空就会触发这条路径（端侧 `SkippedNoEntrypoint`），这也是本测试实际抓到过的问题。

**差量/批量/卸载的纯逻辑层**：`internal/service/artifact_plan.go` —— `PlanInstall` / `PlanBatch` / `PlanUninstall`，零 IO、输入顺序无关、绝不返回 nil slice；已装投影的 key 口径复用 `plugin:` + `tool:` 前缀约定（`InstalledRefsFromCapabilities`），**协议能力 `fs.list` 与工具 `fs_list` 永不互相匹配**。

### 7.2 工具视图的 `plugin:` 投影语义（按会话归属设备）

**能力 key 形状（唯一口径，与 `web/src/stores/pluginStore.ts` 的 `KEY_PREFIX` 逐字对齐）**：

```
plugin:tool:<name>     内置工具的已装条目
plugin:mcp:<server>    MCP Server
plugin:skill:<name>    技能
```

写入时统一补 `plugin:` 前缀（`internal/service/device_service.go::pluginCapabilityPrefix = "plugin:"`），读出时剥前缀（`partitionPluginKeys`，**唯一判据纯函数**）。

**服务端投影链路（一次 Run）**：

```
session.WorkspaceID → workspaces.DeviceID → devices.capabilities_hash（缓存键）
                    → capabilities.ListByDevice → partitionPluginKeys → installedSet
```

实现位置：`internal/service/toolview.go::ToolView.RefsForSession`（唯一入口），调用点在 `internal/service/run_service.go::CreateRunWithSystem` 内、与 `resolveToolPolicy` **同一作用域同一份 `sess`**。

| 会话情形 | 注入结果 |
| --- | --- |
| `WorkspaceID` 为空（纯对话） | 全量 base（档位由 `resolveToolPolicy` 裁决，通常 `readonly`） |
| 内置 `ws-server` | 全量 base（执行面就是服务端本地，不加任何标注） |
| `workspace.DeviceID = X` | **X 已装的工具** + 「服务端专属工具」（描述追加「（仅服务端执行）」标注） |
| 解析失败（悬空 workspace / 未绑设备 / 设备已吊销） | **fail-closed 返回零工具**（`RefsOrNone` → `nil`），**绝不回落全量** |

**两条补注**：
- 「服务端专属」判据 = `Spec.Normalized().Executor == toolapi.ExecutorServer`（必须用 `Normalized()`：零值 `Executor == ""` 会被补成 `ExecutorServer`，直接用裸字段会把 `spawn_subagent` 等误判为非服务端专属从而在客户端空间**错误隐藏**）。
- 缓存键是 `devices.capabilities_hash`，缓存内容是 `installedSet`（**不是** ToolRef 切片）：base 每轮重新取，保证 `PATCH /tools/tiers` 改档下一轮即生效；设备未上报 hash（空串）时走短 TTL（5s），避免「刚装的工具必须重启服务端」。

### 7.3 派发闸门 `ErrToolNotInstalled`（不可重试、禁止降级改派）

定义：`internal/device/dispatcher.go::ErrToolNotInstalled = errors.New("device: 目标设备未安装该工具")`。

| 错误 | 前提 | 调用方必须做什么 |
| --- | --- | --- |
| `ErrDeviceUnavailable` | 端侧**不可用**（不在线 / 写帧失败） | **静默降级**本地执行（不变量 5），不向用户报错 |
| `ErrToolNotInstalled` | 设备是好的，**只是没装这个工具** | **明确失败**：不降级本地、不改派其他设备、不标 `Degraded` |

**为什么不降级**：降级到本地 = 在**错误的机器**上执行（用户让手机空间里的 Agent 改文件，结果动的是服务端工作区）；改派其他设备 = 越权改派。二者都会让执行面失真，比「功能缺失」严重得多。

**实现要点**（`Dispatcher.dispatch` 内，`sendToCandidates` 未发出且 `errors.Is(lastErr, ErrToolNotInstalled)` 时）：
- 返回 `TaskResult{Status: model.ToolError, SourceTrust: model.TrustUntrusted, Degraded: **false**}` + 原 error；
- 文案含「未安装」+ 工具名 + 设备 ID，让模型理解重试无用，不再反复调用；
- 判据 `deviceHasTool`（`dispatcher.go::deviceHasTool`）容错三种清单口径：裸名 `read_file`、`tool:read_file`、`plugin:tool:read_file`；**不做前缀通配**，协议能力名与工具名互不匹配。
- fixture：`internal/device/dispatcher_toolgate_test.go`（含 `TestDispatchGateAutoPickFiltersUninstalled`）。

### 7.4 工具分发的 HTTP 端点（服务端侧实况）

| 方法 | 路径 | 语义 | 实现 |
| --- | --- | --- | --- |
| GET | `/api/v1/artifacts?kind=&device_id=` | 列可发布制品目录；带 `device_id` 时逐项标注 `install`/`upgrade`/`skip`/`blocked`（设备不存在 → 404 `device.not_found`，**绝不**降级成「返回全部无动作」） | `internal/api/artifact_handler.go::listArtifacts` |
| GET | `/api/v1/artifacts/{id}/download` | 取制品下载地址（**本轮为占位 URL**，真实制品存储未接入） | 同上 `downloadArtifactURL` |
| GET | `/api/v1/artifacts/{id}` | ⚠️ **语义不同**：按 sha256 从快照 CAS 取二进制流（会话导出附件等），与工具分发无关；打错端点只会得 404 `not_found` | `downloadArtifact` |
| GET | `/api/v1/packages` | 列本机已装工具包（`tool_packages`） | `internal/api/market_handler.go::listPackages` |
| POST | `/api/v1/packages/install` | 安装本地 pkg.zip（`{"path": "<zip 路径>"}`；一期只接受服务端本地路径） | `installPackage` |
| POST | `/api/v1/packages/{id}/rollback` | 按 `previous_version` 回滚 | `rollbackPackage` |
| DELETE | `/api/v1/packages/{id}` | 卸载 | `uninstallPackage` |
| POST | `/api/v1/packages/{id}/enable` · `/disable` | 启停 | `enablePackage` / `disablePackage` |

> 端侧（桌面端）安装器流水线不在本文件范围内，归属 `docs/系统内置工具可安装性与多端协同.md` §4.2 与 `harness_desktop` 的 `hd-runner/src/installer/mod.rs`（① 幂等 → ② 路径安全 → ③ 版本门槛 → ④ 依赖探测 → ⑤ 审批 → ⑥ 下载 → ⑦ 验签 → ⑧ hash 比对 → ⑨ 落盘 → ⑩ 写注册表 → ⑪ 注册 Router → ⑫ 回执全量清单）。
>
> 移动端不参与上述第 1~2 环节（无制品下载、无安装器），只做纯能力声明并复用第 3~5 环节，
> 详见 `docs/移动端工具声明式能力规划.md`（方案 A）。

---

## 8. 前端静态资源与 embed 契约（B-1）

### 8.1 embed 契约

```go
// web/embed.go
package webdist

//go:embed all:dist
var Assets embed.FS
```

- `//go:embed all:dist` 在**编译期**要求 `web/dist` 目录存在 → 仓库必须保留 `web/dist/.gitkeep`（只占位、不缓存构建产物）。
- `.gitignore` 必须精确化，否则占位文件无法入库：
  ```
  /demo/dist/
  /web/dist/*
  !/web/dist/.gitkeep
  ```
- **未构建前端时不许编译失败、不许 500**：`index.html` 缺失则 `/` 返回 **200 提示页**（含构建命令），
  静态资源返回 404，并只打一次 `Warn` 日志。这保证 `go build` / `go test ./...` 在纯后端环境可用。

### 8.2 路由与缓存策略

| 路径 | 处理 | Cache-Control |
| --- | --- | --- |
| `GET /` | SSO 拦截（带 `user_name` 走 302）；否则返回 `index.html` | `no-store` |
| `GET /login` | SPA 入口（前端自行渲染 `LoginPage`） | `no-store` |
| `GET /assets/*` | 构建产物（文件名带内容 hash） | `public, max-age=31536000, immutable` |
| `GET /manifest.webmanifest` `/sw.js` `/icons/*` | PWA 资源 | `no-cache` |

### 8.3 两个不可回退的细节

1. **`.webmanifest` 的 MIME 必须显式映射为 `application/manifest+json`**：Windows 的 mime 注册表没有该扩展名，
   `mime.TypeByExtension` 会退化成 `application/octet-stream`，浏览器直接拒绝解析 PWA manifest（控制台报错）。
   实现见 `internal/api/static.go: contentTypeFor`。
2. **含 `..` 的原始路径直接 404**：`path.Clean("/../index.html")` 会归一成 `/index.html`，
   虽然 embed FS 不会越界，但放过它就是放过穿越意图，故在 Clean 之前显式拒绝。

前端适配层（B-1 新增，demo 无此文件）：
- `web/src/lib/api.ts`：`apiMode: 'mock' | 'real'`（`VITE_API_MODE` > `localStorage['harness.apiMode']` > 默认 `mock`），
  `ApiClient` 双实现同签名；real 侧 `fetch` 带 `credentials:'include'`、统一解析 `{error:{code,message,trace_id}}` 为 `ApiError`。
- `web/src/lib/sse.ts`：`EventSource` + 自管指数退避（不依赖浏览器自动重连），续传走 `?last_event_id=`（EventSource 无法设请求头，
  服务端 `runEvents` 同时支持 `Last-Event-ID` 头与该 query），收到 `resync` 后停止自动重连并回调上层重拉消息。

---

## 9. 阶段 A 出口自检清单（本文件覆盖部分）

| 门 | 判据 | 现状 |
| --- | --- | --- |
| ① lint + test | `gofmt -l .` 空、`go vet ./...` 干净、`go test ./...` 全绿 | ✅（`-race` 需 CGO/gcc，本机不可用，CI 跑 `make test-race`） |
| ② 单二进制冷启动 | 冷启动 → 多轮真实对话 | ✅ |
| ③ 重启不丢 | kill 后未完成 Run 置 `interrupted`（`RecoverInterrupted`） | ✅ |
| ④ 免登直达 | `GET /?user_name=&pwd=` → 302 + Cookie，地址栏无 query | ✅ |
| ⑤ 7 类协议冻结 + fixture | 本文件 §1~§7 | ✅（§6 设备协议已全量实现，见 §6.5 出口 fixture 表；§7 含 MCP/HTTP/本地包，见 §7.1~§7.4，2026-12 状态回填） |

---

## 10. 阶段 C 出口自检清单（多端协同 M5）

| 门 | 判据 | 现状 |
| --- | --- | --- |
| ① 代码门禁 | `gofmt -l .` 空、`go vet ./...` 干净、`go test ./...` 全绿 | ✅ 全 PASS |
| ② 主链闭环 | 配对 → 连上 → 派发 → 回流 → 降级 → 拔网重连 | ✅ `TestGatewayFullChainPairDispatchDegradeReconnect` |
| ③ 真实二进制联调 | 真 `cmd/fake-runner` 配对/重连/吊销/降级 | ✅ `dev/e2e-c.ps1` → `E2E_C_RESULT PASS`（43 断言） |
| ④ 单写者 | 第二次 Acquire → `epoch+1`，旧端收 `lease.revoked` | ✅ `lease_test.go`（9 测试） |
| ⑤ 不变量 5 | 端侧缺席 → `executor=server`，无用户可见错误 | ✅ `device_runner_test.go` + `dev/e2e-c.ps1` |
| ⑥ 不变量 4 | 端侧结果 `source_trust=untrusted` 落库 | ✅ `dispatcher_test.go` + `engine_test.go` |
| ⑦ 零跨库事务 | 设备四表在主库；会话库仅 `approvals` 审计列 | ✅ `repo_device_test.go`（含 v1→v2 增量升级） |
| ⑧ 响应式贯穿项 | 360/768/1440 三档无横向溢出、Console 零报错 | ✅ `dev/run-responsive.ps1` → `RESPONSIVE_RESULT PASS` |

---

## 11. 端侧写入工具语义（write_file / edit_file，2026-12 落地）

### 11.1 契约对齐

两个工具在 `internal/plugins/fs/manifest.json` 均声明 `"executor": "any"`，端侧
`crates/hd-core/src/executor/` 原生实现（**不发布制品、不走下载**）：

| 工具 | 入参 | 端侧实现 |
| --- | --- | --- |
| `write_file` | `path`（必填）、`content`（必填，允许空串=清空） | `executor/fs_write.rs` |
| `edit_file` | `path`、`old_string`、`new_string`（允许空串=删除）、`replace_all` | `executor/fs_edit.rs` |

能力申报：两者都映射到 `workspace.write`（`pkg/toolapi/spec.go:97`），
经 `hd-protocol/src/capability.rs::capability_for_tool` 与
`hd-runner/src/capabilities.rs::EXPOSED_TOOLS` 两处显式登记。
⚠️ 新增该能力会改变 `capabilities_hash`（**预期行为**）：服务端 `toolview.go`
的已装清单缓存靠它失效，否则客户端空间里看不到这两个工具。

### 11.2 端侧五条安全措施（缺一条即不可上线）

| # | 措施 | 落点 |
| --- | --- | --- |
| ① | 写入专用路径闸门：末级可不存在，但**父目录须存在且在根内**；目标若存在必须是普通文件；拒 `..` / 相对路径 / 符号链接逃逸 / Windows 保留名 / ADS 冒号 | `security/guard.rs::Policy::check_path_for_write` |
| ② | 体积上限 **4 MiB 拒绝而非截断**（截断写会静默毁数据） | `executor/fs_util.rs::WRITE_MAX_BYTES` |
| ③ | 原子写：同目录 temp → fsync → rename，失败不留半截文件、不留临时文件 | `fs_util.rs::atomic_write` |
| ④ | 写前快照基线（原字节 + meta），写入失败自动 restore | `snapshot/` |
| ⑤ | CRLF→LF 归一，与服务端 `fs.go:250` 逐字一致 | `fs_util.rs::normalize_write_content` |

> ⚠️ **为什么不能复用 `check_path`**：原闸门要求路径**已存在**（`canonicalize`
> 失败即 NotFound），而 `write_file` 语义是「创建**或**覆盖」——直接复用会让
> 每个新文件都被判「目录不存在」，功能直接不可用。

### 11.3 快照目录结构（一期：只落盘 + 内部回滚，不暴露工具入口）

```text
<state_dir>/snapshots/write/<unix_nanos>-<seq>/
    ├── meta.json      # id / tool / path / existed / size / sha256 / skipped / created_at
    └── content.bin    # 原文件字节（原文件不存在时无此文件）
```

三条硬约束：
1. **快照目录必须在工作区白名单根之外**，否则 Agent 自己的 `glob`/`grep` 会把快照当项目文件扫出来；
2. **保留策略**：默认 100 条、单条上限 16 MiB；超限按最旧淘汰，超大小则 `skipped=true` 显式记录（**绝不假装备份成功**）；
3. **一期不暴露 `fs.rollback` 工具**，`restore` 只在写入失败时内部调用；目录与 meta 结构已固定，二期加入口时无需迁移。

### 11.4 risk 分档

两者 risk 均为 `write`（`manifest.json:33,41`），审批由服务端 `internal/approval/gate.go`
裁决：`confirm` 模式需人工确认，`full` 模式自动放行。**端侧不实现任何本地放行或审批缓存。**

### 11.5 跨端一致性门禁

`crates/hd-runner/tests/write_tools_cross_lang.rs`（6 条）**直接读服务端 manifest 原文**比对：
工具名存在性、`executor=any` 守卫、`edit_file` 四个参数名、`write_file` 必填字段、
`EXPOSED_TOOLS` 可见性、`workspace.write` 映射。
最后两条专门拦「代码全绿但功能不可见」的假成功。

---

## 12. 工作区能力原语代理协议（workspace.invoke，2026-12 落地）

### 12.1 定位

服务端有一批工具的**逻辑依赖服务端状态**（检索索引、DB），但**落盘目标是用户项目里的
`.harness/` 文件**（`record_memory` / `create_plan` / `todo` / `skill` / `decision` /
`growth` / `sop` / `subagent` 共 22 个，见
`docs/工具执行面与跨端能力分层决策.md` §6A）。

本通道让这些逻辑留在服务端，把 `Workspace.ReadFile/WriteFile/List` 三个原语下沉端侧
执行——**知识索引在服务端、文件内容在用户机器**。

### 12.2 帧契约

| 方向 | 帧类型 | 负载 |
| --- | --- | --- |
| 服→端 | `workspace.invoke` | `{op, path, data?}`（`data` 为 base64） |
| 端→服 | `workspace.invoke.result` | `{ok, data?, entries?, size?, code?, error?}` |

`op` 枚举：`read_file` / `write_file` / `list`。
信封 `id` 必须**逐字回显**请求的 `id`（端侧改写会导致服务端配对失败）。

**关键：这不是任务帧**（`MessageType::is_task_frame` 必须返回 false）。理由与 `fs.list` 同源：
- 它是工具**内部**实现细节，一次 `record_memory` 可能触发多次原语调用；
- 走任务族会让一次工具调用产生多条 `tool_event` 审计记录；
- 权限已在工具级判定，原语级不应重复套用；
- 前端不该看到内部原语调用的进度块。

### 12.3 服务端侧

`internal/device/workspace_proxy.go`：

| 项 | 值 | 理由 |
| --- | --- | --- |
| 超时 | 10s | 比 `fs.list`(3s) 宽松：涉及磁盘 IO 与 fsync；但必须有上限 |
| 在途上限 | 128 | 防端侧失联时 pending map 无限增长 |
| 无等待者应答 | **静默丢弃** | 超时后的迟到应答是常态，不得刷日志 |
| 设备离线 | `fs.host_offline` **显式失败** | **绝不回落服务端本地执行** |

`internal/device/proxy_adapter.go` 把 `WorkspaceProxy` 适配成
`hostimpl.CapabilityProxy` 窄接口（device 包单向依赖 tools/hostimpl，
**工具内核不 import 设备域**）。

### 12.4 Host 接线（ctx 载体，不改接口）

`internal/tools/hostimpl/proxy_ctx.go` 提供 `WithCapabilityProxy` / `CapabilityProxyFrom`，
范式与既有 `WithWorkspaceRoot` 一致；`workspace.ReadFile/WriteFile/List` 入口先查 ctx：

```go
if proxy, ok := CapabilityProxyFrom(ctx); ok { return proxy.ReadFile(ctx, rel) }
// …未注入时走本地实现
```

三条铁律：
1. **未注入 = 行为逐字不变**（19 个插件零改动、既有测试全绿）；
2. **注入了就绝不回落本地**（回落 = 文件静默写进服务器硬盘，是 §5.3 缺口二的复发）；
3. **沙箱判定不外包**：服务端只传相对路径，端侧必须自己过 `check_path` / `check_path_for_write`。

### 12.5 端侧侧

`crates/hd-runner/src/workspace_invoke.rs`：

| op | 路径闸门 | 结果 |
| --- | --- | --- |
| `read_file` | `Policy::check_path`（要求存在） | base64 内容 |
| `write_file` | `Policy::check_path_for_write`（末级可不存在） | 原子落盘 + size |
| `list` | `Policy::check_path` | 条目名列表 |

失败也回帧（错误码 `path_denied` / `path_not_found` / `bad_args` / `io` / `unsupported`）——
静默会让服务端干等 10 秒超时，正是 `fs.list` 历史上踩过的坑。

### 12.6 执行面归属判定（易混淆点）

`session.WorkspaceID`（执行面归属，决定读写落到**哪台机器**）与
`session.ProjectDir`（项目目录，决定在**哪个目录**执行）是两件正交的事
（`internal/model/model.go:106-127`）。能力代理只看前者：

| 情形 | 解析结果 | 走哪 |
| --- | --- | --- |
| 会话未绑定工作空间（纯对话） | `""` | 服务端本地（正确执行面） |
| 工作空间 = `ws-server`（内置服务端空间） | `""` | 服务端本地（正确执行面） |
| 工作空间绑定了 device:X | `"X"` | 端侧 X |
| 主库读取失败 / 悬空外键 | **error** | **显式失败**，不回落本地 |

### 12.7 门禁

三条核心断言（缺一不可）：
1. `TestWorkspaceWithProxyWriteDoesNotTouchLocalDisk`——注入代理后服务端磁盘**不产生文件**；
2. `TestWorkspaceProxyDeviceOfflineFailsExplicitly`——设备离线显式失败，不静默成功；
3. `TestCapabilityProxyFailsClosedOnResolveError`——解析不出执行端就报错，**不回退本地**。

⚠️ **仍未覆盖**：真实设备联调（需同时启动 hd-runner 与服务端）。「文件确实落在桌面端机器」
**只能靠实机验证**，不可由单测替代。

---

## 13. 服务端回落语义（D1 决策，2026-12 落地）

### 13.1 规则

设备空间（会话绑定 `device:X`）里调用 `executor=server` 的工具时：

| 条件 | 行为 |
| --- | --- |
| `requires` 不含 `process`（纯服务端状态类） | ✅ **回落服务端本地执行**（`runLocal`） |
| `requires` 含 `process`（需端侧独占资源） | ❌ 显式失败，可读文案说明「需要设备本地资源」 |
| `executor ∈ {device, any}` 且端侧未安装 | ❌ 不变：`ErrToolNotInstalled`（不可重试、禁止降级） |

判据实现：`internal/tools/server_fallback.go::canFallbackToServer`。

### 13.2 为什么这样安全

回落只决定「工具逻辑在哪跑」；**文件落在哪台机器由 §12 的能力代理决定**：

```
create_plan（设备空间，executor=server）
  → 回落服务端本地执行（本节的规则）
    → host.Workspace().WriteFile(".harness/plan.json")
      → ctx 带 CapabilityProxy（§12）→ 真实写到用户机器 ✅
```

两条护栏（均有测试）：
1. `requires` 含 `process` 的工具不得回落（`TestFallbackDeniesWhenRequiresProcess`）；
2. 回落路径**绝不**调用 dispatcher，绝不改派其他在线设备。

### 13.3 视图标注

设备空间里这类工具的描述追加 **「（在服务端执行，无需在本机安装）」**
（`internal/service/toolview.go::serverOnlyNote`）。

旧文案「（仅服务端执行）」在 D1 之后会误导模型以为「调了会失败」而不敢使用。
新文案同时说明执行位置与可用性。**该标注只加在视图副本上，绝不改全局 registry。**

### 13.4 ⚠️ 新增 `executor: server` 工具的审查点

若新工具使用 `host.Workspace().Root()` / `.Resolve()` **绕过能力代理**直接操作
绝对路径，那么在设备空间回落时会在**服务端磁盘**读写。

**正确写法**：只用 `ReadFile` / `WriteFile` / `List`（这三个走代理）。
该约束无法运行期可靠检测，写在 `server_fallback.go` 文件头与本文档，由评审拦截。

