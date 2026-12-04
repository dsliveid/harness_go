package api

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-go/internal/model"
	"harness-go/internal/service"
)

// ============ E-07 完整安装流水线：服务端半段 ============
//
// 为什么需要这个文件（与 crates/hd-runner/tests/install_pipeline_e2e.rs 配对）：
//
// 本节的 P0 与 R1 两次事故，根因都是「两侧单测各自全绿，串联即断」。
// 客户端半段已由 install_pipeline_e2e.rs 证明「给定合规的服务端响应，能装得上」；
// 本文件负责证明**服务端真的会产出合规响应**：
//
//	列表响应里 risk/signature/entrypoint 都非空（P0 事故直接判据）
//	→ 下载端点返回的字节与磁盘 pkg.zip 逐字节相等（B1 占位实现回归）
//	→ 恶意 id 被拒（防穿越）
//
// 两者合起来才是完整闭环：客户端假设的契约 == 服务端实际产出的契约。
//
// 与既有 TestDownloadArtifactURL 的分工：那个测「单个端点行为」，
// 本文件测「按客户端消费顺序串联后，每一环的产物都满足下一环的输入要求」。

// TestArtifactPipelineContractForClient 按客户端真实消费顺序验证服务端契约。
//
// 模拟顺序与 hd-runner 的 HttpArtifactSource + Installer 完全一致：
//  1. GET /api/v1/artifacts?device_id=X  → 拿清单（客户端会跳过 action=skip）
//  2. 校验清单项字段是否足以让端侧继续（risk/signature/content_hash/entrypoint/download_path）
//  3. GET {download_path}                → 拿字节
//  4. 校验字节与磁盘包逐字节相等
func TestArtifactPipelineContractForClient(t *testing.T) {
	env := newArtifactTestEnv(t)

	// 刻意**不复用** env.seed：那份夹具是为「差量判定」设计的，只填了部分字段，
	// 且不落盘 pkg.zip。而本测试要验证的是「服务端产出的响应是否足以让客户端装完」，
	// 因此必须构造一条**完整合规**的制品（元数据齐全 + 真实落盘包）。
	pkgBytes := env.putPackage(t, "package", "pipeline-tool", "1.0.0",
		[]byte("PK\x03\x04fake-zip-bytes-for-pipeline-tool-1.0.0"))
	if err := env.main.Artifacts().Create(t.Context(), &model.Artifact{
		Kind:        "package",
		Name:        "pipeline-tool",
		Version:     "1.0.0",
		Risk:        model.RiskReadonly,
		InstallMode: "按需下发",
		Entrypoint:  "bin/windows_amd64/pipeline-tool.exe",
		ContentHash: "sha256:pipeline",
		Signature:   "ed25519:pipeline",
		Origin:      model.ArtifactOriginMarket,
	}); err != nil {
		t.Fatalf("预置完整制品失败: %v", err)
	}
	// 设备未装该制品 → 差量结论应为 install。
	env.seedDevice(t, "dev-pipeline", nil)

	// 第 1 步：拉清单（带 device_id，服务端才会做差量判定 → checked=true）。
	status, raw := env.get(t, "/api/v1/artifacts?device_id=dev-pipeline")
	if status != 200 {
		t.Fatalf("列表端点应 200，实际 %d：%s", status, raw)
	}

	var resp artifactsResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("列表响应无法解析（客户端会直接整批失败）：%v\n%s", err, raw)
	}
	// 客户端对 checked=false 会整体报错（artifact_handler.go 的语义），
	// 因此这里必须为 true，否则 App 拉不到任何可安装项。
	if !resp.Checked {
		t.Fatalf("带 device_id 时 checked 必须为 true，否则客户端会整体拒绝该清单")
	}
	if len(resp.Items) == 0 {
		t.Fatal("清单不应为空")
	}

	// 第 2 步：校验该条制品「是否足以让端侧走完全流程」。
	//
	// 这是 P0 事故的直接防线：服务端曾登记出 risk="" / signature="" 的行，
	// 端侧 parse_risk("") 立即 BadManifest，且因 list_pending 按条消费，
	// 一条脏数据会让整批 0 安装。
	var item *artifactItemResp
	for i := range resp.Items {
		if resp.Items[i].Name == "pipeline-tool" {
			item = &resp.Items[i]
			break
		}
	}
	if item == nil {
		t.Fatalf("清单中应包含 pipeline-tool，实际 %+v", resp.Items)
	}
	if item.Action != string(service.ActionInstall) {
		t.Fatalf("设备未装该制品，action 应为 install，实际 %q", item.Action)
	}
	if strings.TrimSpace(item.Risk) == "" {
		t.Errorf("risk 为空 —— 端侧 parse_risk(\"\") 会 BadManifest（P0 事故形态）")
	}
	if strings.TrimSpace(item.Signature) == "" {
		t.Errorf("signature 为空 —— 端侧验签必然 MissingSignature（P0 事故形态）")
	}
	if strings.TrimSpace(item.ContentHash) == "" {
		t.Errorf("content_hash 为空 —— 端侧无法绑定元数据与下载包")
	}
	if strings.TrimSpace(item.DownloadPath) == "" {
		t.Errorf("download_path 为空 —— 客户端无从下载")
	}
	// entrypoint 是注册的前置条件：为空会被 SkippedNoEntrypoint 跳过，
	// 表现为「装上了却用不了」（工具不在 Router 里，服务端派发必然失败）。
	if strings.TrimSpace(item.Entrypoint) == "" {
		t.Errorf("entrypoint 为空 —— 端侧会跳过注册，工具将无法被派发")
	}

	// 第 3+4 步：按 download_path 取字节，并与磁盘包逐字节比对。
	dStatus, dRaw := env.get(t, item.DownloadPath)
	if dStatus != 200 {
		t.Fatalf("下载应 200，实际 %d：%s", dStatus, dRaw)
	}
	if len(dRaw) == 0 {
		t.Fatal("下载返回空字节 —— 客户端会拿到一个无法验签的空包")
	}
	// 与磁盘上的真实包比对：证明端点没有做任何改写/截断。
	onDisk := readDiskPackage(t, env, item.Kind, item.Name, item.Version)
	if !bytes.Equal(dRaw, onDisk) {
		t.Fatalf("下载字节与磁盘 pkg.zip 不一致：下载 %d 字节，磁盘 %d 字节",
			len(dRaw), len(onDisk))
	}
	if !bytes.Equal(dRaw, pkgBytes) {
		t.Fatalf("下载字节应与写入的包一致：下载 %d 字节，写入 %d 字节",
			len(dRaw), len(pkgBytes))
	}
}

// TestArtifactPipelineRejectsSkippedFromDownload 已是最新的制品不应被
// 客户端重复下载；这里只固定服务端的 skip 语义，防止差量判定退化。
func TestArtifactPipelineSkippedHasNoDownloadNeed(t *testing.T) {
	env := newArtifactTestEnv(t)

	// 与上一个用例同理：自建完整制品，不复用为差量场景设计的简化 seed。
	env.putPackage(t, "package", "skip-tool", "2.0.0", []byte("PK\x03\x04skip-tool-2.0.0"))
	if err := env.main.Artifacts().Create(t.Context(), &model.Artifact{
		Kind: "package", Name: "skip-tool", Version: "2.0.0",
		Risk: model.RiskReadonly, InstallMode: "按需下发",
		Entrypoint:  "bin/windows_amd64/skip-tool.exe",
		ContentHash: "sha256:skip2", Signature: "ed25519:skip2",
		Origin: model.ArtifactOriginMarket,
	}); err != nil {
		t.Fatalf("预置制品失败: %v", err)
	}
	// 设备已装同版本 → 差量应收敛为 skip（幂等语义：不发包、不改状态）。
	env.seedDevice(t, "dev-skip", []model.Capability{
		{Name: "plugin:tool:skip-tool", Version: "2.0.0"},
	})

	status, raw := env.get(t, "/api/v1/artifacts?device_id=dev-skip")
	if status != 200 {
		t.Fatalf("列表应 200，实际 %d", status)
	}
	var resp artifactsResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("解析失败: %v", err)
	}

	var sawSkip bool
	for _, item := range resp.Items {
		if item.Action == string(service.ActionSkip) {
			sawSkip = true
			// skip 的语义是「已是最新，不要重复下载」。
			if !item.ActionKnown {
				t.Errorf("制品 %s 的 action=skip 但 action_known=false，客户端会误判", item.ID)
			}
		}
	}
	if !sawSkip {
		// seed 里刻意包含一条「设备已装同版本」的记录；若这里没命中，
		// 说明差量判定退化了 —— 属于必须暴露的回归。
		t.Fatal("seed 应产出一条 action=skip 的制品，实际没有（差量判定可能退化）")
	}
}

// TestArtifactPipelineRejectsTraversalViaDownloadPath 下载路径的防穿越。
//
// 客户端拿到的 download_path 来自服务端，但恶意/被篡改的服务端可能下发改写过的
// 路径；服务端自身也必须拒绝含路径穿越语义的 id。
func TestArtifactPipelineRejectsTraversalViaDownloadPath(t *testing.T) {
	env := newArtifactTestEnv(t)

	for _, id := range []string{
		"../../etc/passwd",
		"package:..%2f..%2fetc/passwd",
		"..%5c..%5cwindows%5csystem32",
	} {
		status, raw := env.get(t, "/api/v1/artifacts/"+id+"/download")
		if status == 200 {
			t.Fatalf("含穿越语义的 id %q 绝不允许返回 200，实际 body=%s", id, raw)
		}
		if status == 500 {
			t.Fatalf("含穿越语义的 id %q 不应触发 500（内部错误），实际 body=%s", id, raw)
		}
	}
}

// readDiskPackage 读取 <dataDir>/artifacts/<kind>/<name>/<version>/pkg.zip 的真实字节。
//
// 用于证明「下载端点返回的字节 == 磁盘上的包」，从而排除端点侧做改写/截断的可能。
func readDiskPackage(t *testing.T, env *artifactTestEnv, kind, name, version string) []byte {
	t.Helper()
	p := filepath.Join(env.dir, service.ArtifactsDirName, kind, name, version, service.ArtifactPackageFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("读取磁盘制品包失败（%s）：%v", p, err)
	}
	return raw
}
