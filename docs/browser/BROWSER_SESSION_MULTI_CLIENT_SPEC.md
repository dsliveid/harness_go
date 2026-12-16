# 浏览器调试会话与多端可见（方案 C）落地说明

> 2026-12 落地。目标：把浏览器能力从「内部调试用的无状态工具」升级为
> **可附着、可多端观测的调试会话**，恢复老版本 harness_mini 的网页调试工作台体验，
> 并让 Web / 桌面端 / 移动端三端可见（移动端只读）。

## 一、改造前后（根因）

改造前 `internal/plugins/browser` 是**一次性进程模型**：每次 `browser_*` 调用都
起一个 Chromium → 连 CDP → 干完活立刻 Kill。结构性后果：

| 现象 | 根因 |
|---|---|
| 面板无从附着 | 没有任何可订阅的对象 |
| 每次动作丢登录态/滚动/DOM | 每次都是全新浏览器 |
| 看不到 console/network | 没有事件流，只有一次性截图 |

因此必须先引入**会话（Session）**，其余能力全部挂在它上面。

## 二、分层设计

```
internal/browser/
  session/session.go    会话模型 + 状态机（无 IO，纯状态）
  session/registry.go   注册中心：增删查 / 宿主路由 / 空闲回收
  host/host.go          跨宿主统一接口（Kind/Start/Attach/Input/Snapshot/Close）
  host/cdp.go           异步 CDP 客户端（读写分离；帧/日志为主动推送）
  host/server.go        服务端本地宿主（长驻 Chromium + screencast + console/network）
  host/device.go        桌面端宿主（接线点，fail-closed）+ ReadOnlyHost 装饰器
  stream/hub.go         事件汇聚与多订阅端广播（帧/事件两套投递策略）
  manager.go            装配门面（Registry + Hub + Host 生命周期对齐）
```

API 层：`internal/api/browser_handler.go`（7 个端点）。
Web 层：`web/src/features/browser/`（api / store / ScreencastView / BrowserPanel）。

## 三、三条不可退让的红线与实现落点

### 1. fail-closed：宿主不可用绝不降级服务端本地

- 判定顺序铁律：**先判 `HostDeviceID`，再判能力**（`registry.hostFor`）。
- 未装配 DeviceHost → `ErrDeviceHostMissing`；设备离线 → `ErrDeviceOffline`。
- 两者都**不会**回落到 ServerHost。
- 单测：`session/registry_test.go::TestRoute_DeviceHostMissingFailsClosed`
  断言「设备宿主缺失时 srv.startCall == 0」。

> 与既有 `resolveToolPolicy` / `tryDevice` 的语义同源：用户以为在调试自己桌面的登录态，
> 实际跑在服务器上 —— 这是安全事故而非降级。

### 2. 最新帧语义：帧可丢，事件不可丢

`stream/hub.go` 对两类数据用**两套投递策略**：

| 维度 | 帧 browser.frame | 事件 console/network/journal |
|---|---|---|
| 语义 | 当前画面「最新值」 | 曾经发生的「历史事实」 |
| 投递 | 每订阅端只保 1 帧，新帧覆盖旧帧 | 有界队列（256） |
| 满了 | 覆盖（丢旧帧无害） | **断开该订阅端**（不静默丢日志） |

生产者永不因慢客户端阻塞；`seq` 由 Hub 统一分配，全序单调。
前端按 `seq` 只判「大于」，**绝不判连续**（跳号是正常现象）。

- 单测：`stream/hub_test.go` 6 条 + `web/src/features/browser/store.test.ts` 7 条。

### 3. 移动端只读：服务端强制，不靠前端隐藏按钮

- 调用端用请求头 `X-Browser-View: readonly` 自报视角。
- 服务端对 `/input`、创建、关闭一律 **403**（`browser_handler.go::isReadOnlyCaller`）。
- 双层防护：`host.ReadOnlyHost` 装饰器在宿主层再拦一次（未来新增入口不会漏）。
- 单测：`api/browser_handler_test.go` 断言 403 **且宿主 inputCalls == 0**。

## 四、状态机

```
idle → launching → ready → closed
  └────────┴────────┴──→ crashed → closed
```

- `closed` 不可逆（任何从 closed 出发的转移都非法）。
- `crashed` **不能**直接回 `ready`（故障后必须显式重建会话，杜绝"悄悄重连后看似正常"）。
- 单测：`session/session_test.go::TestTransition_IllegalFailsClosed`。

## 五、SSE 协议（下行）与 POST（上行）

选型理由：服务端已有 `internal/events` + `web/src/lib/sessionEvents.ts` 的 SSE 底座与测试；
新造 WS 需重做鉴权与连接治理，而输入对往返延迟不敏感（几十 ms 可接受）。

| 端点 | 用途 |
|---|---|
| `GET /api/v1/browser/sessions` | 会话列表（含 readonly 标记） |
| `POST /api/v1/browser/sessions` | 创建（拉起宿主浏览器） |
| `GET /api/v1/browser/sessions/{sid}` | 详情 |
| `DELETE /api/v1/browser/sessions/{sid}` | 关闭（幂等） |
| `GET /api/v1/browser/sessions/{sid}/stream` | SSE：帧 + console + network + journal + state |
| `POST /api/v1/browser/sessions/{sid}/input` | 注入输入（只读端 403） |
| `GET /api/v1/browser/sessions/{sid}/snapshot` | 即时快照（分页按需拉） |

首帧：最近一帧画面（重连不黑屏）+ 一条 `browser.snapshot`（声明 readonly 视角）。

## 六、兼容性（最重要的约束）

既有 6 个 `browser_*` 工具的 manifest **一字未改**：

- `browser_text/probe/click/type/scroll/screenshot` 契约保持原样，
  harness_desktop 的 `crates/hd-browser` 同名实现不受影响；
- 新增的 3 个会话工具（`browser_open/attach/close`）与它们并列，互不影响；
- 回归门禁：`internal/tools/server_fallback_matrix_test.go` 与
  `internal/plugins/browser/browser_test.go` 全部保持通过。

## 七、踩过的坑（复用时必读）

1. **screencast 必须 ack**：CDP 在收到 `Page.screencastFrameAck` 前不会推下一帧。
   不 ack 的表现是「只收到第一帧然后永远静止」。
2. **同步 CDP 客户端不能用于长驻会话**：串行模型每发一条命令只能拿到"下一条到达的帧"，
   业务命令会被帧淹死。因此新建了异步 `cdpx`（按 id 分发应答 + 独立事件 channel）。
3. **zustand 里嵌套 set 会被外层返回覆盖**：`_ingest` 早期在 `browser.state` 分支
   嵌套调用 `set`，结果被函数末尾返回的 state 覆盖 —— 表现是"崩溃了但列表仍显示就绪"。
   已改为在同一次返回里更新。
4. **契约三方一致**：新增端点必须同步 `api/openapi.yaml` 与 `web/src/lib/apiTypes.ts`，
   否则 `TestContractPathsNoDrift` / `TestContractRouterNoDrift` 直接失败。
   注意 `apiTypes.ts` 注释里不要出现裸的反引号路径（会被契约扫描器当成端点）。

## 八、桌面端宿主接线（2026-12 已完成）

### 8.1 协议新增 5 帧（跨语言必须同步）

| 帧 | 方向 | 请求方 | 说明 |
|---|---|---|---|
| `browser.stream` | 端→服 | **无** | 画面帧 / console / network / journal，**本协议唯一的端侧主动单向推送帧** |
| `browser.session` | 服→端 | 有 | 会话控制：`start` / `close` / `snapshot` |
| `browser.session.result` | 端→服 | 应答 | 回显信封 ID |
| `browser.input` | 服→端 | 有 | 注入点击 / 键入 / 按键 / 滚动 |
| `browser.input.result` | 端→服 | 应答 | 回显信封 ID |

🔴 **白名单铁律**：服务端 `internal/device/protocol.go` 的 `MessageType.Valid()` 与端侧
`hd_protocol::MessageType` 必须**一次加全 5 个**。漏任何一个都会让该方向的帧被判未知帧
→ 端侧断连重连 → 服务端判离线 → R3 杀对话（与 `MsgWorkspaceInvoke` 那次事故完全同型）。
两侧各有测试守着：`protocol_valid_test.go::TestBrowserFramesWhitelisted` 做逐项比对。

### 8.2 为什么必须新增帧族，而不是复用 `workspace.invoke`

现有所有通道都是「服务端发起 → 端侧应答 → 按信封 ID 配对」。而画面帧是**端侧自主
持续产生的单向流**，没有请求方也无从配对 —— 硬塞进 `workspace.invoke` 等于
「服务端必须先发一个请求，端侧才能回一帧」，而 screencast 每秒数帧，
每秒伪造一个请求，语义与资源双双失控。

### 8.3 服务端侧（harness_go）

- `internal/device/browser_relay.go`（新增）：**上行按 `session_id` 路由**（一台设备可跑多会话，
  按 device_id 路由会让 A 会话画面推给 B 会话面板 —— 串台比没画面更糟）；
  下行复用信封 ID 配对的请求-应答。
- `gateway.handleFrame` 新增三分支；`MsgError` 分支**同时唤醒 relay 的两个等待者池**
  （漏了会把「端侧毫秒级明确拒绝」谎报成「端侧超时 15 秒」）。
- `internal/browser/host/device.go` 五个方法从空壳换真实现（fail-closed 语义不变）。
- `main.go` 装配存在依赖环（DeviceHost→Relay→Manager→DeviceHost），
  用 `Manager.SetDeviceHost` 后置注入破环；nil 期间设备会话 fail-closed 而非降级本地。

### 8.4 端侧（harness_desktop）

- `hd-protocol`：5 个枚举 + 5 个 payload 结构（字段与服务端逐字对齐）。
- `hd-browser/src/session.rs`（新增）：**读写分离的异步 CDP**（`AsyncCdp`）。
  不能复用 `CdpSession` 的三个理由：① 串行模型会吞掉 screencast 帧；
  ② 必须 ack `Page.screencastFrameAck` 才推下一帧（不 ack 表现为「只收到第一帧然后永远静止」）；
  ③ 业务命令会被帧淹死。
- `hd-runner/src/frames/browser.rs`（新增）：会话注册表 + 三个帧处理器 + 上行转发任务。
- `hd-runner/src/cli.rs`：`with_browser_sessions(...)` 启用能力（不调用 = 明确回错误）。

### 8.5 流控三层（端侧）

```
CDP 读循环 ──try_send──► outbox(有界 64) ──独立任务──► out_tx(WS 出站队列 256)
              队列满丢帧        背压只压本任务
```

- 读循环**绝不阻塞**（否则 ack 发不出 → screencast 永久停帧）；
- 帧类可丢（最新值语义），事件类满时记 warn（显式而非静默）；
- 出站队列满只阻塞转发任务，**心跳不受影响**（否则服务端判离线 → R3 杀对话）。

### 8.6 进程回收

`hd-browser` 的 `BrowserSession` 用 `kill_on_drop(true)` + 显式 `shutdown()`；
会话关闭 / 连接断开 / 进程退出都必须杀 Chromium，绝不泄漏子进程。

### 8.7 端侧事件缓冲（2026-12 联调补齐）

**缺口**：面板从「画面」切到「控制台/网络/动作」分页时会调一次 `snapshot` 拉历史。
服务端宿主（ServerHost）自己维护 200 条环形缓冲，所以切分页立刻有内容；
而桌面端宿主的 snapshot 走端侧，端侧原先只回 `url/title/dom` —— 于是
**桌面端会话的这三页永远是空的**（用户以为"没有日志"，实际日志都在 SSE 流里）。

**修法**：`hd-browser` 新增 `EventBuffer`（console/network/journal 三个独立环形缓冲，
各 200 条，与服务端同口径）。

三条设计要点：
1. **断开点选在读循环之后、上行之前**：`buffer.record(&ev)` 用 `try_lock`（非 await），
   抢不到锁就丢弃该条缓冲记录 —— 只影响历史快照，不影响实时 SSE 流。
   读循环绝不允许阻塞（阻塞会让 screencast ack 发不出 → 永久停帧）。
2. **帧不进缓冲**：base64 JPEG 单帧可达 200KB，留历史毫无价值且会撑爆内存。
   只有"看过就没了"的事件才值得缓冲。
3. **端侧自产 journal 也要入缓冲**：`push_journal`（navigate/click/type/scroll）
   原先只走上行队列，不进缓冲 —— 面板切到「动作」分页就看不到自己刚点的操作。

**回归测试**：`crates/hd-browser/tests/event_buffer_test.rs`（5 条）
覆盖分类累积 / 有界丢最旧 / 忽略帧 / 忽略未知类型 / 空缓冲不 panic。

### 8.8 联调踩死过的三个坑（复用必读）

1. **tokio 读写死锁（最贵）**：最初读循环与 `rpc()` 共用 `Arc<Mutex<WebSocketStream>>`，
   读循环持锁 `next().await` 永久等帧 → `rpc()` 永远拿不到锁。表现是
   「日志停在某一行后完全静默，既不报错也不超时」。修法：`StreamExt::split()`
   拆成读写两半。修复后同一操作从 60s 超时变为 **1.45s**。
2. **relay 超时**：`start` 要在端侧拉一个完整 Chromium，实测 15~25s，
   原先 15s 必然超时；且第二次超时会被判别式误报成「端侧未实现，请升级」。
   修法：`browserRelayTimeout = 60s`，输入另设 `browserRelayInputTimeout = 10s`。
3. **token 文件 BOM**：PowerShell `Set-Content` 默认写 UTF-8 with BOM，
   `\uFEFF` 让服务端鉴权失败并被归因为 `device.revoked`。
   修法：`[System.IO.File]::WriteAllText(..., UTF8Encoding($false))`。

## 九、移动端面板（2026-12 已完成）

### 9.1 关键结论：移动端**不需要**第二个面板实现

`harness_mobile` 是 **Flutter + WebView 加载服务端同一份 web SPA**
（`lib/features/webview/webview_page.dart`），并已注入 `window.harnessMobile`。
因此 Web 侧已实现的 `BrowserPanel` / `ScreencastView` 在移动端**自动渲染**，
三端天然一致 —— 这是「服务端下发同一份代码」这条架构决定的直接收益。

### 9.2 🔴 修复的真实缺口：只读判定靠屏幕宽度「猜」

修复前 `web/src/features/browser/api.ts::isReadOnlyView()` 读的是
`window.__HARNESS_VIEW__` —— 该变量**全项目没有任何一处设置**
（移动端注入的是 `window.harnessMobile`）。实际生效的只有「窄屏(<900px) + 触摸」兜底。

**后果链**：平板横屏 / 分屏（宽 ≥900px）→ 判成可交互端 → `viewHeaders()` 不带
`X-Browser-View: readonly` → 服务端 `isReadOnlyCaller` 认为这是可交互端
→ **POST input 被放行，移动端真的能接管浏览器**。

即「移动端只读」这条需求当时是靠屏幕宽度碰巧成立的，换个屏幕就失效。

### 9.3 三层判定（缺一漏判）

```
① 服务端强制（唯一权威）   internal/api/browser_handler.go::isReadOnlyCaller
                          认 X-Browser-View: readonly → input/创建/关闭 403
② Web 请求头（修复点）      web/src/features/browser/api.ts::viewHeaders()
                          必须真的带上头，服务端才可能拦
③ UI 降级（礼貌层）        不渲染接管控件
```

修复前 ② 实际失效，① 永远不触发，只剩 ③ 在靠屏幕宽度猜。

### 9.4 判定真源：能力声明，不是屏幕尺寸

沿用项目既有约定（`web/src/lib/mobileCapabilities.ts`）：

- 新增能力位 **`browserControl`**（能否接管浏览器画面）；
- 未注入壳对象 → 全部宽松 `true`（桌面端 / 纯浏览器零回归）；
- `isReadOnlyView()` 改为：**壳内以 `!canControlBrowser()` 为准（与屏幕宽度无关）**，
  壳外仍保留窄屏兜底（纯浏览器手机访问防误触）。

移动端侧 `lib/features/webview/js_bridge.dart` 的 `kMobileCapabilities`
同步增加 `'browserControl': false`。

🔴 **字段名必须两侧逐字一致**：写错名字不报错，只会静默回落宽松默认 `true`
→ 移动端又能接管。两侧各有测试守着这条契约：
`web/src/lib/mobileCapabilities.test.ts` 与 `harness_mobile/test/js_bridge_capabilities_test.dart`。

### 9.5 入口避让

窄屏（`<640px`）浮动入口改为**底部居中并抬高**（`bottom-20`），
避开对话输入区发送热区；宽屏保持右下角（`sm:right-4`）。
历史依据：`HostSettingsFab` 曾因固定在右下压住热区被用户投诉，后改到右侧中部。

## 十、本期仍未完成

- 无（方案 C 三端全部完成：服务端 / 桌面端宿主 / 移动端只读）。

## 十一、验证

```bash
go build ./... && go vet ./... && go test ./...      # 全绿
cd web && npx tsc --noEmit && npx vitest run && npm run build   # 全绿
```
