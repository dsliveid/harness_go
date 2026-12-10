package prompt

// 多模态片段装配测试（2026-12，「用户发了图模型看不见」修复）。
//
// 这组守的是 Builder 侧的装配契约，缺陷形态很具体：
//  1. UserParts 必须**真的**挂到本轮那条 user 消息上（不是被丢弃、不是挂到 system）；
//  2. 只有图片、正文为空的轮次（粘贴截图直接回车）不得因为「正文空」而整轮丢失；
//  3. 无 UserParts 时消息形态与改造前逐字段一致（零回归）。

import (
	"testing"

	"harness-go/internal/llm"
)

// tinyImg 一个非空字节切片，仅用于表达「有图片字节」。
var tinyImg = []byte("\x89PNG\r\n\x1a\n")

// TestBuildUserPartsAttachedToUserMessage 图片片段必须挂在本轮 user 消息上。
func TestBuildUserPartsAttachedToUserMessage(t *testing.T) {
	b := NewBuilder(nil, DefaultLimits())
	res := b.Build(Input{
		SystemBase: "BASE",
		UserInput:  "识别图片",
		UserParts: []llm.ContentPart{
			{Type: llm.ContentPartImage, Image: tinyImg, MIME: "image/png"},
		},
	})

	var found bool
	for _, m := range res.Request.Messages {
		if m.Role != llm.RoleUser {
			continue
		}
		if len(m.Parts) == 0 {
			continue
		}
		found = true
		if m.Content != "识别图片" {
			t.Fatalf("user 正文应保持原文，得到 %q", m.Content)
		}
		if m.Parts[0].Type != llm.ContentPartImage {
			t.Fatalf("片段类型应为 image，得到 %q", m.Parts[0].Type)
		}
	}
	if !found {
		t.Fatalf("本轮 user 消息必须携带 Parts，实际消息: %+v", res.Request.Messages)
	}
}

// TestBuildEmptyInputWithPartsStillEmitsUserMessage 只有图片、无正文时不得整轮丢失。
//
// 这是「粘贴截图直接回车」的真实场景：service 层会补一句占位正文，
// 但若有人改回「正文空就不追加 user 消息」，图片就会被静默吞掉。
func TestBuildEmptyInputWithPartsStillEmitsUserMessage(t *testing.T) {
	b := NewBuilder(nil, DefaultLimits())
	res := b.Build(Input{
		SystemBase: "BASE",
		UserInput:  "",
		UserParts: []llm.ContentPart{
			{Type: llm.ContentPartImage, Image: tinyImg, MIME: "image/png"},
		},
	})

	last := res.Request.Messages[len(res.Request.Messages)-1]
	if last.Role != llm.RoleUser {
		t.Fatalf("末条消息应为 user，得到 %q（消息数 %d）", last.Role, len(res.Request.Messages))
	}
	if len(last.Parts) != 1 {
		t.Fatalf("末条 user 消息必须带 1 个片段，得到 %d", len(last.Parts))
	}
}

// TestBuildNoPartsKeepsLegacyShape 无 Parts 时消息形态必须与改造前一致。
func TestBuildNoPartsKeepsLegacyShape(t *testing.T) {
	b := NewBuilder(nil, DefaultLimits())
	res := b.Build(Input{SystemBase: "BASE", UserInput: "你好"})

	last := res.Request.Messages[len(res.Request.Messages)-1]
	if last.Role != llm.RoleUser || last.Content != "你好" {
		t.Fatalf("纯文本轮次形态不符: %+v", last)
	}
	if len(last.Parts) != 0 {
		t.Fatalf("无 UserParts 时不得凭空产生片段，得到 %+v", last.Parts)
	}
}
