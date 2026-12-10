package tools

import "harness-go/pkg/toolapi"

// ============ 服务端回落判据（D1 决策，2026-12） ============
//
// ## 这个文件解决什么问题
//
// `device_runner.go` 对「会话绑定 device:X，但工具未声明端侧执行能力
// （Executor=server）」一律显式拒绝。而视图层又给这些工具标注了
// 「（仅服务端执行）」——标注说"在服务端跑"，行为却是"拒绝执行"。
//
// 模型看到标注会以为可用，一调用必然失败，浪费 token 与轮次。
// 受影响的是 39 个 `executor: server` 工具，其中 `create_plan` / `todo` /
// `record_memory` / `list_sops` 等是高频实用工具。
//
// ## 判据为什么是 requires 而不是 capabilities（实测依据）
//
// 设计初期曾想用 `spec.Capabilities` 判断「该工具是否需要端侧资源」，
// 但**全仓实测**（18 个 manifest）发现：
//
//	只有 `internal/plugins/echo/manifest.json:18` 声明了 capabilities（且是空数组），
//	其余 17 个 manifest 完全没有该字段。
//
// ⇒ 靠 capabilities 判断等于「所有工具都是 0 个能力」，判据恒真，毫无区分力。
//
// `requires` 则有真实信号（虽然覆盖面也窄）：
//   - `internal/plugins/command/manifest.json:9` → `["process"]`
//   - `internal/plugins/subagent/manifest.json:9` → `["llm"]`
//
// 因此改用「requires 不含端侧独占资源」作为否定判据。
//
// ## 为什么不用 `executor: any`（看似更省事的错误解法）
//
// `executor: any` 的语义是「端侧也可以执行这个工具」。而端侧**没有** memory
// 检索索引、plan 存储、subagent 调度——一旦标 any，`tryDevice` 的 `wantsDevice`
// 就会为真，帧真的被派发到端侧，端侧报「未实现该工具」。
//
// 那等于把「服务端专属」伪装成「两端都能跑」，必然在运行期失败，
// 违反可安装性铁律第 4 条（禁止静默失败）。
//
// ## 🚨 为什么「几乎全部回落」在本项目里是安全的
//
// 直觉上「让 server 工具在设备空间回落到服务端」很危险——万一某个 server
// 工具要写用户磁盘呢？本项目有一个**恰好覆盖该风险的保护网**：
//
//	create_plan（设备空间，executor=server）
//	  → 回落服务端本地执行（本判据允许）
//	    → host.Workspace().WriteFile(".harness/plan.json")
//	      → ctx 带 CapabilityProxy（workspace.invoke 通道）
//	        → 写入真实落到用户机器 ✅
//
// **回落决定「工具逻辑在哪跑」，能力代理决定「文件落在哪台机器」**，
// 两者正交且互补。这使 `.harness/` 类工具既能在设备空间可用，
// 又不会把文件写进服务器硬盘。
//
// ## ⚠️ 新增 server 工具的审查点（写在这里让它拦住评审）
//
// 若未来新增一个 `executor: server` 的工具，且它用
// `host.Workspace().Root()` / `.Resolve()` **绕过能力代理**直接操作绝对路径，
// 那么在设备空间回落时会在**服务端磁盘**上读写。
//
// 正确写法是只用 `ReadFile` / `WriteFile` / `List`（这三个走代理）。
// 该约束无法在运行期可靠检测，故写在文档与注释里，由评审拦截。
//
// ## F2.3：`requires` 的声明义务（服务端独占资源）
//
// 若新增的 server 工具依赖**服务端独占**资源（如 chromium / 模型 provider），
// 必须在 manifest 的 `requires` 里声明：
//   - 它**不会**阻止回落（回落本身是对的——服务端有该资源就该在服务端跑）；
//   - 但会让缺失时的错误信息**可归因**：`router.CanRun` 会按 `requires`
//     逐项校验，缺失时返回「工具 X 缺少依赖 "chromium"」（见 router.go:56-62），
//     而不是让插件在运行期抛一个无法定位的底层错误。
//
// 反例警示：`requires` 里写什么取决于该资源**在哪个执行面存在**。
// 2026-12 端侧实现 `run_command` 后，`process` 已不再是「端侧不具备」的资源，
// 详见下方 `deviceOnlyRequires` 的说明。

// deviceOnlyRequires 出现即**禁止回落服务端**的依赖名。
//
// ## 🔴 这里的名字来源是「不该回落」而非「端侧独有」（2026-12 修正）
//
// 旧注释写「只有 `process`（子进程）算端侧独占」，**与事实相反**：
// 在端侧实现 `run_command` 之前，`process` 是**服务端**才有的能力，端侧根本没有。
// 把 `process` 放进本表的**真实理由**是：
//
//   - 声明了 `requires: ["process"]` 的工具（当前只有 `run_command`）是**命令执行类**，
//     两端执行语义**不等价**（跑在用户机器 vs 跑在服务器，副作用落在不同机器上）。
//   - 因此即使它显式声明了 `FallbackToServer`，也绝不允许回落到服务端 ——
//     否则用户在设备空间里让 Agent 跑 `go test`，命令却在服务器上跑，
//     验证的是服务端那份可能不同步的代码副本。
//
// 换句话说：本表的语义是「这些依赖出现 = 该工具不能回落」，
// **不是**「这些依赖是端侧独有的」。
//
// ## 为什么这个区别重要（理由错比结论错更隐蔽）
//
// 旧注释的结论（不回落）恰好是对的，所以测试全绿、行为正确，没人会去质疑注释。
// 但一旦有人基于「process 是端侧独有」这个错误前提做后续决策
// （例如「端侧有 process、所以把 run_command 改成 FallbackToServer: true 就能回落了」），
// 就会得出错误结论。修正注释是为了让后续决策基于正确前提。
//
// ## 其它条目
//
//   - `llm` 是服务端能力（模型通道在服务端），不构成回落障碍；
//   - `fs` / `shell` / `net` 等如果未来出现在 requires 里，需在此显式登记
//     并加对应测试 —— 默认**不**把它们当作障碍，因为 `.harness/` 写文件
//     已经由能力代理安全覆盖。
var deviceOnlyRequires = map[string]struct{}{
	"process": {},
}

// canFallbackToServer 判定「设备空间下该工具能否回落服务端本地执行」。
//
// 判定顺序（每一步都必须有对应测试）：
//  1. `Executor == server` → 进入「服务端专属工具」判定（步骤 2/3）；
//     `Executor ∈ {device, any}` 时**默认不回落**，除非显式声明 `FallbackToServer`
//     （步骤 4，2026-12 新增）。声明 device/any 的工具默认必须在端侧跑——
//     回落到服务端等于在错误的机器上执行（`tryDevice` 的 L3 铁律）。
//  2. 任一 `requires` 属于端侧独占资源 → false。
//     它明确需要端侧子进程；当前无此类工具（`run_command` 是 any，不会到这一步），
//     但代码要能拦住未来新增。
//  3. 其余 server 类 → true（回落服务端本地）。
//  4. `Executor ∈ {device, any}` 且 `FallbackToServer` 为真且 requires 不含端侧独占
//     资源 → true。这是 browser 6 个工具的通道（见下）。
//
// ## 步骤 4 的存在理由（2026-12，勿删）
//
// 「端侧未安装该工具」有两种应对，必须按**执行语义是否等价**区分：
//
//	fs 7 个（read_file / write_file / glob …）：
//	  端侧跑读的是用户机器，服务端跑读的是**服务器磁盘** → 不等价，绝不回落。
//	  未安装 = 该设备功能确实缺失，显式失败才是诚实的。
//
//	browser 6 个（browser_text / click / screenshot …）：
//	  两端抓同一个 URL、返回同形状结果，**语义等价**，差异只在「网络出口在哪台机器」。
//	  端侧未安装（未升级的旧端侧）时回落到服务端，用户仍能用，只是访问不到内网目标；
//	  若不回落，升级期的旧设备会**直接失去**原本可用的 browser 功能（功能回归）。
//
// 因此回落与否不能由 requires 推断，必须由工具自己**显式声明**
// `Spec.FallbackToServer`（默认 false，保持全部既有行为不变）。
//
// 注意：本函数**只**回答「能否在服务端跑」，不回答「文件会落到哪」——
// 后者由能力代理在 ctx 层决定（见文件头注释）。
func canFallbackToServer(spec toolapi.Spec) bool {
	s := spec.Normalized()

	// 步骤 1：executor 归属分派。
	switch s.Executor {
	case toolapi.ExecutorServer:
		// 服务端专属工具：走步骤 2/3 的既有判据。
	case toolapi.ExecutorDevice, toolapi.ExecutorAny:
		// 端侧工具：默认不回落，只有显式声明 fallback_to_server 才放行到步骤 4。
		if !s.FallbackToServer {
			return false
		}
	default:
		return false
	}

	// 步骤 2 / 4 共用：任一 requires 属于端侧独占资源 → 不得回落。
	// 对 server 类它拦「未来新增的 server+process 工具」；
	// 对声明了 FallbackToServer 的 any 类它拦「端侧独占资源在服务端根本跑不了」。
	for _, req := range s.Requires {
		if _, denied := deviceOnlyRequires[req]; denied {
			return false
		}
	}

	// 步骤 3：纯服务端状态类（plan / todo / memory / decision / growth /
	// subagent / skill / sop 等）→ 回落服务端本地执行。
	// 步骤 4：显式声明 FallbackToServer 的 any 类（browser 6 个）→ 同样回落。
	return true
}
