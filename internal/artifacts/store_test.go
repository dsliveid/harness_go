package artifacts

// ============ 会话视觉资产中台的行为契约（2026-12，对齐 harness_mini）============
//
// 这里钉住的四件事，恰好是「为什么不能直接把截图丢进项目目录」的四个理由：
//
//	① 会话隔离：资产必须落在 <data>/sessions/<sid>/artifacts，**绝不**在工作区；
//	② CAS 去重：同内容只占一份磁盘，重复写入不改 mtime；
//	③ 缩略图：旁路生成，且**失败不得**导致截图失败；
//	④ 滚动配额：每会话最多 N 张，超出淘汰最早的（否则磁盘无限增长）。
//
// 任何一条退化都不会让用户立刻报错，但会以「仓库莫名多出 PNG」「磁盘涨满」
// 「Agent 的 glob 把截图全扫回来」等形式慢慢显现 —— 所以必须有测试。

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// makePNG 生成 w×h 的纯色 PNG（可指定颜色以产生不同字节内容）。
func makePNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("生成测试 PNG 失败: %v", err)
	}
	return buf.Bytes()
}

func newTestStore(t *testing.T, maxKeep int) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := New(Options{DataDir: dir, MaxKeep: maxKeep})
	if err != nil {
		t.Fatalf("创建资产存储失败: %v", err)
	}
	return s, dir
}

// TestStoreLandsInSessionArtifactsNotWorkspace 资产必须落在 data 目录，不在工作区。
func TestStoreLandsInSessionArtifactsNotWorkspace(t *testing.T) {
	s, dataDir := newTestStore(t, 20)
	pngBytes := makePNG(t, 800, 600, color.RGBA{255, 0, 0, 255})

	art, err := s.StoreScreenshot(context.Background(), "sess-1", pngBytes, "browser")
	if err != nil {
		t.Fatalf("存储截图失败: %v", err)
	}

	wantPrefix := filepath.Join(dataDir, "sessions", "sess-1", "artifacts")
	if !strings.HasPrefix(art.OriginalPath, wantPrefix) {
		t.Fatalf("资产路径必须在会话隔离域内：want 前缀 %q，实际 %q", wantPrefix, art.OriginalPath)
	}
	if _, statErr := os.Stat(art.OriginalPath); statErr != nil {
		t.Fatalf("原图文件必须真实存在: %v", statErr)
	}
	if art.MimeType != "image/png" {
		t.Fatalf("mime 应为 image/png，实际 %q", art.MimeType)
	}
	if art.ByteSize != int64(len(pngBytes)) {
		t.Fatalf("字节数不符：want %d，got %d", len(pngBytes), art.ByteSize)
	}
	if !strings.HasPrefix(art.FileName, "browser_") {
		t.Fatalf("展示名应带语义前缀 browser_，实际 %q", art.FileName)
	}
}

// TestStoreScreenshotCASDedup 同内容写两次：同 hash、同路径、第二次不改 mtime。
func TestStoreScreenshotCASDedup(t *testing.T) {
	s, _ := newTestStore(t, 20)
	pngBytes := makePNG(t, 640, 480, color.RGBA{0, 128, 255, 255})

	first, err := s.StoreScreenshot(context.Background(), "sess-cas", pngBytes, "browser")
	if err != nil {
		t.Fatalf("第一次存储失败: %v", err)
	}
	mtime1, statErr := os.Stat(first.OriginalPath)
	if statErr != nil {
		t.Fatalf("stat 原图失败: %v", statErr)
	}

	// 等待确保若发生写盘，mtime 会变化（部分文件系统时间戳精度较粗）。
	time.Sleep(15 * time.Millisecond)

	second, err := s.StoreScreenshot(context.Background(), "sess-cas", pngBytes, "browser")
	if err != nil {
		t.Fatalf("第二次存储失败: %v", err)
	}

	if first.Hash != second.Hash {
		t.Fatalf("同内容必须同 hash：%q vs %q", first.Hash, second.Hash)
	}
	if first.OriginalPath != second.OriginalPath {
		t.Fatalf("同内容必须同物理路径（CAS 去重）：%q vs %q", first.OriginalPath, second.OriginalPath)
	}
	mtime2, statErr := os.Stat(second.OriginalPath)
	if statErr != nil {
		t.Fatalf("二次 stat 原图失败: %v", statErr)
	}
	if !mtime1.ModTime().Equal(mtime2.ModTime()) {
		t.Fatalf("CAS 去重不应触碰磁盘：mtime 变了 %v → %v",
			mtime1.ModTime(), mtime2.ModTime())
	}
}

// TestStoreScreenshotGeneratesThumbnail 大图必须生成更小的缩略图。
func TestStoreScreenshotGeneratesThumbnail(t *testing.T) {
	s, _ := newTestStore(t, 20)
	pngBytes := makePNG(t, 1280, 720, color.RGBA{10, 20, 30, 255})

	art, err := s.StoreScreenshot(context.Background(), "sess-thumb", pngBytes, "browser")
	if err != nil {
		t.Fatalf("存储失败: %v", err)
	}
	if art.ThumbnailPath == "" {
		t.Fatal("大图必须生成缩略图（长边 1280 > 240）")
	}
	thumbInfo, statErr := os.Stat(art.ThumbnailPath)
	if statErr != nil {
		t.Fatalf("缩略图文件必须存在: %v", statErr)
	}
	if thumbInfo.Size() >= int64(len(pngBytes)) {
		t.Fatalf("缩略图应小于原图：缩略图 %d 字节，原图 %d 字节",
			thumbInfo.Size(), len(pngBytes))
	}
	// 缩略图必须真的被缩到阈值内。
	thumbImg, _, decErr := image.Decode(bytes.NewReader(readFile(t, art.ThumbnailPath)))
	if decErr != nil {
		t.Fatalf("缩略图无法解码: %v", decErr)
	}
	if b := thumbImg.Bounds(); b.Dx() > ThumbnailMaxEdge || b.Dy() > ThumbnailMaxEdge {
		t.Fatalf("缩略图长边必须 <= %d，实际 %dx%d", ThumbnailMaxEdge, b.Dx(), b.Dy())
	}
}

// TestStoreScreenshotThumbnailFailureDoesNotBreakStore 缩略图失败不得影响截图落盘。
//
// 用「非法图片字节」构造：hash/写盘都成功（它只是字节），但解码必然失败。
// 这正是老版本 `if let Ok(()) = generate_thumbnail` 的语义。
func TestStoreScreenshotThumbnailFailureDoesNotBreakStore(t *testing.T) {
	s, _ := newTestStore(t, 20)
	bogus := []byte("这不是一张图片，只是任意字节流")

	art, err := s.StoreScreenshot(context.Background(), "sess-bad-thumb", bogus, "browser")
	if err != nil {
		t.Fatalf("缩略图失败不应导致存储失败: %v", err)
	}
	if art.OriginalPath == "" {
		t.Fatal("原图路径必须仍被返回")
	}
	if _, statErr := os.Stat(art.OriginalPath); statErr != nil {
		t.Fatalf("原图必须已落盘: %v", statErr)
	}
	if art.ThumbnailPath != "" {
		t.Fatalf("非法图片不该产出缩略图，实际 %q", art.ThumbnailPath)
	}
}

// TestStoreScreenshotRetentionDropsOldest 写满配额后必须淘汰最早的。
func TestStoreScreenshotRetentionDropsOldest(t *testing.T) {
	const maxKeep = 5
	s, _ := newTestStore(t, maxKeep)

	var paths []string
	for i := 0; i < maxKeep+3; i++ {
		// 每次用不同颜色 → 不同字节 → 不同 hash（避免 CAS 去重干扰计数）
		pngBytes := makePNG(t, 300, 200, color.RGBA{uint8(i), 50, 100, 255})
		art, err := s.StoreScreenshot(context.Background(), "sess-ret", pngBytes, "browser")
		if err != nil {
			t.Fatalf("第 %d 次存储失败: %v", i, err)
		}
		paths = append(paths, art.OriginalPath)
		// 拉开 mtime，让淘汰顺序确定（部分文件系统精度较粗）。
		time.Sleep(12 * time.Millisecond)
	}

	// 磁盘上应恰好剩 maxKeep 张。
	remaining := countFiles(t, filepath.Join(s.sessionArtifactsRoot("sess-ret"), "blobs"))
	if remaining != maxKeep {
		t.Fatalf("配额应为 %d，实际剩 %d 张", maxKeep, remaining)
	}
	// 最早的 3 张必须已被删除。
	for i := 0; i < 3; i++ {
		if _, err := os.Stat(paths[i]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("第 %d 张（最早的之一）应已被淘汰，但文件仍存在: %s", i, paths[i])
		}
		// 联动删缩略图。
		thumbDir := filepath.Join(s.sessionArtifactsRoot("sess-ret"), "thumbs")
		if hasThumbFor(t, thumbDir, paths[i]) {
			t.Fatalf("第 %d 张的缩略图应联动删除", i)
		}
	}
	// 最新的 maxKeep 张必须仍在。
	for i := 3; i < len(paths); i++ {
		if _, err := os.Stat(paths[i]); err != nil {
			t.Fatalf("第 %d 张（较新）不该被淘汰: %v", i, err)
		}
	}
}

// TestPurgeSessionRemovesArtifacts 会话清理必须整目录清空，且幂等。
func TestPurgeSessionRemovesArtifacts(t *testing.T) {
	s, _ := newTestStore(t, 20)
	art, err := s.StoreScreenshot(context.Background(), "sess-purge",
		makePNG(t, 400, 300, color.RGBA{1, 2, 3, 255}), "browser")
	if err != nil {
		t.Fatalf("存储失败: %v", err)
	}
	root := s.sessionArtifactsRoot("sess-purge")
	if _, statErr := os.Stat(root); statErr != nil {
		t.Fatalf("前置条件失败：资产目录应存在: %v", statErr)
	}

	if purgeErr := s.PurgeSession(context.Background(), "sess-purge"); purgeErr != nil {
		t.Fatalf("清理会话资产失败: %v", purgeErr)
	}
	if _, statErr := os.Stat(art.OriginalPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("清理后原图必须不存在")
	}
	// 幂等：再清一次也不报错。
	if purgeErr := s.PurgeSession(context.Background(), "sess-purge"); purgeErr != nil {
		t.Fatalf("重复清理应幂等成功，实际: %v", purgeErr)
	}
}

// TestSessionIDSanitizationRejectsTraversal 会话 ID 绝不能被用作路径穿越。
//
// 资产目录是唯一「由插件数据触发写盘」的位置，这里必须 fail-closed。
func TestSessionIDSanitizationRejectsTraversal(t *testing.T) {
	s, _ := newTestStore(t, 20)
	pngBytes := makePNG(t, 10, 10, color.RGBA{0, 0, 0, 255})
	bad := []string{
		"", "  ", ".", "..",
		"../../etc", `..\..\windows`,
		"a/b", `a\b`,
		"C:evil", "sess\x00id", "sess\nid",
	}
	for _, sid := range bad {
		if _, err := s.StoreScreenshot(context.Background(), sid, pngBytes, "browser"); err == nil {
			t.Fatalf("非法会话 ID %q 必须被拒绝", sid)
		}
	}
}

// TestEmptyDataIsRejected 空内容没有意义，且会让 hash 变成空图片的固定值。
func TestEmptyDataIsRejected(t *testing.T) {
	s, _ := newTestStore(t, 20)
	if _, err := s.StoreScreenshot(context.Background(), "sess-x", nil, "browser"); err == nil {
		t.Fatal("空截图必须被拒绝")
	}
}

// ---------- 测试辅助 ----------

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}
	return b
}

// countFiles 递归统计目录下所有文件数。
func countFiles(t *testing.T, root string) int {
	t.Helper()
	n := 0
	err := filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // 单点失败不中断统计
		}
		if !info.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历 %s 失败: %v", root, err)
	}
	return n
}

// hasThumbFor 判断某原图对应的缩略图是否还存在（按文件名 stem 推导）。
func hasThumbFor(t *testing.T, thumbsRoot, originalPath string) bool {
	t.Helper()
	base := filepath.Base(originalPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if len(stem) < 2 {
		return false
	}
	dir := filepath.Join(thumbsRoot, stem[:2])
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())) == stem {
			return true
		}
	}
	return false
}
