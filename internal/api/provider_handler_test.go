package api

import (
	"net/http"
	"testing"
)

// providerCapsDTO 厂商出参里本用例关心的最小字段集（model_caps 为 map，缺省时不出现在 JSON 中）。
type providerCapsDTO struct {
	ID        string              `json:"id"`
	Name      string              `json:"name"`
	Models    []string            `json:"models"`
	ModelCaps map[string][]string `json:"model_caps"`
}

// providerCapsList 厂商列表出参。
type providerCapsList struct {
	Items []providerCapsDTO `json:"items"`
}

// capsEqual 比较两个「模型 id → 能力列表」映射（顺序敏感，能力列表本身有序）。
func capsEqual(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if av[i] != bv[i] {
				return false
			}
		}
	}
	return true
}

// TestProviderModelCapsRoundTrip 带 model_caps 创建厂商 → GET 列表能原样读回。
//
// 这是「为对话模型设置视觉能力勾选后刷新即丢失」的回归守卫：能力必须真正落库，
// 而不是被扁平化丢弃（旧实现 models 只有字符串，capabilities 无处存放）。
func TestProviderModelCapsRoundTrip(t *testing.T) {
	srv, token := newTestServer(t)
	base := srv.URL + "/api/v1"

	wantCaps := map[string][]string{
		"qwen2.5-vl-7b":  {"chat", "vision"},
		"qwen2.5-7b":     {"chat"},
		"flux-1-schnell": {"image"},
	}

	// ① 创建时提交能力映射
	var created providerCapsDTO
	doJSON(t, http.MethodPost, base+"/providers", token, map[string]any{
		"name":       "多模态厂商",
		"base_url":   "http://127.0.0.1:8000/v1",
		"api_key":    "sk-secret-value",
		"models":     []string{"qwen2.5-vl-7b", "qwen2.5-7b", "flux-1-schnell"},
		"model_caps": wantCaps,
	}, http.StatusCreated, &created)
	if created.ID == "" {
		t.Fatalf("厂商创建失败: %+v", created)
	}
	if !capsEqual(created.ModelCaps, wantCaps) {
		t.Fatalf("创建响应中的 model_caps 不符: 期望 %v，得到 %v", wantCaps, created.ModelCaps)
	}

	// ② 列表回读：能力必须从库里读出来（而不是靠请求体回显）
	var list providerCapsList
	doJSON(t, http.MethodGet, base+"/providers", token, nil, http.StatusOK, &list)
	if len(list.Items) != 1 {
		t.Fatalf("期望 1 个厂商，得到 %d", len(list.Items))
	}
	if !capsEqual(list.Items[0].ModelCaps, wantCaps) {
		t.Fatalf("列表回读的 model_caps 不符: 期望 %v，得到 %v", wantCaps, list.Items[0].ModelCaps)
	}
	// models 仍是纯字符串数组（未被结构改造破坏）
	if len(list.Items[0].Models) != 3 || list.Items[0].Models[0] != "qwen2.5-vl-7b" {
		t.Fatalf("models 列表被破坏: %v", list.Items[0].Models)
	}
}

// TestProviderLegacyRequestWithoutModelCaps 旧式请求（不传 model_caps）必须照常创建成功，
// 且能力为空 —— 迁移 0019 之前的存量/旧前端提交体不允许因为新字段而 400。
func TestProviderLegacyRequestWithoutModelCaps(t *testing.T) {
	srv, token := newTestServer(t)
	base := srv.URL + "/api/v1"

	var created providerCapsDTO
	doJSON(t, http.MethodPost, base+"/providers", token, map[string]any{
		"name":     "旧式厂商",
		"base_url": "http://127.0.0.1:8000/v1",
		"models":   []string{"gpt-4o-mini"},
	}, http.StatusCreated, &created)
	if created.ID == "" {
		t.Fatalf("旧式请求创建失败: %+v", created)
	}
	if len(created.ModelCaps) != 0 {
		t.Fatalf("未提交能力时应为空，得到 %v", created.ModelCaps)
	}

	var list providerCapsList
	doJSON(t, http.MethodGet, base+"/providers", token, nil, http.StatusOK, &list)
	if len(list.Items) != 1 {
		t.Fatalf("期望 1 个厂商，得到 %d", len(list.Items))
	}
	if len(list.Items[0].ModelCaps) != 0 {
		t.Fatalf("库内能力应为空 map，得到 %v", list.Items[0].ModelCaps)
	}
	if len(list.Items[0].Models) != 1 || list.Items[0].Models[0] != "gpt-4o-mini" {
		t.Fatalf("models 解析异常: %v", list.Items[0].Models)
	}
}

// TestProviderUpdateKeepsModelCapsWhenOmitted 局部更新（不传 model_caps）不得清空已存能力。
//
// 语义与 Models 对齐：nil = 本次未提供（保留），非 nil = 显式覆盖。
// 否则前端「只改名字」的一次 PATCH 就会把视觉能力设置再次抹掉。
func TestProviderUpdateKeepsModelCapsWhenOmitted(t *testing.T) {
	srv, token := newTestServer(t)
	base := srv.URL + "/api/v1"

	wantCaps := map[string][]string{"qwen2.5-vl-7b": {"chat", "vision"}}

	var created providerCapsDTO
	doJSON(t, http.MethodPost, base+"/providers", token, map[string]any{
		"name":       "厂商",
		"base_url":   "http://127.0.0.1:8000/v1",
		"models":     []string{"qwen2.5-vl-7b"},
		"model_caps": wantCaps,
	}, http.StatusCreated, &created)

	// 只改名字，不提交 model_caps
	doJSON(t, http.MethodPatch, base+"/providers/"+created.ID, token, map[string]any{
		"name":    "厂商改名",
		"enabled": true,
	}, http.StatusOK, nil)

	var list providerCapsList
	doJSON(t, http.MethodGet, base+"/providers", token, nil, http.StatusOK, &list)
	if len(list.Items) != 1 {
		t.Fatalf("期望 1 个厂商，得到 %d", len(list.Items))
	}
	if !capsEqual(list.Items[0].ModelCaps, wantCaps) {
		t.Fatalf("局部更新后能力被清空: 期望 %v，得到 %v", wantCaps, list.Items[0].ModelCaps)
	}
}
