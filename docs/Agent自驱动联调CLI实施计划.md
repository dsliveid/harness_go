# Agent 自驱动联调 CLI 实施计划

| 项 | 内容 |
| --- | --- |
| 文档版本 | v1.0 |
| 日期 | 2026-12-03 |
| 状态 | 阶段一待施工（阶段二仅预留） |
| 上游依据 | 本仓 `cmd/device-e2e/README.md`、`docs/protocols.md` §6；`harness_desktop/docs`、`harness_mobile/docs` 勘察结论 |
| 关联计划 | `.harness/plans/20261203-Agent-自驱动联调-CLI-实施计划-*.md` |
| 覆盖范围 | 服务端派发端点（P0）、桌面端 `hd-cli`（P1）、移动端 headless CLI（P2）、两处小修（P3） |

---

## 0. 为什么要做（问题陈述）

当前三端的调试方式不统一，人工成本高：

| 端 | 现状 | 痛点 |
| --- | --- | --- |
| 服务端 Web | 已有 `browser_*` 无头浏览器 + `.harness/browser_flows/` 固化流程 | ✅ 已可 Agent 自驱动 |
| 服务端 ↔ 桌面端 | `cmd/device-e2e` 已能自起真服务端并 exec 真桌面端二进制做对撞 | ⚠️ `-external` 模式派发段只能 SKIP（无 HTTP 派发端点） |
| 桌面端 | `hd-host.exe --runner` 是无窗口入口，但只认 stdin，无机器可读输出、凭据不可隔离 | ❌ Agent 无法安全调用 |
| 移动端 | 协议层可 headless，但被一行 import 拽进插件依赖树 | ❌ `dart run` 编译即失败 |

**目标**：三端各有一条 shell 命令，Agent 可直接 `run_command` 调用、判退出码、读 JSONL，且**全程不影响用户日常使用**。

**非目标**：
- 不做 MCP server 形态（用户已明确选 shell）。
- 不做真 App 自动化回归（阶段一）；真 App 仅保留手动冒烟兜底。

---

## 1. 用户已确认的三项决策

| # | 决策 | 本计划如何落实 |
| --- | --- | --- |
| 1 | **接受补 P0**（服务端 HTTP 派发端点） | §3 完整设计，含审批闸门与不变量 |
| 2 | **CLI 消费方形态 = shell 命令** | §4/§5 均产出独立可执行命令，stdout 打 JSONL，日志走 stderr |
| 3 | **移动端分阶段** | 阶段一 headless CLI 承担日常回归；阶段二真 App + CDP 做里程碑验证（§7） |

---

## 2. 不可破的六条约束

1. **不影响用户电脑操作** —— 进程 / 身份 / 目录 / 端口 四道隔离必须同时成立（§6）。
2. **令牌红线** —— 桌面端绝不以 argv/env 传 token。argv 对 `ps` 与任务管理器可见，env 在 `/proc/<pid>/environ` 可读，两者都会被崩溃上报顺带带走。只允许 `--token-file`（0600，读后立即 unlink）或父进程自建管道。
3. **安全闸门不可绕** —— 派发端点必须复用现有审批闸门（`strict_approval_device`），配独立 `kind: cli` 设备身份。**禁止**开 dev-only 免审批旁路：一旦上线就难收回。
4. **服务端铁律不动** —— `task_id` 恒等于 `tool_event_id`（幂等键）；`source_trust` 恒为 `untrusted`（服务端必须覆盖端侧自报）；幂等缓存 256 条 / 5min，降级结果不入缓存。
5. **stdout 只留机器可读结果** —— 日志全走 stderr。这条纪律桌面端 `hd-runner/src/cli.rs:89` 已有先例，三端统一沿用。
6. **进程管理精确到 PID** —— 只终止自己 `exec.Command` 拉起的进程，严禁按镜像名全局杀。

---

## 3. P0：服务端 HTTP 派发端点

### 3.1 为什么这是整盘棋的杠杆点

`dispatcher.Dispatch` 目前**只被单测与进程内代码调用**（`internal/api` 下无任何引用）。这导致：

- `cmd/device-e2e -external` 模式连已部署的服务端时，派发段只能 SKIP；
- Agent 无法「从服务端方向」驱动真端侧执行，桌面端 CLI 做完也只能自连自测。

补了这一个端点，**既有 `device-e2e` 资产立刻被激活**（零改动即可跑完整链）。

### 3.2 端点契约

```
POST /api/v1/devices/tasks
鉴权：用户令牌（Authorization: Bearer <user_token> 或 Cookie）
      → 走全局 Auth 中间件，**不进** publicPaths
```

**请求体**

```jsonc
{
  "tool_name": "fs.list",        // 必填，端侧据此分发实现
  "args": { "path": "." },       // 可选，原样透传
  "device_id": "dev_xxxx",       // 可选，空 = 自动挑选在线设备
  "task_id": "可选",             // 空则由 handler 生成
  "tool_event_id": "可选",       // 与 task_id 互为兜底，二者必须一致
  "run_id": "可选",
  "timeout_s": 30                // 可选，0 = Dispatcher 默认 TaskTTL
}
```

**200 响应体（终态）**

```jsonc
{
  "task_id": "tx_...",
  "device_id": "dev_xxxx",
  "status": "ok",                // ok | error | timeout
  "result": { "entries": [] },   // 成功时的端侧结果 JSON
  "error": "",                   // 失败原因
  "source_trust": "untrusted",   // **恒为 untrusted**，不接受调用方传入
  "degraded": false
}
```

### 3.3 端口定义（Deps 新增）

`internal/api` **已经 import `internal/device`**（见 `device_events_handler.go`），因此新增端口不引入新的依赖方向，无需改架构分层。

```go
// DeviceTaskDispatcher 把单次工具任务派发到指定设备并等待终态。
//
// 为什么用接口而不是直接持有 *device.Dispatcher：
// 与 Deps.Devices / Deps.DeviceState 的既有口径保持一致 —— api 层只依赖
// 「能力」，具体实现由 cmd 装配点注入，便于测试注入假实现。
type DeviceTaskDispatcher interface {
    Dispatch(ctx context.Context, req device.TaskRequest) (device.TaskResult, error)
}
```

**nil 语义**：`h.d.DeviceTask == nil` → `503 device.disabled`，与 `Devices` / `DeviceState` 的 nil 处理口径一致（设备域未配置时返回可读错误，而非挂起）。

### 3.4 handler 侧强制的不变量

这三条是「不信任调用方」的硬要求，必须写进实现与测试：

| # | 不变量 | 实现要点 |
| --- | --- | --- |
| I-1 | `task_id` 与 `tool_event_id` 必须一致 | 接受调用方任传其一，handler 内部互相补全（对齐 `device.TaskRequest.normalized()`）；两者都传且**不相等** → `400`，绝不静默择一 |
| I-2 | `source_trust` 恒为 `untrusted` | 只从 `TaskResult.SourceTrust` 原样透出，**不接受**请求体传入同名或近名字段 |
| I-3 | `degraded` 必须显式失败 | `TaskResult.Degraded == true` 时返回 **5xx + 明确错误码**，不得返回 200 |

> ⚠️ **I-3 与产品侧口径不同，必须写进注释**：产品侧「端侧不可用静默降级 `executor=server`，不向用户报错」是正确设计；但本端点定位是**调试端点**，静默降级会掩盖「端侧根本没连上」这个 Agent 最想知道的事实。两处口径并存，注释里必须说明是**调试端点专用语义**，防止后来者误当作实现不一致而"修正"。

### 3.5 审批闸门

派发前必须走与工具执行**同一套** approval 判定，不允许 `executor=device` 绕过。

**🔴 编码前置**：本次只读勘察**未覆盖** `internal/approval/` 的具体接口签名。P0-1 步必须先读该包确认调用方式，**禁止按猜测编码**。若发现现有审批接口只服务于 Run 内工具事件（无法脱离 Run 单独审批），则需在方案评审时明确取舍：
- 方案 a：为调试端点引入「预审批令牌」（先申请审批，拿到令牌后用令牌派发）——更安全但多一步；
- 方案 b：调试端点要求 `strict_approval_device=false` 时才可用，否则 403 并提示——最省，但能力收窄。

**建议**：先按方案 b 落地（零新概念、复用既有开关），待有实际需求再升级方案 a。

### 3.6 错误码

优先复用现有 `apperr` code，缺的按既有命名规范补：

| 场景 | 建议错误码 | HTTP |
| --- | --- | --- |
| 设备域未装配 | `device.disabled` | 503 |
| 无在线设备 | `device.no_online_device` | 503 |
| 同 `task_id` 执行中 | `device.task_in_flight` | 409 |
| `task_id` 与 `tool_event_id` 冲突 | `err.bad_request`（复用） | 400 |
| 派发失败 | `device.dispatch_failed` | 502 |
| 降级（I-3） | `device.no_online_device` 或 `device.dispatch_failed` | 503 / 502 |

### 3.7 契约同步（本仓强制项）

`docs/protocols.md` §2 已确立「HTTP API 契约由 `api/openapi.yaml` → `web/src/lib/apiTypes.ts` 单向同步，并有路径一对一校验」。新增端点必须同批更新：

1. `api/openapi.yaml` 设备段新增 `POST /api/v1/devices/tasks`；
2. `web/src/lib/apiTypes.ts` 同步类型（若前端暂不消费，也需保持路径校验通过）；
3. `docs/protocols.md` §6 设备协议表补一行。

### 3.8 激活 `cmd/device-e2e`

`[6]` 步「派发」从「进程内 `Dispatcher.Dispatch`」改为：

```
优先走 HTTP POST /api/v1/devices/tasks
  ├─ 成功 → PASS（并已覆盖鉴权中间件 + 契约序列化）
  └─ 404 / 501（旧服务端无此端点）→ 回落进程内 Dispatch，标注「降级路径」
```

效果：`-external` 模式不再 SKIP（除非连的是旧版本服务端）。README 的「已知限制 1」与「如何解读失败」表相应更新。

---

## 4. P1：桌面端 `hd-cli`

### 4.1 方案比选（结论：S 档）

| 档 | 做法 | 量级 | 结论 |
| --- | --- | --- | --- |
| **S** | `hd-runner/src/cli.rs` 参数化 + `hd-host` 下新增**不带 gui feature** 的 bin | ~300–600 行 + ~80 行重构 | ✅ **采纳**。复用全部既有语义（幂等/闸门/心跳/重连），不产生第二份启动逻辑 |
| M | 新建 `hd-cli` crate | ~700–1200 行 | ❌ 会与 `run_cli` 启动逻辑立刻分叉：令牌打码、`--dev` 校验、`reload_policy` 重建 Router 这些细节迟早只在一处被修 |
| L | 给 `hd-host --headless` 加参数 | 表面小、实际最大 | ❌ `[[bin]] required-features = ["gui"]` → headless 分支仍链接 Tauri/WebView2，直接违背 `main.rs:20-25` 的设计意图 |

### 4.2 重构：`run_cli` → `run_with_auth`

**现状**：`crates/hd-runner/src/cli.rs` 的 `run_async(dev_mode)` 硬绑 `IpcReader::new(BufReader::new(std::io::stdin()))` + `read_auth()` 阻塞读。

**目标**：

```rust
/// 以 Runner 模式运行（授权配置由调用方提供），返回进程退出码。
/// 只能从主线程同步上下文调用（内部自建 tokio runtime）。
pub fn run_with_auth(
    auth: AuthConfig,
    dev: bool,
    observer: &mut impl SupervisorObserver,
) -> u8

/// 保留为「从 stdin 读 auth」的薄壳，行为与现状**完全一致**。
pub fn run_cli<I, S>(args: I) -> u8
```

**红线**：`run_cli` 的对外行为零变化。验收判据是 `cargo test -p hd-runner`（既有 98 内联 + 4 集成文件）与 `cargo test -p hd-host`（219 内联 + 4 集成）**全绿**，且 `cmd/device-e2e -mode runner` 仍能拉起 `hd-host --runner` 通过 `[R1]~[R5]`。

### 4.3 新 bin：`crates/hd-host/src/bin/hd_cli.rs`

```toml
# crates/hd-host/Cargo.toml
[[bin]]
name = "hd-cli"
path = "src/bin/hd_cli.rs"
# 🔴 刻意不写 required-features = ["gui"]：本 bin 必须能在无 WebView2 的环境编译运行
```

**参数设计**

| flag | 必填 | 说明 |
| --- | --- | --- |
| `--server <ws_url>` | 是 | Runner 要连的 WS 地址。明文 `ws://` 必须同时给 `--dev` |
| `--token-file <path>` | 是 | 设备令牌文件，**读后立即 unlink**；读取失败即退出且不打印明文 |
| `--dev` | 否 | 只放宽地址校验（允许 `ws://`），**绝不**放宽令牌来源 |
| `--config-dir <path>` | 否 | 隔离 `profile.json` / `instance_lock` / 日志目录。缺省时用系统默认（GUI 共用） |
| `--once <tool_name>` | 否 | 执行一次工具后退出（不进入长驻循环） |
| `--args <json>` | 否 | 配合 `--once` 的工具参数 |
| `--timeout-s <n>` | 否 | 单次派发超时 |

**输出契约**

- stdout：逐行 JSONL（`JsonlObserver` 实现 `SupervisorObserver`，把 `SupervisorEvent` 逐条序列化）
- stderr：全部 `tracing` 日志（沿用 `cli.rs:89` 纪律）
- 退出码：严格取 `hd_protocol::exit_code::*`，脚本可直接判码，无需解析日志

### 4.4 凭据命名空间隔离（P1 最高风险项）

**现状**：`crates/hd-host/src/vault.rs:28/30/36` 的 `KEYRING_SERVICE` / `KEYRING_USER` / `KEYRING_USER_SESSION` 是 `const`，`KeyringVault` 无自定义 service 构造 → **凭据不可隔离**。

**后果（必须重视）**：Agent 自测一次 `unpair` 就把**用户正在用的桌面端踢下线**，且无法进 CI。

**改造**：

```rust
impl KeyringVault {
    /// 自定义命名空间（Agent 隔离用）。生产路径继续走 default_vault()。
    pub fn new_with_service(service: &str, user: &str) -> Self
}
```

同时对 `--config-dir` 贯通：
- `FileProfileStore` —— 已支持 `new(path)`，只需传参；
- `InstanceLock` —— 已支持自定义 path，只需传参；
- 日志目录 —— 跟随 `--config-dir`。

**验收**：Agent 用 `--config-dir .harness/tmp/hd-cli` 跑完全流程后，用户真实凭据（Windows 凭据管理器 `harness_desktop` 条目）**字节不变**，用户 GUI 桌面端**不掉线**。

### 4.5 与 GUI 共存

| 机制 | 现状 | 结论 |
| --- | --- | --- |
| `instance_lock` | 抢不到锁即返回 `None`（进程只能有一份 Runner 负责） | `--config-dir` 隔离后锁文件不同 → 可共存 |
| 服务端同 `device_id` | 只允许一条 WS（`Hub.Register` 是替换语义） | **必须用独立 `device_id`**（配对时现签新设备） |
| `device.replaced` / `lease.revoked` | fatal 级断连 | 独立设备身份即可避开 |

---

## 5. P2：移动端 headless CLI

### 5.1 硬化前置：下沉 `maskToken`（不做则编译即失败）

**根因**：`lib/data/ws/device_ws.dart:29` 为取一个打码函数就 `import '../local/secure_store.dart'`，而后者 `class FlutterSecureStore` 绑 `flutter_secure_storage`（其 Dart 侧 import `dart:ui` / `flutter/services`）。`dart run` 会编译整条 import 链 → **直接失败**。

**解法**：新建 `lib/protocol/token_mask.dart`，把 `maskToken` 移过去，改 `device_ws.dart` 的 import。**仅 1 处定义 + 1 处引用**。

**溢出收益**：下沉后 `lib/protocol/` 与 `lib/data/ws/` 成为**真正无插件纯净区**，web / 移动 / 桌面三端的协议复用均受益。这是全仓「最便宜的一处架构税」。

### 5.2 CLI 本体

**文件**：`tool/agent_cli.dart`（**不动 `pubspec.yaml`**，`web_socket_channel` / `dio` 已是纯 Dart 依赖）

**复用（零改造已就绪）**

| 资产 | 位置 | 说明 |
| --- | --- | --- |
| `DeviceConnectionFactory` | `device_connection.dart:45` | 已是函数式注入点：`DeviceConnection Function(Uri)` |
| `DeviceWsClient` | `device_ws.dart:73` | 构造全注入、无 BuildContext、`Random`/`onLog`/`backoffSchedule` 均可注入 |
| `ApiFactory.forBaseUrl` | `api_services.dart:100` | 不依赖 UI，只依赖一个 `SecureStore` |
| `--dart-define=BASE_URL` | `base_url.dart:66` | 地址注入能力已存在 |
| `FakeDeviceConnection` | `test/data/device_ws_test.dart:24` | 已实证「协议可 headless 驱动」 |

**必须旁路（不复用）**

| 资产 | 原因 |
| --- | --- |
| `DeviceWsController extends ChangeNotifier` | 依赖 `flutter/foundation`，CLI 直接用 `DeviceWsClient` |
| `ws_lifecycle_bridge.dart` | 依赖 `WidgetsBindingObserver`；headless 下改 `ProcessSignal`（SIGINT）调 `stop()` |
| `providers.dart:55 servicesOf(WidgetRef)` | 签名吃 `WidgetRef`，CLI 绕开走 `ApiFactory.forBaseUrl` |

**新增纯 Dart store**：`tool/file_stores.dart`
- `FileSecureStore implements SecureStore`（接口不动）
- `FileSettingsStore implements SettingsStore`（接口不动）

**命令设计**

| 命令 | 阶段 | 说明 |
| --- | --- | --- |
| `watch` | **先做** | 只读：连上 WS，订阅 `frames` 流逐条打印 JSONL。风险最低、当天可见效 |
| `status` | 次 | 打印连接状态、`welcome` 参数、心跳间隔、重试计数 |
| `pair` | 后 | 配对换 `device_token`，写入 `FileSecureStore` |
| `call` | 后 | 派发一次工具任务并等终态（依赖 P0 端点） |

**输出契约**：stdout 打 JSONL，日志走 stderr。

---

## 6. 四道隔离（「不影响用户电脑」的技术保证）

| 维度 | 服务端 | 桌面端 | 移动端 |
| --- | --- | --- | --- |
| **进程** | `device-e2e` 自包含（`httptest` 随机端口，**不占 5611**） | `hd-cli` 独立 bin，不碰 GUI 进程 | 纯 Dart CLI 不起 App，无单实例问题 |
| **身份** | 每次现签现用配对码（TTL 120s 一次性） | **独立 `device_id`**（避开 `instance_lock` + 服务端单连接互踢） | 同左（`device.replaced`/`lease.revoked` 是 fatal） |
| **目录** | `-data-dir` 已支持保留/清理 | **`--config-dir` + keyring 命名空间**（P1 必须） | `FileSecureStore` 写独立 JSON |
| **端口** | 随机 | 无监听 | 无监听 |

---

## 7. 阶段二（本次仅预留，不编码）

### 7.1 为什么阶段一可以先不做真 App 回归

真 App 的**独占价值**只有 5 条，全部是「壳 ↔ WebView 桥」且全部是**静默失败型**：

| 断言点 | Web 侧能否覆盖 | 说明 |
| --- | --- | --- |
| ticket 首帧注入（`#ticket=` → 前端读 fragment → 兑换） | ❌ | 浏览器能手动拼 URL，但验的不是壳注入的那一份 |
| Cookie 注入（`hg_sess` HttpOnly 是否真进 WebView CookieStore） | ❌ | WebView Cookie 管理独立于浏览器 |
| `harness://` 深链白名单拦截 | ❌ | `webview_page.dart:143-145` 明写这是唯一拦截点 |
| fail-closed（两条凭据路径都失败 → 不创建 WebView） | ❌ | 壳的行为，不是页面行为 |
| 前后台切换（`suspendForBackground` / `resumeFromBackground` / `resyncNow`） | ❌ | 只在真机/模拟器触发 |

**关键事实**：这 5 条契约是**冻结的**（不随功能对齐而变化）。而当前主任务是「参照老版本对齐几十个功能、每个十几轮迭代」——真 App 单轮 2–5 分钟、只能跑一个实例、断言靠截图，会直接卡住这个量。

**结论**：阶段一用 headless CLI 承担回归量（3–10s/轮、可并行、可 CI），把 5 条桥接断言留到对齐告一段落时一次性验证。

### 7.2 阶段一的兜底约定（防埋雷）

> **不许用「Web 侧测过了」去关掉任何涉及壳的 bug 单。**
> 两者的失败**看起来一样**（白屏 / 卡住），但根因完全不同。已有先例：「局域网明文 ws 漏带 `--dev` → `EXIT_NO_AUTH` → 守护循环误清凭据」就是一个「看起来像业务 bug、实际是壳的启动契约问题」的连锁误判。

具体：阶段一期间，凡改动以下文件，**手动冒烟一次真 App**（`run.sh -d windows` 即可，不要求自动化）：

- `lib/features/webview/webview_page.dart`
- `lib/features/webview/js_bridge.dart`
- `lib/data/remote/webview_ticket_api.dart`
- `lib/data/ws/ws_lifecycle_bridge.dart`

### 7.3 阶段二强制前置：开 WebView 可调试能力

**现状**：`InAppWebViewSettings`（`webview_page.dart:141`）**未开 `isInspectable`**，全仓 grep 该关键字零命中。

**不做这一步的后果**：Agent 连不进 WebView，看不到 DOM / Console / Network，只能「截图 + 人眼判断」——这不叫自动调试。

**做法**（约 20 行）：

| 平台 | 引擎 | 开启方式 |
| --- | --- | --- |
| Windows | WebView2 | 追加 `--remote-debugging-port=<port>` |
| Android | System WebView | `WebView.setWebContentsDebuggingEnabled(true)` |
| iOS | WKWebView | `isInspectable = true`（14+；Windows 上连不上，仅 macOS 可用） |

均按 `kDebugMode` 门控，release 构建不生效。

**⚠️ 端口冲突**：桌面端 `hd-host` 也用 WebView2，两条 WebView2 会争同一个 debug 端口 → 需显式端口隔离。

**核心收益**：CDP 协议对 Chromium 内核是一致的 → 现有 `browser_batch` / `probe_page` / `list_browser_flows` **可原样连进真 App 的 WebView**，真 App 形态立刻从「自动截图」升级为「自动调试」。

### 7.4 阶段二触发条件

满足以下**任一条**才启动：
1. 功能对齐进入收尾，回归量下降；
2. 出现跨端桥接类 bug（ticket / Cookie / 深链 / 前后台），headless 无法定位；
3. 需要验证 Windows 桌面形态下 `flutter_inappwebview` 的 WebView2 特有问题。

---

## 8. 分步实施清单

### P0 服务端（本仓）

| 步 | 内容 | 验收 |
| --- | --- | --- |
| P0-1 | **编码前确认**：读 `internal/approval/` 与 Deps 定义，锁定审批闸门接口与端口注入点 | 输出接口签名结论，**禁止按猜测编码** |
| P0-2 | 定义 `DeviceTaskDispatcher` 端口 + Deps 装配，nil → 503 | 编译通过，nil 路径有测试 |
| P0-3 | 实现 handler：I-1/I-2/I-3 三条不变量 | 不变量测试全绿 |
| P0-4 | 注册路由（进 Auth，不进 publicPaths）+ `openapi.yaml` + `apiTypes.ts` + `protocols.md` | 路径一对一校验通过 |
| P0-5 | `device_tasks_handler_test.go` + `go test ./...` | 全绿 |
| P0-6 | `cmd/device-e2e` 派发优先走 HTTP，`-external` 不再 SKIP | 两种模式全 PASS |

### P1 桌面端（`../harness_desktop`）

| 步 | 内容 | 验收 |
| --- | --- | --- |
| P1-1 | `cli.rs` 参数化为 `run_with_auth`，`run_cli` 保留 stdin 薄壳 | `cargo test -p hd-runner -p hd-host` 全绿 |
| P1-2 | 新增 `bin/hd_cli.rs` + `[[bin]]`（不带 gui）+ `JsonlObserver` | `cargo build -p hd-host --bin hd-cli` 无 WebView2 依赖 |
| P1-3 | `KeyringVault::new_with_service` + `--config-dir` 贯通 | 真实凭据零污染 |
| P1-4 | CLI 测试：参数解析、token-file 读后 unlink、退出码语义 | 全绿 |
| P1-5 | `device-e2e -mode runner` 改走 `hd-cli`，验证与 GUI 同时在线 | 不互踢 |

### P2 移动端（`../harness_mobile`）

| 步 | 内容 | 验收 |
| --- | --- | --- |
| P2-1 | 下沉 `maskToken` → `lib/protocol/token_mask.dart` | `dart run` 能编译 |
| P2-2 | `tool/file_stores.dart`（纯 Dart 实现既有接口） | 编译通过 |
| P2-3 | `tool/agent_cli.dart`：先 `watch`，再 `pair`/`status`/`call` | 可 `run_command` 调用 |
| P2-4 | `test/tool/agent_cli_test.dart`（`FakeDeviceConnection` + fixtures） | `flutter test` 全绿 |

### P3 收尾

| 步 | 内容 |
| --- | --- |
| P3-1 | 修正 `../harness_desktop/README.md:230` 的失效构建命令（`cargo build -p hd-runner --bin hd-runner` 指向**已删除的 bin**，必然失败） |
| P3-2 | `crates/hd-host/src/bin/fake_runner.rs` 加 `#[cfg(test)]` 门控，避免常规 `cargo build` 多产测试 exe（与 `dev.ps1` 的 stray-exe 告警同源） |
| P4-1 | 三端联合验收 |
| P4-2 | 沉淀记忆 |

---

## 9. 验收命令

```powershell
# 服务端（本仓）
go build ./... ; go test ./...
go run ./cmd/device-e2e                                              # 自包含：全 PASS
go run ./cmd/device-e2e -external -base-url http://127.0.0.1:5611    # 派发段不再 SKIP

# 桌面端
cd ../harness_desktop
cargo test --workspace
cargo build -p hd-host --bin hd-cli
.\target\debug\hd-cli.exe --config-dir .\.harness\tmp\hd-cli `
    --token-file .\.harness\tmp\tok.txt `
    --server ws://127.0.0.1:5611/api/v1/devices/ws --dev `
    --once fs.list --args '{"path":"."}'

# 移动端
cd ../harness_mobile
dart run tool/agent_cli.dart watch --server http://127.0.0.1:5611     # 编译通过 = maskToken 下沉生效
flutter test                                                           # 25 个既有测试文件全绿
```

### 硬性验收判据

1. `hd-cli` 与 GUI 桌面端**可同时在线**（独立 `device_id`，互不踢下线）。
2. 派发端点走审批闸门：未审批时返回明确拒绝，**不存在**免审批旁路。
3. `hd-cli` 全程不出现 token 明文（**stdout / stderr / 日志文件三处都验**）。
4. `dart run` 能编译执行（证明 `flutter_secure_storage` 已彻底切断）。
5. 三端命令均为 shell 形态，可被 `run_command` 直接调用并判退出码。

---

## 10. 风险与回滚

| # | 风险 | 影响 | 缓解 / 回滚 |
| --- | --- | --- | --- |
| R-1 | 派发端点是**新攻击面**：能调 API 的人就能让任意在线设备执行工具 | 高 | 复用审批闸门 + 用户令牌中间件；**禁止**免审批旁路；上线前补安全评审 |
| R-2 | `run_with_auth` 重构破坏 `run_cli` 既有语义 | 高 | 先重构、后加 bin，分两次提交；`device-e2e -mode runner` 是回归哨兵 |
| R-3 | keyring 命名空间改造污染真实凭据 | 高 | 改造前先补「真实凭据零污染」测试；`--config-dir` 与 keyring 隔离**必须同一提交落地** |
| R-4 | 移动端误 import 插件导致 `dart run` 失败 | 中 | P2-1 单独提交并立即验证 `dart run`；把 `dart run tool/agent_cli.dart --help` 加进门禁 |
| R-5 | 阶段一跳过真 App 导致桥接 bug 积压 | 中 | §7.2 兜底约定：改动 4 个桥接文件必须手动冒烟 |
| R-6 | 动 `pubspec.yaml` 触发 `dependency_overrides` 链式失败 | 中 | 本计划**明确不动** `pubspec.yaml`；阶段二若需新增依赖，先跑 `flutter pub deps` 复核 |
| R-7 | 双 WebView2（`hd-host` + 移动端 Windows）争 debug 端口 | 低 | 阶段二显式端口隔离 |

**通用回滚**：每个 P 段独立提交，失败只回滚该段。P0 的 handler 可单独 disable（返回 503）而不影响其他设备端点。

---

## 11. 附：本次勘察已确认的关键事实（供后来者核对）

### 服务端

- `cmd/device-e2e` 默认自包含：进程内装配真实 `api.NewRouter` + 真实 sqlite（临时目录，退出即删）+ 真实 `DeviceService`/`Gateway`/`Hub`/`Dispatcher`，监听 `httptest` 随机端口 → **不占 5611**。
- `internal/api` **已 import `internal/device`**（`device_events_handler.go`），新增端口不引入新依赖方向。
- `internal/api` 下**无任何** `device.Dispatcher` 引用 → 印证「无 HTTP 派发端点」。
- `device.TaskRequest` 字段：`TaskID`/`RunID`/`ToolEventID`/`ToolName`/`Args`/`DeviceID`/`Timeout`/`OnProgress`；`normalized()` 保证 `TaskID` 与 `ToolEventID` 互补。
- `device.TaskResult` 字段：`TaskID`/`DeviceID`/`Status`/`Result`/`Error`/`SourceTrust`/`Degraded`。
- 装配点在 `cmd`（`device_executor.go`）：cmd 是**唯一**允许同时看见 `tools` 与 `device` 的位置。

### 桌面端

- `hd-host.exe --runner` 在 `tauri::Builder::run()` **之前**分流，该分支绝不触碰 `tauri::` API。
- `crates/{hd-core,hd-protocol,hd-runner,hd-testkit}` 内 `tauri` 命中数 **0**；仅 `hd-host/src/gui.rs` 147 处。
- 参数全手写解析（无 clap），全仓只有 `--runner`、`--dev` 两个开关。
- 安全闸门是**类型级**：`router.rs` 的 `ToolTable` 唯一写入路径 `Router::register` 内包 `Guarded<E>`（`hd-core/src/security/guard.rs:193`）→ Agent 走 `Router::dispatch` 不可能绕过闸门。
- 测试规模：≈377 内联 + 10 个集成文件。
- `vault.rs:28/30/36` keyring 常量硬编码 = 凭据不可隔离（**P1 最高风险**）。

### 移动端

- `DeviceConnectionFactory` 已是函数式注入点（`device_connection.dart:45`）。
- `DeviceWsClient` 构造全注入、无 BuildContext、无插件。
- `device_ws.dart:29` 的 `show maskToken` 是**唯一**阻断 `dart run` 的依赖。
- 25 个测试文件、9 个 fixtures 恰好覆盖 9 种 `MessageType`、8 个帧错误码 group。
- `test/e2e_live_server_test.dart` 已在跑「真 API ↔ 真服务端」全链（登录 → 配对 → 签 ticket → 页面兑换 → 建会话 → 发起 run → 轮询断言），跑在 Dart VM 里。
- `android/app/src/main/res/xml/network_security_config.xml:21` 已 `cleartextTrafficPermitted="true"`，局域网明文不成问题。
- `pubspec.yaml:64-89` 的 `dependency_overrides` 必须保留（打断「凭据存储 → path_provider_android → jni → NDK」链）。
