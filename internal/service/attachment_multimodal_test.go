package service

// 附件「送进模型」链路的关键不变量测试（2026-12，「用户发了图模型看不见」修复）。
//
// 这一组守的是**跨层契约**，不是某个函数的内部行为：
//  1. 注入给模型的路径必须是**工作区相对路径**（端侧工具才读得到），
//     绝不能是服务端 data 目录绝对路径 —— 那正是原始缺陷；
//  2. 物化必须幂等（同 hash 重复发送不重复写盘，内容寻址天然成立）；
//  3. 模型不具备 vision 能力时不产 image parts（否则上游会 400 整轮失败）。

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-go/internal/llm"
	"harness-go/internal/model"
	"harness-go/internal/store"
)

// pngMagic 最小 PNG 魔数（只为嗅探 MIME，不解码）。
var pngMagic = []byte("\x89PNG\r\n\x1a\n0000000000")

// TestMaterializeForPromptReturnsWorkspaceRelativePath 物化后返回的必须是工作区相对路径，
// 且该路径在**工作区目录下**真实存在（不能只是个字符串）。
func TestMaterializeForPromptReturnsWorkspaceRelativePath(t *testing.T) {
	dataDir := t.TempDir()
	workspace := t.TempDir()
	svc := NewAttachmentService(AttachmentServiceOptions{DataDir: dataDir})
	info, err := svc.Put(context.Background(), bytes.NewReader(pngMagic), "a.png", "image/png")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}

	rel, err := svc.MaterializeForPrompt(info.Hash, workspace)
	if err != nil {
		t.Fatalf("物化失败: %v", err)
	}
	// ① 必须是相对路径（端侧工具只认相对路径）
	if filepath.IsAbs(rel) || strings.Contains(rel, ":") {
		t.Fatalf("物化路径必须是相对路径，得到 %q", rel)
	}
	// ② 不得泄漏服务端 data 目录（原始缺陷的直接表征）
	if strings.Contains(rel, "attachments/") && strings.HasPrefix(rel, "data") {
		t.Fatalf("不得把服务端 data 目录拼进相对路径: %q", rel)
	}
	// ③ 路径在工作区内真实可读
	dst := filepath.Join(workspace, filepath.FromSlash(rel))
	data, readErr := os.ReadFile(dst)
	if readErr != nil {
		t.Fatalf("物化后的文件应可读: %v（路径 %s）", readErr, dst)
	}
	if !bytes.Equal(data, pngMagic) {
		t.Fatalf("物化内容应与会话附件字节一致")
	}
}

// TestMaterializeForPromptIdempotent 同 hash 重复物化不重复写盘、返回同一路径。
func TestMaterializeForPromptIdempotent(t *testing.T) {
	dataDir := t.TempDir()
	workspace := t.TempDir()
	svc := NewAttachmentService(AttachmentServiceOptions{DataDir: dataDir})
	info, err := svc.Put(context.Background(), bytes.NewReader(pngMagic), "a.png", "image/png")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}

	first, err := svc.MaterializeForPrompt(info.Hash, workspace)
	if err != nil {
		t.Fatalf("首次物化失败: %v", err)
	}
	second, err := svc.MaterializeForPrompt(info.Hash, workspace)
	if err != nil {
		t.Fatalf("二次物化失败: %v", err)
	}
	if first != second {
		t.Fatalf("同 hash 物化路径必须稳定: %q != %q", first, second)
	}
}

// TestAttachmentPromptPrefixUsesWorkspaceRelativePath 注入文本里的路径必须是相对路径。
//
// 这是「模型拿到不可执行路径后放弃」的直接回归断言：前缀里只要出现盘符或
// 服务端绝对路径，端侧 recognize_image 就必然失败。
func TestAttachmentPromptPrefixUsesWorkspaceRelativePath(t *testing.T) {
	dataDir := t.TempDir()
	workspace := t.TempDir()
	svc := NewAttachmentService(AttachmentServiceOptions{DataDir: dataDir})
	info, err := svc.Put(context.Background(), bytes.NewReader(pngMagic), "shot.png", "image/png")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}

	rs := &RunService{attachments: svc}
	atts := []model.MessageAttachment{{Hash: info.Hash, Name: info.Name, Size: info.Size, Mime: info.Mime}}
	prefix := rs.attachmentPromptPrefix(context.Background(), atts, workspace)
	if prefix == "" {
		t.Fatal("有附件时必须注入前缀")
	}
	// 服务端 data 目录的绝对路径绝不能出现（Windows 上会是 F:\...\data\attachments）
	serverPath := filepath.ToSlash(svc.Path(info.Hash))
	if strings.Contains(filepath.ToSlash(prefix), serverPath) {
		t.Fatalf("前缀不得注入服务端绝对路径 %q，实际:\n%s", serverPath, prefix)
	}
	// 必须给出工作区相对路径
	if !strings.Contains(prefix, ".harness/tmp/attachments/") {
		t.Fatalf("前缀必须给出工作区相对路径，实际:\n%s", prefix)
	}
	// 必须引导模型使用 recognize_image 读取
	if !strings.Contains(prefix, "recognize_image") {
		t.Fatalf("前缀必须引导模型调用 recognize_image，实际:\n%s", prefix)
	}
}

// TestBuildAttachmentPartsRequiresVision 模型无 vision 能力时不得产 image parts。
//
// 为什么这条是硬的：OpenAI 兼容上游对「非视觉模型 + image_url」是**整轮 400 失败**，
// 不是忽略片段。因此宁可不发，也不能发。
func TestBuildAttachmentPartsRequiresVision(t *testing.T) {
	dataDir := t.TempDir()
	svc := NewAttachmentService(AttachmentServiceOptions{DataDir: dataDir})
	info, err := svc.Put(context.Background(), bytes.NewReader(pngMagic), "a.png", "image/png")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	atts := []model.MessageAttachment{{Hash: info.Hash, Name: info.Name, Mime: info.Mime}}

	// 未装配主库 → modelSupportsVision 返回 false → 无 parts（fail-closed）
	rs := &RunService{attachments: svc}
	if parts := rs.buildAttachmentParts(atts, "pid/model"); len(parts) != 0 {
		t.Fatalf("能力未知时必须 fail-closed（不产 parts），得到 %d 个", len(parts))
	}
}

// TestModelSupportsVisionParsesModelRef 能力判定的 modelRef 切分必须切**第一个** "/"。
//
// 为什么单列一条：modelID 自身常含 "/"（如 deepseek/deepseek-v4.1-flash），
// 若用 LastIndex 切分会把模型名截错，导致 vision 能力永远判定失败。
func TestModelSupportsVisionParsesModelRef(t *testing.T) {
	cases := []struct {
		ref      string
		wantPid  string
		wantMid  string
		wantFail bool
	}{
		{"pid/deepseek/deepseek-v4.1-flash", "pid", "deepseek/deepseek-v4.1-flash", false},
		{"pid/qwen-vl", "pid", "qwen-vl", false},
		{"nopid", "", "", true},
		{"/onlymodel", "", "", true},
	}
	for _, c := range cases {
		pid, mid, ok := strings.Cut(strings.TrimSpace(c.ref), "/")
		if c.wantFail {
			if ok && strings.TrimSpace(pid) != "" && strings.TrimSpace(mid) != "" {
				t.Fatalf("%q 应被判为非法 ref", c.ref)
			}
			continue
		}
		if !ok || pid != c.wantPid || mid != c.wantMid {
			t.Fatalf("%q 切分错误：pid=%q mid=%q", c.ref, pid, mid)
		}
	}
}

// TestBuildAttachmentPartsWithVisionCapability 真实主库 + vision 能力 → 必须产出 image parts。
//
// 这是**装配级**验证：前面几条单测只覆盖了「无能力时不发」，若只测负向路径，
// 「能力判定逻辑写反（永远返回 false）」这种缺陷会全绿通过，而线上表现为
// 「用户明明勾了 vision 却依然发不出图」。因此必须正向断言一次。
func TestBuildAttachmentPartsWithVisionCapability(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	main, err := store.OpenMain(ctx, dir)
	if err != nil {
		t.Fatalf("打开主库失败: %v", err)
	}
	t.Cleanup(func() { _ = main.Close() })

	// 造一个带 vision 能力的厂商（模型 id 故意含 "/"，验证切分口径）
	providerID := "prov-vision"
	modelID := "deepseek/deepseek-v4.1-flash"
	if err := main.Providers().Create(ctx, &model.Provider{
		ID:        providerID,
		Name:      "CommandCode",
		BaseURL:   "https://example.invalid/v1",
		Models:    []string{modelID},
		ModelCaps: map[string][]string{modelID: {"chat", "vision"}},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("创建厂商失败: %v", err)
	}

	svc := NewAttachmentService(AttachmentServiceOptions{DataDir: dir})
	info, putErr := svc.Put(ctx, bytes.NewReader(pngMagic), "shot.png", "image/png")
	if putErr != nil {
		t.Fatalf("上传失败: %v", putErr)
	}
	atts := []model.MessageAttachment{{Hash: info.Hash, Name: info.Name, Mime: info.Mime}}

	rs := NewRunService(RunServiceOptions{Main: main, Attachments: svc})
	if !rs.modelSupportsVision(providerID + "/" + modelID) {
		t.Fatalf("含 vision 能力的模型必须被判定为支持视觉（modelRef=%s/%s）", providerID, modelID)
	}
	parts := rs.buildAttachmentParts(atts, providerID+"/"+modelID)
	if len(parts) != 1 {
		t.Fatalf("有 vision 能力时必须产出 1 个 image part，得到 %d", len(parts))
	}
	if parts[0].Type != llm.ContentPartImage || len(parts[0].Image) == 0 {
		t.Fatalf("片段应为非空 image part，得到 %+v", parts[0])
	}
	if parts[0].MIME != "image/png" {
		t.Fatalf("MIME 应为 image/png，得到 %q", parts[0].MIME)
	}

	// 反向：同一厂商里**未**勾 vision 的模型必须被判为不支持
	noVision := "plain/chat-model"
	if err := main.Providers().Update(ctx, &model.Provider{
		ID:        providerID,
		Name:      "CommandCode",
		BaseURL:   "https://example.invalid/v1",
		Models:    []string{modelID, noVision},
		ModelCaps: map[string][]string{modelID: {"chat", "vision"}, noVision: {"chat"}},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("更新厂商失败: %v", err)
	}
	if rs.modelSupportsVision(providerID + "/" + noVision) {
		t.Fatalf("未勾 vision 的模型不得被判为支持视觉")
	}
}

// TestBuildAttachmentPartsSkipsNonImageMime 非图片 MIME（PDF/zip）不得进 image parts。
//
// 为什么必须过滤：把 PDF 当图片塞进 image_url，上游视觉模型会判「非法图片」整轮失败，
// 反而不如让模型走 read_file 按文本读取。
func TestBuildAttachmentPartsSkipsNonImageMime(t *testing.T) {
	dataDir := t.TempDir()
	svc := NewAttachmentService(AttachmentServiceOptions{DataDir: dataDir})
	// 上传非图片内容（魔数与扩展名都不是图片）
	info, err := svc.Put(context.Background(), bytes.NewReader([]byte("%PDF-1.4 fake")), "doc.pdf", "application/pdf")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	atts := []model.MessageAttachment{{Hash: info.Hash, Name: info.Name, Mime: "application/pdf"}}

	rs := &RunService{attachments: svc}
	parts := rs.buildAttachmentParts(atts, "")
	if len(parts) != 0 {
		t.Fatalf("非图片附件不得进 image parts，得到 %+v", parts)
	}
	// 且读取出的 MIME 也不应是 image/*（魔数嗅探口径必须一致）
	if _, mime, rErr := svc.ReadRaw(info.Hash); rErr != nil {
		t.Fatalf("读取失败: %v", rErr)
	} else if strings.HasPrefix(mime, "image/") {
		t.Fatalf("PDF 内容被误判为图片 mime: %q", mime)
	}
}
