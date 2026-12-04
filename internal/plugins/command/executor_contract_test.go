package command

import (
	"testing"

	"harness-go/pkg/toolapi"
)

// TestRunCommandExecutorAny 钉死 run_command 的执行面归属（L4，2026-12）。
//
// run_command 在**工作区内**派生子进程，属于最典型的「必须在用户那台机器上执行」
// 的工具：用户在桌面端工作空间里要求 Agent 跑 `go test ./...`，若该工具停留在
// 服务端执行面，测的就是服务端目录里的代码（执行面失真 + 真实副作用落到错机器）。
//
// 因此必须声明 ExecutorAny：服务端内置空间本地执行 + 端侧 Runner 派发两者都要成立。
func TestRunCommandExecutorAny(t *testing.T) {
	var found bool
	for _, spec := range Manifest().Tools {
		if spec.Name != "run_command" {
			continue
		}
		found = true
		if spec.Executor != toolapi.ExecutorAny {
			t.Fatalf("run_command 的 executor 应为 %q，实际 %q", toolapi.ExecutorAny, spec.Executor)
		}
	}
	if !found {
		t.Fatal("command manifest 缺少 run_command")
	}
}
