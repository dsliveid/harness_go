# 阶段 C：工具执行面统一与能力代理推广

> 版本：v1.0（详细实施文档）
> 日期：2026-12-07
> 性质：**实施文档**。本文是阶段 C 施工的权威依据，写清「为什么改、改什么、怎么验、哪些不改」。
> 前置：阶段 A（端侧 fs 族 7/7）+ 阶段 B（`workspace.invoke` 能力代理通道）均已落地。
> 关联：`docs/工具执行面与跨端能力分层决策.md`（ADR，§6A 三类划分 / §6.5.1 阶段 B 实录 / §8 D1 决策）、`docs/protocols.md` §11~§12。

---

## 0. 一页速览

| 项 | 内容 |
| --- | --- |
| **要解决的问题** | 39 个 `executor=server` 的工具在设备空间「看得见调不了」（ADR §5.2 缺口一）；第 2 类 22 个工具的 `.harness/` 落盘位置错误（ADR §5.3 缺口二） |
| **核心发现** | 阶段 B 的代理通道在设备空间**根本走不到**——`tryDevice` 在 `!wantsDevice` 时就显式失败了 |
| **方案** | 「语义兑现」：`executor=server` 的工具在设备空间**在服务端执行**（它们本就不碰设备磁盘），并按需注入能力代理 |
| **工作量真相** | **不在「迁移 22 个工具」**，而在「执行面语义修正」这一处。22 个工具已全部走 `host.Workspace()`，阶段 B 的 ctx 载体在 `hostimpl` 内部统一拦截 |
| **改动面** | 2 个源文件（`device_runner.go` / `invoke.go`）+ 1 个既有测试断言修订 + 新增测试 |
| **不变量** | L3「设备空间 + `any` 工具 + 端侧不可用 → 绝不本地执行」**不得削弱** |

---

## 1. 背景与阻塞事实

### 1.1 阶段 B 做了什么

`workspace.invoke` 通道让服务端工具的 `Workspace.ReadFile/WriteFile/List` 可代理到端侧执行：

```
工具逻辑（服务端 Go）
  └─ host.Workspace().WriteFile(".harness/memory/x.md", …)
        └─ hostimpl.workspace 发现 ctx 带 CapabilityProxy
              └─ 代理 → workspace.invoke 帧 → 端侧执行 → 文件落在用户机器 ✅
```

### 1.2 但在设备空间，它走不到

设备空间调用 `record_memory`（`internal/plugins/memory/manifest.json` 未声明 `executor`
→ `spec.go:156-157 Normalized()` 默认 `server`）：

```
Run(ctx, req)                          internal/tools/invoke.go:101
  req.DeviceID == "dev-X" → 非空
  └─ tryDevice(ctx, spec, req)         internal/tools/device_runner.go:122
       情形 A：deviceID != ""          :135
         if !wantsDevice(spec)         :140
           → deviceFailure(…「该工具不支持在设备 X 上执行（未声明端侧执行能力）」)
           → return (失败结果, ok=true)   ← 调用方直接返回，绝不继续
  └─ runLocal 永不执行                 ★ 于是 capabilityProxyFor 永不执行
                                        ★ 于是能力代理形同虚设
```

`wantsDevice` 的判据（`:102-109`）：

```go
func wantsDevice(spec toolapi.Spec) bool {
    switch spec.Executor {
    case toolapi.ExecutorDevice, toolapi.ExecutorAny:
        return true
    default:            // server（含未声明）
        return false
    }
}
```

该行为被 `internal/tools/device_runner_pinning_test.go:138-166`
`TestTryDeviceSkipsServerOnlyTool` 明确钉死：

```go
// 指定设备：必须显式失败，既不改派端侧，也不降级本地。
res, ok := r.tryDevice(... DeviceID: "dev-a")
if !ok { t.Fatal("指定设备 + 服务端专属工具必须显式失败…") }
```

> **结论**：不改执行面语义，阶段 C 的「迁移 21 个工具」是空转——改了也不生效。

### 1.3 为什么当初这样设计，以及为什么现在应该改

当初（D7 铁律，2026-11 定案）的理由是**正确的**，它防的是这类事故：

> 会话绑定的是手机 A，用户预期命令在手机 A 上跑。静默降级到服务端本地执行，
> 等于「在错误的机器上执行」——用户完全无感，属最危险的失真。

问题在于：这条铁律把**「工具本应在设备上跑，却没跑成」**与**「工具本来就在服务端跑」**
混为一谈了。`record_memory` 从来不该在设备上跑（端侧没有检索索引），
它跑在服务端**就是正确执行面，不是降级**。

---

## 2. 三类执行面划分（阶段 C 的判据表）

| 类别 | 数量 | 代表工具 | 设备空间中的**正确**形态 | 读写的现实 |
| --- | --- | --- | --- | --- |
| **第 1 类**（碰设备磁盘） | 10 | `read_file` / `write_file` / `run_command` | **端侧执行**（`executor: any`） | 天然在设备 |
| **第 2 类**（碰 `.harness/`） | 22 | `record_memory` / `create_plan` / `todo` | **服务端执行 + 注入能力代理** | 经代理落到设备 |
| **第 3 类**（不碰文件） | 15 | `echo` / `spawn_subagent` / `browser_text` | **服务端执行，无需代理** | 无文件副作用 |

实测三类划分依据与应用锚点见 ADR §6A（以 `host.Workspace()` / `host.Exec()`
实际调用点为判据，可复核）。

---

## 3. 设计

### 3.1 Run() 新控制流

改造后 `invoke.go` 的 `Run` 在设备空间有三条**互斥**出口：

```go
deviceID := strings.TrimSpace(req.DeviceID)
if deviceID != "" {
    // 路径 1：端侧执行（executor ∈ {device, any}）
    if res, ok := r.tryDevice(ctx, spec, req); ok {
        return res, nil
    }
    // 路径 2（新增）：工具契约本就是服务端专属 → 服务端就是它的正确执行面
    if spec.Normalized().Executor == toolapi.ExecutorServer {
        return r.runLocal(ctx, tool, spec, req), nil
    }
    // 路径 3：兜底（理论上不可达）→ 保持 L3 硬闸门
    return deviceFailure(deviceID,
        "该工具未在设备 "+deviceID+" 上执行（执行面路由拒绝本地回退）"), nil
}
// 未绑定设备：保持既有语义（自动挑选 → 不可用则本地）
…既有逻辑不变
```

### 3.2 tryDevice 情形 A 的修正

```go
if deviceID != "" {
    if r.devices == nil {
        // 保持：设备域未装配 ≠ 可以本地执行
        return deviceFailure(deviceID, "服务端未接入设备域…"), true
    }
    if !wantsDevice(spec) {
        // 改：不再自己判失败，交回 Run 按工具契约决定执行面
        return agent.ToolRunResult{}, false
    }
    return r.runOnDevice(ctx, spec, req, deviceID)
}
```

⇒ `tryDevice` 的 `ok=false` 语义从「应降级本地」**收窄**为「本层不接管，由 Run 决定」。
这个收窄是安全的，因为 `Run` 里现在只有两条 `ok=false` 后的去向：
`ExecutorServer` → `runLocal`；其余 → `deviceFailure`。**没有任何路径会把第 1 类
工具静默送到本地。**

### 3.3 代理注入时机：绑定设备即注入

`capabilityProxyFor`（阶段 B 已实现）的语义保持不变，但阶段 C 让它真正被走到：

| 会话情形 | 解析结果 | 代理 | 实际读写位置 |
| --- | --- | --- | --- |
| 未绑定工作空间（纯对话） | `""` | 不注入 | 服务端本地（正确） |
| 工作空间 = `ws-server` | `""` | 不注入 | 服务端本地（正确） |
| 工作空间绑定 `device:X` | `"X"` | **注入** | 设备 X（经代理） |
| 主库读取失败 / 悬空外键 | error | — | **显式失败**（fail-closed） |

### 3.4 为什么 ProxyFor 刻意不检查设备在线状态

`proxy_adapter.go::ProxyFactory.ProxyFor` 只判断 `proxy != nil`，**不检查在线**；
在线判定推迟到 `WorkspaceProxy.Invoke`。这个设计带来恰好正确的分档：

| 工具 | 是否调用代理 | 设备离线时的行为 |
| --- | --- | --- |
| `echo`（第 3 类，不碰文件） | 从不调用 | **正常成功** ✅ |
| `create_plan`（第 2 类，碰 `.harness/`） | 调用 | `fs.host_offline` **显式失败** ✅ |

⇒ 无需给每个工具加「是否碰文件」的静态标记，让调用行为自己决定。

⚠️ **这条必须在代码注释里写明是刻意设计**，否则后来者会当成疏漏去"修复"，
一修就把第 3 类工具的离线可用性弄坏。

---

## 4. 改动清单

### 4.1 源文件（2 个）

| 文件 | 改动 | 要点 |
| --- | --- | --- |
| `internal/tools/device_runner.go` | 情形 A 的 `!wantsDevice` 分支：`deviceFailure` → `(zero, false)` | 保留 `r.devices == nil` 时的失败；同步修正三处注释 |
| `internal/tools/invoke.go` | `Run()` 增加路径 2 | 用控制流保证 L3 不变量；`runLocal` 无需改动 |

### 4.2 测试（1 改 + 4 新增）

| 文件 | 类型 | 内容 |
| --- | --- | --- |
| `internal/tools/device_runner_pinning_test.go` | **改断言** | `TestTryDeviceSkipsServerOnlyTool` 按新语义重写，注释写明是**有意变更** |
| `internal/tools/execution_surface_test.go` | 新增 | 4 条：server→runLocal；any→端侧；any+离线→仍显式失败；代理确实注入 ctx |
| `internal/plugins/memory/proxy_integration_test.go` | 新增 | `record_memory` 注入 stub 代理：本地不产文件 / 代理收到 write / 代理报错则工具失败 |
| `internal/plugins/plan/proxy_integration_test.go` | 新增 | `create_plan` 交叉验证同一模式（防「只有 memory 生效」的假阳性） |
| `internal/tools/execution_surface_test.go`（同文件） | 新增 | 第 3 类工具（`echo`）设备离线仍成功 |

### 4.3 文档（3 处）

- 本文（`docs/阶段C-工具执行面统一与能力代理推广.md`）
- ADR：§6.5 补阶段 C 状态、§8 的 D1 标记为已定案
- `docs/protocols.md` §12 补「设备空间执行面归属」小节

---

## 5. 第 2 类 22 个工具实测清单（无需逐个改代码）

| 插件 | 工具数 | 落盘路径 | 已走 `host.Workspace()` | 代码锚点 |
| --- | --- | --- | --- | --- |
| `plan` | 4 | `.harness/plan.json` | ✅ | `plan.go:156,164` |
| `subagent` | 5 | `.harness/subagents.json` | ✅ | `subagent.go:320,367` |
| `memory` | 2 | `.harness/memory/` | ✅ | `memory.go:66,112,143` |
| `skill` | 3 | `.harness/skills/` | ✅ | `skill.go:28,46,70,95` |
| `growth` | 3 | `.harness/memory/growth/` | ✅ | `growth.go:25,53` |
| `decision` | 2 | `.harness/decisions.jsonl` | ✅ | `decision.go:38,46,63` |
| `sop` | 2 | `.harness/`（EntriesDir） | ✅ | `sop.go:33,68,78` |
| `todo` | 1 | `.harness/todo.json` | ✅ | `todo.go:95,103` |
| **合计** | **22** | | **22/22** | |

**验证策略**：不逐个改代码，而是每类挑**两个**代表（`record_memory` + `create_plan`）
做 ctx 注入测试，证明「写入走代理、本地不产文件」。其余 20 个共享同一拦截点，
由 `hostimpl` 的单元测试（阶段 B 已交付）保证。

---

## 6. 验收判据

### 6.1 必须全部通过

| # | 判据 | 防的是什么 |
| --- | --- | --- |
| ① | `go build` + `go vet` + `go test ./...` 零 FAIL | 基础 |
| ② | 19 个插件既有测试**零改动全绿** | 证明未注入代理时行为逐字不变 |
| ③ | 设备空间 + `any` 工具 + 端侧不可用 → **仍显式失败** | L3 不变量被削弱 |
| ④ | 设备空间 + `server` 工具 → 走 `runLocal`，结果 `executor=server`/`trusted` | 执行面正确 |
| ⑤ | `record_memory` 注入代理后：**服务端本地磁盘不产生 `.harness/memory/` 文件** | ADR §5.3 缺口二复发 |
| ⑥ | `create_plan` 同上（交叉验证） | 「只有 memory 生效」的假阳性 |
| ⑦ | `echo`（第 3 类）设备离线 → **仍成功** | 误把「离线」当「一律失败」 |

### 6.2 反向验证（必须显式确认不做错）

- ❌ 不得把第 1 类工具（`fs` 族）在设备空间送到本地执行
- ❌ 不得在代理失败时回落本地（`hostimpl` 三方法已保证，需回归确认）
- ❌ 不得让第 3 类工具因设备离线而失败

---

## 7. 三层防线（防「误标 server 的工具静默写服务器」）

| # | 防线 | 落点 | 状态 |
| --- | --- | --- | --- |
| ① | **绑定设备即注入代理**（不是「有代理才注入」） | `capabilityProxyFor` | 阶段 B 已实现 |
| ② | **代理调用失败绝不回落本地** | `hostimpl.workspace` 三方法 | 阶段 B 已实现 |
| ③ | 审计：代理路径可观测 | `AuditSink` | 二期 |

### 7.1 已知残余风险（必须承认）

**若某工具本该操作设备文件却被误标 `executor: server`，改造后会在设备空间写服务器本地。**

- 现行防线：代码评审 + ADR §6A 的三类划分表（有代码锚点，可逐条核对）
- 加强建议（二期）：给工具加显式的「执行面自检」单测，断言「碰文件路径的工具必须声明 `any`」

> 这条风险在改造前**不存在**（因为 server 工具一调用就失败），所以必须明确记录它是**新增的**。

---

## 8. 明确不做（防误以为遗漏）

| 不做 | 理由 |
| --- | --- |
| 给 manifest 新增 executor 取值 | `server` 语义本身没错，错的是它在设备空间的**行为** |
| 逐个改 22 个工具的代码 | 它们已走 `host.Workspace()`，共用拦截点 |
| `CommandRunner` 代理 | `run_command` 已是 `executor: any`，端侧执行，无需代理 |
| 改第 1 类 10 个工具的契约 | 已是 `any` |
| 真实设备联调 | 需同时启动 hd-runner 与服务端；代码层就绪后单独进行 |
| 移动端 | 方案 A 无执行面 |

---

## 9. 施工顺序

```
① 本文档（先给用户确认）
② device_runner.go 情形 A 语义修正 + 注释
③ invoke.go Run() 路径 2
④ device_runner_pinning_test.go 断言修订
⑤ execution_surface_test.go（执行面 4 条）
⑥ memory / plan 的代理注入集成测试
⑦ 全量门禁
⑧ ADR / protocols.md 回填
⑨ 记忆沉淀 + 交付报告
```

---

## 10. 落地实录（2026-12-07）

### 10.1 实际实现比原计划更精细

原计划（本文 v1.0 §3）的判据是「`ExecutorServer` → 一律回落服务端」。
实际实现时发现这**不安全**，改为更细的两分：

`internal/tools/server_fallback.go::canFallbackToServer(spec)`：

| 工具特征 | 处置 | 理由 |
| --- | --- | --- |
| `executor=server` 且 `requires` **不含** `process` | ✅ 回落服务端（ok=false → Run 走 runLocal） | 纯状态类，不碰端侧独占资源 |
| `executor=server` 且 `requires` **含** `process` | ❌ 显式失败 | 端侧才有子进程，既不能本地跑也不能越权改派 |

**判据为什么从 `capabilities` 改成 `requires`（重要实测）**：
设计初期想用 `spec.Capabilities` 判断「是否需要端侧资源」，但**全仓实测 18 个 manifest**
后发现——只有 `internal/plugins/echo/manifest.json:18` 声明了 capabilities（且是空数组），
其余 17 个完全没有该字段。⇒ 靠 capabilities 判断等于「所有工具都是 0 个能力」，
判据恒真、毫无区分力。

`requires` 才有真实信号（虽然覆盖面也窄）：
- `internal/plugins/command/manifest.json:9` → `["process"]`
- `internal/plugins/subagent/manifest.json:9` → `["llm"]`

> 这条实测结论值得记住：**设计一个判据前必须先数一遍真实数据**，
> 否则会写出"看起来合理但恒真"的条件。

### 10.2 交付清单

**生产代码**（2 处，与计划一致）：

| 文件 | 内容 |
| --- | --- |
| `internal/tools/server_fallback.go` | **新增**：`canFallbackToServer` 判据 + 完整的决策依据文件头注释 |
| `internal/tools/device_runner.go` | 情形 A 的 `!wantsDevice` 分支改为按判据分叉；保留 `r.devices == nil` 的显式失败 |
| `internal/tools/invoke.go` | `Run()` 增加回落路径（`ok=false` + server 工具 → `runLocal`） |

**测试**（5 个文件）：

| 文件 | 用例数 | 覆盖 |
| --- | --- | --- |
| `internal/tools/server_fallback_test.go` | 多组表驱动 | 判据的两条边界（含 process 失败 / 纯状态通过） |
| `internal/tools/fallback_proxy_integration_test.go` | 3 | 回落 + 代理组合；无代理时写本地是正确行为；两者正交 |
| `internal/tools/device_runner_pinning_test.go` | 修订 | 既有断言按新语义更新（**有意变更**，见 §10.3） |
| `internal/plugins/memory/proxy_integration_test.go` | 3 | `record_memory` 真实 Invoke 路径：写走代理 / 本地零写入 / 代理报错不静默 |
| `internal/plugins/plan/proxy_integration_test.go` | 4 | `create_plan` + `update_plan`（读写双向）；同样三条断言 |

> 插件级测试**走真实 `Factory().New(host).Tools()` → `Tool.Invoke()` 路径**，
> 不是 tools 包里的桩级拟真——这是它的价值所在（能抓到"插件根本没用 host.Workspace"这类问题）。

### 10.3 一处**有意的语义变更**（后来者勿误判为回归）

`TestTryDeviceSkipsServerOnlyTool` 的断言被改写。改造前后对比：

| | 改造前 | 改造后 |
| --- | --- | --- |
| 设备空间 + server 工具 | 「**必须显式失败**」 | 「返回 `ok=false` 且不产生派发，由 `Run` 决定服务端执行」 |

**这不是放宽，而是纠正**：原断言把「工具本应在设备跑却没跑成」（真失真）
与「工具本来就在服务端跑」（正确执行面）混为一谈。`record_memory` 从来不该在设备上跑
（端侧没有检索索引）。

### 10.4 门禁实证

| 项 | 结果 |
| --- | --- |
| `go build ./...` | ✅ 零输出 |
| `go vet ./...` | ✅ 零输出 |
| `go test ./...` | ✅ **零 FAIL** |
| 19 个插件既有测试 | ✅ 零改动全绿（未注入代理时行为逐字不变） |
| 新增插件级代理测试 | ✅ 7 个用例全过 |

### 10.5 仍未覆盖

- **真实设备联调**：需同时启动 `hd-runner` 与服务端。「文件确实落在桌面端机器」
  只能实机验证，单测不可替代（阶段 B 遗留项，非阶段 C 引入）。
- **§7.1 的残余风险**仍在：误标 `executor: server` 的文件类工具会写服务器本地。
  现行防线是评审 + ADR §6A 三类划分表；二期建议加「执行面自检」单测。

---

## 11. 变更历史

- **v1.1（2026-12-07）**：落地完成。实现比计划更精细——判据从「executor=server 一律回落」
  收敛为 `canFallbackToServer`（`requires` 不含 process），**依据是全仓 18 个 manifest 的实测**
  （capabilities 字段实际未被使用，原计划判据恒真无效）。补 §10 落地实录。
- **v1.0（2026-12-07）**：首次落盘。确认阻塞事实（阶段 B 通道在设备空间走不到）、
  确立三类执行面划分、「语义兑现」方案、Run() 新控制流、三层防线与残余风险、
  22 个工具实测清单与验证策略。
