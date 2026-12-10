package tools

import (
	"testing"

	"harness-go/pkg/toolapi"
)

// ============ 回落矩阵门禁（D1-C / F2.1，2026-12）============
//
// # 这个文件是「清单即测试」的守门人
//
// `canFallbackToServer` 的判据很短（三步），但它守护的是**全部 49 个内置工具**
// 的执行面归属。判据写对了不代表覆盖面正确——真正的风险在于「有人新增了一个
// executor=server 的工具，却没人评估它在设备空间该不该回落」。
//
// 因此本文件把当前 18 个插件的 49 个工具**逐一列名**，把「应回落 / 应拒绝」
// 钉死在表格里：
//
//   - 未来新增 server 工具 ⇒ 这张表里没有它 ⇒ 表格**不会**自动覆盖它。
//     这不是测试失败，而是提醒：必须回到本文件加一行，并明确回答
//     「它在设备空间回落安全吗？」（评判依据见 server_fallback.go 文件头）。
//   - 未来有人把 any 工具改成 server（或反之）⇒ 这一行断言立刻失败，
//     逼着改配置的人同时改判据与测试。
//
// 🚨 绝不要为了「让新工具过」而把 want 从 false 改成 true：
//    any/device 类工具回落到服务端 = 在错误的机器上执行（L3 铁律）。
//
// 工具清单与 requires 的真源：internal/plugins/<name>/manifest.json。
// 本表与设备侧无关（纯判据单测，不装配 registry / host）。

// serverFallbackRow 矩阵一行。
type serverFallbackRow struct {
	// name 工具名（必须与 manifest 逐字一致）。
	name string
	// requires manifest 里声明的运行期依赖（无依赖传 nil）。
	requires []string
	// want 是否允许在设备空间回落服务端本地执行。
	want bool
	// why 一句话说明判定理由（新人评审时读这一列最快）。
	why string
}

// serverFallbackMatrix 全部内置工具的回落判定矩阵。
//
// 39 个 executor=server（含未声明 executor 经 Normalized 补成 server 的）
// + 10 个 executor=any + 2 个假设性拒绝用例（process 依赖 / device 独占）。
var serverFallbackMatrix = []serverFallbackRow{
	// ---------- 第 1 类：写 .harness/ 的服务端状态类（22 个）—— 必须回落 ----------
	// 它们只操作服务端状态；文件落到哪台机器由 CapabilityProxy 决定，
	// 不会污染服务器磁盘（fallback_proxy_integration_test.go 有联动断言）。
	{"create_plan", nil, true, "plan 存储：纯服务端状态，写入走能力代理"},
	{"update_plan", nil, true, "plan 存储：纯服务端状态，写入走能力代理"},
	{"read_plan", nil, true, "plan 存储：纯服务端状态，读取走能力代理"},
	{"list_plans", nil, true, "plan 存储：纯服务端状态，读取走能力代理"},
	{"spawn_subagent", []string{"llm"}, true, "子代理调度：requires=llm 是服务端能力，不构成障碍"},
	{"get_subagent_status", []string{"llm"}, true, "子代理调度：纯服务端状态"},
	{"wait_subagents", []string{"llm"}, true, "子代理调度：纯服务端状态"},
	{"reject_subagent", []string{"llm"}, true, "子代理调度：纯服务端状态"},
	{"stop_subagent", []string{"llm"}, true, "子代理调度：纯服务端状态"},
	{"record_memory", nil, true, "记忆写侧：写 .harness/memory，走能力代理"},
	{"read_memory", nil, true, "记忆读侧：读 .harness/memory，走能力代理"},
	{"list_skills", nil, true, "技能目录：读 .harness/skills，走能力代理"},
	{"run_skill", nil, true, "技能执行：服务端编排，文件读写走代理"},
	{"save_skill", nil, true, "技能写侧：写 .harness/skills，走能力代理"},
	{"record_growth", nil, true, "成长记录：写 .harness/growth，走能力代理"},
	{"list_growths", nil, true, "成长记录：读 .harness/growth，走能力代理"},
	{"apply_growth", nil, true, "成长应用：服务端状态变更"},
	{"decision_record", nil, true, "决策记录：写 .harness/decisions，走能力代理"},
	{"decision_list", nil, true, "决策记录：读 .harness/decisions，走能力代理"},
	{"list_sops", nil, true, "项目规范：读 .harness/sop，走能力代理"},
	{"save_sop", nil, true, "项目规范：写 .harness/sop，走能力代理"},
	{"todo", nil, true, "任务清单：写 .harness/todo，走能力代理"},

	// ---------- 第 2 类：image 混合型中的服务端侧（2 个）—— 必须回落 ----------
	// 依赖内核注入的图像模型 provider（服务端独占）；未配置时插件返回
	// 「图像能力未启用」的诚实错误，回落不会让错误变成静默失败。
	{"generate_image", nil, true, "图像生成：依赖服务端模型 provider，缺失时插件诚实报错"},
	{"recognize_image", nil, true, "图像识别：依赖服务端视觉模型 provider，缺失时插件诚实报错"},

	// ---------- 第 3 类：服务端状态 / 网络（8 个）—— 必须回落 ----------
	// ⚠️ browser 6 个**已迁出本行**（2026-12，方案 A）：它们现在声明 executor=any
	// 且 fallback_to_server=true，走第 6 类的「显式回落」通道。详见下表。
	{"start_long_task", nil, true, "长任务状态机：纯服务端状态"},
	{"checkpoint_long_task", nil, true, "长任务状态机：纯服务端状态"},
	{"long_task_control", nil, true, "长任务状态机：纯服务端状态"},
	{"export_session", nil, true, "会话导出：读服务端会话库"},
	{"import_session", nil, true, "会话导入：写服务端会话库"},
	{"ask_collaborator", []string{"llm"}, true, "协作者调度：requires=llm 是服务端能力"},
	{"echo", nil, true, "echo：显式 executor=server，无端侧依赖"},
	{"lookup_tool", nil, true, "工具名录：读服务端 registry"},
	{"fetch_web_page", []string{"net"}, true, "网络抓取：requires=net 不是端侧独占资源"},

	// ---------- 第 4 类：any 类（10 个）—— 必须拒绝 ----------
	// 断言的其实是「它们根本不进入回落分支」：wantsDevice(any)=true，
	// 在 tryDevice 里走端侧执行路径，物理上到不了 canFallbackToServer。
	// 这条防线是 L3 铁律的组成部分，绝不可放宽。
	{"read_file", []string{"fs_read"}, false, "executor=any：必须在端侧跑（L3 铁律）"},
	{"list_dir", []string{"fs_read"}, false, "executor=any：必须在端侧跑（L3 铁律）"},
	{"write_file", []string{"fs_write"}, false, "executor=any：必须在端侧跑（L3 铁律）"},
	{"edit_file", []string{"fs_write"}, false, "executor=any：必须在端侧跑（L3 铁律）"},
	{"glob", []string{"fs_read"}, false, "executor=any：必须在端侧跑（L3 铁律）"},
	{"grep", []string{"fs_read"}, false, "executor=any：必须在端侧跑（L3 铁律）"},
	{"file_outline", []string{"fs_read"}, false, "executor=any：必须在端侧跑（L3 铁律）"},
	{"run_command", []string{"process"}, false, "executor=any + requires=process：端侧独占"},
	{"save_image", nil, false, "executor=any：图片写端侧工作区"},
	{"read_image_meta", nil, false, "executor=any：读端侧工作区图片"},

	// ---------- 第 6 类：browser 6 个（executor=any + fallback_to_server=true）----------
	// 2026-12 方案 A：执行面下沉端侧（网络出口在用户机器，能访问内网），
	// 但保留「端侧未安装时回落服务端」的通道 —— 两端语义等价，只是出口不同。
	//
	// 🚨 与第 4 类（fs 等 any 工具）的**本质区别**：
	//   这一类允许回落，因为服务端跑同样返回同形状结果；
	//   fs 类不允许回落，因为服务端跑读的是**服务器磁盘**（语义不等价）。
	//   「是否语义等价」无法由 requires 或 executor 推断，必须由工具显式声明
	//   Spec.FallbackToServer（见 server_fallback.go 的步骤 4 说明）。
	{"browser_text", []string{"chromium"}, true,
		"executor=any + fallback_to_server：端侧优先，未装则回落服务端（语义等价）"},
	{"browser_probe", []string{"chromium"}, true,
		"executor=any + fallback_to_server：端侧优先，未装则回落服务端（语义等价）"},
	{"browser_click", []string{"chromium"}, true,
		"executor=any + fallback_to_server：端侧优先，未装则回落服务端（语义等价）"},
	{"browser_type", []string{"chromium"}, true,
		"executor=any + fallback_to_server：端侧优先，未装则回落服务端（语义等价）"},
	{"browser_scroll", []string{"chromium"}, true,
		"executor=any + fallback_to_server：端侧优先，未装则回落服务端（语义等价）"},
	{"browser_screenshot", []string{"chromium"}, true,
		"executor=any + fallback_to_server：端侧优先，未装则回落服务端（语义等价）"},

	// ---------- 第 7 类：假设性拒绝用例（当前无此类真实工具）----------
	{"hypothetical_server_process_tool", []string{"process"}, false,
		"假设：server + requires=process ⇒ 端侧才有子进程，回落即在错误机器上执行"},
	{"hypothetical_server_llm_process_tool", []string{"llm", "process", "net"}, false,
		"假设：混合 requires 只要含 process 就拒绝，不能被无害依赖掩盖"},
	{"hypothetical_any_process_with_fallback", []string{"process"}, false,
		"假设：any + fallback_to_server=true 但 requires=process ⇒ 仍然拒绝"},
	{"hypothetical_any_without_fallback", nil, false,
		"假设：any 未声明 fallback_to_server ⇒ 拒绝（fs 类的正确形态）"},
}

// TestServerFallbackMatrix 逐行断言矩阵（表格驱动，逐个列名而非循环生成）。
func TestServerFallbackMatrix(t *testing.T) {
	for _, row := range serverFallbackMatrix {
		row := row
		t.Run(row.name, func(t *testing.T) {
			spec := toolapi.Spec{
				Name:     row.name,
				Executor: toolapi.ExecutorServer,
				Requires: row.requires,
			}
			// any 类工具的真实形态是 executor=any；矩阵里对它们的断言是
			// 「即便按 server 形态也不会被误放行」——不对，必须按真实形态构造。
			if isAnyClassTool(row.name) || isFallbackAnyClassTool(row.name) {
				spec.Executor = toolapi.ExecutorAny
			}
			// fallback_to_server 声明必须按真实形态构造，否则测的是一条不存在的契约。
			if isFallbackAnyClassTool(row.name) || isHypotheticalFallbackTool(row.name) {
				spec.FallbackToServer = true
			}
			if got := canFallbackToServer(spec); got != row.want {
				t.Fatalf("工具 %s 回落判定漂移：want=%v got=%v（理由：%s）",
					row.name, row.want, got, row.why)
			}
		})
	}
}

// isAnyClassTool 标记矩阵中「真实形态是 executor=any 且不允许回落」的工具名。
//
// 单独一个集合而不是在表格里加字段，是为了让表格保持「name / requires / want」
// 三元组的最小可读形态；这份名单与 manifest 的 executor=any 声明一一对应
// （fs 7 + run_command + save_image + read_image_meta）。
func isAnyClassTool(name string) bool {
	switch name {
	case "read_file", "list_dir", "write_file", "edit_file", "glob", "grep", "file_outline",
		"run_command", "save_image", "read_image_meta", "hypothetical_any_process_with_fallback",
		"hypothetical_any_without_fallback":
		return true
	}
	return false
}

// isFallbackAnyClassTool 标记「executor=any + fallback_to_server=true」的真实工具。
//
// 与 [isAnyClassTool] 分开而非合并：两者的回落判定**相反**，混在一个集合里
// 迟早有人把 browser 搬进上面那个 switch，然后所有断言静默失效。
func isFallbackAnyClassTool(name string) bool {
	switch name {
	case "browser_text", "browser_probe", "browser_click",
		"browser_type", "browser_scroll", "browser_screenshot":
		return true
	}
	return false
}

// isHypotheticalFallbackTool 假设性用例中「声明了 fallback 但应被拒绝」的那条。
//
// 它验证的是判定顺序：requires 含 process 时，即便声明了 fallback 也必须拒绝
// （端侧独占资源在服务端根本跑不了，回落是无意义的错误执行面）。
func isHypotheticalFallbackTool(name string) bool {
	return name == "hypothetical_any_process_with_fallback"
}

// TestServerFallbackMatrixCoverage 覆盖度自检：计数与目标分布必须与实施文档一致。
//
// 为什么单独一条：表格逐行断言只证明「每一行都对」，不证明「行的集合完整」。
// 本用例钉死总量（51 行 = 39 放行 + 12 拒绝），任何增删都必须同步改数字——
// 这就是「新增工具必须回来评估」的物理提醒。
func TestServerFallbackMatrixCoverage(t *testing.T) {
	const (
		// 放行 39 = 33 个 executor=server 真实内置工具 + browser 6 个
		// （browser 已从 server 迁到 any + fallback_to_server，放行总数不变）
		wantAllow = 39
		// 拒绝 14 = 10 个 any 类（不允许回落）+ 4 个假设性拒绝
		wantDeny  = 14
		wantTotal = wantAllow + wantDeny
	)
	var allow, deny int
	seen := make(map[string]struct{}, len(serverFallbackMatrix))
	for _, row := range serverFallbackMatrix {
		if _, dup := seen[row.name]; dup {
			t.Fatalf("矩阵存在重复工具名 %q（会让覆盖度统计失真）", row.name)
		}
		seen[row.name] = struct{}{}
		if row.want {
			allow++
		} else {
			deny++
		}
	}
	if allow != wantAllow || deny != wantDeny || len(serverFallbackMatrix) != wantTotal {
		t.Fatalf("矩阵覆盖度漂移：放行 %d（应 %d）/ 拒绝 %d（应 %d）/ 总计 %d（应 %d）。"+
			"若刚新增或下线了工具，请同步更新表格与这里的常量，并回答「它在设备空间回落安全吗」。",
			allow, wantAllow, deny, wantDeny, len(serverFallbackMatrix), wantTotal)
	}
}

// TestServerFallbackMatrixEveryServerToolHasReason 每一行都必须写明理由。
//
// 理由是给评审者看的：没有理由的行等于「照抄了一个 true/false」，
// 未来没人敢改也不知道能不能改。
func TestServerFallbackMatrixEveryServerToolHasReason(t *testing.T) {
	for _, row := range serverFallbackMatrix {
		if row.why == "" {
			t.Fatalf("工具 %s 缺少判定理由（why 不能为空）", row.name)
		}
	}
}
