package service

// 制品二进制存储与启动期自动登记（工具分发 P1 发布侧，B1/B2）。
//
// 存储约定（**唯一真源，改动前必读**）：
//
//	<dataDir>/artifacts/<kind>/<name>/<version>/pkg.zip
//
// 为什么这个路径必须只有一处实现：下载（B1）与登记（B2）都要拼同一条路径，
// 拼两次 = 两个规则 = 迟早漂移（一边能下、一边扫不到）。因此路径拼接只在
// PackagePath 里做，DownloadHandler 与 Scan 都走它。
//
// 🚨 与 tool_packages（本机安装状态，data/packages）的边界：
//   本文件只碰「可发布制品目录」的**文件**与**artifacts 表**，
//   绝不读、绝不写 tool_packages 的 data/packages 目录 —— 两者是
//   「能发布什么」与「本机装了什么」，合并即丢失多版本或回滚指针（见 0016 头注释）。
//
// 安全口径（防目录穿越）：kind / name / version 三个片段**全部**校验，绝不
// 依赖「它们本来就来自数据库所以可信」——数据库里的一行可能是别处写坏的，
// 而下载端点的 id 由外部请求指定。校验后再用 filepath.Rel 复核拼接结果确实
// 落在制品根目录内（双重保险：字符白名单 + 路径包含关系）。

import (
	"archive/zip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"harness-go/internal/apperr"
	"harness-go/internal/market"
	"harness-go/internal/model"
	"harness-go/pkg/toolapi"
)

const (
	// ArtifactsDirName 制品存储根目录名（相对 dataDir）。
	ArtifactsDirName = "artifacts"
	// ArtifactPackageFileName 制品包固定文件名（发布产物的落盘名，不可配置）。
	ArtifactPackageFileName = "pkg.zip"
)

// 制品签名前缀与安装方式词汇（**服务端词汇表，端侧负责翻译**）。
//
//   - 签名：目录列存 `ed25519:<hex>`（与 api/artifact_handler_test.go 的既有形态一致，
//     端侧 hd-runner 的 SIGNATURE_PREFIX 也要求该前缀）；包内 SIGNATURE 文件本身是裸 hex，
//     登记时必须补前缀，否则端侧拿到裸 hex 会按「非法签名」拒绝。
//   - install_mode：服务端存中文文案（model/artifact.go:38-39），端侧枚举是
//     bundled / on_demand，由端侧做映射。
const (
	artifactSignaturePrefix     = "ed25519:"
	artifactInstallModeBundled  = "随包内置"
	artifactInstallModeOnDemand = "按需下发"
)

// ============ 制品存储（路径校验 + 打开） ============

// ArtifactStorage 制品二进制存储（只读寻址，不负责登记）。
type ArtifactStorage struct {
	// root 制品根目录的绝对路径（<dataDir>/artifacts）；空串表示未接线。
	root string
}

// NewArtifactStorage 以 dataDir 为基构造制品存储。
//
// dataDir 为空时返回一个未接线实例（Root() 为空串、PackagePath 返回 unavailable），
// 而不是 panic —— 启动期配置缺失不应让进程崩在构造上。
func NewArtifactStorage(dataDir string) *ArtifactStorage {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return &ArtifactStorage{}
	}
	root := filepath.Join(dir, ArtifactsDirName)
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return &ArtifactStorage{root: filepath.Clean(root)}
}

// Root 制品根目录（扫描入口）；空串表示未接线。
func (s *ArtifactStorage) Root() string {
	if s == nil {
		return ""
	}
	return s.root
}

// PackagePath 计算某制品的 pkg.zip 绝对路径（含穿越校验）。
//
// 错误分档：
//   - 未接线（dataDir 缺失）→ 503 unavailable；
//   - 任一片段非法（空 / 分隔符 / ".." / 控制字符 / 盘符冒号）→ 400 invalid_argument；
//   - 拼接结果逃出制品根目录 → 400 invalid_argument（理论上前面已挡住，做兜底复核）。
func (s *ArtifactStorage) PackagePath(kind, name, version string) (string, error) {
	if s == nil || s.root == "" {
		return "", apperr.New(apperr.CodeUnavailable, "制品存储未接线（dataDir 缺失）")
	}
	if err := validateArtifactSegment("kind", kind); err != nil {
		return "", err
	}
	if err := validateArtifactSegment("name", name); err != nil {
		return "", err
	}
	if err := validateArtifactSegment("version", version); err != nil {
		return "", err
	}
	cand := filepath.Join(s.root, kind, name, version, ArtifactPackageFileName)
	// 兜底复核：即便字符白名单被绕过（例如未来放宽规则），也不允许逃出根目录。
	rel, err := filepath.Rel(s.root, cand)
	if err != nil || filepath.IsAbs(rel) || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", apperr.New(apperr.CodeInvalidArgument,
			"制品路径越界（kind/name/version 拼接结果不在制品根目录内）")
	}
	return cand, nil
}

// OpenPackage 打开制品包文件（调用方负责 Close）。
//
// 错误分档：片段非法 → 400；文件缺失 → 404 not_found（**明确的 not_found，
// 绝不返回空 200**）；读盘失败 → 500 internal。
func (s *ArtifactStorage) OpenPackage(kind, name, version string) (*os.File, os.FileInfo, error) {
	p, err := s.PackagePath(kind, name, version)
	if err != nil {
		return nil, nil, err
	}
	f, oErr := os.Open(p)
	if oErr != nil {
		if errors.Is(oErr, os.ErrNotExist) {
			return nil, nil, apperr.New(apperr.CodeNotFound,
				"制品包文件不存在：%s/%s@%s 的 %s 未落盘",
				kind, name, version, ArtifactPackageFileName)
		}
		return nil, nil, apperr.Wrap(oErr, apperr.CodeInternal, "读取制品包失败")
	}
	fi, sErr := f.Stat()
	if sErr != nil {
		_ = f.Close()
		return nil, nil, apperr.Wrap(sErr, apperr.CodeInternal, "读取制品包信息失败")
	}
	if fi.IsDir() {
		_ = f.Close()
		return nil, nil, apperr.New(apperr.CodeNotFound,
			"制品包路径是目录而非文件：%s/%s@%s", kind, name, version)
	}
	return f, fi, nil
}

// validateArtifactSegment 校验单个路径片段（kind / name / version 共用同一套规则）。
//
// 规则刻意从严（宁可拒绝一个奇怪但合法的名字，也不留穿越面）：
//   - 非空，且首尾无空白（避免 "a " 与 "a" 落成两个目录）；
//   - 不含路径分隔符 `/` `\`（含反斜杠是为了在 Windows 上也不被拆分）；
//   - 不含 `..`、不等于 `.`（穿越与「当前目录」语义）；
//   - 不含 `:`（Windows 盘符 / NTFS 备用数据流）；
//   - 不含控制字符（含 NUL，防止路径截断类把戏）。
func validateArtifactSegment(field, v string) error {
	if strings.TrimSpace(v) == "" {
		return apperr.New(apperr.CodeInvalidArgument, "制品元数据非法：%s 为空", field)
	}
	if strings.TrimSpace(v) != v {
		return apperr.New(apperr.CodeInvalidArgument, "制品元数据非法：%s 含首尾空白", field)
	}
	if strings.ContainsAny(v, `/\`) {
		return apperr.New(apperr.CodeInvalidArgument, "制品元数据非法：%s 含路径分隔符", field)
	}
	if v == "." || strings.Contains(v, "..") {
		return apperr.New(apperr.CodeInvalidArgument, "制品元数据非法：%s 含上跳路径", field)
	}
	if strings.ContainsRune(v, ':') {
		return apperr.New(apperr.CodeInvalidArgument, "制品元数据非法：%s 含冒号（盘符/数据流）", field)
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return apperr.New(apperr.CodeInvalidArgument, "制品元数据非法：%s 含控制字符", field)
		}
	}
	return nil
}

// ============ 启动期自动登记（幂等扫描） ============

// ArtifactRegistryOptions 自动登记依赖。
type ArtifactRegistryOptions struct {
	// Catalog 制品目录用例（唯一登记入口，不复用仓储以免绕过错误翻译）。
	Catalog *ArtifactCatalogService
	// Storage 制品存储（提供扫描根目录与路径规则）。
	Storage *ArtifactStorage
	// Log 日志（nil 时用 slog.Default）。
	Log *slog.Logger
}

// ArtifactRegistry 扫描制品目录并幂等登记到 artifacts 表。
//
// 幂等实现：唯一约束 (kind, name, version) 冲突被翻译成 conflict 错误码，
// 此处视为「已登记」正常跳过 —— 因此本扫描可安全地在每次启动时重跑，
// 也可以人工重复触发（例如发布脚本拷完包后再跑一遍）。
type ArtifactRegistry struct {
	catalog *ArtifactCatalogService
	storage *ArtifactStorage
	log     *slog.Logger
}

// NewArtifactRegistry 创建自动登记器。
func NewArtifactRegistry(opts ArtifactRegistryOptions) *ArtifactRegistry {
	logger := opts.Log
	if logger == nil {
		logger = slog.Default()
	}
	return &ArtifactRegistry{catalog: opts.Catalog, storage: opts.Storage, log: logger}
}

// ArtifactScanResult 一轮扫描统计（用于启动日志与自检）。
type ArtifactScanResult struct {
	// Scanned 扫到的 pkg.zip 个数。
	Scanned int
	// Registered 新登记成功的条数。
	Registered int
	// Skipped 已登记（conflict）而跳过的条数 —— 幂等重跑时它等于 Scanned。
	Skipped int
	// Failed 登记失败条数（单条失败不中断整轮扫描）。
	Failed int
	// Missing 目录结构完整到 version 层但缺 pkg.zip 的个数（视为发布半成品）。
	Missing int
	// MetadataRejected 因**元数据不完整/不合法而拒绝登记**的条数
	// （缺 risk / 缺签名 / 非法 JSON 等），已同时计入 Failed。
	//
	// 为什么单独立一档：这类失败与「落库失败」的处置完全不同 ——
	// 前者要发布方补元数据重打包，后者要看数据库告警，混在一个 Failed 里
	// 会让启动日志失去可操作性。
	//
	// ⚠️ 口径：MetadataRejected 是 Failed 的**真子集**，不是全部。
	// 反例：BrokenLayout（目录层级不完整）、读目录失败、落库失败等路径
	// 只计入 Failed 而不计入 MetadataRejected。因此**严禁**用
	// `MetadataRejected == Failed` 做告警或断言（会漏报），
	// 只能断言 `MetadataRejected <= Failed`。
	MetadataRejected int
}

// Scan 扫描 <dataDir>/artifacts/<kind>/<name>/<version>/pkg.zip 并逐条登记。
//
// 容错口径（每一条都必须做到）：
//   - 制品根目录不存在 → 返回零值且**不是错误**（首次启动/纯服务端部署没有产物是常态）；
//   - 单个制品登记失败 → 记 warn 日志并继续，绝不中断整轮；
//   - 目录结构损坏（本应是目录的位置是文件、缺 pkg.zip、名字非法）→ 计入
//     Missing / Failed 后继续，**绝不 panic**；
//   - ctx 取消 → 尽快返回（启动期随进程退出）。
func (r *ArtifactRegistry) Scan(ctx context.Context) (ArtifactScanResult, error) {
	var res ArtifactScanResult
	if r == nil || r.catalog == nil || r.storage == nil {
		return res, nil // 未装配：启动期静默跳过，不报致命错误
	}
	root := r.storage.Root()
	if root == "" {
		return res, nil
	}
	kindEntries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil // 无产物目录不是错误
		}
		return res, fmt.Errorf("扫描制品目录失败: %w", err)
	}

	for _, kindEntry := range kindEntries {
		if cErr := ctx.Err(); cErr != nil {
			return res, cErr
		}
		// 根目录下的散文件（README、.gitkeep 等）不是制品，直接忽略。
		if !kindEntry.IsDir() {
			continue
		}
		kind := kindEntry.Name()
		if vErr := validateArtifactSegment("kind", kind); vErr != nil {
			r.log.Warn("跳过非法制品类目目录", "kind", kind, "err", vErr)
			continue
		}
		nameEntries, nErr := os.ReadDir(filepath.Join(root, kind))
		if nErr != nil {
			res.Failed++
			r.log.Warn("读取制品名目录失败", "kind", kind, "err", nErr)
			continue
		}
		for _, nameEntry := range nameEntries {
			if cErr := ctx.Err(); cErr != nil {
				return res, cErr
			}
			if !nameEntry.IsDir() {
				continue
			}
			name := nameEntry.Name()
			if vErr := validateArtifactSegment("name", name); vErr != nil {
				r.log.Warn("跳过非法制品名目录", "kind", kind, "name", name, "err", vErr)
				continue
			}
			r.scanVersions(ctx, kind, name, &res)
		}
	}
	return res, nil
}

// scanVersions 处理某制品的全部版本目录（拆出来仅为控制 Scan 的嵌套深度）。
func (r *ArtifactRegistry) scanVersions(ctx context.Context, kind, name string, res *ArtifactScanResult) {
	versionDir := filepath.Join(r.storage.Root(), kind, name)
	versionEntries, err := os.ReadDir(versionDir)
	if err != nil {
		res.Failed++
		r.log.Warn("读取制品版本目录失败", "kind", kind, "name", name, "err", err)
		return
	}
	for _, versionEntry := range versionEntries {
		if cErr := ctx.Err(); cErr != nil {
			return
		}
		if !versionEntry.IsDir() {
			continue
		}
		version := versionEntry.Name()
		if vErr := validateArtifactSegment("version", version); vErr != nil {
			r.log.Warn("跳过非法版本目录", "kind", kind, "name", name, "version", version, "err", vErr)
			continue
		}
		pkgPath := filepath.Join(versionDir, version, ArtifactPackageFileName)
		fi, statErr := os.Stat(pkgPath)
		if statErr != nil || fi.IsDir() {
			// 版本目录在、包不在：发布半成品。计数后可观测，但不算失败。
			res.Missing++
			r.log.Debug("制品版本目录缺少 pkg.zip，跳过登记",
				"kind", kind, "name", name, "version", version)
			continue
		}
		res.Scanned++
		r.registerOne(ctx, kind, name, version, pkgPath, res)
	}
}

// registerOne 登记单个制品（失败只记录，不向上抛）。
//
// 元数据真源（**只认包内，不认包外**）：
//   - `manifest.json`（market.ManifestFile，format.go:53-54）—— risk / install_mode / entrypoint；
//   - `SIGNATURE`（market.SignatureFile，format.go:56）—— ed25519 签名。
//
// 决策依据（替代旧的「缺失信息留空由端侧策略决定」）：端侧对空 risk 会
// BadManifest、对空签名会 MissingSignature，两者都是**正确且必须保留**的安全闸门
// （见 hd-runner installer/source.rs:464-469 与 manifest.rs:307-308）。因此服务端
// 登记一条缺元数据的行 = 下发一条必然 Failed 的制品。口径改为：
// **宁可不在列表里，也不下发一条必然装不上的制品** —— 读不到/不合法就整行不登记，
// 记 Warn（说明哪个制品、缺哪个字段）并计入 Failed + MetadataRejected。
//
// 🚨 绝不臆造签名、绝不把 risk 默认成 readonly 来凑数：安全档位与来源证明都不许猜。
func (r *ArtifactRegistry) registerOne(
	ctx context.Context, kind, name, version, pkgPath string, res *ArtifactScanResult,
) {
	hash, hErr := artifactFileHash(pkgPath)
	if hErr != nil {
		res.Failed++
		r.log.Warn("计算制品包内容哈希失败，跳过登记",
			"kind", kind, "name", name, "version", version, "err", hErr)
		return
	}
	meta, mErr := readArtifactPackageMeta(pkgPath)
	if mErr != nil {
		res.Failed++
		res.MetadataRejected++
		r.log.Warn("制品元数据不可用，跳过登记（宁可不在列表里，也不下发必然安装失败的制品）",
			"kind", kind, "name", name, "version", version,
			"pkg", pkgPath, "reason", mErr)
		return
	}
	a := &model.Artifact{
		Kind:        kind,
		Name:        name,
		Version:     version,
		Risk:        meta.risk,
		InstallMode: meta.installMode,
		Entrypoint:  meta.entrypoint,
		Signature:   meta.signature,
		// Origin 从磁盘自动发现的制品一律记为 market（发布产物）。
		Origin:      model.ArtifactOriginMarket,
		ContentHash: hash,
	}
	if err := r.catalog.Register(ctx, a); err != nil {
		var ae *apperr.Error
		if errors.As(err, &ae) && ae.Code == apperr.CodeConflict {
			// 已登记（幂等重跑的正常路径），不是错误。
			res.Skipped++
			return
		}
		res.Failed++
		r.log.Warn("登记制品失败（继续扫描其余制品）",
			"kind", kind, "name", name, "version", version, "err", err)
		return
	}
	res.Registered++
	r.log.Info("已自动登记制品",
		"kind", kind, "name", name, "version", version,
		"risk", string(meta.risk), "install_mode", meta.installMode,
		"content_hash", hash)
}

// artifactPackageMeta 从包内元数据换算出的目录列值（返回前均已校验，调用方无需再判空）。
type artifactPackageMeta struct {
	risk        model.Risk
	installMode string
	entrypoint  string
	signature   string
}

// readArtifactPackageMeta 从 pkg.zip 读取 manifest.json 与 SIGNATURE，换算为 artifacts 列值。
//
// 返回的 error 一律是「可读的拒绝原因」（直接进 Warn 日志，不含磁盘绝对路径之外的敏感信息）。
// 任何一步失败都返回错误让调用方**跳过登记**，绝不做部分登记（半条元数据的行同样装不上）。
func readArtifactPackageMeta(pkgPath string) (artifactPackageMeta, error) {
	var meta artifactPackageMeta
	zr, err := zip.OpenReader(pkgPath)
	if err != nil {
		return meta, fmt.Errorf("制品包不是合法 zip: %w", err)
	}
	defer func() { _ = zr.Close() }()

	var manifestBytes, signatureBytes []byte
	var hasSignature, hasManifest bool
	for _, f := range zr.File {
		// 与 market.Parse 同样的路径归一（format.go:101）：包内可能带 "./" 前缀。
		entry := path.Clean(strings.TrimPrefix(filepath.ToSlash(f.Name), "./"))
		switch entry {
		case market.ManifestFile:
			b, rErr := readZipEntry(f)
			if rErr != nil {
				return meta, fmt.Errorf("读取包内 %s 失败: %w", market.ManifestFile, rErr)
			}
			manifestBytes, hasManifest = b, true
		case market.SignatureFile:
			b, rErr := readZipEntry(f)
			if rErr != nil {
				return meta, fmt.Errorf("读取包内 %s 失败: %w", market.SignatureFile, rErr)
			}
			signatureBytes, hasSignature = b, true
		}
	}

	// ① 清单存在且可解析。
	// 这里刻意**不用** DisallowUnknownFields：格式严格校验是安装侧 market.Parse 的职责，
	// 登记侧只取自己需要的字段；重复实现一套严格解析会造成「两处规则、迟早漂移」。
	if !hasManifest {
		return meta, fmt.Errorf("包内缺少 %s（无法得知 risk/install_mode，拒绝登记）", market.ManifestFile)
	}
	var m toolapi.Manifest
	if uErr := json.Unmarshal(manifestBytes, &m); uErr != nil {
		return meta, fmt.Errorf("包内 %s 不是合法 JSON: %w", market.ManifestFile, uErr)
	}

	// ② risk：安全档位不得猜 —— 缺失/未知一律拒绝登记（不回落 readonly/write）。
	riskRaw := metaString(m.Meta, "risk")
	risk, ok := parseArtifactRisk(riskRaw)
	if !ok {
		return meta, fmt.Errorf("%s 未声明合法的 meta.risk（得到 %q，应 readonly/write/command/danger）：安全档位不得猜，拒绝登记",
			market.ManifestFile, riskRaw)
	}
	meta.risk = risk

	// ③ signature：缺失即拒（端侧 MissingSignature 是必须保留的安全闸门）。
	// 目录列存 "ed25519:<hex>"（与 api/artifact_handler_test.go:135 既有形态、端侧
	// SIGNATURE_PREFIX 一致）；包内 SIGNATURE 是裸 hex，需补前缀。
	if !hasSignature {
		return meta, fmt.Errorf("包内缺少 %s（无法证明来源；端侧缺失即拒装，登记一条注定装不上的行无意义）",
			market.SignatureFile)
	}
	sigHex := strings.TrimSpace(string(signatureBytes))
	sigHex = strings.TrimPrefix(sigHex, artifactSignaturePrefix)
	raw, dErr := hex.DecodeString(sigHex)
	if dErr != nil || len(raw) != ed25519.SignatureSize {
		return meta, fmt.Errorf("包内 %s 不是合法的 ed25519 hex 签名（%d 字符）", market.SignatureFile, len(sigHex))
	}
	meta.signature = artifactSignaturePrefix + sigHex

	// ④ install_mode：优先用清单显式声明（meta.install_mode 接受中文文案或 bundled/on_demand）。
	// 未声明时按**物理事实**记为「按需下发」（制品躺在可发布目录里、由端侧下载安装），
	// 并已在上层 Info 日志里可见。这不是猜安全档位：install_mode 只影响端侧展示与
	// 「是否随包」，端侧对不可识别值本就回落到 OnDemand（source.rs:477 + map_install_mode），
	// 因此这里的缺省不会造成任何放行/拒绝语义差异。
	mode, modeOK := parseArtifactInstallMode(metaString(m.Meta, "install_mode"))
	if !modeOK {
		mode = artifactInstallModeOnDemand
	}
	meta.installMode = mode

	meta.entrypoint = artifactEntrypoint(zr, m)
	return meta, nil
}

// readZipEntry 读取一个 zip 条目的全部内容（上限与 market.Parse 一致，防超大条目打爆内存）。
func readZipEntry(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(io.LimitReader(rc, 512<<20))
}

// metaString 从 manifest.Meta 取字符串字段（缺失 / 类型不符一律返回空串）。
func metaString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	s, _ := meta[key].(string)
	return strings.TrimSpace(s)
}

// parseArtifactRisk 严格解析 risk（**不做任何回落**，与 toolapi.ParseRisk 的「保守回落 write」刻意不同：
// 登记侧宁可拒登记，也不把未知档位写成某个具体档位）。
func parseArtifactRisk(s string) (model.Risk, bool) {
	switch risk := model.Risk(strings.TrimSpace(strings.ToLower(s))); risk {
	case model.RiskReadonly, model.RiskWrite, model.RiskCommand, model.RiskDanger:
		return risk, true
	}
	return "", false
}

// parseArtifactInstallMode 解析安装方式（接受服务端中文文案与端侧英文枚举两种写法）。
func parseArtifactInstallMode(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case artifactInstallModeBundled, "bundled":
		return artifactInstallModeBundled, true
	case artifactInstallModeOnDemand, "on_demand":
		return artifactInstallModeOnDemand, true
	}
	return "", false
}

// artifactEntrypoint 推算包内可执行文件相对路径（与服务端安装侧 market.Binary 的规则一致：
// bin/<goos>_<goarch>/ 下唯一文件即目标；多文件时由 manifest.Meta["binary"] 指名）。
//
// 只对当前 GOOS/GOARCH 求解 —— entrypoint 在端侧是「本端要跑哪个文件」，
// 跨平台路径对端侧无意义。求不出时返回空串（entrypoint 是 omitempty 的可选列，
// 不影响登记；解压安装仍由 market.Parse/Extract 校验，不会因此放行非法包）。
func artifactEntrypoint(zr *zip.ReadCloser, m toolapi.Manifest) string {
	dir := market.BinaryDir + "/" + runtime.GOOS + "_" + runtime.GOARCH
	var candidates []string
	for _, f := range zr.File {
		entry := path.Clean(strings.TrimPrefix(filepath.ToSlash(f.Name), "./"))
		if strings.HasPrefix(entry, dir+"/") && !strings.HasSuffix(entry, "/") {
			candidates = append(candidates, entry)
		}
	}
	switch len(candidates) {
	case 0:
		return ""
	case 1:
		return candidates[0]
	}
	if want := metaString(m.Meta, "binary"); want != "" {
		rel := path.Join(dir, path.Base(want))
		for _, c := range candidates {
			if c == rel {
				return rel
			}
		}
	}
	return ""
}

// artifactFileHash 计算制品包的 sha256（返回 "sha256:<hex>"，与目录既有格式一致）。
func artifactFileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, cErr := io.Copy(h, f); cErr != nil {
		return "", cErr
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
