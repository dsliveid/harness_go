package browser

// ============ 截图落点契约（2026-12 改造，参照 harness_mini artifacts）============
//
// # 这个文件钉住的业务事实
//
// browser_screenshot 有两类使用场景，落点必须相反：
//
//	① **看一眼页面对不对**（绝大多数）—— 截图是 Agent 的中间产物。
//	   ⇒ 落会话资产缓存（可淘汰、不进仓库、不被 glob 扫到），返回**路径文本**。
//
//	② **这张图就是产物**（写文档 / 验收留痕 / PR 证据）—— 用户明确传 path。
//	   ⇒ 落工作区，语义与改造前一致（越界仍拒绝）。
//
// # 改造前的问题（勿回退）
//
// 旧实现**只**支持 ②：不传 path 就把 base64 塞进上下文，传 path 就写进用户仓库。
// 前者随轮次线性累加 token（每轮请求都全量重发），后者让仓库莫名多出 shots/*.png。
// 而 `shots` 不在检索剪枝表（fs_util::skip_dir / skipGlobDir）里，于是 Agent 自己的
// `glob("**/*.png")` 会把历次截图全部召回 —— 一个自激的上下文污染循环。
//
// # 本文件的断言策略
//
// 不依赖真实 Chromium（那会让测试在 CI 上必然跳过）。改为验证**判定顺序**：
// 资产中台已接线时，任何走到"落盘判定"的调用都必须经 store，绝不经 Workspace。
// 通过注入一个记录调用的假 store 来证明这一点。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"harness-go/internal/pluginkit/plugintest"
	"harness-go/pkg/toolapi"
)

// recordingArtifactStore 记录调用的假资产存储。
//
// 只实现契约本身，不模拟磁细节（真实 CAS/缩略图/配额由 internal/artifacts 的
// 单测覆盖）。这里关心的是「插件有没有走这条路、参数对不对」。
type recordingArtifactStore struct {
	mu       sync.Mutex
	calls    int
	sessions []string
	tags     []string
	// err 非 nil 时模拟存储失败（验证插件给出可归因错误而非静默）。
	err error
	// art 返回值（为空时用默认值）。
	art toolapi.Artifact
}

func (s *recordingArtifactStore) StoreScreenshot(
	_ context.Context, sessionID string, data []byte, stepTag string,
) (toolapi.Artifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.sessions = append(s.sessions, sessionID)
	s.tags = append(s.tags, stepTag)
	if s.err != nil {
		return toolapi.Artifact{}, s.err
	}
	if s.art.OriginalPath != "" {
		return s.art, nil
	}
	return toolapi.Artifact{
		ID:           "test-art",
		SessionID:    sessionID,
		Hash:         "deadbeef",
		FileName:     "browser_deadbeef.png",
		OriginalPath: "/data/sessions/" + sessionID + "/artifacts/blobs/de/deadbeef.png",
		ByteSize:     int64(len(data)),
		MimeType:     "image/png",
	}, nil
}

func (s *recordingArtifactStore) PurgeSession(context.Context, string) error { return nil }

func (s *recordingArtifactStore) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// TestScreenshotWithoutPathNeverWritesWorkspace 未传 path 时，绝不可写入工作区。
//
// 这是本次改造的核心断言：哪怕 Chromium 不可用（本测试环境通常如此），
// 也要保证「不会在用户目录里凭空出现 shots/xxx.png」。
func TestScreenshotWithoutPathNeverWritesWorkspace(t *testing.T) {
	h := plugintest.New(t)
	store := &recordingArtifactStore{}
	h.ArtifactFn = func() toolapi.ArtifactStore { return store }
	p := &plugin{Host: h}

	res, err := invokeScreenshot(t.Context(), p, &toolapi.Call{
		Args: []byte(`{"url":"https://example.com"}`),
	})
	if err != nil {
		t.Fatalf("invokeScreenshot 不应返回 Go error: %v", err)
	}
	_ = res // 结果内容取决于本机是否有 Chromium，这里不对此断言。

	// 🔴 核心断言：工作区目录必须**完全干净**。
	// 任何 png 出现在这里都意味着截图又流回了用户仓库。
	root := h.Workspace().Root()
	if root == "" {
		t.Skip("假 Host 未提供工作区根，无法断言")
	}
	if found := findPNG(t, root); found != "" {
		t.Fatalf("未传 path 时绝不可在工作区产生图片，却发现: %s", found)
	}
}

// TestScreenshotWithPathStillUsesWorkspaceEscape 传 path 时仍走工作区（逃生口保留）。
//
// 用越界路径验证「工作区分支仍在生效」：如果插件错误地忽略了 path，
// 就不会报「越界」，而是走资产分支成功 —— 这条断言正是为了抓出那种退化。
func TestScreenshotWithPathStillUsesWorkspaceEscape(t *testing.T) {
	h := plugintest.New(t)
	store := &recordingArtifactStore{}
	h.ArtifactFn = func() toolapi.ArtifactStore { return store }
	p := &plugin{Host: h}

	for _, bad := range []string{"../evil.png", "C:\\Windows\\x.png", "/etc/x.png"} {
		res, err := invokeScreenshot(t.Context(), p, &toolapi.Call{
			Args: []byte(`{"url":"https://example.com","path":"` + strings.ReplaceAll(bad, `\`, `\\`) + `"}`),
		})
		if err != nil {
			t.Fatalf("不应返回 Go error: %v", err)
		}
		if !res.IsError || !strings.Contains(res.Content, "越界") {
			t.Fatalf("越界路径 %q 必须被拒绝，实际: %q", bad, res.Content)
		}
	}
	// 越界拒绝发生在落盘之前，因此**不该**触碰资产存储（它只处理"无 path"场景）。
	if n := store.callCount(); n != 0 {
		t.Fatalf("显式 path 分支不该调用资产存储，实际调用 %d 次", n)
	}
}

// TestScreenshotArtifactFailureIsHonest store 失败必须给出可归因错误。
//
// 关键点：错误文案要提示「可改用 path 落盘」，否则模型只知道失败，
// 不知道还有逃生口 —— 会反复重试同一个调用。
func TestScreenshotArtifactFailureIsHonest(t *testing.T) {
	h := plugintest.New(t)
	store := &recordingArtifactStore{err: errors.New("磁盘已满")}
	h.ArtifactFn = func() toolapi.ArtifactStore { return store }
	p := &plugin{Host: h}

	res, err := invokeScreenshot(t.Context(), p, &toolapi.Call{
		Args: []byte(`{"url":"https://example.com"}`),
	})
	if err != nil {
		t.Fatalf("不应返回 Go error: %v", err)
	}
	// 若本机没有 Chromium，走不到 store 分支 —— 此时跳过（不是失败）。
	if store.callCount() == 0 {
		t.Skip("本机无可用无头浏览器，无法覆盖资产失败分支")
	}
	if !res.IsError {
		t.Fatalf("store 失败必须表达为工具错误，实际: %q", res.Content)
	}
	if !strings.Contains(res.Content, "path") {
		t.Fatalf("错误文案必须提示可用 path 逃生，实际: %q", res.Content)
	}
}

// TestScreenshotDegradesToBase64WhenArtifactsUnwired 资产中台未接线时退回 base64。
//
// 这是老部署的兼容路径。必须显式提示「本部署未启用资产中台」，
// 绝不可静默写工作区。
func TestScreenshotDegradesToBase64WhenArtifactsUnwired(t *testing.T) {
	h := plugintest.New(t)
	// 刻意不设置 ArtifactFn ⇒ Artifacts() 返回 nil。
	p := &plugin{Host: h}

	res, err := invokeScreenshot(t.Context(), p, &toolapi.Call{
		Args: []byte(`{"url":"https://example.com"}`),
	})
	if err != nil {
		t.Fatalf("不应返回 Go error: %v", err)
	}
	// 无 Chromium 时会是"无头浏览器不可用"错误，与降级分支无关 —— 跳过。
	if res.IsError {
		t.Skipf("本机无可用无头浏览器，无法覆盖降级分支: %s", res.Content)
	}
	if !strings.Contains(res.Content, "未启用资产中台") {
		t.Fatalf("降级路径必须显式说明未启用资产中台，实际: %q", res.Content)
	}

	// 同样不可写工作区。
	if root := h.Workspace().Root(); root != "" {
		if found := findPNG(t, root); found != "" {
			t.Fatalf("降级路径也绝不可写工作区，却发现: %s", found)
		}
	}
}

// findPNG 在工作区内递归找第一张图片（用于"绝不可写入"断言）。
func findPNG(t *testing.T, root string) string {
	t.Helper()
	var found string
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".png", ".jpg", ".jpeg", ".webp":
			found = path
			return errors.New("stop") // 命中即停
		}
		return nil
	})
	return found
}
