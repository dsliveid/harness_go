package fs

import (
	"testing"

	"harness-go/pkg/toolapi"
)

// TestManifestAllToolsAreExecutorAny 钉死「执行面归属」契约（L4，2026-12）。
//
// 背景缺陷：Spec.Executor 的零值恰好是 ExecutorServer，因此**未声明 executor 的工具
// 会默认留在服务端执行**。而 internal/tools/device_runner.go 的 wantsDevice 只把
// Executor ∈ {device, any} 的工具派发到端侧 —— 于是用户在桌面端工作空间里让 Agent
// 探查项目时，read_file/glob 等实际读的是**服务端 CWD**，属最危险的执行面失真。
//
// 本文件的 fs 插件全部工具都直接触达用户工作区文件系统，因此必须恒为 ExecutorAny：
// 既要能在服务端内置空间本地执行，也要能派发到桌面端 Runner。
//
// 防回归价值：后续新增 fs 工具若忘记声明 executor，会立刻变红。
func TestManifestAllToolsAreExecutorAny(t *testing.T) {
	tools := Manifest().Tools
	if len(tools) == 0 {
		t.Fatal("fs manifest 未声明任何工具")
	}
	for _, spec := range tools {
		if spec.Executor != toolapi.ExecutorAny {
			t.Errorf("fs 工具 %s 的 executor 应为 %q（触达用户文件系统，须可派发端侧），实际 %q",
				spec.Name, toolapi.ExecutorAny, spec.Executor)
		}
		// Normalized 不得把 any 抹成 server（防止后续重构误改默认值语义）。
		if got := spec.Normalized().Executor; got != toolapi.ExecutorAny {
			t.Errorf("fs 工具 %s 归一化后 executor 漂移为 %q", spec.Name, got)
		}
	}
}

// TestManifestCoversAllFileTools 钉死「fs 工具清单」——防止清单被悄悄删减后
// 上面的 any 断言因空集合而空转通过。
func TestManifestCoversAllFileTools(t *testing.T) {
	want := []string{
		"read_file", "list_dir", "write_file", "edit_file",
		"glob", "grep", "file_outline",
	}
	got := make(map[string]bool, len(Manifest().Tools))
	for _, spec := range Manifest().Tools {
		got[spec.Name] = true
	}
	for _, n := range want {
		if !got[n] {
			t.Errorf("fs manifest 缺少工具 %s", n)
		}
	}
}
