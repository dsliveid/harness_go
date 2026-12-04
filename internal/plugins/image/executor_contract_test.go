package image

import (
	"testing"

	"harness-go/pkg/toolapi"
)

// TestImageFSToolsExecutorAny 钉死「触达工作区文件系统的图片工具必须可派发端侧」（L4，2026-12）。
//
// save_image / read_image_meta 直接经 Host.Workspace() 读写用户工作区磁盘：
// 用户在桌面端工作空间里贴图或看图片元信息时，这些 IO 必须发生在**用户那台机器**上。
//
// generate_image / recognize_image 的上游是内核注入的图像模型 provider（服务端能力），
// 因此刻意保持 ExecutorServer（零值）——它们只有在服务端才能拿到 provider。
// 本用例同时把这两类边界钉死，防止后续「一律改成 any」的粗暴改动。
func TestImageFSToolsExecutorAny(t *testing.T) {
	wantAny := map[string]bool{"save_image": true, "read_image_meta": true}
	wantServer := map[string]bool{"generate_image": true, "recognize_image": true}

	seen := map[string]bool{}
	for _, spec := range Manifest().Tools {
		seen[spec.Name] = true
		switch {
		case wantAny[spec.Name]:
			if spec.Executor != toolapi.ExecutorAny {
				t.Errorf("%s 的 executor 应为 %q（触达工作区文件系统），实际 %q",
					spec.Name, toolapi.ExecutorAny, spec.Executor)
			}
		case wantServer[spec.Name]:
			if spec.Executor != toolapi.ExecutorServer && spec.Executor != "" {
				t.Errorf("%s 的 executor 应保持服务端（零值），实际 %q", spec.Name, spec.Executor)
			}
		default:
			t.Errorf("image manifest 出现未预期工具 %s", spec.Name)
		}
	}
	for n := range wantAny {
		if !seen[n] {
			t.Errorf("image manifest 缺少工具 %s", n)
		}
	}
	for n := range wantServer {
		if !seen[n] {
			t.Errorf("image manifest 缺少工具 %s", n)
		}
	}
}
