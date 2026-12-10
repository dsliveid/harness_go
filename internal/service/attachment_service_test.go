package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
)

// 附件存储的核心不变量：内容寻址去重、体积上限、hash 白名单（防穿越）。
func TestAttachmentServicePutDedupAndWhitelist(t *testing.T) {
	dir := t.TempDir()
	svc := NewAttachmentService(AttachmentServiceOptions{DataDir: dir})
	if !svc.Ready() {
		t.Fatalf("附件服务应可用: %v", svc.initErr)
	}
	content := []byte("fake-png-bytes")

	first, err := svc.Put(context.Background(), bytes.NewReader(content), "截图 1.png", "image/png")
	if err != nil {
		t.Fatalf("首次上传失败: %v", err)
	}
	if len(first.Hash) != 64 {
		t.Fatalf("hash 应为 64 位十六进制，得到 %q", first.Hash)
	}
	if first.Size != int64(len(content)) {
		t.Fatalf("size 不符: %d != %d", first.Size, len(content))
	}
	if first.Name != "截图 1.png" {
		t.Fatalf("文件名应被保留: %q", first.Name)
	}
	if first.Mime != "image/png" {
		t.Fatalf("mime 应保留调用方声明: %q", first.Mime)
	}

	// 重复上传同内容：hash 相同，且磁盘只有一份文件（去重）
	second, err := svc.Put(context.Background(), bytes.NewReader(content), "another.png", "")
	if err != nil {
		t.Fatalf("重复上传失败: %v", err)
	}
	if second.Hash != first.Hash {
		t.Fatalf("同内容必须得到同 hash: %q != %q", second.Hash, first.Hash)
	}
	// 未声明 MIME 时应按扩展名兜底（.png → image/png）
	if !strings.HasPrefix(second.Mime, "image/png") {
		t.Fatalf("未声明 mime 时应按扩展名推断，得到 %q", second.Mime)
	}

	// 分桶目录里只应有 1 个文件
	entries, err := os.ReadDir(filepath.Dir(svc.Path(first.Hash)))
	if err != nil {
		t.Fatalf("读取分桶目录失败: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("同内容不应重复落盘，实际有 %d 个文件", len(entries))
	}

	// 白名单：路径穿越/非法串一律 400
	// 注意：大写十六进制**不在**拒绝清单里 —— 设计上先 ToLower 归一化再校验，
	// 拒绝它会让「复制粘贴时大小写变化」变成莫名其妙的失败。
	for _, bad := range []string{"../etc/passwd", "", "abc", strings.Repeat("g", 64), "zz" + strings.Repeat("0", 62)} {
		if _, err := NormalizeAttachmentHash(bad); err == nil {
			t.Fatalf("非法 hash 应被拒: %q", bad)
		}
	}
	if _, err := NormalizeAttachmentHash(strings.ToUpper(first.Hash)); err != nil {
		t.Fatalf("大写 hash 应被归一化而非拒绝: %v", err)
	}
}

// 体积上限：恰好等于上限合法，超 1 字节即拒（且不留下半截文件）。
func TestAttachmentServiceMaxBytes(t *testing.T) {
	dir := t.TempDir()
	svc := NewAttachmentService(AttachmentServiceOptions{DataDir: dir, MaxBytes: 8})

	if _, err := svc.Put(context.Background(), bytes.NewReader([]byte("12345678")), "a.bin", ""); err != nil {
		t.Fatalf("恰好等于上限应允许: %v", err)
	}
	_, err := svc.Put(context.Background(), bytes.NewReader([]byte("123456789")), "b.bin", "")
	if err == nil {
		t.Fatal("超过上限必须报错")
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) || appErr.Code != apperr.CodeInvalidArgument {
		t.Fatalf("超限应返回 invalid_argument，得到 %v", err)
	}
	// tmp 目录不得残留 .part（失败路径必须清理）
	tmps, _ := os.ReadDir(filepath.Join(dir, "tmp"))
	if len(tmps) != 0 {
		t.Fatalf("失败上传不应残留临时文件，实际 %d 个", len(tmps))
	}
}

// Satisfy 必须 fail-closed：不存在的 hash 一律报错（否则历史回放就是死链）。
func TestAttachmentServiceSatisfy(t *testing.T) {
	svc := NewAttachmentService(AttachmentServiceOptions{DataDir: t.TempDir()})
	info, err := svc.Put(context.Background(), bytes.NewReader([]byte("x")), "x.txt", "text/plain")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	if missing, err := svc.Satisfy([]string{info.Hash}); err != nil || missing != "" {
		t.Fatalf("已存在的 hash 应通过校验: missing=%q err=%v", missing, err)
	}
	unknown := strings.Repeat("a", 64)
	missing, err := svc.Satisfy([]string{unknown})
	if err == nil {
		t.Fatal("不存在的 hash 必须报错")
	}
	if missing != unknown {
		t.Fatalf("应返回缺失的 hash，得到 %q", missing)
	}
}

// 附件清单渲染：必须带上文件名、体积与路径，模型才能按路径读取。
func TestFormatAttachmentLines(t *testing.T) {
	atts := []model.MessageAttachment{
		{Hash: strings.Repeat("a", 64), Name: "截图.png", Size: 2048, Mime: "image/png"},
		{Hash: strings.Repeat("b", 64), Name: "日志.txt", Size: 100, Mime: "text/plain"},
	}
	got := model.FormatAttachmentLines(atts, func(hash string) string {
		return "D:/data/attachments/" + hash[:2] + "/" + hash
	})
	for _, want := range []string{"[附件 1] 截图.png", "image/png", "2KB", "D:/data/attachments/aa/", "[附件 2] 日志.txt"} {
		if !strings.Contains(got, want) {
			t.Fatalf("渲染结果缺少 %q，实际:\n%s", want, got)
		}
	}
	// 无附件 → 空串（调用方据此不加任何前缀，避免空白污染前缀缓存）
	if model.FormatAttachmentLines(nil, nil) != "" {
		t.Fatal("无附件时应返回空串")
	}
	// 拿不到路径时降级为 hash，绝不输出空路径
	fallback := model.FormatAttachmentLines(atts[:1], nil)
	if !strings.Contains(fallback, "hash：") {
		t.Fatalf("无路径时应降级为 hash，实际: %s", fallback)
	}
}
