package api

// 对话附件端到端链路：上传 → 随 Run 提交 → 消息落库带附件元信息 → 可下载回读。
//
// 这一组测试锁死的是**用户可见的完整路径**（对话框粘贴截图）：
// 任何一环断掉（上传 404 / Run 忽略 attachments / 落库不写列 / 下载取不到字节），
// 用户看到的就是「粘贴了图但 AI 什么也没收到」，因此必须有集成级断言。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// uploadAttachmentForTest 走真实上传端点，返回 (hash, 规范化文件名)。
func uploadAttachmentForTest(t *testing.T, base, token, name, contentType string, content []byte) (string, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/attachments", bytes.NewReader(content))
	if err != nil {
		t.Fatalf("构造上传请求失败: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
	// 文件名需 URL 编码（避免非 ASCII 头乱码），与服务端解码口径一致
	req.Header.Set("X-Attachment-Name", url.QueryEscape(name))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("上传附件请求失败: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("上传应返回 201，得到 %d: %s", resp.StatusCode, raw)
	}
	var info struct {
		Hash string `json:"hash"`
		Name string `json:"name"`
		Size int64  `json:"size"`
		Mime string `json:"mime"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("解析上传响应失败: %v (%s)", err, raw)
	}
	if len(info.Hash) != 64 {
		t.Fatalf("hash 应为 64 位十六进制，得到 %q", info.Hash)
	}
	return info.Hash, info.Name
}

// 上传 → 下载回读：字节必须完全一致，且 Content-Type 按真实内容嗅探（图片能内联预览）。
func TestAttachmentUploadAndDownload(t *testing.T) {
	srv, token := newTestServer(t)
	// 最小 PNG 头（真实内容嗅探据此返回 image/png）
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("payload", 20))
	hash, name := uploadAttachmentForTest(t, srv.URL, token, "截图 1.png", "image/png", png)
	if name != "截图 1.png" {
		t.Fatalf("文件名应原样保留（中文不丢），得到 %q", name)
	}

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/"+hash, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("下载附件失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("下载应 200，得到 %d", resp.StatusCode)
	}
	// 必须是 inline（图片要在气泡里直接展出，attachment 会变成强制下载）
	if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") {
		t.Fatalf("Content-Disposition 应为 inline，得到 %q", cd)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/png") {
		t.Fatalf("Content-Type 应按内容嗅探为 image/png，得到 %q", ct)
	}
	got, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(got, png) {
		t.Fatalf("回读字节应与上传一致：len %d != %d", len(got), len(png))
	}

	// 非法 hash（路径穿越尝试）必须 400，不是 500 也不是透传
	badReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/..%2f..%2fetc%2fpasswd", nil)
	badReq.Header.Set("Authorization", "Bearer "+token)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("非法 hash 请求失败: %v", err)
	}
	defer badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest && badResp.StatusCode != http.StatusNotFound {
		t.Fatalf("非法 hash 应为 400/404，得到 %d", badResp.StatusCode)
	}
}

// 携带附件发起 Run：附件元信息必须落进用户消息，且正文仍是用户原文。
func TestCreateRunWithAttachmentsPersistsMetadata(t *testing.T) {
	srv, token := newTestServer(t)

	var sess struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "附件会话", "model_ref": "fake-model"}, http.StatusCreated, &sess)

	hash, _ := uploadAttachmentForTest(t, srv.URL, token, "shot.png", "image/png",
		[]byte("\x89PNG\r\n\x1a\n content"))

	// 发起 Run（fake provider 秒完成）
	var run struct {
		RunID string `json:"run_id"`
	}
	doJSON(t, http.MethodPost, fmt.Sprintf("%s/api/v1/sessions/%s/runs", srv.URL, sess.ID), token,
		map[string]any{
			"input":     "这张图的配色如何？",
			"model_ref": "fake-model",
			"attachments": []map[string]any{
				{"hash": hash, "name": "shot.png", "size": 20, "mime": "image/png"},
			},
		}, http.StatusAccepted, &run)
	waitRunStatus(t, srv.URL+"/api/v1", token, sess.ID, run.RunID, "completed")

	// 消息记录必须带 attachments 元信息，正文不得被附件清单污染
	var page struct {
		Items []struct {
			Role        string `json:"role"`
			Content     string `json:"content"`
			Attachments []struct {
				Hash string `json:"hash"`
				Name string `json:"name"`
				Mime string `json:"mime"`
			} `json:"attachments"`
		} `json:"items"`
	}
	doJSON(t, http.MethodGet, fmt.Sprintf("%s/api/v1/sessions/%s/messages", srv.URL, sess.ID), token,
		nil, http.StatusOK, &page)

	var found bool
	for _, m := range page.Items {
		if m.Role != "user" {
			continue
		}
		found = true
		if m.Content != "这张图的配色如何？" {
			t.Fatalf("用户消息正文必须是原文（附件清单不得混进正文），得到 %q", m.Content)
		}
		if len(m.Attachments) != 1 {
			t.Fatalf("用户消息应带 1 个附件，得到 %d", len(m.Attachments))
		}
		if m.Attachments[0].Hash != hash {
			t.Fatalf("附件 hash 不符: %q != %q", m.Attachments[0].Hash, hash)
		}
		if m.Attachments[0].Name != "shot.png" || m.Attachments[0].Mime != "image/png" {
			t.Fatalf("附件元信息落库不完整: %+v", m.Attachments[0])
		}
	}
	if !found {
		t.Fatal("未找到用户消息")
	}
}

// 只有附件、没有正文也必须能发送（粘贴截图后直接回车是主场景）。
func TestCreateRunAttachmentOnly(t *testing.T) {
	srv, token := newTestServer(t)

	var sess struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "纯附件", "model_ref": "fake-model"}, http.StatusCreated, &sess)

	hash, _ := uploadAttachmentForTest(t, srv.URL, token, "only.png", "image/png",
		[]byte("\x89PNG\r\n\x1a\n x"))

	var run struct {
		RunID string `json:"run_id"`
	}
	doJSON(t, http.MethodPost, fmt.Sprintf("%s/api/v1/sessions/%s/runs", srv.URL, sess.ID), token,
		map[string]any{
			"input":       "",
			"model_ref":   "fake-model",
			"attachments": []map[string]any{{"hash": hash, "name": "only.png"}},
		}, http.StatusAccepted, &run)
	if run.RunID == "" {
		t.Fatal("纯附件消息也应创建 Run")
	}
}

// 未上传的 hash 必须被拒（fail-closed）：绝不把死链写进消息记录。
func TestCreateRunRejectsUnknownAttachment(t *testing.T) {
	srv, token := newTestServer(t)

	var sess struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, srv.URL+"/api/v1/sessions", token,
		map[string]any{"title": "死链", "model_ref": "fake-model"}, http.StatusCreated, &sess)

	doJSON(t, http.MethodPost, fmt.Sprintf("%s/api/v1/sessions/%s/runs", srv.URL, sess.ID), token,
		map[string]any{
			"input": "hi",
			"attachments": []map[string]any{
				{"hash": strings.Repeat("a", 64), "name": "ghost.png"},
			},
		}, http.StatusBadRequest, nil)
}
