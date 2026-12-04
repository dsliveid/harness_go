package service

// 制品存储与启动期自动登记（B1/B2）的单元测试。
//
// 覆盖矩阵（与交接书验收项一一对应）：
//  1. 空目录（甚至目录不存在）→ 不报错、零登记；
//  2. 单制品 → 登记一行，content_hash 为 sha256，且 risk/signature/install_mode 均非空；
//  3. 多版本并存 → 每版本各一行（artifacts 天然多版本）；
//  4. 重复扫描幂等 → 第二轮全部 skipped，表里仍只有 N 行；
//  5. 损坏目录结构（散文件 / 缺 pkg.zip / 非法名 / 版本位置为文件）→ 不 panic、按档计数；
//  6. 路径穿越防护：kind/name/version 三段分别校验，任一段非法即拒绝；
//  7. 记录无磁盘文件的边界（OpenPackage → not_found）；
//  8. **缺 risk → 跳过登记 + 计入 Failed/MetadataRejected**（绝不登记一条空 risk 的行）；
//  9. **缺 signature → 跳过登记 + 计入 Failed/MetadataRejected**（绝不臆造签名）；
// 10. **risk 取值非法 → 跳过登记**（安全档位不得猜，不得回落 readonly）；
// 11. 元数据损坏（非法 JSON / 非 zip）→ 跳过且不 panic；
// 12. 缺元数据的制品不阻断同轮其余完好制品的登记。

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"harness-go/internal/apperr"
	"harness-go/internal/market"
	"harness-go/internal/model"
	"harness-go/internal/store"
	"harness-go/pkg/toolapi"
)

// newArtifactRegistryEnv 构造「主库 + 目录服务 + 存储 + 登记器」，dataDir 用 t.TempDir()。
type artifactRegistryEnv struct {
	dir     string
	main    *store.MainStore
	catalog *ArtifactCatalogService
	storage *ArtifactStorage
	reg     *ArtifactRegistry
}

func newArtifactRegistryEnv(t *testing.T) *artifactRegistryEnv {
	t.Helper()
	env := newArtifactRegistryEnvNoScan(t)
	env.reg = NewArtifactRegistry(ArtifactRegistryOptions{
		Catalog: env.catalog,
		Storage: env.storage,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return env
}

func newArtifactRegistryEnvNoScan(t *testing.T) *artifactRegistryEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	main, err := store.OpenMain(ctx, dir)
	if err != nil {
		t.Fatalf("打开主库失败: %v", err)
	}
	t.Cleanup(func() { _ = main.Close() })
	return &artifactRegistryEnv{
		dir:     dir,
		main:    main,
		catalog: NewArtifactCatalogService(main),
		storage: NewArtifactStorage(dir),
	}
}

// writePkg 在制品目录里落一个 pkg.zip（自动建父目录），内容为给定的原始字节。
//
// ⚠️ 只用于「包根本不是合法 zip / 缺元数据」这类负向用例。正向用例必须用
// writeSignedPkg（真实签名包），因为登记侧现在要求 risk + SIGNATURE 齐全。
func writePkg(t *testing.T, dir, kind, name, version, content string) {
	t.Helper()
	p := filepath.Join(dir, ArtifactsDirName, kind, name, version, ArtifactPackageFileName)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("写入 pkg.zip 失败: %v", err)
	}
}

// artifactTestSigner 测试用 ed25519 密钥对（一次性生成，进程内复用）。
type artifactTestSigner struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newArtifactTestSigner(t *testing.T) artifactTestSigner {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}
	return artifactTestSigner{pub: pub, priv: priv}
}

// signedPkgFixture 一个待落盘的 pkg.zip 夹具（option 可任意改造，便于构造负向用例）。
type signedPkgFixture struct {
	files map[string][]byte
	m     toolapi.Manifest
	// omitSignature 不写 SIGNATURE 条目（模拟未签名包）。
	omitSignature bool
}

// signedPkgOption 调整夹具形态。
type signedPkgOption func(t *testing.T, f *signedPkgFixture)

// withoutRisk 删掉 manifest.meta.risk（模拟发布方漏声明安全档位）。
func withoutRisk() signedPkgOption {
	return func(_ *testing.T, f *signedPkgFixture) {
		delete(f.m.Meta, "risk")
	}
}

// withRisk 覆写 manifest.meta.risk（可用于非法取值）。
func withRisk(risk string) signedPkgOption {
	return func(_ *testing.T, f *signedPkgFixture) {
		f.m.Meta["risk"] = risk
	}
}

// withInstallMode 覆写 manifest.meta.install_mode。
func withInstallMode(mode string) signedPkgOption {
	return func(_ *testing.T, f *signedPkgFixture) {
		f.m.Meta["install_mode"] = mode
	}
}

// withoutSignature 产出一个**未签名**包（只有 manifest + bin，没有 SIGNATURE 条目）。
func withoutSignature() signedPkgOption {
	return func(_ *testing.T, f *signedPkgFixture) {
		f.omitSignature = true
	}
}

// withCorruptManifest 把 manifest.json 换成非法 JSON。
func withCorruptManifest() signedPkgOption {
	return func(_ *testing.T, f *signedPkgFixture) {
		f.files[market.ManifestFile] = []byte(`{"id": "x", "risk": `)
	}
}

// writeSignedPkg 用真实 market 打包布局落一个 pkg.zip，并写进制品目录。
//
// 之所以不手搓 zip：登记侧读的就是 market 的包格式（manifest.json / DIGESTS / SIGNATURE /
// bin/<goos>_<goarch>/），手搓一份等于把格式定义抄第二遍，测试就失去监视能力。
func writeSignedPkg(
	t *testing.T, dir, kind, name, version string, opts ...signedPkgOption,
) {
	t.Helper()
	signer := newArtifactTestSigner(t)
	f := &signedPkgFixture{
		m: toolapi.Manifest{
			ID:              name,
			Name:            name,
			Version:         version,
			Kind:            toolapi.KindPackage,
			DefaultTier:     toolapi.TierDeferred,
			ProtocolVersion: toolapi.ProtocolVersion,
			Meta: map[string]any{
				"risk":         string(toolapi.RiskReadonly),
				"install_mode": artifactInstallModeOnDemand,
				"binary":       name,
			},
		},
		files: map[string][]byte{
			market.BinaryDir + "/" + runtime.GOOS + "_" + runtime.GOARCH + "/" + name: []byte("bin-" + name),
		},
	}
	for _, opt := range opts {
		opt(t, f)
	}
	// manifest 一律按最终形态回填，除非 option 已显式替换（损坏夹具走这条）。
	if _, replaced := f.files[market.ManifestFile]; !replaced {
		manBytes, err := toolapi.MarshalManifest(f.m)
		if err != nil {
			t.Fatalf("序列化 manifest 失败: %v", err)
		}
		f.files[market.ManifestFile] = manBytes
	}
	digests := market.BuildDigests(f.files)
	f.files[market.DigestsFile] = digests
	if !f.omitSignature {
		f.files[market.SignatureFile] = []byte(market.Sign(signer.priv, digests))
	}

	p := filepath.Join(dir, ArtifactsDirName, kind, name, version, ArtifactPackageFileName)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(p, zipFilesForTest(t, f.files), 0o644); err != nil {
		t.Fatalf("写入 pkg.zip 失败: %v", err)
	}
}

// zipFilesForTest 把文件映射组装为 zip 字节。
func zipFilesForTest(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("创建 zip 条目失败: %v", err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("写入 zip 条目失败: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 zip 失败: %v", err)
	}
	return buf.Bytes()
}

// TestArtifactScanEmptyDir 空目录 / 目录不存在 → 零登记且不是错误。
func TestArtifactScanEmptyDir(t *testing.T) {
	ctx := context.Background()

	// ① 制品根目录根本不存在（纯服务端部署的常态）
	env := newArtifactRegistryEnv(t)
	res, err := env.reg.Scan(ctx)
	if err != nil {
		t.Fatalf("制品目录不存在不应报错: %v", err)
	}
	if res != (ArtifactScanResult{}) {
		t.Fatalf("期望零值统计，实际 %+v", res)
	}

	// ② 根目录存在但为空
	if err := os.MkdirAll(filepath.Join(env.dir, ArtifactsDirName), 0o755); err != nil {
		t.Fatalf("创建制品根目录失败: %v", err)
	}
	res, err = env.reg.Scan(ctx)
	if err != nil {
		t.Fatalf("空制品目录不应报错: %v", err)
	}
	if res.Scanned != 0 || res.Registered != 0 {
		t.Fatalf("空目录不应扫到制品，实际 %+v", res)
	}
}

// TestArtifactScanSingle 单制品登记：一行，content_hash 为 sha256，元数据三件套齐全。
func TestArtifactScanSingle(t *testing.T) {
	env := newArtifactRegistryEnv(t)
	writeSignedPkg(t, env.dir, "package", "readfile", "1.0.0")

	res, err := env.reg.Scan(context.Background())
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if res.Scanned != 1 || res.Registered != 1 || res.Failed != 0 || res.MetadataRejected != 0 {
		t.Fatalf("期望 scanned=1/registered=1/failed=0/metadata_rejected=0，实际 %+v", res)
	}

	got, err := env.catalog.Get(context.Background(), "package:readfile@1.0.0")
	if err != nil {
		t.Fatalf("登记后应能按 ID 取到: %v", err)
	}
	if got.Kind != "package" || got.Name != "readfile" || got.Version != "1.0.0" {
		t.Fatalf("登记字段不符: %+v", got)
	}
	if !strings.HasPrefix(got.ContentHash, "sha256:") {
		t.Fatalf("content_hash 应为 sha256:xxx，实际 %q", got.ContentHash)
	}
	if got.Origin == "" {
		t.Fatalf("自动登记必须给出 origin（否则端侧无法判断来源）: %+v", got)
	}

	// 🔴 P0 回归锚点：这三个字段任一为空，端侧就会整批 0 安装
	// （risk 空 → BadManifest；signature 空 → MissingSignature；install_mode 空 → 展示缺失）。
	if got.Risk != model.RiskReadonly {
		t.Fatalf("risk 必须从包内 manifest.meta.risk 落库，实际 %q", got.Risk)
	}
	if !strings.HasPrefix(got.Signature, artifactSignaturePrefix) {
		t.Fatalf("signature 必须为 %s<hex>（端侧 SIGNATURE_PREFIX 要求），实际 %q",
			artifactSignaturePrefix, got.Signature)
	}
	if got.Signature == artifactSignaturePrefix {
		t.Fatalf("signature 不得为空 hex: %q", got.Signature)
	}
	if got.InstallMode == "" {
		t.Fatalf("install_mode 不得为空（P1 回归点）: %+v", got)
	}
	if got.Entrypoint == "" {
		t.Fatalf("entrypoint 应从 bin/<goos>_<goarch>/ 推导出来: %+v", got)
	}
}

// TestArtifactScanMultiVersion 多版本并存：每个版本各一行（artifacts 与 tool_packages 的核心差异）。
func TestArtifactScanMultiVersion(t *testing.T) {
	env := newArtifactRegistryEnv(t)
	writeSignedPkg(t, env.dir, "package", "editfile", "1.0.0")
	writeSignedPkg(t, env.dir, "package", "editfile", "1.1.0")
	writeSignedPkg(t, env.dir, "package", "editfile", "1.2.0")

	res, err := env.reg.Scan(context.Background())
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if res.Registered != 3 {
		t.Fatalf("三个版本都应各自登记，实际 %+v", res)
	}
	versions, err := env.catalog.ListVersions(context.Background(), "package", "editfile")
	if err != nil {
		t.Fatalf("查询版本失败: %v", err)
	}
	if len(versions) != 3 {
		t.Fatalf("应保留 3 个版本（多版本并存），实际 %d", len(versions))
	}
}

// TestArtifactScanIdempotent 重复扫描：第二轮全部 skipped，表行数不变。
func TestArtifactScanIdempotent(t *testing.T) {
	env := newArtifactRegistryEnv(t)
	writeSignedPkg(t, env.dir, "package", "readfile", "1.0.0")
	writeSignedPkg(t, env.dir, "skill", "deploy", "0.1.0")
	ctx := context.Background()

	first, err := env.reg.Scan(ctx)
	if err != nil {
		t.Fatalf("首轮扫描失败: %v", err)
	}
	if first.Registered != 2 || first.Skipped != 0 {
		t.Fatalf("首轮应登记 2 条，实际 %+v", first)
	}

	second, err := env.reg.Scan(ctx)
	if err != nil {
		t.Fatalf("次轮扫描失败: %v", err)
	}
	if second.Registered != 0 || second.Skipped != 2 || second.Failed != 0 {
		t.Fatalf("次轮应全部 skipped（幂等），实际 %+v", second)
	}

	all, err := env.catalog.List(ctx, "")
	if err != nil {
		t.Fatalf("列目录失败: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("重复扫描不得产生重复行，实际 %d 行", len(all))
	}
}

// TestArtifactScanBrokenLayout 损坏目录结构不致 panic，且按档计数。
func TestArtifactScanBrokenLayout(t *testing.T) {
	env := newArtifactRegistryEnv(t)
	root := filepath.Join(env.dir, ArtifactsDirName)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("创建根目录失败: %v", err)
	}
	// ① 根目录散文件（README / .gitkeep）→ 忽略
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("写散文件失败: %v", err)
	}
	// ② kind 位置是文件 → 忽略
	if err := os.WriteFile(filepath.Join(root, "package"), []byte("not a dir"), 0o644); err != nil {
		t.Fatalf("写非法 kind 失败: %v", err)
	}
	// ③ 合法 kind 下 name 位置是文件 → 忽略
	goodKind := filepath.Join(root, "skill")
	if err := os.MkdirAll(goodKind, 0o755); err != nil {
		t.Fatalf("创建 kind 目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(goodKind, "loose.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("写散文件失败: %v", err)
	}
	// ④ 版本目录存在但缺 pkg.zip → Missing 计数
	if err := os.MkdirAll(filepath.Join(goodKind, "deploy", "0.1.0"), 0o755); err != nil {
		t.Fatalf("创建版本目录失败: %v", err)
	}
	// ⑤ 版本位置是文件（不是目录）→ 忽略
	if err := os.WriteFile(filepath.Join(goodKind, "deploy", "0.2.0"), []byte("file"), 0o644); err != nil {
		t.Fatalf("写非法版本失败: %v", err)
	}
	// ⑥ 一个完好的制品，确保损坏项不影响正常项
	writeSignedPkg(t, env.dir, "skill", "deploy", "0.3.0")

	res, err := env.reg.Scan(context.Background())
	if err != nil {
		t.Fatalf("损坏结构不应让整轮报错: %v", err)
	}
	if res.Scanned != 1 || res.Registered != 1 {
		t.Fatalf("完好制品应被登记，实际 %+v", res)
	}
	if res.Missing != 1 {
		t.Fatalf("缺 pkg.zip 的版本目录应计入 Missing=1，实际 %+v", res)
	}
}

// TestArtifactScanSkipsInvalidNames 非法目录名（含 ".." / 冒号）被跳过而非崩溃。
func TestArtifactScanSkipsInvalidNames(t *testing.T) {
	env := newArtifactRegistryEnv(t)
	root := filepath.Join(env.dir, ArtifactsDirName)
	// 目录名里放 ".." 在文件系统上就是字面目录 "a..b"，不是穿越，但按我们的规则应拒绝。
	if err := os.MkdirAll(filepath.Join(root, "package", "a..b", "1.0.0"), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "package", "a..b", "1.0.0", ArtifactPackageFileName),
		[]byte("x"), 0o644); err != nil {
		t.Fatalf("写入包失败: %v", err)
	}
	res, err := env.reg.Scan(context.Background())
	if err != nil {
		t.Fatalf("非法目录名不应让扫描报错: %v", err)
	}
	if res.Scanned != 0 {
		t.Fatalf("含 .. 的目录名应被跳过，实际 %+v", res)
	}
}

// TestArtifactStorageRejectsTraversal kind/name/version 三段分别做穿越校验。
func TestArtifactStorageRejectsTraversal(t *testing.T) {
	s := NewArtifactStorage(t.TempDir())
	cases := []struct {
		name                string
		kind, artifact, ver string
	}{
		{"kind 穿越", "../../etc", "readfile", "1.0.0"},
		{"name 穿越", "package", "../../../etc", "1.0.0"},
		{"version 穿越", "package", "readfile", "../../1.0.0"},
		{"kind 空", "", "readfile", "1.0.0"},
		{"name 空", "package", "", "1.0.0"},
		{"version 空", "package", "readfile", ""},
		{"kind 反斜杠", `..\..\etc`, "readfile", "1.0.0"},
		{"name 含斜杠", "package", "a/b", "1.0.0"},
		{"version 含冒号", "package", "readfile", "C:1.0.0"},
		{"name 首尾空白", "package", " readfile", "1.0.0"},
		{"name 是点", "package", ".", "1.0.0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := s.PackagePath(c.kind, c.artifact, c.ver)
			if err == nil {
				t.Fatalf("非法片段必须被拒绝: %+v", c)
			}
			var ae *apperr.Error
			if !asAppErr(err, &ae) || ae.Code != apperr.CodeInvalidArgument {
				t.Fatalf("错误码应为 invalid_argument，实际 %v", err)
			}
		})
	}
}

// TestArtifactStoragePackagePathOK 合法路径拼接结果落在制品根目录下。
func TestArtifactStoragePackagePathOK(t *testing.T) {
	dir := t.TempDir()
	s := NewArtifactStorage(dir)
	p, err := s.PackagePath("package", "readfile", "1.0.0")
	if err != nil {
		t.Fatalf("合法路径不应报错: %v", err)
	}
	want := filepath.Join(dir, ArtifactsDirName, "package", "readfile", "1.0.0", ArtifactPackageFileName)
	if p != want {
		t.Fatalf("路径不符：want %s got %s", want, p)
	}
}

// TestArtifactStorageUnwired 空 dataDir → unavailable（不 panic、不拼出相对路径）。
func TestArtifactStorageUnwired(t *testing.T) {
	s := NewArtifactStorage("")
	if s.Root() != "" {
		t.Fatalf("空 dataDir 应为未接线状态，实际 root=%q", s.Root())
	}
	_, err := s.PackagePath("package", "readfile", "1.0.0")
	if err == nil {
		t.Fatalf("未接线必须报错")
	}
	var ae *apperr.Error
	if !asAppErr(err, &ae) || ae.Code != apperr.CodeUnavailable {
		t.Fatalf("错误码应为 unavailable，实际 %v", err)
	}
}

// TestArtifactStorageOpenMissing 文件缺失 → not_found（绝不返回空内容）。
func TestArtifactStorageOpenMissing(t *testing.T) {
	s := NewArtifactStorage(t.TempDir())
	f, fi, err := s.OpenPackage("package", "readfile", "1.0.0")
	if err == nil {
		_ = f.Close()
		t.Fatalf("包不存在必须报错（不能返回空文件当作成功），fi=%v", fi)
	}
	var ae *apperr.Error
	if !asAppErr(err, &ae) || ae.Code != apperr.CodeNotFound {
		t.Fatalf("错误码应为 not_found，实际 %v", err)
	}
}

// TestArtifactScanMissingRiskSkipsRegistration 缺 risk → 跳过登记并计入失败（绝不登记一条空 risk 的行）。
//
// 🔴 这是 P0 缺陷的回归锚点：空 risk 会让端侧 list_pending 整个 Err（整批 0 安装）。
func TestArtifactScanMissingRiskSkipsRegistration(t *testing.T) {
	env := newArtifactRegistryEnv(t)
	writeSignedPkg(t, env.dir, "package", "noread", "1.0.0", withoutRisk())

	res, err := env.reg.Scan(context.Background())
	if err != nil {
		t.Fatalf("缺 risk 不应让整轮扫描报错: %v", err)
	}
	if res.Scanned != 1 {
		t.Fatalf("包存在应计入 Scanned=1，实际 %+v", res)
	}
	if res.Registered != 0 {
		t.Fatalf("缺 risk 必须跳过登记，实际登记了 %d 条（%+v）", res.Registered, res)
	}
	if res.Failed != 1 || res.MetadataRejected != 1 {
		t.Fatalf("缺 risk 应计入 Failed=1 且 MetadataRejected=1，实际 %+v", res)
	}
	if _, getErr := env.catalog.Get(context.Background(), "package:noread@1.0.0"); getErr == nil {
		t.Fatalf("缺 risk 的制品绝不能出现在目录里（否则端侧整批安装失败）")
	}
}

// TestArtifactScanMissingSignatureSkipsRegistration 缺签名 → 跳过登记并计入失败（绝不臆造签名）。
func TestArtifactScanMissingSignatureSkipsRegistration(t *testing.T) {
	env := newArtifactRegistryEnv(t)
	writeSignedPkg(t, env.dir, "package", "unsigned", "1.0.0", withoutSignature())

	res, err := env.reg.Scan(context.Background())
	if err != nil {
		t.Fatalf("缺签名不应让整轮扫描报错: %v", err)
	}
	if res.Registered != 0 {
		t.Fatalf("缺签名必须跳过登记（端侧 MissingSignature 会拒装），实际 %+v", res)
	}
	if res.Failed != 1 || res.MetadataRejected != 1 {
		t.Fatalf("缺签名应计入 Failed=1 且 MetadataRejected=1，实际 %+v", res)
	}
	if _, getErr := env.catalog.Get(context.Background(), "package:unsigned@1.0.0"); getErr == nil {
		t.Fatalf("未签名制品绝不能登记（会产生注定 Failed 的下发行）")
	}
}

// TestArtifactScanUnknownRiskSkipsRegistration risk 取值非法 → 跳过（安全档位不得猜、不得回落 readonly）。
func TestArtifactScanUnknownRiskSkipsRegistration(t *testing.T) {
	for _, bad := range []string{"", "sudo", "READONLY ", "管理员"} {
		env := newArtifactRegistryEnv(t)
		writeSignedPkg(t, env.dir, "package", "weird", "1.0.0", withRisk(bad))
		res, err := env.reg.Scan(context.Background())
		if err != nil {
			t.Fatalf("risk=%q 不应让整轮扫描报错: %v", bad, err)
		}
		// 注意 "READONLY " 会被 TrimSpace+ToLower 归一为合法 readonly，其余应被拒。
		if strings.EqualFold(strings.TrimSpace(bad), string(model.RiskReadonly)) {
			if res.Registered != 1 {
				t.Fatalf("risk=%q 归一后合法，应正常登记，实际 %+v", bad, res)
			}
			continue
		}
		if res.Registered != 0 || res.MetadataRejected != 1 {
			t.Fatalf("risk=%q 非法，必须跳过并计入 MetadataRejected，实际 %+v", bad, res)
		}
	}
}

// TestArtifactScanCorruptMetadataSkipsNoPanic 元数据损坏（非法 JSON / 非 zip）→ 跳过且不 panic。
func TestArtifactScanCorruptMetadataSkipsNoPanic(t *testing.T) {
	env := newArtifactRegistryEnv(t)
	writeSignedPkg(t, env.dir, "package", "brokenjson", "1.0.0", withCorruptManifest())
	// 根本不是 zip 的 pkg.zip（发布中断/磁盘损坏的典型形态）
	writePkg(t, env.dir, "package", "notzip", "1.0.0", "PK not really a zip")
	// 完好制品必须照常登记
	writeSignedPkg(t, env.dir, "package", "healthy", "1.0.0", withInstallMode("bundled"))

	res, err := env.reg.Scan(context.Background())
	if err != nil {
		t.Fatalf("元数据损坏不应让整轮扫描报错: %v", err)
	}
	if res.Scanned != 3 {
		t.Fatalf("三个 pkg.zip 都应计入 Scanned，实际 %+v", res)
	}
	if res.Registered != 1 {
		t.Fatalf("只有完好制品应登记，实际 %d 条（%+v）", res.Registered, res)
	}
	if res.MetadataRejected != 2 || res.Failed != 2 {
		t.Fatalf("两个损坏制品应计入 MetadataRejected=2 / Failed=2，实际 %+v", res)
	}
	got, getErr := env.catalog.Get(context.Background(), "package:healthy@1.0.0")
	if getErr != nil {
		t.Fatalf("完好制品必须登记成功: %v", getErr)
	}
	if got.InstallMode != artifactInstallModeBundled {
		t.Fatalf("meta.install_mode=bundled 应归一为 %q，实际 %q", artifactInstallModeBundled, got.InstallMode)
	}
}

// TestArtifactScanInstallModeDefault 未声明 install_mode 时按「按需下发」落库（永不留空串）。
func TestArtifactScanInstallModeDefault(t *testing.T) {
	env := newArtifactRegistryEnv(t)
	writeSignedPkg(t, env.dir, "package", "nomode", "1.0.0", withInstallMode(""))

	res, err := env.reg.Scan(context.Background())
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if res.Registered != 1 {
		t.Fatalf("install_mode 缺失不应阻塞登记（端侧本就有默认），实际 %+v", res)
	}
	// 注意：主键由 artifactID 做 ToLower 归一（repo_artifact.go:249-252），故用小写名。
	got, getErr := env.catalog.Get(context.Background(), "package:nomode@1.0.0")
	if getErr != nil {
		t.Fatalf("应能取到登记行: %v", getErr)
	}
	if got.InstallMode != artifactInstallModeOnDemand {
		t.Fatalf("未声明的 install_mode 应为 %q，实际 %q", artifactInstallModeOnDemand, got.InstallMode)
	}
	if got.Risk == "" || got.Signature == "" {
		t.Fatalf("risk/signature 仍必须齐全: %+v", got)
	}
}

// asAppErr 判定 err 链上是否带 apperr.Error（并回填目标）。
func asAppErr(err error, target **apperr.Error) bool {
	return errors.As(err, target)
}
