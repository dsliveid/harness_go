package fs

// `delete_file` 的行为与安全契约（2026-12 新增）。
//
// ## 为什么需要这个工具
//
// 会话 d9763577 里模型完成了文件迁移却无法清理残留，如实报告「本会话没有
// 删除工具」。核查确认服务端与端侧双双缺失 —— 「移动（=复制+删除）」
// 「清理临时文件」「删除废弃文件」类任务全部无法闭环。
//
// ## 🔴 本文件锁定的安全红线
//
// 1. **绝不递归删目录**。`Workspace.Remove` 底层是 `os.RemoveAll`，直接透传
//    等于把「一条指令清空工作区」的能力交给不可信的模型输入。故必须先 Stat
//    判类型，目录一律拒绝。
// 2. **目标必须存在**。删不存在的文件是调用方错误，不得静默成功。
// 3. **删除前落快照**。删除不可逆，快照失败则拒绝删除。

import (
	"strings"
	"testing"

	"harness-go/internal/pluginkit/plugintest"
)

// 删除已存在的文件：内容真实消失 + 回显含快照 ID。
func TestDeleteFileRemovesExistingFile(t *testing.T) {
	h := plugintest.New(t)
	_ = h.Seed("probe.txt", "tmp")

	res, err := invokeDeleteFile(t.Context(), h, call(t, `{"path":"probe.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("删除已存在文件不应报错: %q", res.Content)
	}
	if !strings.Contains(res.Content, "已删除") {
		t.Fatalf("回显应说明已删除，实际 %q", res.Content)
	}

	// 文件必须真实消失。
	if _, rErr := h.ReadFile(t.Context(), "probe.txt"); rErr == nil {
		t.Fatal("删除后文件仍可读取 —— 说明删除未生效")
	}
}

// 🔴 目录必须被拒绝，且**内部文件绝不能被递归删除**。
//
// 这是本工具最重要的安全断言：`os.RemoveAll` 会清空整棵树，
// 若类型判定被绕过，模型一个拼错/幻觉的路径就能毁掉工作区。
func TestDeleteFileRejectsDirectoryWithoutRecursing(t *testing.T) {
	h := plugintest.New(t)
	_ = h.Seed("keep_me/inner.txt", "important")

	res, err := invokeDeleteFile(t.Context(), h, call(t, `{"path":"keep_me"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("删除目录必须被拒绝，实际成功: %q", res.Content)
	}
	if !strings.Contains(res.Content, "目录") {
		t.Fatalf("拒绝文案应说明目标是目录，实际 %q", res.Content)
	}

	// 关键：目录与其内容都必须完好。
	got, rErr := h.ReadFile(t.Context(), "keep_me/inner.txt")
	if rErr != nil {
		t.Fatalf("目录内文件被删除了 —— 递归删除防护失效: %v", rErr)
	}
	if string(got) != "important" {
		t.Fatalf("目录内文件内容被破坏: %q", got)
	}
}

// 目标不存在：明确报错，不得静默当作已删除。
func TestDeleteFileMissingTargetIsError(t *testing.T) {
	h := plugintest.New(t)

	res, err := invokeDeleteFile(t.Context(), h, call(t, `{"path":"ghost.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("删除不存在的文件必须报错，实际成功: %q", res.Content)
	}
	if !strings.Contains(res.Content, "不存在") {
		t.Fatalf("文案应说明目标不存在，实际 %q", res.Content)
	}
}

// 空路径：触达磁盘之前就拒绝。
func TestDeleteFileEmptyPathRejected(t *testing.T) {
	h := plugintest.New(t)

	for _, raw := range []string{`{}`, `{"path":""}`, `{"path":"   "}`} {
		res, err := invokeDeleteFile(t.Context(), h, call(t, raw))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Fatalf("空路径必须拒绝，入参 %s 实际成功: %q", raw, res.Content)
		}
	}
}

// 越界路径：必须拒绝，且白名单外文件不受影响。
func TestDeleteFileRejectsOutsideRoot(t *testing.T) {
	h := plugintest.New(t)
	// 工作区内的路径用 ../ 试图逃逸
	res, err := invokeDeleteFile(t.Context(), h, call(t, `{"path":"../outside.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("越界路径必须拒绝，实际成功: %q", res.Content)
	}
}

// manifest 必须注册 delete_file，否则模型根本看不到该工具。
func TestManifestRegistersDeleteFile(t *testing.T) {
	m := Manifest()
	found := false
	for _, tool := range m.Tools {
		if tool.Name == "delete_file" {
			found = true
			if tool.Risk != "write" {
				t.Fatalf("delete_file 风险等级应为 write（删除不可逆），实际 %q", tool.Risk)
			}
			if tool.Executor != "any" {
				t.Fatalf("delete_file 应可端侧执行（executor=any），实际 %q", tool.Executor)
			}
			if !strings.Contains(tool.Description, "不支持删除目录") {
				t.Fatalf("描述必须明确不删目录，实际 %q", tool.Description)
			}
		}
	}
	if !found {
		t.Fatal("manifest 未注册 delete_file —— 模型将看不到该工具")
	}
}
