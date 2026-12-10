// Package artifacts 实现会话视觉资产中台（2026-12，参照 harness_mini）。
//
// # 为什么需要这个包
//
// browser_screenshot 这类工具产出的是**中间产物**：Agent 为了让模型「看一眼页面」
// 而截的图，不是用户要交付的代码。历史上它默认写进会话工作区（相对路径），
// 于是同一个仓库跑几次就堆出 shots/*.png。而工作区检索的剪枝表
// （fs_util::skip_dir / internal/plugins/fs 的 skipGlobDir）**不含** shots，
// 导致 Agent 自己的 `glob("**/*.png")` 会把历次截图全召回，白吃 token 预算。
//
// 老版本（harness_mini/src-tauri/src/artifacts/mod.rs）已经给出了正确答案，
// 本包按同一契约移植：
//
//   - **会话隔离域**：`<data>/sessions/<sid>/artifacts/`，绝不落在工作区；
//   - **CAS 内容寻址**：按 SHA-256 去重，同内容只占一份磁盘；
//   - **缩略图**：240px 旁路生成（供前端长列表消费，防显存膨胀）；
//   - **滚动配额**：每会话默认保留 20 张，超出按 mtime 淘汰最早的；
//   - **会话级清理**：会话删除时整目录清空。
//
// # 目录拓扑（与老版本逐字一致）
//
//	<data>/sessions/<sid>/artifacts/
//	  blobs/<hash[:2]>/<sha256>.<ext>     原图
//	  thumbs/<hash[:2]>/<sha256>.<ext>    缩略图
//
// 两级散列目录（取 hash 前 2 位）避免单目录塞进成千上万个文件——
// 这是 CAS 实现的通行做法，删除/统计都受益。
//
// # 与 internal/snapshot 的关系（勿混淆）
//
// snapshot 存的是**文件写入前后的内容快照**（用于回滚，与 DB 行强关联）；
// artifacts 存的是**视觉中间产物**（一次性、可淘汰、无回滚语义）。
// 两者都用 CAS 与 data 目录，但生命周期与消费方完全不同，故独立成包。
package artifacts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"harness-go/pkg/toolapi"
)

// DefaultMaxSnapshots 单会话保留的最大截图数（对齐老版本 DEFAULT_MAX_SNAPSHOTS）。
//
// 为什么是 20：一次调试交互通常看 5~15 张页面状态；20 足够覆盖「翻回去看前几步」，
// 又不至于让磁盘无限增长。语义是**滚动缓冲**而非归档——需要长期保留的图，
// 调用方应显式传 path 落到工作区（那是用户的决定，不是默认行为）。
const DefaultMaxSnapshots = 20

// ThumbnailMaxEdge 缩略图长边像素（对齐老版本 thumbnail(240, 240)）。
const ThumbnailMaxEdge = 240

// Store 资产存储（实现 toolapi.ArtifactStore）。
type Store struct {
	dataDir string
	maxKeep int
	log     *slog.Logger
	// mu 串行化「写盘 + 配额淘汰」。
	//
	// 为什么必须串行：两个并发截图可能同时读到「当前 20 张」，各自淘汰自己
	// 认为是「最早」的那张，结果删多或删错。资产写入是低频操作，
	// 一把互斥锁的代价远小于排查「截图莫名消失」的成本。
	mu sync.Mutex
	// now 时钟（测试注入）。
	now func() time.Time
}

// Options 构造参数。
type Options struct {
	// DataDir 数据目录（资产落在 <DataDir>/sessions/<sid>/artifacts）。
	//
	// 🔴 必须是**服务端数据目录**，绝不能是工作区根：资产目录若落在工作区内，
	// Agent 的 glob/grep 会把它当项目文件扫出来（这正是本包要消灭的问题）。
	DataDir string
	// MaxKeep 单会话保留张数（<=0 取 DefaultMaxSnapshots）。
	MaxKeep int
	// Log 可选日志器。
	Log *slog.Logger
}

// New 创建资产存储。
func New(opts Options) (*Store, error) {
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		return nil, fmt.Errorf("artifacts: DataDir 不能为空")
	}
	maxKeep := opts.MaxKeep
	if maxKeep <= 0 {
		maxKeep = DefaultMaxSnapshots
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	return &Store{
		dataDir: dataDir,
		maxKeep: maxKeep,
		log:     log,
		now:     time.Now,
	}, nil
}

// SetClock 注入时钟（测试）。
func (s *Store) SetClock(fn func() time.Time) {
	if fn != nil {
		s.now = fn
	}
}

// StoreScreenshot 实现 toolapi.ArtifactStore。
//
// 完整流程（顺序不可调换）：算 hash → 布局目录 → CAS 写盘（已存在则跳过）
// → 缩略图（失败不阻断）→ 配额淘汰 → 返回元数据。
func (s *Store) StoreScreenshot(
	ctx context.Context, sessionID string, data []byte, stepTag string,
) (toolapi.Artifact, error) {
	if err := ctx.Err(); err != nil {
		return toolapi.Artifact{}, err
	}
	if len(data) == 0 {
		return toolapi.Artifact{}, fmt.Errorf("artifacts: 截图内容为空")
	}
	sessionID, err := sanitizeSessionID(sessionID)
	if err != nil {
		return toolapi.Artifact{}, err
	}

	// ① 内容寻址：同字节恒同 hash ⇒ 天然去重。
	sum := sha256.Sum256(data)
	hashHex := hex.EncodeToString(sum[:])
	subDir := hashHex[:2]

	artifactsRoot := s.sessionArtifactsRoot(sessionID)
	blobDir := filepath.Join(artifactsRoot, "blobs", subDir)
	thumbDir := filepath.Join(artifactsRoot, "thumbs", subDir)

	ext := detectImageExt(data)
	blobPath := filepath.Join(blobDir, hashHex+"."+ext)
	thumbPath := filepath.Join(thumbDir, hashHex+"."+thumbExt(ext))

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		return toolapi.Artifact{}, fmt.Errorf("artifacts: 创建资产目录失败: %w", err)
	}
	if err := os.MkdirAll(thumbDir, 0o755); err != nil {
		return toolapi.Artifact{}, fmt.Errorf("artifacts: 创建缩略图目录失败: %w", err)
	}

	// ② CAS 去重：文件已在则**跳过写盘**（不改 mtime，配额按首次创建时间滚动）。
	if _, statErr := os.Stat(blobPath); statErr == nil {
		s.log.Debug("资产已存在，跳过写盘（CAS 去重）",
			"event", "artifact_dedup", "session_id", sessionID, "hash", hashHex)
	} else if writeErr := os.WriteFile(blobPath, data, 0o644); writeErr != nil {
		return toolapi.Artifact{}, fmt.Errorf("artifacts: 写入资产失败: %w", writeErr)
	}

	// ③ 缩略图：**失败绝不阻断**。缩略图只是前端长列表的省显存优化，
	//    缺失时前端回落显示原图，比「因为缩略图挂了导致截图失败」好得多。
	thumb, _ := ensureThumbnail(blobPath, thumbPath, data)

	// ④ 配额淘汰（滚动缓冲语义）。
	if trimErr := s.applyRetentionLocked(artifactsRoot); trimErr != nil {
		// 淘汰失败只告警：资产已经安全落盘，不该因清理问题让工具调用失败。
		s.log.Warn("资产配额淘汰失败（不影响本次结果）",
			"event", "artifact_retention_failed", "session_id", sessionID, "err", trimErr)
	}

	tag := strings.TrimSpace(stepTag)
	if tag == "" {
		tag = "shot"
	}
	shortHash := hashHex[:8]
	now := s.now().UnixMilli()

	return toolapi.Artifact{
		ID:            fmt.Sprintf("%d-%s", now, shortHash),
		SessionID:     sessionID,
		Hash:          hashHex,
		FileName:      fmt.Sprintf("%s_%s.%s", tag, shortHash, ext),
		OriginalPath:  blobPath,
		ThumbnailPath: thumb,
		MimeType:      mimeOf(ext),
		ByteSize:      int64(len(data)),
		CreatedAt:     now,
	}, nil
}

// PurgeSession 实现 toolapi.ArtifactStore：清空某会话的资产目录。
//
// 只在会话被删除/归档时调用。刻意不删会话目录本身——会话目录还有
// session.db 等其它内容，归属由会话仓储负责，本包不越界。
func (s *Store) PurgeSession(ctx context.Context, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sid, err := sanitizeSessionID(sessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	root := s.sessionArtifactsRoot(sid)
	if _, statErr := os.Stat(root); os.IsNotExist(statErr) {
		return nil // 无资产：幂等成功
	}
	if rmErr := os.RemoveAll(root); rmErr != nil {
		return fmt.Errorf("artifacts: 清理会话资产失败: %w", rmErr)
	}
	return nil
}

// ApplyRetention 供运维/测试直接触发某会话的淘汰。
func (s *Store) ApplyRetention(sessionID string) error {
	sid, err := sanitizeSessionID(sessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyRetentionLocked(s.sessionArtifactsRoot(sid))
}

// sessionArtifactsRoot 会话资产根：`<data>/sessions/<sid>/artifacts`。
//
// 与老版本逐字一致。放在 sessions/<sid> 下而不是全局 artifacts/ 下，
// 是为了让「删除会话 = 删一个目录」这件事在文件系统层面也成立。
func (s *Store) sessionArtifactsRoot(sessionID string) string {
	return filepath.Join(s.dataDir, "sessions", sessionID, "artifacts")
}

// applyRetentionLocked 按 mtime 滚动淘汰，保留最新 maxKeep 张。
//
// 调用方必须已持有 s.mu。
func (s *Store) applyRetentionLocked(artifactsRoot string) error {
	blobsBase := filepath.Join(artifactsRoot, "blobs")
	type entry struct {
		path string
		mod  time.Time
	}
	var files []entry

	subDirs, err := os.ReadDir(blobsBase)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, sd := range subDirs {
		if !sd.IsDir() {
			continue
		}
		entries, readErr := os.ReadDir(filepath.Join(blobsBase, sd.Name()))
		if readErr != nil {
			continue // 单目录读失败不该中断整体清理
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			info, infoErr := e.Info()
			if infoErr != nil {
				continue
			}
			files = append(files, entry{
				path: filepath.Join(blobsBase, sd.Name(), e.Name()),
				mod:  info.ModTime(),
			})
		}
	}

	if len(files) <= s.maxKeep {
		return nil
	}
	// 按修改时间正序（最早的在前），删掉多余的头若干项。
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	excess := len(files) - s.maxKeep
	for _, f := range files[:excess] {
		if rmErr := os.Remove(f.path); rmErr != nil {
			s.log.Warn("资产淘汰删除失败", "event", "artifact_remove_failed",
				"path", f.path, "err", rmErr)
			continue
		}
		// 联动删缩略图：只按「同名换目录」推导，绝不猜其它路径
		// （猜错的代价是删掉用户/别处的文件）。
		base := filepath.Base(f.path)
		stem := strings.TrimSuffix(base, filepath.Ext(base))
		if len(stem) >= 2 {
			thumbDir := filepath.Join(artifactsRoot, "thumbs", stem[:2])
			for _, te := range []string{".png", ".jpg", ".jpeg", ".webp"} {
				_ = os.Remove(filepath.Join(thumbDir, stem+te))
			}
		}
	}
	return nil
}

// sanitizeSessionID 校验会话 ID 作为**单级目录名**是否安全。
//
// 🔴 服务端下发的 session_id 来自数据库，理论上可信；但本函数仍严格校验，
// 因为「ID 直接拼进路径」是路径穿越的经典入口，且 artifacts 目录是
// 唯一一个由插件数据触发的写盘位置，必须 fail-closed。
//
// 拒绝：空、含路径分隔符、含上跳段（..）、含盘符/冒号、含空白或控制字符。
func sanitizeSessionID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("artifacts: 会话 ID 为空")
	}
	if s == "." || s == ".." {
		return "", fmt.Errorf("artifacts: 会话 ID 非法: %q", raw)
	}
	if strings.ContainsAny(s, `/\`) || strings.Contains(s, "..") {
		return "", fmt.Errorf("artifacts: 会话 ID 不得包含路径分隔符或上跳段: %q", raw)
	}
	if strings.ContainsAny(s, ":\x00") {
		return "", fmt.Errorf("artifacts: 会话 ID 含非法字符: %q", raw)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("artifacts: 会话 ID 含控制字符")
		}
	}
	return s, nil
}

// detectImageExt 按魔数判断图片类型（不信任调用方声明的格式）。
//
// 目前只需覆盖截图实际会产生的格式（PNG 为主），但保留 JPEG/WEBP 分支：
// 未来 browser_screenshot 支持 format 参数时无需再改这里。
func detectImageExt(data []byte) string {
	if len(data) >= 8 && string(data[1:4]) == "PNG" {
		return "png"
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "jpg"
	}
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "webp"
	}
	return "png" // 兜底：截图默认就是 PNG
}

func thumbExt(ext string) string {
	if ext == "jpg" {
		return "jpg"
	}
	return "png"
}

func mimeOf(ext string) string {
	switch ext {
	case "jpg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	default:
		return "image/png"
	}
}
