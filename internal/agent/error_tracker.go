package agent

// 工具级「连续失败 / 重复调用」追踪与自纠提示。
//
// # 为什么必须有这一层（2026-11 事故取证）
//
// 事故会话 9ee34e00（「分析项目为什么启动变慢」）的 tool_events 时间线：
//
//	11:12:44 run_command go build  → 失败，耗时 85s（需下载依赖）
//	11:17:08 run_command go build  → 失败，耗时 88s（同一命令，参数几乎相同）
//	11:18:08 run_command go run    → 失败，耗时 98s（同上）
//	11:20:09 run_command go build  → 成功，耗时 12s
//
// 三次同类失败共烧掉 271 秒，占整轮 13.7 分钟的三分之一。模型没有被任何机制
// 告知「你已经失败过两次、且参数几乎一模一样」，只能靠运气在第四次撞对。
//
// 老版本 harness_mini（src-tauri/src/agent.rs:35 ToolErrorTracker）对此有完整实现：
//   - 同一工具连续失败计数，超限（max_retry_limit=2）后注入中文自纠提示；
//   - 提示明确写「严禁不作分析直接重复调用相同参数！」；
//   - 并按工具名给出**具体**建议（edit_file → 先 read_file 复核原文；
//     run_command → 阅读 stderr、检查 Windows PowerShell 语法兼容性）。
//
// 本文件把它移植到 Go 侧，并额外补上「参数完全重复」的拦截（老版本只统计失败，
// 不检测重复调用；而重复调用在成功路径上同样是纯浪费）。
//
// # 作用域
//
// 追踪器必须**按 Run 隔离**（每次 loop 一个实例），不能放 Engine 字段：
// Engine 是全进程单例、8 路并发共享，共享追踪器会把 A 会话的失败算到 B 会话头上
// （与 maxCompactionsPerRun 必须放 loop 局部是同一个理由，见 engine.go:94 注释）。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"harness-go/internal/model"
)

// maxConsecutiveToolFailures 同一工具允许的连续失败次数上限。
//
// 取 2 与老版本一致：第一次失败允许重试（可能是偶发），第二次仍失败就必须
// 明确告知模型「换个策略」，第三次开始直接拦下。
const maxConsecutiveToolFailures = 2

// maxIdenticalCalls 同一 (工具名 + 归一化参数) 完全重复的调用次数上限。
//
// 重复调用**即便成功**也是纯浪费（结果已在上下文里）。给 2 而不是 1：
// 允许「同参数重跑一次以确认非偶发」这一合法用法，第三次必须拦。
const maxIdenticalCalls = 2

// maxConsecutiveRootCauseFailures 同一**根因**（错误码前缀）允许的连续失败次数上限（跨工具累计）。
//
// # 为什么必须有这一维度（2026-12 事故会话 d9763577）
//
// failures[name] 是按**工具名**计数的。事故里 `todo` / `create_plan` / `write_file`
// 各失败 1 次（错误码全是 `fs.path_not_found`），单工具计数都没到 2，
// 于是模型靠"换一个工具名重试同一个操作"绕过了全部守护，连续烧了 7 次失败。
// 根因只有一个：`.harness` 目录不存在。按工具名计数看不见这一点。
//
// # 为什么取 2（与 maxConsecutiveToolFailures 同量级）
//
// 与既有常量的心算模型保持一致：第一次失败允许是偶发（可能是竞态/网络抖动），
// 第二个**不同工具**报同一个错误码时，就基本排除了"某个工具本身的偶发问题"，
// 只能是同一个环境/前置条件缺陷。取 3 会让事故里那 3 次失败白白浪费掉前两次提示；
// 取 1 则把正常的首败也当成根因确认，容易误报。
const maxConsecutiveRootCauseFailures = 2

// toolErrorTracker 单 Run 内的工具调用健康度追踪器。
type toolErrorTracker struct {
	// failures 工具名 → 连续失败次数（成功即清零）。
	failures map[string]int
	// rootCauses 根因（错误码前缀）→ 连续失败次数，**跨工具累计**（成功即清零）。
	//
	// 与 failures 并存而不是取代它：两者回答不同问题 ——
	// failures 答"这个工具是不是坏了"，rootCauses 答"环境是不是坏了"。
	rootCauses map[string]int
	// rootCauseTools 根因 → 触发过该根因的工具名（按发生顺序，用于提示语中点名）。
	rootCauseTools map[string][]string
	// calls 调用指纹（工具名+归一化参数哈希）→ 累计调用次数。
	calls map[string]int
	// count 本 Run 累计调用次数（仅用于提示语中的「第 N 次」）。
	count int
}

func newToolErrorTracker() *toolErrorTracker {
	return &toolErrorTracker{
		failures:       make(map[string]int),
		rootCauses:     make(map[string]int),
		rootCauseTools: make(map[string][]string),
		calls:          make(map[string]int),
	}
}

// fingerprint 生成调用指纹：工具名 + **规范化**参数。
//
// 归一化分两层：
//  1. 合法性（复用 normalizeArgs：非法 JSON 先包成字符串，连这都失败退化 {}）；
//  2. 形状（unmarshal → marshal）：消除缩进/空格/键序差异。
//
// 否则模型只要改一个空格就能绕过重复检测 —— 那在语义上是同一个调用。
func fingerprint(name string, args []byte) string {
	norm := normalizeArgs(args)
	var v any
	if err := json.Unmarshal(norm, &v); err == nil {
		if b, mErr := json.Marshal(v); mErr == nil {
			norm = b
		}
	}
	h := sha256.Sum256([]byte(name + "\x00" + string(norm)))
	return hex.EncodeToString(h[:8])
}

// allow 判断本次调用是否放行；拒绝时返回给模型的提示文案。
//
// 返回 (allowed, notice)。notice 非空时**必须**作为该次工具结果回灌模型，
// 让模型知道"为什么被拦"，而不是收到一个无法解释的空结果。
func (t *toolErrorTracker) allow(name string, args []byte) (bool, string) {
	t.count++
	key := fingerprint(name, args)
	t.calls[key]++

	if t.calls[key] > maxIdenticalCalls {
		return false, toolDuplicateNotice(name, t.calls[key])
	}
	// 连续失败已在「超限」态：不允许继续用同一工具盲试（换工具或换参数才放行）。
	if n := t.failures[name]; n > maxConsecutiveToolFailures {
		return true, toolFailureWarning(name, n)
	}
	return true, ""
}

// recordSuccess 记录成功（清零该工具的失败计数与全部根因计数）。
//
// 根因桶一并清零：成功说明当前环境前置条件已满足，旧的根因连续链到此中断，
// 否则一个早就修好的问题会在很久之后仍触发聚合告警。
func (t *toolErrorTracker) recordSuccess(name string) {
	delete(t.failures, name)
	if len(t.rootCauses) > 0 {
		t.rootCauses = make(map[string]int)
	}
	if len(t.rootCauseTools) > 0 {
		t.rootCauseTools = make(map[string][]string)
	}
}

// recordFailure 记录失败并返回 (是否已超限, 连续失败次数)。
//
// 🚨 语义保持不变（按工具名计数）——既有单测与 toolReflexionAdvice 分支依赖它。
func (t *toolErrorTracker) recordFailure(name string) (bool, int) {
	t.failures[name]++
	n := t.failures[name]
	return n > maxConsecutiveToolFailures, n
}

// recordRootCause 记录一次失败的**根因**（错误码前缀），跨工具累计。
//
// 返回 (是否达阈值, 根因前缀, 该根因连续失败次数)。根因无法提取时返回
// (false, "", 0) 并且**不动**任何桶 —— 未知失败绝不能硬塞进某个桶制造假聚合。
//
// 「连续」的严格定义：中间出现**不同根因**时，其它根因的链即中断（清零）。
// 否则 A、B、A 三次失败会被当成 A 连续 3 次，属于误报。
func (t *toolErrorTracker) recordRootCause(name, content string) (bool, string, int) {
	prefix := rootCausePrefix(content)
	if prefix == "" {
		return false, "", 0
	}
	for k := range t.rootCauses {
		if k != prefix {
			delete(t.rootCauses, k)
			delete(t.rootCauseTools, k)
		}
	}
	t.rootCauses[prefix]++
	n := t.rootCauses[prefix]
	if t.rootCauseTools == nil {
		t.rootCauseTools = make(map[string][]string)
	}
	t.rootCauseTools[prefix] = append(t.rootCauseTools[prefix], name)
	return n >= maxConsecutiveRootCauseFailures, prefix, n
}

// toolRootCauseWarning 同根因多次失败（跨工具）的聚合自纠提示。
//
// 事故会话 d9763577 的形态：模型用 todo / create_plan / write_file 分别试同一个目录写，
// 每次都是 fs.path_not_found，单工具计数永远到不了阈值 —— 提示必须点明
// 「失败的是同一个根因，换工具名不解决问题」。
func toolRootCauseWarning(prefix string, n int, toolNames []string) string {
	toolsDesc := ""
	if len(toolNames) > 0 {
		toolsDesc = "（涉及工具：" + strings.Join(toolNames, "、") + "）"
	}
	return "\n\n【⚠️ 根因聚合告警：同一根因已连续失败 " + itoa(n) + " 次】\n" +
		"错误码：`" + prefix + "`" + toolsDesc + "\n" +
		"【关键判断】这不是某个工具「坏了」，而是**同一个环境/前置条件缺陷**：" +
		"换工具名重试同一个操作不会成功。\n" +
		"【该换的策略】:\n" +
		"1. 先解决根因（如目录/文件不存在 → 先创建或改用已存在的路径；权限被拒 → 检查允许范围）；或\n" +
		"2. 换**做法**而不是换工具名（例：从「写入新路径」改为「改已有文件」）；或\n" +
		"3. 如实向用户说明该前置条件缺失，请其确认后再继续。\n" +
		"严禁继续用不同工具名重复同一动作！"
}

// toolReflexionAdvice 按工具名给出**具体**自纠建议（照搬老版本的分支口径）。
//
// 泛泛的「请检查参数」对模型几乎无引导作用 —— 老版本的实测经验是：
// 给出该工具最常见的失败原因，模型当轮就能改对。
func toolReflexionAdvice(name string) string {
	switch name {
	case "edit_file":
		return "目标文本未匹配到。请务必先调用 `read_file` 重新读取该文件相关代码行，" +
			"获取准确的缩进、换行与上下文后再发起编辑。"
	case "read_file", "glob", "list_dir":
		return "文件或路径不存在。请检查路径拼写，或先用 `glob` 搜索工作区以确认真实相对路径。"
	case "run_command", "run_skill":
		return "命令执行报错。请仔细阅读错误流（stderr），检查命令参数、依赖是否已下载，" +
			"以及是否混用了不兼容的 shell 语法（cmd / PowerShell）。"
	case "todo", "update_plan":
		return "参数不符合契约。请先调用 `lookup_tool` 取到完整参数规范再调用，不要猜参数名。"
	default:
		return "请检查工具参数是否符合规范，修正后重新尝试。"
	}
}

// toolFailureWarning 连续失败超限的警告文案（不阻断，但强引导换策略）。
func toolFailureWarning(name string, n int) string {
	return "\n\n【⚠️ 工具调用错误自纠提示（已连续失败 " + itoa(n) + " 次）】\n" +
		"工具 `" + name + "` 反复失败。\n" +
		"【自纠建议】: " + toolReflexionAdvice(name) + "\n" +
		"请根据上述原因，自主分析并**改变策略**（换工具 / 换参数 / 先勘察再重试）；" +
		"严禁不作分析直接重复调用相同参数！"
}

// toolDuplicateNotice 完全重复调用的拦截文案（不执行，直接回灌）。
func toolDuplicateNotice(name string, n int) string {
	return "【调用已被拦截】工具 `" + name + "` 使用**完全相同的参数**已调用 " + itoa(n) + " 次。\n" +
		"重复调用不会产生新信息（结果已在上文中）。请改为：\n" +
		"1. 从已有结果中读取结论；或\n" +
		"2. 改变参数范围（更精确的路径 / 条件 / 命令）后再试；或\n" +
		"3. 换用其它工具达成同一目标。\n" +
		"【自纠建议】: " + toolReflexionAdvice(name)
}

// itoa 整数字面量转字符串（提示文案拼接用）。
func itoa(n int) string { return strconv.Itoa(n) }

// toolFailurePrefixes 失败文案前缀表 —— **全仓唯一一份**失败判据来源。
//
// 为什么集中在一处：isToolFailure（判定是否失败）与 rootCausePrefix（归并根因）
// 必须用同一张表。两张表并存必然漂移：新增一个错误码只加了一边，另一边静默失效
// （2026-12 端侧裸错误码就是这样漏掉的，见下方注释）。
var toolFailurePrefixes = []string{
	"工具执行失败:",
	"工具事件落库失败:",
	"审批登记失败:",
	"审批状态迁移失败:",
	"审批后状态回迁失败:",
	"denied:",
	// 端侧错误码前缀（2026-12 补齐）。
	//
	// 为什么必须有：端侧执行完但 status != ok 时，引擎曾把**裸错误码**直接回灌
	// （`timeout: 执行超时`、`fs.path_denied: ...`），前缀表全部 miss → 失败计数
	// 被清零、自纠提示与重复调用闸门对端侧失败**完全失效**（实测事故：glob 因盘符
	// 根全树遍历连续两次 20s 超时，模型毫无外部信号阻止它第三次重试）。
	// 引擎侧现已统一补「工具执行失败: 」前缀（engine.go execTool），但历史数据与
	// 未来新增的裸错误码路径仍需兜底，故两层同时保留。
	"fs.path_denied:",
	"fs.path_not_found:",
	"fs.host_offline:",
	"fs.host_timeout:",
	"fs.host_unsupported:",
	"timeout:",
	"device_tool_not_installed",
	"device_unavailable",
	"device_offline",
	"device_timeout",
	"device_send_failed",
	"device_bad_result",
}

// engineInternalPrefixes 引擎/审批层的通用失败前缀：不可作为「根因」归并。
//
// 理由：它们只说明"失败了"，不含任何根因信息（`工具执行失败: xxx` 后面的 xxx 才
// 是根因）。若把它们也当成根因桶，所有失败会被归并进同一个桶，
// 反而制造假聚合告警 —— 那比没有聚合更糟。
var engineInternalPrefixes = map[string]struct{}{
	"工具执行失败:":    {},
	"工具事件落库失败:":  {},
	"审批登记失败:":    {},
	"审批状态迁移失败:":  {},
	"审批后状态回迁失败:": {},
	"denied:":    {},
}

// rootCausePrefixes 可作为「根因」归并的错误码前缀。
//
// 🚨 必须**从 toolFailurePrefixes 派生**（过滤掉引擎内部通用前缀），
// 绝不新造第二份清单：新增端侧错误码时只改 toolFailurePrefixes 一处，
// 失败判定与根因聚合自动同步，不会漂移。
var rootCausePrefixes = func() []string {
	out := make([]string, 0, len(toolFailurePrefixes))
	for _, p := range toolFailurePrefixes {
		if _, skip := engineInternalPrefixes[p]; skip {
			continue
		}
		out = append(out, p)
	}
	return out
}()

// rootCausePrefix 从工具结果正文提取「根因前缀」（如 `fs.path_not_found`/`device_tool_not_installed`）。
//
// 返回 "" 表示无法归并根因（未知错误 / 纯引擎内部失败）——调用方必须保守处理：
// 不计入根因桶、不注入聚合告警，绝不把未知失败硬塞进某个桶。
//
// 为什么需要剥头部：引擎统一加的前缀会把裸错误码包起来
// （`工具执行失败: fs.path_not_found: 目录不存在`），藤壶不剥就永远匹配不到错误码。
func rootCausePrefix(content string) string {
	s := strings.TrimSpace(content)
	// 剥掉可能叠加的引擎通用前缀（理论上最多一层，保险起见循环）。
	for {
		stripped := false
		for p := range engineInternalPrefixes {
			if strings.HasPrefix(s, p) {
				s = strings.TrimSpace(strings.TrimPrefix(s, p))
				stripped = true
				break
			}
		}
		if !stripped {
			break
		}
	}
	for _, p := range rootCausePrefixes {
		if strings.HasPrefix(s, p) {
			return strings.TrimSuffix(p, ":")
		}
	}
	return ""
}

// isToolFailure 判断一条 tool 消息是否代表**执行失败**（用于失败计数）。
//
// 为什么按文案前缀判定而不是让 execTool 返回错误标志：
// model.Message 没有 is_error 列，而改动存储 schema 的代价远大于收益；
// 且这几种前缀本身就在 execTool 内唯一产生（见 execTool 的各个 return 点），
// 是一份稳定契约。若将来新增失败文案，**只需**加进 toolFailurePrefixes 一处。
func isToolFailure(m *model.Message) bool {
	if m == nil || m.Role != model.RoleTool {
		return false
	}
	for _, p := range toolFailurePrefixes {
		if strings.HasPrefix(m.Content, p) {
			return true
		}
	}
	return false
}
