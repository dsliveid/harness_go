# D2 决策材料：`run_command` 端侧实现的安全评估

> 版本：v1.0（评估材料，**不含实现**）
> 日期：2026-12
> 性质：**安全决策材料**。本文只盘点事实、列出选项与代价，**不替产品/安全决策下结论**。
> 适用范围：`harness_desktop`（端侧 Rust）、`harness_go`（服务端），后续 `harness_go_client`。
> 关联文档：`docs/工具执行面与跨端能力分层决策.md`（执行面归属 ADR）、`docs/阶段C-工具执行面统一与能力代理推广.md`。

---

## 0. 一句话现状

**端侧根本没有 `run_command` 实现，也没有任何子进程执行能力。**
这不是"刻意不外报"，而是**能力缺失**。当前的失败形态是"明确报错"，不是"静默降级"——这一点是安全的，但它与代码注释里的一处表述**事实相反**（见 §3）。

---

## 1. 事实盘点（代码锚点，可复核）

### 1.1 端侧：零实现

| 检查项 | 结论 | 证据 |
| --- | --- | --- |
| `hd-core` 有 command executor？ | **无** | `crates/hd-core/src/executor/` 下只有 `fs_*` 系列，无 `CommandExecutor` |
| `hd-runner` 有子进程执行？ | **无**（生产代码） | 全仓 `grep "run_command\|CommandExecutor"` 在 `crates/` 下零命中（仅 `hd-host` 的 GUI 用 `Command::new` 打开浏览器，与本议题无关） |
| `EXPOSED_TOOLS` 含 `run_command`？ | **否** | `crates/hd-runner/src/capabilities.rs` 的常量清单 |
| `build_tool_router` 注册了它？ | **否** | `crates/hd-runner/src/cli.rs` |

结论：**端侧从未具备命令执行能力**。

### 1.2 服务端：成熟实现，护栏齐全

`harness_go/internal/plugins/command/` + `internal/tools/hostimpl/command.go`：

| 护栏 | 现状 | 锚点 |
| --- | --- | --- |
| 不经 shell 解释 | ✅ `exec.Command(cmd, args...)`，参数列表直传 | `hostimpl/command.go:83` |
| 工作目录限制 | ✅ 相对 `dir` 必须落在生效根内（`resolveWithin`） | `hostimpl/command.go:70-79` |
| 超时上限 | ✅ `DefaultCommandTimeout` / `MaxCommandTimeout` 双重夹取 | `hostimpl/command.go:56-62` |
| 进程树回收 | ✅ Unix 进程组 / Windows Job Object，取消即杀整棵树 | `hostimpl/command.go:86-109` |
| 输出上限 | ✅ `MaxOutputBytes`，超限后停止收集但继续消费管道防阻塞 | `hostimpl/command.go:144-151` |
| 环境变量白名单 | ✅ `childCommandEnv(req.Env, r.opts.EnvWhitelist)` | `hostimpl/command.go:85` |
| 实时输出推送 | ✅ `tool.progress`（含节流） | `plugins/command/command.go:37-45` |
| 终态三分流 | ✅ `exit=N` / `timeout` / `cancelled`（取消不当错误回灌） | `plugins/command/command.go:55-73` |

### 1.3 派发层：当前端侧行为是"明确失败"

`run_command` 的 manifest 声明 `executor: "any"` + `requires: ["process"]`，
即**架构上认定"两端都能跑"**。但端侧未注册该工具，故派发时走到：

```
device.ErrToolNotInstalled
  → device_executor.go: ToolNotInstalled = true（Degraded = false）
  → tools/device_runner.go: canFallbackToServer(spec) 判 requires 含 "process" → false
  → 显式失败："设备 X 未安装工具 run_command（该工具不支持回落到服务端执行）"
```

🚨 **这个行为是正确的**：不降级到服务端（否则会在错误的机器上跑命令），也不改派其他设备。
用户与模型都能看到明确失败，而不是静默在别处执行。

---

## 2. 需求侧：为什么有人想开它

设备空间（工作空间绑定到某台设备）的典型诉求：

1. **在用户机器上跑构建/测试**：Agent 改完代码想 `go test ./...`，命令必须跑在**用户机器**上——服务端的代码副本与用户机器可能不同步，跑在服务端等于验证错对象。
2. **访问用户机器本地工具链**：内网 SDK、签名工具、只有本机装了的构建器。
3. **与 `read_file`/`write_file` 执行面一致性**：目前设备空间里"能读写文件但不能执行"，语义上是割裂的。

这是真实需求，不是伪需求。所以才有 D2 这个议题。

---

## 3. 🔴 一处必须纠正的事实性表述

`internal/tools/server_fallback.go:75-88` 的注释写着：

> 反例警示：`requires` 里**只能**写「端侧不具备」的资源名。若把 `process`
> 之外的端侧资源（如未来的 `fs` / `shell`）误写进来，需同步在
> `deviceOnlyRequires` 登记并补矩阵测试，否则会被当作「不构成回落障碍」。
>
> ```go
> // deviceOnlyRequires 需要端侧独占资源的依赖名。
> //
> // 只有 `process`（子进程）算端侧独占：
> //   - `llm` 是服务端能力（模型通道在服务端），不构成回落障碍；
> var deviceOnlyRequires = map[string]struct{}{
> 	"process": {},
> }
> ```

即：代码把 `process` 归类为"**端侧**独占"，并据此推断"端侧跑得了、所以不该回落"。

**事实相反**：`process`（子进程）是**服务端独占**，端侧从未实现。
端侧独占的其实是 `chromium`（浏览器，见 `hd-browser`）这类。

### 这条错误为什么没有造成事故

因为 `deviceOnlyRequires` 的**实际用途**恰好被写对了：它拦的是
「声明了 `FallbackToServer` 的 any 类工具，若依赖 process 则**不准回落服务端**」。
而"不准回落"这个结论，在当前端侧没实现的情况下恰好是对的（回落了也没地方跑）。

但**理由错、结论对**是危险的：一旦将来端侧真的实现了 `run_command`，
这条注释会让人以为"端侧有 process 能力、所以不该回落"仍是同一个理由，
而真实情况是"两端都有 process 能力，此时 `FallbackToServer` 才真正变成
一个可选项"。**理由错会导致后续决策基于错误前提。**

> 📌 建议（本次不实施）：把该注释修正为"`process` 在当前实现中**服务端独占**；
> 端侧将来若实现命令执行，此表需重新评审"。这属于文档修正，可与 D2 决策一并处理。

---

## 4. 若开启：必须同时满足的护栏（缺一不可）

以下是我的评估意见，**不是决策**。每条都标明"为什么不能省"。

### 4.1 强制审批，且**不可随 `full` 放行**

**现状风险点（最重要的一条）**：`internal/approval/gate.go:141-147` 的行为是
`ModeFull` 下 `RiskWrite` 与 `RiskCommand` **一律自动放行**，只有 `RiskDanger` 需审批
（`gate_test.go:34-41` 的 `TestFullModeAutoAllowsExceptDanger` 钉死了这个行为）：

```go
case ModeFull:
    if req.Risk == model.RiskDanger {
        return Verdict{NeedApproval: true, Reason: "高危操作必须逐次确认（不可永久放行）"}
    }
    return Verdict{Auto: AllowOnce, Reason: "完全访问模式自动放行"}
```

这意味着：若端侧实现 `run_command` 且沿用 `risk: "command"`，用户一旦把会话切到
`full` 模式，**Agent 就能在用户机器上任意执行命令，零确认**。

对比服务端：服务端跑命令影响的是服务器工作区（可重建、可快照）；
端侧跑命令影响的是**用户的个人电脑**——那里有用户的全部文件、浏览器 cookie、
SSH 私钥、以及其他项目的代码。**风险量级完全不同，不能沿用同一套放行规则。**

**因此最小护栏**：端侧 `run_command` 在端侧独立判定，**不可被 `full` 模式绕过**。
实现选项：
- (a) 端侧把该工具风险级视为 `danger`（复用既有审批通道，零新增机制）；
- (b) 端侧新增独立的"命令执行总开关"（用户显式开启才可用），与审批模式正交；
- (c) 两者都做（最保守）。

### 4.2 命令白名单 / 可执行文件白名单

服务端没有命令白名单（有工作目录限制 + 审批）。端侧是否更严？
**需要决策**：端侧是"用户自己的机器"，某种意义上用户授权 Agent 在他机器上工作，
但"授权改文件"与"授权执行任意程序"是两件事。

选项：
- 不设白名单，只靠审批（与用户直连感最强，风险最高）；
- 可配置白名单（默认空 = 不可用，用户自己加）；
- 仅允许"已声明的构建工具"（需维护清单，最安全但最不灵活）。

### 4.3 工作目录必须限制在 `Policy.roots` 内

端侧已有完备的 `Policy` 三闸（归属判定），但那是**文件路径**闸门。
命令的 `dir` 必须复用同一套判定，**且必须额外注意**：
命令可以把工作目录 `cd ..` 出去，或在内部访问任意绝对路径。
**`dir` 限制只约束起点，不约束进程行为**——这一点必须在文档与 UI 上诚实说明，
不能让用户以为"限制在工作区内"就等于"命令只能碰工作区"。

### 4.4 环境变量白名单

服务端有 `EnvWhitelist`。端侧继承用户环境是双刃剑：
- 继承 → 构建工具链可用（`PATH`/`GOPATH`/`JAVA_HOME` 等）；
- 继承 → `AWS_SECRET_ACCESS_KEY`、`GITHUB_TOKEN` 等也可能被命令读到并**写进工具输出**，
  进而进入对话上下文、最终可能被发到模型服务端。

**这条是本议题里最容易被忽略、后果最严重的一条**：不是"命令执行"本身的破坏性，
而是**用户机器上的凭据可能被命令的 stdout 带到服务端日志与模型上下文里**。

服务端侧同样存在此问题，但服务端的环境变量是运维可控的；端侧是用户机器的全套环境。

### 4.5 超时 / 进程树 / 输出上限

可直接照搬服务端口径（`MaxCommandTimeout` / 杀整棵树 / `MaxOutputBytes`）。
端侧实现还需注意 Windows 的 Job Object 语义（服务端已有 `proctree_windows.go` 可参考）。

### 4.6 实时输出通道

服务端走 `tool.progress`。端侧任务通道是否已支持 `tool.progress` 上行？
**需核实**（本次未勘察该路径）。若不支持，端侧命令将是"跑完才返回"，
长命令体验显著劣化，且无法中途取消。

### 4.7 快照/回滚的诚实边界

`run_command` 造成的文件变更**不在快照覆盖范围内**（服务端已如此，见 UI 文案
"run_command 变更不在快照覆盖范围内"）。端侧更应如此——端侧快照只覆盖
`write_file`/`edit_file`/`delete_file` 三个工具。
**必须在 UI 上明示**：命令改的文件不可回滚。

---

## 5. 三个可选路线（供决策，非建议）

| 路线 | 内容 | 代价 | 风险 |
| --- | --- | --- | --- |
| **A. 不实现**（维持现状） | 端侧继续明确报错 | 零 | 设备空间的"构建/测试"场景不可用；执行面语义割裂 |
| **B. 最小可用**（仅审批 + 目录限制 + 环境白名单） | 落地 §4.1(a)/4.3/4.4/4.5 | 中等（端侧新增 executor + 通道 ≥4 处） | 用户把模式切到 full 时的护栏必须单独处理，否则等于全面放开 |
| **C. 受限白名单** | 在 B 之上增加"可执行文件白名单，默认空" | 较大（含 UI 配置面） | 最安全；但用户不配置时功能等于不可用，容易被认为是 bug |

> 注：B 与 C 的差别不在实现复杂度，而在**默认值**。默认放开还是默认关闭，
> 是产品决策，不是技术决策。

---

## 6. 需要你决策的点（按优先级）

1. **是否实现？**（A / B / C）
2. 若实现：**`full` 模式下是否也要确认？**（我的评估：必须确认，不可绕过）
3. 若实现：**环境变量是否继承全套？**（我的评估：至少剥离常见凭据类变量）
4. 若实现：**默认开启还是默认关闭？**（涉及 UI 配置面）
5. §3 的注释事实错误是否一并修正？（纯文档，无风险）

---

## 7. 本次评估未做的事

- **没有写任何实现代码**（本议题属安全决策，不代决策）。
- 未勘察端侧 `tool.progress` 上行能力（§4.6）——若决定走 B/C 路线，需补这一步。
- 未评估移动端（Android）上的命令执行（沙箱模型完全不同，需单独议题）。
