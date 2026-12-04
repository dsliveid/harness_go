//go:build ignore

// gen-artifact-fixture 用 **harness_go 的 market 真实产出** 一个制品包，作为跨端
// 验签的黄金样本，供 harness_desktop 的 hd-runner 做「真实包能否验签通过」的门禁。
//
// 用法（在工作区根目录）：
//
//	go run scripts/gen-artifact-fixture.go
//	go run scripts/gen-artifact-fixture.go -out ../harness_desktop/crates/hd-runner/tests/fixtures/artifact
//
// # 为什么需要这个脚本（这是本脚本存在的唯一理由，改动前务必读完）
//
// R1 缺陷的教训：服务端 `market.Sign` 是对 **DIGESTS 原始字节**签名，而端侧旧实现
// 用自造载荷 `hd-artifact-v1\n<kind>\n<name>\n<version>\n<content_hash>` 验签。
// 两边的**单元测试各自都绿**，但串联起来任何真实制品必然 `BadSignature` ——
// 因为没有任何一个测试用「服务端真实产出的包」去喂端侧的验签器。
//
// 本脚本补上这一环：产出的是 Go 侧真实 `market.BuildPackage` 的字节，Rust 侧
// `crates/hd-runner/tests/artifact_cross_lang.rs` 直接消费它做验签。
// 任何一侧改了签名语义而另一侧没跟，这个门禁立刻红。
//
// # CI 门禁（已落地，见 harness_desktop/.github/workflows/ci.yml 的 protocol-gate）
//   - 「校验 fixtures 改动须有 protocol-sync 标签」把
//     crates/hd-runner/tests/fixtures/artifact/ 列入 GUARDED，手改 fixture 必须带标签；
//   - 「跨仓重新生成 fixtures 并比对」在配置 HARNESS_GO_TOKEN 时会真正调用本脚本
//     重新生成并 `git diff --exit-code`，不一致即失败 —— 这是唯一能证明 fixture
//     反映当前服务端实现的手段（两侧单测各自全绿也发现不了漂移）；
//   - 「制品跨端验签门禁」直接跑 artifact_cross_lang 测试。
//
// 本地回归：`.\scripts\gen-artifact-fixture.ps1` 或 `./scripts/gen-artifact-fixture.sh`。
//
// # 设计约束
//  1. **禁止手写包内容**：必须走 `market.BuildPackage`，否则只验证「我以为的包格式」。
//  2. 公私钥**固定**（由固定种子派生），保证重复执行产出逐字节一致，fixture 才能当基准。
//     私钥是公开的测试密钥，**绝不能用于任何真实发布**。
//  3. 本文件带 `//go:build ignore`，不参与 go build / go vet / go test ./... 常规编译。
//  4. 除 pkg.zip 外还导出 `public_key.txt`（hex）与 `expect.json`（期望的 kind/name/
//     version/content_hash/risk），Rust 侧据此装配验签器与断言，避免两侧各自硬编码漂移。
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"harness-go/internal/market"
	"harness-go/pkg/toolapi"
)

// fixtureSeed 固定种子 → 固定密钥对（仅测试用途，公开无密）。
// 固定而非随机，是为了让 pkg.zip 与签名逐字节可复现，fixture 才能当黄金基准。
var fixtureSeed = sha256.Sum256([]byte("harness-go/artifact-cross-lang-fixture/v1"))

func main() {
	out := flag.String("out", filepath.Join("crates", "hd-runner", "tests", "fixtures", "artifact"),
		"fixture 输出目录（默认相对当前目录，即 harness_desktop 仓内路径）")
	flag.Parse()

	if err := os.MkdirAll(*out, 0o755); err != nil {
		fail("创建输出目录失败: %v", err)
	}

	priv := ed25519.NewKeyFromSeed(fixtureSeed[:])
	pub := priv.Public().(ed25519.PublicKey)

	// 用临时目录放一个假二进制，避免在仓库里留下构建产物。
	tmp, err := os.MkdirTemp("", "artifact-fixture-")
	if err != nil {
		fail("创建临时目录失败: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	binPath := filepath.Join(tmp, "fixture-bin")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\necho artifact-fixture\n"), 0o755); err != nil {
		fail("写入假二进制失败: %v", err)
	}

	// 清单字段固定，保证可复现。risk 必填（服务端 Register 入口守卫要求非空）。
	m := toolapi.Manifest{
		ID:              "crosslang",
		Kind:            toolapi.KindPackage,
		Name:            "crosslang",
		Version:         "1.0.0",
		ProtocolVersion: toolapi.ProtocolVersion,
		// Meta 里的 risk 是发布方声明的安全档位；端侧 ArtifactManifest.risk 从此读。
		Meta: map[string]any{"risk": "readonly", "install_mode": "on_demand"},
	}

	pkg, err := market.BuildPackage(m, binPath, priv)
	if err != nil {
		fail("构建制品包失败: %v", err)
	}

	// content_hash = 整包 zip 的 sha256，与服务端登记侧口径一致。
	sum := sha256.Sum256(pkg)
	contentHash := "sha256:" + hex.EncodeToString(sum[:])

	if err := os.WriteFile(filepath.Join(*out, "pkg.zip"), pkg, 0o644); err != nil {
		fail("写入 pkg.zip 失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(*out, "public_key.txt"),
		[]byte(hex.EncodeToString(pub)), 0o644); err != nil {
		fail("写入 public_key.txt 失败: %v", err)
	}

	expect := map[string]string{
		"kind":         string(toolapi.KindPackage),
		"name":         m.Name,
		"version":      m.Version,
		"content_hash": contentHash,
		"risk":         fmt.Sprint(m.Meta["risk"]),
	}
	buf, err := json.MarshalIndent(expect, "", "  ")
	if err != nil {
		fail("序列化 expect.json 失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(*out, "expect.json"), append(buf, '\n'), 0o644); err != nil {
		fail("写入 expect.json 失败: %v", err)
	}

	fmt.Printf("✅ 制品 fixture 已产出到 %s\n", *out)
	fmt.Printf("   pkg.zip      %d 字节\n", len(pkg))
	fmt.Printf("   content_hash %s\n", contentHash)
	fmt.Printf("   public_key   %s\n", hex.EncodeToString(pub))
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "❌ "+format+"\n", args...)
	os.Exit(1)
}
