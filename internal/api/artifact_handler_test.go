package api

// 可发布制品目录与下载端点（P1 发布侧）的传输层测试。
//
// 覆盖：无 device_id 的纯目录列表（checked=false，不编造 action）／
// 带 device_id 的差量标注（install / upgrade / skip / blocked）／
// 设备不存在 → 404 device.not_found／download 端点返回磁盘 pkg.zip 真实字节流／
// 记录存在但磁盘缺包 → 404／脏元数据（穿越）→ 400／存储未接线 → 503／Range 断点续传。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"harness-go/internal/apperr"
	"harness-go/internal/auth"
	"harness-go/internal/model"
	"harness-go/internal/observ"
	"harness-go/internal/service"
	"harness-go/internal/store"
)

// artifactTestEnv 制品目录端点测试装配体。
type artifactTestEnv struct {
	srv   *httptest.Server
	token string
	main  *store.MainStore
	// dir 临时 dataDir（制品包落盘于此：<dir>/artifacts/<kind>/<name>/<version>/pkg.zip）。
	dir string
}

// newArtifactTestEnv 组装最小链路（主库 → auth → ArtifactCatalog/Devices → api）。
//
// 设备已装投影走真实 DeviceService + capabilities 表，不注入假实现 ——
// 「按设备标注差量」这条链路的正确性恰恰取决于真实仓储语义。
func newArtifactTestEnv(t *testing.T) *artifactTestEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	main, err := store.OpenMain(ctx, dir)
	if err != nil {
		t.Fatalf("打开主库失败: %v", err)
	}
	authSvc := auth.NewService(auth.Options{Main: main})
	if _, _, err := authSvc.EnsureBootstrapUser(ctx, "admin", "test-password-123"); err != nil {
		t.Fatalf("创建 owner 账号失败: %v", err)
	}
	plain, _, err := authSvc.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	router := NewRouter(Deps{
		Version:         "test",
		Log:             observ.NewLogger("error", "text", io.Discard),
		Devices:         service.NewDeviceService(service.DeviceServiceOptions{Main: main}),
		ArtifactCatalog: service.NewArtifactCatalogService(main),
		ArtifactStorage: service.NewArtifactStorage(dir),
		Auth:            authSvc,
		VerifyToken:     authSvc.VerifyToken,
	})
	srv := httptest.NewServer(router)
	t.Cleanup(func() {
		srv.Close()
		_ = main.Close()
	})
	return &artifactTestEnv{srv: srv, token: plain, main: main, dir: dir}
}

// putPackage 把制品包写入 <dir>/artifacts/<kind>/<name>/<version>/pkg.zip 并返回字节。
func (e *artifactTestEnv) putPackage(t *testing.T, kind, name, version string, content []byte) []byte {
	t.Helper()
	p := filepath.Join(e.dir, service.ArtifactsDirName, kind, name, version, service.ArtifactPackageFileName)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("创建制品目录失败: %v", err)
	}
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatalf("写入制品包失败: %v", err)
	}
	return content
}

// getWithHeader 发起带令牌的 GET，返回 (状态码, 响应头, body)。
func (e *artifactTestEnv) getWithHeader(t *testing.T, path string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s 失败: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

// get 发起带令牌的 GET，返回 (状态码, body)。
func (e *artifactTestEnv) get(t *testing.T, path string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s 失败: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

// seed 预置目录：四个制品覆盖 install / upgrade / skip 三种结论。
func (e *artifactTestEnv) seed(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	repo := e.main.Artifacts()
	for _, a := range []model.Artifact{
		// 设备未装 → install
		{Kind: "package", Name: "readfile", Version: "1.0.0", Risk: model.RiskReadonly,
			InstallMode: "按需下发", ContentHash: "sha256:r1", Signature: "ed25519:s1",
			Origin: model.ArtifactOriginMarket, MinHostVersion: "0.9.0"},
		// 设备装 1.0.0、目录 2.0.0 → upgrade
		{Kind: "package", Name: "editfile", Version: "2.0.0", Risk: model.RiskWrite,
			Origin: model.ArtifactOriginMarket},
		// 设备装 0.3.0 且目录同版本 → skip
		{Kind: "package", Name: "grep", Version: "0.3.0", Risk: model.RiskReadonly,
			Origin: model.ArtifactOriginMarket},
		// 技能类：kind 过滤用
		{Kind: "skill", Name: "deploy", Version: "0.1.0", Origin: model.ArtifactOriginExtension},
	} {
		item := a
		if err := repo.Create(ctx, &item); err != nil {
			t.Fatalf("预置制品失败: %v", err)
		}
	}
}

// seedDevice 建一台设备并写入其已装工具投影（plugin: 命名空间）。
func (e *artifactTestEnv) seedDevice(t *testing.T, id string, caps []model.Capability) {
	t.Helper()
	ctx := context.Background()
	if err := e.main.Devices().Create(ctx, &model.Device{
		ID: id, Name: "test-" + id, TokenHash: "hash-" + id, UserID: "u1",
		AppVersion: "1.0.0",
	}); err != nil {
		t.Fatalf("预置设备失败: %v", err)
	}
	for i := range caps {
		caps[i].DeviceID = id
	}
	if err := e.main.Capabilities().Replace(ctx, id, caps); err != nil {
		t.Fatalf("预置能力失败: %v", err)
	}
}

// TestListArtifactsWithoutDevice 无 device_id：纯目录，checked=false 且不编造 action。
func TestListArtifactsWithoutDevice(t *testing.T) {
	env := newArtifactTestEnv(t)
	env.seed(t)

	code, raw := env.get(t, "/api/v1/artifacts")
	if code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", code, raw)
	}
	var resp artifactsResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("响应不是 JSON: %s", raw)
	}
	if resp.Checked {
		t.Fatal("未指定 device_id 时 checked 必须为 false")
	}
	if len(resp.Items) != 4 {
		t.Fatalf("应返回 4 条制品，实际 %d", len(resp.Items))
	}
	for _, it := range resp.Items {
		if it.Action != "" || it.ActionKnown {
			t.Fatalf("未判定设备时 action/known 必须为空/false: %+v", it)
		}
		if it.DownloadPath == "" {
			t.Fatalf("每条制品都应带 download_path: %+v", it)
		}
	}
}

// TestListArtifactsWithDevice 带 device_id：按该设备已装投影标注差量动作。
func TestListArtifactsWithDevice(t *testing.T) {
	env := newArtifactTestEnv(t)
	env.seed(t)
	// 设备已装：editfile 1.0.0（目录 2.0.0 → upgrade）、grep 0.3.0（同版 → skip）。
	env.seedDevice(t, "dev-1", []model.Capability{
		{Name: "plugin:tool:editfile", Version: "1.0.0"},
		{Name: "plugin:tool:grep", Version: "0.3.0"},
	})

	code, raw := env.get(t, "/api/v1/artifacts?device_id=dev-1")
	if code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", code, raw)
	}
	var resp artifactsResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("响应不是 JSON: %s", raw)
	}
	if !resp.Checked {
		t.Fatal("指定 device_id 时 checked 必须为 true")
	}
	if resp.DeviceID != "dev-1" {
		t.Fatalf("device_id 回显错误: %q", resp.DeviceID)
	}
	byName := map[string]artifactItemResp{}
	for _, it := range resp.Items {
		byName[it.Name] = it
		if !it.ActionKnown {
			t.Fatalf("做过判定时 action_known 必须为 true: %+v", it)
		}
	}
	if byName["readfile"].Action != "install" {
		t.Fatalf("readfile 未装应为 install，实际 %q", byName["readfile"].Action)
	}
	if byName["editfile"].Action != "upgrade" {
		t.Fatalf("editfile 已装 1.0.0 / 目录 2.0.0 应为 upgrade，实际 %q", byName["editfile"].Action)
	}
	if byName["grep"].Action != "skip" {
		t.Fatalf("grep 同版本应为 skip，实际 %q", byName["grep"].Action)
	}
}

// TestListArtifactsBlockedByMinHostVersion 宿主版本过低 → blocked 且带 reason。
func TestListArtifactsBlockedByMinHostVersion(t *testing.T) {
	env := newArtifactTestEnv(t)
	env.seed(t)
	// 设备 AppVersion=1.0.0，readfile 要求 min_host_version=0.9.0 → 不阻塞。
	// 再补一条要求 9.0.0 的，验证阻塞分档（blocked 不等于从列表中消失）。
	ctx := context.Background()
	high := model.Artifact{Kind: "package", Name: "future", Version: "1.0.0",
		MinHostVersion: "9.0.0"}
	if err := env.main.Artifacts().Create(ctx, &high); err != nil {
		t.Fatalf("预置 future 失败: %v", err)
	}
	env.seedDevice(t, "dev-2", nil)

	code, raw := env.get(t, "/api/v1/artifacts?device_id=dev-2")
	if code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", code, raw)
	}
	var resp artifactsResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("响应不是 JSON: %s", raw)
	}
	byName := map[string]artifactItemResp{}
	for _, it := range resp.Items {
		byName[it.Name] = it
	}
	f, ok := byName["future"]
	if !ok {
		t.Fatal("被阻塞的制品必须仍在列表中（隐藏会让用户无从知晓）")
	}
	if f.Action != "blocked" || f.Reason == "" {
		t.Fatalf("future 应为 blocked 且带 reason: %+v", f)
	}
	if byName["readfile"].Action != "blocked" && byName["readfile"].Action != "install" {
		// readfile 声明了 Deps=[]（seed 中未设 Deps），故应为 install。
		t.Fatalf("readfile 不应被误判: %+v", byName["readfile"])
	}
}

// TestListArtifactsKindFilter kind 过滤。
func TestListArtifactsKindFilter(t *testing.T) {
	env := newArtifactTestEnv(t)
	env.seed(t)

	code, raw := env.get(t, "/api/v1/artifacts?kind=skill")
	if code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", code, raw)
	}
	var resp artifactsResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("响应不是 JSON: %s", raw)
	}
	if len(resp.Items) != 1 || resp.Items[0].Name != "deploy" {
		t.Fatalf("kind=skill 应只有 deploy，实际 %+v", resp.Items)
	}
	if resp.Kind != "skill" {
		t.Fatalf("kind 回显错误: %q", resp.Kind)
	}
}

// TestListArtifactsUnknownDevice 设备不存在 → 404 device.not_found，绝不降级成空目录。
func TestListArtifactsUnknownDevice(t *testing.T) {
	env := newArtifactTestEnv(t)
	env.seed(t)

	code, raw := env.get(t, "/api/v1/artifacts?device_id=nope")
	if code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d: %s", code, raw)
	}
	if got := errCode(t, raw); got != string(apperr.CodeDeviceNotFound) {
		t.Fatalf("错误码应为 %s，实际 %s", apperr.CodeDeviceNotFound, got)
	}
}

// TestDownloadArtifactURL download 端点：返回磁盘 pkg.zip 的真实字节流。
func TestDownloadArtifactURL(t *testing.T) {
	env := newArtifactTestEnv(t)
	env.seed(t)
	// 制品记录 + 磁盘包同时存在，才是「可下载」的完整前置。
	pkgBytes := env.putPackage(t, "package", "readfile", "1.0.0",
		[]byte("PK\x03\x04fake-zip-bytes-for-readfile-1.0.0"))

	ctx := context.Background()
	got, err := env.main.Artifacts().GetByKey(ctx, "package", "readfile", "1.0.0")
	if err != nil {
		t.Fatalf("取制品失败: %v", err)
	}

	// The download endpoint writes the artifact binary as its response body.
	code, hdr, raw := env.getWithHeader(t, "/api/v1/artifacts/"+got.ID+"/download")
	if code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", code, raw)
	}
	if ct := hdr.Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("Content-Type 应为 application/zip，实际 %q", ct)
	}
	if cd := hdr.Get("Content-Disposition"); !strings.Contains(cd, "readfile-1.0.0.zip") {
		t.Fatalf("Content-Disposition 应带制品名与版本，实际 %q", cd)
	}
	if cl := hdr.Get("Content-Length"); cl != strconv.Itoa(len(pkgBytes)) {
		t.Fatalf("Content-Length 应为 %d，实际 %q", len(pkgBytes), cl)
	}
	if !bytes.Equal(raw, pkgBytes) {
		t.Fatalf("响应体应为磁盘上的 pkg.zip 字节，实际 %d 字节", len(raw))
	}
}

// TestDownloadArtifactURLNotFound 未知 id → 404 not_found。
func TestDownloadArtifactURLNotFound(t *testing.T) {
	env := newArtifactTestEnv(t)

	code, raw := env.get(t, "/api/v1/artifacts/package:nope@1.0.0/download")
	if code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d: %s", code, raw)
	}
	if got := errCode(t, raw); got != string(apperr.CodeNotFound) {
		t.Fatalf("错误码应为 %s，实际 %s", apperr.CodeNotFound, got)
	}
}

// TestDownloadArtifactURLMissingPackageOnDisk 记录存在但磁盘缺 pkg.zip → 404 not_found。
//
// 这是最容易做错的一条：绝不能返回空 200（客户端会把「没发布产物」当成「安装成功」）。
func TestDownloadArtifactURLMissingPackageOnDisk(t *testing.T) {
	env := newArtifactTestEnv(t)
	env.seed(t)

	ctx := context.Background()
	got, err := env.main.Artifacts().GetByKey(ctx, "package", "editfile", "2.0.0")
	if err != nil {
		t.Fatalf("取制品失败: %v", err)
	}
	// 只有目录行，没有磁盘包。
	code, raw := env.get(t, "/api/v1/artifacts/"+got.ID+"/download")
	if code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d: %s", code, raw)
	}
	if gotCode := errCode(t, raw); gotCode != string(apperr.CodeNotFound) {
		t.Fatalf("错误码应为 %s，实际 %s", apperr.CodeNotFound, gotCode)
	}
}

// TestDownloadArtifactURLCorruptMetadataInvalidArg 目录行带非法片段（含穿越）→ 400。
//
// 说明：正常发布流程不会产生这种行，但下载端点的防穿越校验不能依赖「数据一定干净」。
func TestDownloadArtifactURLCorruptMetadataInvalidArg(t *testing.T) {
	env := newArtifactTestEnv(t)

	ctx := context.Background()
	// name 里带 "../"：仓储层只校验非空，脏行确实能落库（这正是要防的情形）。
	bad := &model.Artifact{Kind: "package", Name: "../../../etc", Version: "1.0.0",
		Origin: model.ArtifactOriginMarket}
	if err := env.main.Artifacts().Create(ctx, bad); err != nil {
		t.Fatalf("写入脏制品行失败: %v", err)
	}
	// 必须转义：不转义的话 "/" 会把 URL 拆成多段，请求根本到不了本 handler。
	code, raw := env.get(t, "/api/v1/artifacts/"+url.PathEscape(bad.ID)+"/download")
	if code != http.StatusBadRequest {
		t.Fatalf("期望 400，实际 %d: %s", code, raw)
	}
	if got := errCode(t, raw); got != string(apperr.CodeInvalidArgument) {
		t.Fatalf("错误码应为 %s，实际 %s", apperr.CodeInvalidArgument, got)
	}
}

// TestDownloadArtifactURLStorageUnwired ArtifactStorage 未装配 → 503（绝不回落占位 JSON）。
func TestDownloadArtifactURLStorageUnwired(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	main, err := store.OpenMain(ctx, dir)
	if err != nil {
		t.Fatalf("打开主库失败: %v", err)
	}
	authSvc := auth.NewService(auth.Options{Main: main})
	if _, _, err := authSvc.EnsureBootstrapUser(ctx, "admin", "test-password-123"); err != nil {
		t.Fatalf("创建 owner 账号失败: %v", err)
	}
	plain, _, err := authSvc.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}
	// 刻意不注入 ArtifactStorage。
	router := NewRouter(Deps{
		Version:         "test",
		Log:             observ.NewLogger("error", "text", io.Discard),
		ArtifactCatalog: service.NewArtifactCatalogService(main),
		Auth:            authSvc,
		VerifyToken:     authSvc.VerifyToken,
	})
	srv := httptest.NewServer(router)
	t.Cleanup(func() {
		srv.Close()
		_ = main.Close()
	})
	env := &artifactTestEnv{srv: srv, token: plain, main: main, dir: dir}
	env.seed(t)

	got, err := main.Artifacts().GetByKey(ctx, "package", "readfile", "1.0.0")
	if err != nil {
		t.Fatalf("取制品失败: %v", err)
	}
	code, raw := env.get(t, "/api/v1/artifacts/"+got.ID+"/download")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("期望 503，实际 %d: %s", code, raw)
	}
	if gotCode := errCode(t, raw); gotCode != string(apperr.CodeUnavailable) {
		t.Fatalf("错误码应为 %s，实际 %s", apperr.CodeUnavailable, gotCode)
	}
}

// TestDownloadArtifactURLRange Range 请求复用 http.ServeContent（断点续传）。
func TestDownloadArtifactURLRange(t *testing.T) {
	env := newArtifactTestEnv(t)
	env.seed(t)
	content := []byte("PK\x03\x04" + strings.Repeat("z", 100))
	env.putPackage(t, "package", "readfile", "1.0.0", content)

	ctx := context.Background()
	got, err := env.main.Artifacts().GetByKey(ctx, "package", "readfile", "1.0.0")
	if err != nil {
		t.Fatalf("取制品失败: %v", err)
	}
	req, rErr := http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/artifacts/"+got.ID+"/download", nil)
	if rErr != nil {
		t.Fatalf("构造请求失败: %v", rErr)
	}
	req.Header.Set("Authorization", "Bearer "+env.token)
	req.Header.Set("Range", "bytes=0-3")
	resp, dErr := http.DefaultClient.Do(req)
	if dErr != nil {
		t.Fatalf("Range 请求失败: %v", dErr)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("期望 206，实际 %d: %s", resp.StatusCode, raw)
	}
	if !bytes.Equal(raw, content[:4]) {
		t.Fatalf("Range 段内容不符: %q", raw)
	}
}
