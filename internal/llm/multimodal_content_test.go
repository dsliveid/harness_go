package llm

// 多模态 content 数组的序列化契约测试（2026-12，「用户发了图模型看不见」修复）。
//
// 这组测试守三条铁律，任何一条被改坏都会让「图片真的送进模型」这件事静默失效：
//  1. Parts 为空 → content 必须是 **string**（逐字节兼容旧网关与前缀缓存）；
//  2. Parts 非空 → content 是数组，图片片段以 image_url + data URL 表达；
//  3. 图片字节缺失/为空 → 不构造半截片段，整体回落文本（绝不下发空数组）。

import (
	"encoding/json"
	"strings"
	"testing"
)

// tinyPNGBytes 最小合法 PNG 头（只需魔数可被嗅探为 image/png，不解码）。
var tinyPNGBytes = []byte("\x89PNG\r\n\x1a\n0000000000")

// TestBuildContentTextOnlyKeepsString 无 Parts 时必须原样退化，不留任何多模态痕迹。
func TestBuildContentTextOnlyKeepsString(t *testing.T) {
	m := Message{Role: RoleUser, Content: "纯文本"}
	got, ok := buildContent(m).(string)
	if !ok {
		t.Fatalf("Parts 为空时 content 必须是 string，得到 %T", buildContent(m))
	}
	if got != "纯文本" {
		t.Fatalf("正文被改动: %q", got)
	}
}

// TestBuildContentWithImageProducesParts 带图片时必须是数组，且 text 片段置首。
func TestBuildContentWithImageProducesParts(t *testing.T) {
	m := Message{
		Role:    RoleUser,
		Content: "识别图片",
		Parts: []ContentPart{
			{Type: ContentPartImage, Image: tinyPNGBytes, MIME: "image/png"},
		},
	}
	v := buildContent(m)
	parts, ok := v.([]oaContentPart)
	if !ok {
		t.Fatalf("带图片时必须输出片段数组，得到 %T", v)
	}
	if len(parts) != 2 {
		t.Fatalf("期望 2 个片段（text+image），得到 %d: %+v", len(parts), parts)
	}
	if parts[0].Type != "text" || parts[0].Text != "识别图片" {
		t.Fatalf("首个片段应是正文 text，得到 %+v", parts[0])
	}
	if parts[1].Type != "image_url" || parts[1].ImageURL == nil {
		t.Fatalf("第二个片段应是 image_url，得到 %+v", parts[1])
	}
	if !strings.HasPrefix(parts[1].ImageURL.URL, "data:image/png;base64,") {
		t.Fatalf("图片片段必须是 data URL，得到 %.60s", parts[1].ImageURL.URL)
	}
}

// TestBuildContentEmptyImageFallsBackToText 空字节的图片片段必须被跳过并回落文本，
// 绝不产生 content: []（多数上游会把它判为非法请求）。
func TestBuildContentEmptyImageFallsBackToText(t *testing.T) {
	m := Message{
		Role:    RoleUser,
		Content: "只有文字",
		Parts:   []ContentPart{{Type: ContentPartImage, Image: nil, MIME: "image/png"}},
	}
	if got, ok := buildContent(m).(string); !ok || got != "只有文字" {
		t.Fatalf("空图片片段必须回落为纯文本，得到 %T", buildContent(m))
	}
}

// TestBuildContentMIMESniffedWhenEmpty MIME 缺失时必须按魔数推断（不能下发 image/octet-stream）。
func TestBuildContentMIMESniffedWhenEmpty(t *testing.T) {
	m := Message{
		Role:  RoleUser,
		Parts: []ContentPart{{Type: ContentPartImage, Image: tinyPNGBytes}},
	}
	parts, ok := buildContent(m).([]oaContentPart)
	if !ok || len(parts) != 1 {
		t.Fatalf("期望单个 image 片段，得到 %T %+v", buildContent(m), parts)
	}
	if !strings.HasPrefix(parts[0].ImageURL.URL, "data:image/png;base64,") {
		t.Fatalf("MIME 未按魔数推断: %.60s", parts[0].ImageURL.URL)
	}
}

// TestBuildBodySerializesPartsAsArray 端到端校验请求体形状：content 是数组而非字符串。
//
// 这是「装配级」断言 —— 单测 buildContent 通过但 payload 仍写成字符串的情况真实存在过
// （oaMessage.Content 曾被声明为 string），因此必须从最终 body 反查。
func TestBuildBodySerializesPartsAsArray(t *testing.T) {
	p := &OpenAICompat{name: "test", baseURL: "http://127.0.0.1:1", sessionID: "s"}
	body, err := p.buildBody(ChatRequest{
		Model:  "m",
		Stream: true,
		Messages: []Message{{
			Role:    RoleUser,
			Content: "看图",
			Parts:   []ContentPart{{Type: ContentPartImage, Image: tinyPNGBytes}},
		}},
	})
	if err != nil {
		t.Fatalf("buildBody 失败: %v", err)
	}
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("请求体不是合法 JSON: %v", err)
	}
	if len(payload.Messages) != 1 {
		t.Fatalf("期望 1 条消息，得到 %d", len(payload.Messages))
	}
	raw := strings.TrimSpace(string(payload.Messages[0].Content))
	if !strings.HasPrefix(raw, "[") {
		t.Fatalf("带多模态片段时 content 必须是数组，实际: %.60s", raw)
	}
	if !strings.Contains(raw, `"image_url"`) {
		t.Fatalf("数组里必须含 image_url 片段，实际: %.120s", raw)
	}
}

// TestBuildBodyTextOnlyKeepsStringContent 纯文本请求体的 content 必须仍是字符串。
func TestBuildBodyTextOnlyKeepsStringContent(t *testing.T) {
	p := &OpenAICompat{name: "test", baseURL: "http://127.0.0.1:1", sessionID: "s"}
	body, err := p.buildBody(ChatRequest{
		Model:    "m",
		Stream:   true,
		Messages: []Message{{Role: RoleUser, Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("buildBody 失败: %v", err)
	}
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("请求体不是合法 JSON: %v", err)
	}
	raw := strings.TrimSpace(string(payload.Messages[0].Content))
	if !strings.HasPrefix(raw, `"`) {
		t.Fatalf("纯文本 content 必须是字符串（零回归），实际: %.60s", raw)
	}
}
