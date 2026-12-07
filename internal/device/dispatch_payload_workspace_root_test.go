package device

import (
	"encoding/json"
	"strings"
	"testing"
)

// ============ v2 增量字段 workspace_root 的线格式兼容性（阶段 C，2026-12）============
//
// 为什么必须锁死这两条：
//   - 服务端与端侧（harness_desktop）是**独立发版**的。旧端侧不认识 workspace_root，
//     但 serde 默认忽略未知字段，所以「服务端多发」不致命；
//   - 反过来「服务端在没根时发一个空串」就会出现 workspace_root:"" —— 端侧若把空串
//     当路径去 canonicalize，会得到「相对路径式」的怪异结果（或 CWD），
//     属于把「没有根」伪装成「根是空路径」。omitempty 是这里唯一正确的开关。

// ① 没取到会话根 → JSON **不含** workspace_root 键（旧端侧可原样解析）。
func TestTaskDispatchPayloadOmitsEmptyWorkspaceRoot(t *testing.T) {
	p := TaskDispatchPayload{
		TaskID:      "te-1",
		RunID:       "run-1",
		ToolEventID: "te-1",
		ToolName:    "glob",
		Deadline:    1700000000000,
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("序列化载荷失败: %v", err)
	}
	if strings.Contains(string(raw), "workspace_root") {
		t.Fatalf("空 WorkspaceRoot 不得出现在 JSON 中（旧端侧兼容性），实际: %s", raw)
	}
}

// ② 有会话根 → 键存在且值原样出现（端侧据此作为默认扫描基准）。
func TestTaskDispatchPayloadCarriesWorkspaceRoot(t *testing.T) {
	const want = `D:\WorkSpace\Other\harness_go`
	p := TaskDispatchPayload{
		TaskID:        "te-2",
		RunID:         "run-2",
		ToolEventID:   "te-2",
		ToolName:      "grep",
		Deadline:      1700000000000,
		WorkspaceRoot: want,
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("序列化载荷失败: %v", err)
	}
	var back map[string]any
	if uErr := json.Unmarshal(raw, &back); uErr != nil {
		t.Fatalf("反序列化失败: %v", uErr)
	}
	got, ok := back["workspace_root"]
	if !ok {
		t.Fatalf("非空 WorkspaceRoot 必须出现在 JSON 中，实际: %s", raw)
	}
	if got != want {
		t.Fatalf("workspace_root 应原样透传 %q，得到 %v", want, got)
	}
}

// ③ 往返一致：解码回结构体后字段不丢（服务端自测与请求重放都依赖这一点）。
func TestTaskDispatchPayloadWorkspaceRootRoundTrip(t *testing.T) {
	const want = `/home/bob/proj`
	raw, err := json.Marshal(TaskDispatchPayload{TaskID: "te-3", WorkspaceRoot: want})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var out TaskDispatchPayload
	if uErr := json.Unmarshal(raw, &out); uErr != nil {
		t.Fatalf("反序列化失败: %v", uErr)
	}
	if out.WorkspaceRoot != want {
		t.Fatalf("往返后 workspace_root 应为 %q，得到 %q", want, out.WorkspaceRoot)
	}
}
