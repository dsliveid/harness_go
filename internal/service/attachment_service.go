package service

// AttachmentService 对话附件存储（对话框粘贴截图 / 选择文件的上传落点）。
//
// 为什么单独一个服务而不是塞进 ArtifactService：
//   - ArtifactService 面向「制品下载」（只读 Open），附件需要**写入**通道；
//   - 二者的目录与生命周期不同（制品是快照 CAS 的只读视图，附件是可上传的用户内容）。
// 但**安全模型完全一致**，故实现上直接复用同一套白名单与分桶规则（见下）。
//
// 目录布局：<dataDir>/attachments/<sha256 前两位>/<sha256 全串>
//   - 内容寻址：同一张截图重复粘贴只落一份（去重天然成立，无需引用计数）；
//   - 分桶避免单目录百万文件（与 snapshots/blobs、logvault 既有风格一致）。
//
// 🔴 安全铁律：hash 必须先过 `^[a-f0-9]{64}$` 白名单才能拼路径。
// 任何用户可控字符串（"../"、路径分隔符、空串、超长串、大写）都在此被拒，
// 拼进路径的片段因此只可能是 64 个十六进制字符，不存在目录穿越面。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"harness-go/internal/apperr"
)

// DefaultAttachmentMaxBytes 单个附件体积上限（32MB）。
//
// 取 32MB 而非快照的 64MB：截图/文档场景足够，且一次对话可能连发多张，
// 上限过大时一个误操作就能把请求体推到内存/磁盘的临界点。
const DefaultAttachmentMaxBytes int64 = 32 << 20

// attachmentNameMaxLen 附件文件名长度上限（仅用于展示与响应头，避免异常长串污染 UI/日志）。
const attachmentNameMaxLen = 200

// attachmentHashPattern 附件 hash 白名单（与制品 id 同口径：64 位小写 sha256 十六进制）。
var attachmentHashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// AttachmentInfo 附件元信息。
//
// Path 不对外序列化（json:"-"）：它是服务端绝对路径，只用于注入模型输入，
// 绝不通过 HTTP 响应泄漏磁盘布局。
type AttachmentInfo struct {
	Hash string `json:"hash"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	Mime string `json:"mime,omitempty"`
	Path string `json:"-"`
}

// AttachmentServiceOptions 附件服务依赖。
type AttachmentServiceOptions struct {
	// DataDir 数据目录（附件挂 data/attachments）。
	DataDir string
	// MaxBytes 单附件体积上限；<=0 时取 DefaultAttachmentMaxBytes。
	MaxBytes int64
}

// AttachmentService 对话附件存储。
type AttachmentService struct {
	root     string
	tmpDir   string
	maxBytes int64
	initErr  error
}

// NewAttachmentService 创建附件服务。
//
// 目录创建失败不 panic：错误保留在 initErr，各方法返回 internal/unavailable，
// 让对话主流程（文本消息）完全不受影响 —— 附件能力是可选项，绝不阻断对话。
func NewAttachmentService(opts AttachmentServiceOptions) *AttachmentService {
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultAttachmentMaxBytes
	}
	s := &AttachmentService{maxBytes: maxBytes}
	dir := strings.TrimSpace(opts.DataDir)
	if dir == "" {
		s.initErr = fmt.Errorf("附件服务未配置数据目录")
		return s
	}
	s.root = filepath.Join(dir, "attachments")
	s.tmpDir = filepath.Join(dir, "tmp")
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		s.initErr = err
		return s
	}
	if err := os.MkdirAll(s.tmpDir, 0o755); err != nil {
		s.initErr = err
		return s
	}
	return s
}

// MaxBytes 单附件体积上限（传输层据此设置 LimitReader，避免超限内容先进内存）。
func (s *AttachmentService) MaxBytes() int64 {
	if s == nil || s.maxBytes <= 0 {
		return DefaultAttachmentMaxBytes
	}
	return s.maxBytes
}

// Ready 附件子系统是否可用（未接线/初始化失败 → false）。
func (s *AttachmentService) Ready() bool { return s != nil && s.initErr == nil && s.root != "" }

func (s *AttachmentService) unavailableErr() error {
	if s != nil && s.initErr != nil {
		return apperr.Wrap(s.initErr, apperr.CodeInternal, "附件存储初始化失败")
	}
	return apperr.New(apperr.CodeUnavailable, "附件子系统未接线")
}

// Put 保存一份附件，返回内容寻址后的元信息（同内容重复上传自动去重）。
//
// 写入铁律（与 snapshot.GlobalBlobs 同口径）：先在同盘 tmp 目录写 .part 并同时算
// sha256，fsync 后 rename 到最终路径 —— 跨盘 rename 非原子、直接写目标路径则
// 中途失败会留下**半截文件**并被后续请求当成完整内容读出。
func (s *AttachmentService) Put(ctx context.Context, r io.Reader, name, mimeType string) (AttachmentInfo, error) {
	var info AttachmentInfo
	if !s.Ready() {
		return info, s.unavailableErr()
	}
	if r == nil {
		return info, apperr.New(apperr.CodeInvalidArgument, "附件内容为空")
	}

	part, err := os.CreateTemp(s.tmpDir, "att-*.part")
	if err != nil {
		return info, apperr.Wrap(err, apperr.CodeInternal, "创建附件临时文件失败")
	}
	partPath := part.Name()
	// 失败路径统一清理：rename 成功后置空，避免误删已就位的内容。
	defer func() {
		_ = part.Close()
		if partPath != "" {
			_ = os.Remove(partPath)
		}
	}()

	hasher := sha256.New()
	// 多读 1 字节用于判定「是否超限」：恰好等于上限是合法的，超出才算超限。
	limited := io.LimitReader(r, s.maxBytes+1)
	size, err := io.Copy(io.MultiWriter(part, hasher), limited)
	if err != nil {
		return info, apperr.Wrap(err, apperr.CodeInternal, "写入附件失败")
	}
	if size > s.maxBytes {
		return info, apperr.New(apperr.CodeInvalidArgument,
			"附件超过 %d 字节上限", s.maxBytes)
	}
	if size == 0 {
		return info, apperr.New(apperr.CodeInvalidArgument, "附件内容为空")
	}
	// 请求取消时立刻收手（大文件上传中途断连不必写完全部字节）
	if err := ctx.Err(); err != nil {
		return info, apperr.Wrap(err, apperr.CodeInternal, "附件上传已取消")
	}
	if err := part.Sync(); err != nil {
		return info, apperr.Wrap(err, apperr.CodeInternal, "刷新附件到磁盘失败")
	}
	if err := part.Close(); err != nil {
		return info, apperr.Wrap(err, apperr.CodeInternal, "关闭附件临时文件失败")
	}

	hash := hex.EncodeToString(hasher.Sum(nil))
	finalPath := s.Path(hash)
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
		return info, apperr.Wrap(err, apperr.CodeInternal, "创建附件分桶目录失败")
	}
	if _, statErr := os.Stat(finalPath); statErr == nil {
		// 去重命中：直接丢弃临时文件（defer 负责删除）
		_ = os.Remove(partPath)
		partPath = ""
	} else {
		if err := os.Rename(partPath, finalPath); err != nil {
			return info, apperr.Wrap(err, apperr.CodeInternal, "附件落盘失败")
		}
		partPath = "" // 已就位，不再删除
	}

	// ⚠️ name 必须先归一化再用于 MIME 推断：直接引用 info.Name 会拿到零值空串，
	// 导致「未声明 MIME 时按扩展名兜底」这条分支永远不生效（实测踩过）。
	safeName := normalizeAttachmentName(name)
	info = AttachmentInfo{
		Hash: hash,
		Name: safeName,
		Size: size,
		Mime: normalizeAttachmentMime(mimeType, safeName),
		Path: finalPath,
	}
	return info, nil
}

// Open 打开附件内容流（调用方负责 Close）。
func (s *AttachmentService) Open(_ context.Context, hash string) (io.ReadCloser, AttachmentInfo, error) {
	var info AttachmentInfo
	if !s.Ready() {
		return nil, info, s.unavailableErr()
	}
	normalized, err := NormalizeAttachmentHash(hash)
	if err != nil {
		return nil, info, err
	}
	path := s.Path(normalized)
	f, openErr := os.Open(path)
	if openErr != nil {
		if os.IsNotExist(openErr) {
			return nil, info, apperr.New(apperr.CodeNotFound, "附件不存在")
		}
		return nil, info, apperr.Wrap(openErr, apperr.CodeInternal, "读取附件失败")
	}
	st, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, info, apperr.Wrap(statErr, apperr.CodeInternal, "读取附件信息失败")
	}
	info = AttachmentInfo{Hash: normalized, Size: st.Size(), Path: path}
	return f, info, nil
}

// Satisfy 校验一批 hash 是否都已存在（用于创建 Run 时的 fail-closed 校验）。
//
// 返回第一个缺失的 hash；全部存在返回空串。
// 为什么必须校验：前端上传与发送是两次请求，若把任意 hash 直接写进消息记录，
// 历史回放会出现「点开是 404 的死链」，且 bundle 打包时会静默漏件。
func (s *AttachmentService) Satisfy(hashes []string) (string, error) {
	if len(hashes) == 0 {
		return "", nil
	}
	if !s.Ready() {
		return "", s.unavailableErr()
	}
	for _, raw := range hashes {
		hash, err := NormalizeAttachmentHash(raw)
		if err != nil {
			return raw, err
		}
		if _, statErr := os.Stat(s.Path(hash)); statErr != nil {
			if os.IsNotExist(statErr) {
				return hash, apperr.New(apperr.CodeInvalidArgument, "附件未上传或已过期：%s", hash)
			}
			return hash, apperr.Wrap(statErr, apperr.CodeInternal, "校验附件失败")
		}
	}
	return "", nil
}

// Path 返回附件落盘路径（调用方必须已通过 hash 白名单校验）。
func (s *AttachmentService) Path(hash string) string {
	prefix := "xx"
	if len(hash) >= 2 {
		prefix = hash[:2]
	}
	return filepath.Join(s.root, prefix, hash)
}

// NormalizeAttachmentHash 校验并归一化附件 hash（对外唯一入口）。
func NormalizeAttachmentHash(raw string) (string, error) {
	hash := strings.ToLower(strings.TrimSpace(raw))
	if !attachmentHashPattern.MatchString(hash) {
		return "", apperr.New(apperr.CodeInvalidArgument,
			"附件 hash 非法：必须为 64 位 sha256 十六进制串")
	}
	return hash, nil
}

// AttachmentPathForPrompt 生成注入模型输入的「附件绝对路径」。
//
// 为 nil/未就绪时返回空串，调用方据此降级（不注入路径，只报文件名）。
//
// Deprecated：该路径是**服务端数据目录**绝对路径，而执行侧（端侧 read_file /
// recognize_image）只接受「工作区相对路径」，注入它等于给模型一条不可执行的线索
// （实测：模型据此无法识别，转去 glob 猜文件）。多模态启用时走 ReadRaw，
// 未启用时走 MaterializeForPrompt 拿相对路径。
func (s *AttachmentService) AttachmentPathForPrompt(hash string) string {
	if !s.Ready() {
		return ""
	}
	normalized, err := NormalizeAttachmentHash(hash)
	if err != nil {
		return ""
	}
	return s.Path(normalized)
}

// ReadRaw 读取附件原始字节与媒体类型（多模态注入的唯一数据源）。
//
// 为什么在这里而不是让 llm 层自己读盘：附件存储的路径规则、hash 白名单与
// 目录布局都属于本服务的私有不变量，泄露给上层会让安全校验出现第二份实现。
func (s *AttachmentService) ReadRaw(hash string) ([]byte, string, error) {
	if !s.Ready() {
		return nil, "", s.unavailableErr()
	}
	normalized, err := NormalizeAttachmentHash(hash)
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(s.Path(normalized))
	if err != nil {
		return nil, "", apperr.Wrap(err, apperr.CodeInternal, "读取附件字节失败")
	}
	// MIME 按魔数嗅探而非仅靠扩展名：扩展名可被用户改名伪造，
	// 而上游视觉模型对错的 mime 会直接报非法图片。
	return data, normalizeAttachmentMime("", sniffAttachmentName(normalized, data)), nil
}

// sniffAttachmentName 仅用于 MIME 推断：内容寻址文件名没有扩展名，
// 因此先按魔数判一次；判不出再回退 "附件"（会走到 octet-stream）。
//
// ⚠️ 这里刻意不引入图片解码库：只为取 MIME，魔数足够，解码属于工具层职责。
func sniffAttachmentName(hash string, data []byte) string {
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return hash + ".png"
	case len(data) >= 3 && string(data[:3]) == "\xff\xd8\xff":
		return hash + ".jpg"
	case len(data) >= 6 && string(data[:6]) == "GIF89a", len(data) >= 6 && string(data[:6]) == "GIF87a":
		return hash + ".gif"
	case len(data) >= 12 && string(data[8:12]) == "WEBP":
		return hash + ".webp"
	default:
		return hash
	}
}

// MaterializeForPrompt 把附件物化到**会话工作区**的可读相对路径并返回该相对路径。
//
// 为什么必须物化：模型只有通过工具（read_file / recognize_image）才能读图，
// 而这些工具按「工作区相对路径」定位文件，且常常在**端侧设备**上执行 ——
// 服务端 data/attachments 目录在那里根本不存在。把字节复制一份到项目工作区的
// .harness/tmp/attachments/ 下，相对路径才是真正可执行的，而不是编出来的字符串。
//
// 幂等性：内容寻址意味着同名必同内容，目标已存在即直接返回，重复发送不重复写盘。
// 失败只返回错误交由调用方降级（Warn 不阻断），绝不影响正文送达。
func (s *AttachmentService) MaterializeForPrompt(hash, workspaceDir string) (string, error) {
	if !s.Ready() {
		return "", s.unavailableErr()
	}
	normalized, err := NormalizeAttachmentHash(hash)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(workspaceDir) == "" {
		return "", apperr.New(apperr.CodeInvalidArgument, "未指定工作区目录，无法物化附件")
	}
	data, mime, err := s.ReadRaw(normalized)
	if err != nil {
		return "", err
	}
	rel := attachmentWorkspaceRel(normalized, mime)
	dst := filepath.Join(workspaceDir, filepath.FromSlash(rel))
	if _, statErr := os.Stat(dst); statErr == nil {
		return rel, nil // 内容寻址：已存在即同一份内容，幂等返回
	}
	if mkErr := os.MkdirAll(filepath.Dir(dst), 0o755); mkErr != nil {
		return "", apperr.Wrap(mkErr, apperr.CodeInternal, "创建附件物化目录失败")
	}
	// 先写同盘临时文件再 rename：与 Put 同口径，避免中途失败留下半截文件被当成完整内容。
	tmp, tmpErr := os.CreateTemp(filepath.Dir(dst), "att-*.part")
	if tmpErr != nil {
		return "", apperr.Wrap(tmpErr, apperr.CodeInternal, "创建附件物化临时文件失败")
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	if _, wErr := tmp.Write(data); wErr != nil {
		return "", apperr.Wrap(wErr, apperr.CodeInternal, "写入物化附件失败")
	}
	if cErr := tmp.Close(); cErr != nil {
		return "", apperr.Wrap(cErr, apperr.CodeInternal, "关闭物化附件失败")
	}
	if rErr := os.Rename(tmpPath, dst); rErr != nil {
		return "", apperr.Wrap(rErr, apperr.CodeInternal, "附件物化落盘失败")
	}
	tmpPath = ""
	return rel, nil
}

// attachmentWorkspaceRel 物化相对路径（固定 .harness/tmp/attachments/<sha><ext>）。
//
// 为什么放在 .harness/tmp：该目录本就是 harness 的临时区，滚动清理不会误删用户资产；
// 扩展名按 mime 补齐，让 read_image_meta 与 recognize_image 的扩展名兜底也能识别。
func attachmentWorkspaceRel(hash, mime string) string {
	ext := ""
	switch mime {
	case "image/png":
		ext = ".png"
	case "image/jpeg":
		ext = ".jpg"
	case "image/gif":
		ext = ".gif"
	case "image/webp":
		ext = ".webp"
	}
	return ".harness/tmp/attachments/" + hash + ext
}

// normalizeAttachmentName 归一化展示文件名：去路径段 + 截断超长 + 兜底默认名。
//
// 去路径段是安全要求：文件名只用于展示与 Content-Disposition，
// 但若原样回显 "..\\..\\evil.png" 会在某些客户端造成误导。
func normalizeAttachmentName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed != "" {
		// 同时切 Windows 与 POSIX 分隔符（filepath.Base 在 Windows 上不认 "/"）
		if i := strings.LastIndexAny(trimmed, "/\\"); i >= 0 {
			trimmed = trimmed[i+1:]
		}
	}
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return "附件"
	}
	runes := []rune(trimmed)
	if len(runes) > attachmentNameMaxLen {
		return string(runes[:attachmentNameMaxLen])
	}
	return trimmed
}

// normalizeAttachmentMime 归一化 MIME：优先用调用方声明，其次按扩展名推断，最后 octet-stream。
func normalizeAttachmentMime(mimeType, name string) string {
	if mt, _, err := mime.ParseMediaType(strings.TrimSpace(mimeType)); err == nil && mt != "" {
		return mt
	}
	if ext := filepath.Ext(name); ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt
		}
	}
	return "application/octet-stream"
}
