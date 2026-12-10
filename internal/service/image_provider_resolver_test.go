package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"harness-go/internal/model"
	"harness-go/internal/store"
	"harness-go/pkg/toolapi"
)

// stubImageProvider 桩图像能力实现，用于断言「回落 envFallback 时确实被调用」。
type stubImageProvider struct {
	mu       sync.Mutex
	genCalls int
	descCall int
}

func (s *stubImageProvider) Generate(_ context.Context, _ toolapi.ImageGenRequest) (toolapi.ImageGenResult, error) {
	s.mu.Lock()
	s.genCalls++
	s.mu.Unlock()
	return toolapi.ImageGenResult{Data: []byte("stub"), MIME: "image/png", Model: "env-model"}, nil
}

func (s *stubImageProvider) Describe(_ context.Context, _ toolapi.ImageUnderstandRequest) (string, error) {
	s.mu.Lock()
	s.descCall++
	s.mu.Unlock()
	return "from-env-fallback", nil
}

// newTestMainStore 打开一个临时主库（Windows 下 TempDir 清理需先关句柄，故注册 Cleanup）。
func newTestMainStore(t *testing.T) *store.MainStore {
	t.Helper()
	ctx := context.Background()
	main, err := store.OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("打开主库失败: %v", err)
	}
	t.Cleanup(func() { _ = main.Close() })
	return main
}

// TestImageProviderResolverNoSlotNoFallback 槽位未设置 + env 兜底为 nil ⇒
// 必须返回诚实的「未启用」错误（绝不 panic、绝不伪造结果）。
func TestImageProviderResolverNoSlotNoFallback(t *testing.T) {
	ctx := context.Background()
	main := newTestMainStore(t)
	r := NewImageProviderResolver(main, nil, nil, nil)

	if _, err := r.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("x"), MIME: "image/png"}); err == nil {
		t.Fatal("槽位未设置且无 env 兜底时 Describe 必须返回错误")
	} else if !strings.Contains(err.Error(), "图像能力未启用") {
		t.Fatalf("错误文案应明确说明未启用，得到: %v", err)
	}
	if _, err := r.Generate(ctx, toolapi.ImageGenRequest{Prompt: "cat"}); err == nil {
		t.Fatal("槽位未设置且无 env 兜底时 Generate 必须返回错误")
	}

	// main 为 nil（模拟主库未注入）也必须诚实报错而不是 panic。
	rNil := NewImageProviderResolver(nil, nil, nil, nil)
	if _, err := rNil.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("x")}); err == nil {
		t.Fatal("main 为 nil 时应返回错误")
	}
}

// TestImageProviderResolverUnknownProviderFallsBack 槽位指向不存在的厂商 ⇒
// 回落 envFallback（并断言桩确实被调用，防止「解析失败就静默不干活」）。
func TestImageProviderResolverUnknownProviderFallsBack(t *testing.T) {
	ctx := context.Background()
	main := newTestMainStore(t)
	setSlot(t, ctx, main, settingsKeyVisionModel, "does-not-exist/gpt-4o-mini")

	stub := &stubImageProvider{}
	r := NewImageProviderResolver(main, nil, nil, stub)

	got, err := r.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("x"), MIME: "image/png"})
	if err != nil {
		t.Fatalf("厂商不存在时应回落 env 兜底而不是报错: %v", err)
	}
	if got != "from-env-fallback" {
		t.Fatalf("应返回 env 兜底结果，得到 %q", got)
	}
	if stub.descCall != 1 {
		t.Fatalf("env 兜底应被调用 1 次，实际 %d 次", stub.descCall)
	}

	// 槽位为空同样回落。
	setSlot(t, ctx, main, settingsKeyImageModel, "")
	if _, err := r.Generate(ctx, toolapi.ImageGenRequest{Prompt: "cat"}); err != nil {
		t.Fatalf("图像生成槽位为空时应回落 env 兜底: %v", err)
	}
	if stub.genCalls != 1 {
		t.Fatalf("env 兜底 Generate 应被调用 1 次，实际 %d 次", stub.genCalls)
	}
}

// TestImageProviderResolverUsesProviderTable 槽位指向启用厂商 ⇒ 用假上游严格断言
// 请求体里的 model 字段是**裸 modelID**（不是 `providerID/modelID` 展示串）。
func TestImageProviderResolverUsesProviderTable(t *testing.T) {
	ctx := context.Background()

	var (
		mu       sync.Mutex
		gotModel []string
		gotPath  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		gotModel = append(gotModel, body.Model)
		gotPath = append(gotPath, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"一只橘猫"}}]}`))
	}))
	defer srv.Close()

	main := newTestMainStore(t)
	svc := NewProviderService(ProviderServiceOptions{Main: main})
	p, err := svc.Create(ctx, model.Provider{
		Name:    "vision-vendor",
		BaseURL: srv.URL,
		Models:  []string{"Qwen/Qwen-VL-Plus"},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("创建厂商失败: %v", err)
	}

	// 模型名含 `/`，验证只按第一个 `/` 切分厂商 ID。
	slot := p.ID + "/Qwen/Qwen-VL-Plus"
	setSlot(t, ctx, main, settingsKeyVisionModel, slot)

	r := NewImageProviderResolver(main, nil, nil, nil)
	text, err := r.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("\x89PNG"), MIME: "image/png"})
	if err != nil {
		t.Fatalf("命中启用厂商时 Describe 应成功: %v", err)
	}
	if text != "一只橘猫" {
		t.Fatalf("应透传上游回复，得到 %q", text)
	}

	// 二次调用：缓存的是 **provider 实例**（避免重复解密 api_key 与重建 HTTP 客户端），
	// 不是响应，所以上游仍会收到请求；这里断言缓存确实复用了同一实例。
	before := r.cacheSize()
	if _, err := r.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("\x89PNG"), MIME: "image/png"}); err != nil {
		t.Fatalf("第二次 Describe 失败: %v", err)
	}
	if after := r.cacheSize(); after != before {
		t.Fatalf("同一配置的第二次调用不应新增缓存项（%d → %d）", before, after)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotModel) == 0 {
		t.Fatal("上游未收到任何请求")
	}
	for _, m := range gotModel {
		if m != "Qwen/Qwen-VL-Plus" {
			t.Fatalf("请求体 model 必须是裸 modelID，得到 %q", m)
		}
		if strings.Contains(m, p.ID) {
			t.Fatalf("请求体 model 不得包含厂商 ID 前缀，得到 %q", m)
		}
	}
	if !strings.HasSuffix(gotPath[0], "/chat/completions") {
		t.Fatalf("Describe 应走 /chat/completions，实际 %q", gotPath[0])
	}
}

// TestImageProviderResolverDisabledProviderFallsBack 槽位指向**停用**厂商 ⇒ 回落 env 兜底。
func TestImageProviderResolverDisabledProviderFallsBack(t *testing.T) {
	ctx := context.Background()
	main := newTestMainStore(t)
	svc := NewProviderService(ProviderServiceOptions{Main: main})
	p, err := svc.Create(ctx, model.Provider{
		Name:    "off-vendor",
		BaseURL: "https://off.example.com",
		Models:  []string{"m1"},
		Enabled: false,
	})
	if err != nil {
		t.Fatalf("创建停用厂商失败: %v", err)
	}
	setSlot(t, ctx, main, settingsKeyVisionModel, p.ID+"/m1")

	stub := &stubImageProvider{}
	r := NewImageProviderResolver(main, nil, nil, stub)
	if _, err := r.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("x")}); err != nil {
		t.Fatalf("停用厂商应回落 env 兜底: %v", err)
	}
	if stub.descCall != 1 {
		t.Fatalf("停用厂商时 env 兜底应被调用，实际 %d 次", stub.descCall)
	}
}

// TestValidateModelSlot 覆盖三个能力槽位的形态校验："" 或 providerID/modelID。
func TestValidateModelSlot(t *testing.T) {
	cases := []struct {
		value   string
		wantErr bool
	}{
		{`""`, false},
		{`"pv_1/gpt-image-1"`, false},
		{`"0123456789abcdef0123456789abcdef/Qwen/Qwen-Image"`, false},
		{`"plain-model"`, true},
		{`"pid/"`, true},
		{`"/model"`, true},
		{`123`, true},
	}
	for _, key := range []string{settingsKeyVisionModel, settingsKeyImageModel, settingsKeyDecisionModel} {
		fn := settingsValidators[key]
		if fn == nil {
			t.Fatalf("%s 缺少值域校验器", key)
		}
		if !settingsWhitelist[key] {
			t.Fatalf("%s 未加入 settingsWhitelist（Patch 会 400）", key)
		}
		for _, c := range cases {
			err := fn(json.RawMessage(c.value))
			if c.wantErr && err == nil {
				t.Fatalf("%s 校验 %s 应报错", key, c.value)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("%s 校验 %s 不应报错: %v", key, c.value, err)
			}
		}
	}
}

// setSlot 写入能力模型槽位设置。
func setSlot(t *testing.T, ctx context.Context, main *store.MainStore, key, ref string) {
	t.Helper()
	raw, _ := json.Marshal(ref)
	if err := main.Settings().Set(ctx, key, raw); err != nil {
		t.Fatalf("写入槽位 %s 失败: %v", key, err)
	}
}

// ============ model_caps 槽位自动推断（2026-12 故障修复） ============

// newCapsChatServer 起一个假的 /chat/completions 上游，回显固定文本；
// 用于断言「推断出的 provider 真的被调用、且 model 字段是裸 modelID」。
func newCapsChatServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var (
		mu     sync.Mutex
		models []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		models = append(models, body.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"推断出的视觉模型"}}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, 0, len(models))
		return append(out, models...)
	}
}

// TestImageProviderResolverInfersSingleVisionCandidate 槽位未设置 + providers 里**恰好一个**
// 带 vision 能力的启用模型 ⇒ 自动推断成功（且请求体 model 为裸 modelID），不打 env 兜底。
func TestImageProviderResolverInfersSingleVisionCandidate(t *testing.T) {
	ctx := context.Background()
	srv, models := newCapsChatServer(t)

	main := newTestMainStore(t)
	svc := NewProviderService(ProviderServiceOptions{Main: main})
	p, err := svc.Create(ctx, model.Provider{
		Name:    "auto-vision",
		BaseURL: srv.URL,
		Models:  []string{"deepseek-v4.1-flash"},
		ModelCaps: map[string][]string{
			"deepseek-v4.1-flash": {"chat", "vision"},
			"plain-text-model":    {"chat"},
		},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("创建厂商失败: %v", err)
	}

	stub := &stubImageProvider{}
	r := NewImageProviderResolver(main, nil, nil, stub)
	text, err := r.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("\x89PNG"), MIME: "image/png"})
	if err != nil {
		t.Fatalf("单 vision 候选时应按 model_caps 推断成功（不回落）: %v", err)
	}
	if text != "推断出的视觉模型" {
		t.Fatalf("应由推断出的 provider 返回上游结果，得到 %q", text)
	}
	if stub.descCall != 0 {
		t.Fatalf("推断成功时不应回落 env 兜底，实际调用 %d 次", stub.descCall)
	}
	got := models()
	if len(got) != 1 || got[0] != "deepseek-v4.1-flash" {
		t.Fatalf("上游 model 必须是推断出的裸 modelID，得到 %v", got)
	}
	if strings.Contains(got[0], p.ID) {
		t.Fatalf("请求体 model 不得含厂商 ID 前缀，得到 %q", got[0])
	}
}

// TestImageProviderResolverMultipleVisionCandidatesDoNotGuess 多个带 vision 能力的模型 ⇒
// **不猜**，回落 env 兜底；无兜底时错误文案必须列出候选并要求显式指定。
func TestImageProviderResolverMultipleVisionCandidatesDoNotGuess(t *testing.T) {
	ctx := context.Background()
	main := newTestMainStore(t)
	svc := NewProviderService(ProviderServiceOptions{Main: main})
	for i, caps := range []map[string][]string{
		{"vision-a": {"chat", "vision"}},
		{"vision-b": {"vision"}},
	} {
		if _, err := svc.Create(ctx, model.Provider{
			Name:      []string{"vendor-a", "vendor-b"}[i],
			BaseURL:   "https://v" + []string{"a", "b"}[i] + ".example.com",
			Models:    []string{},
			ModelCaps: caps,
			Enabled:   true,
		}); err != nil {
			t.Fatalf("创建厂商失败: %v", err)
		}
	}

	// ① 有 env 兜底 ⇒ 回落兜底并被真正调用（绝不静默换成某个候选）。
	stub := &stubImageProvider{}
	r := NewImageProviderResolver(main, nil, nil, stub)
	if _, err := r.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("\x89PNG")}); err != nil {
		t.Fatalf("多候选时应回落 env 兜底而不是报错: %v", err)
	}
	if stub.descCall != 1 {
		t.Fatalf("多候选时应回落 env 兜底，实际调用 %d 次", stub.descCall)
	}
	if n := r.cacheSize(); n != 0 {
		t.Fatalf("多候选不应构造任何 provider（缓存应为空），实际 %d 项", n)
	}

	// ② 无兜底 ⇒ 诚实错误，文案点名「多个」并列出候选。
	rNoFallback := NewImageProviderResolver(main, nil, nil, nil)
	_, err := rNoFallback.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("\x89PNG")})
	if err == nil {
		t.Fatal("多候选且无 env 兜底时必须返回错误")
	}
	if !strings.Contains(err.Error(), "多个带 vision 能力的模型") {
		t.Fatalf("错误文案应点明检测到多个候选，得到: %v", err)
	}
	for _, want := range []string{"vision-a", "vision-b", "设置 → 模型"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误文案缺少 %q，得到: %v", want, err)
		}
	}
}

// TestImageProviderResolverNoVisionCandidateFallsBack 零候选（只有 chat 能力标记）⇒
// 保持回落；无兜底时文案提示去勾选能力，绝不伪造结果。
func TestImageProviderResolverNoVisionCandidateFallsBack(t *testing.T) {
	ctx := context.Background()
	main := newTestMainStore(t)
	svc := NewProviderService(ProviderServiceOptions{Main: main})
	if _, err := svc.Create(ctx, model.Provider{
		Name:      "chat-only",
		BaseURL:   "https://chat-only.example.com",
		Models:    []string{"m"},
		ModelCaps: map[string][]string{"m": {"chat"}},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("创建厂商失败: %v", err)
	}

	stub := &stubImageProvider{}
	r := NewImageProviderResolver(main, nil, nil, stub)
	if _, err := r.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("\x89PNG")}); err != nil {
		t.Fatalf("零候选时应回落 env 兜底: %v", err)
	}
	if stub.descCall != 1 {
		t.Fatalf("零候选时应回落 env 兜底，实际 %d 次", stub.descCall)
	}

	rNoFallback := NewImageProviderResolver(main, nil, nil, nil)
	_, err := rNoFallback.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("\x89PNG")})
	if err == nil || !strings.Contains(err.Error(), "没有任何带 vision 能力的模型") {
		t.Fatalf("零候选且无兜底时应提示勾选 vision 能力，得到: %v", err)
	}
}

// TestImageProviderResolverInfersImageSlotByCaps 生成槽位同理：按 image 能力推断，
// 且必须落到 cfg.Model（/images/generations 请求体）而不是 VisionModel。
func TestImageProviderResolverInfersImageSlotByCaps(t *testing.T) {
	ctx := context.Background()

	var (
		mu     sync.Mutex
		models []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/images/generations") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		models = append(models, body.Model)
		mu.Unlock()
		// 1x1 PNG 的 base64。
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFAAH/q842iQAAAABJRU5ErkJggg=="}]}`))
	}))
	defer srv.Close()

	main := newTestMainStore(t)
	capSvc := NewProviderService(ProviderServiceOptions{Main: main})
	if _, err := capSvc.Create(ctx, model.Provider{
		Name:      "img-vendor",
		BaseURL:   srv.URL,
		Models:    []string{"flux-1-schnell"},
		ModelCaps: map[string][]string{"flux-1-schnell": {"image"}},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("创建厂商失败: %v", err)
	}

	stub := &stubImageProvider{}
	r := NewImageProviderResolver(main, nil, nil, stub)
	res, err := r.Generate(ctx, toolapi.ImageGenRequest{Prompt: "cat"})
	if err != nil {
		t.Fatalf("单 image 候选时应按 model_caps 推断成功: %v", err)
	}
	if res.Model != "flux-1-schnell" {
		t.Fatalf("推断出的生成模型应为 flux-1-schnell，得到 %q", res.Model)
	}
	if stub.genCalls != 0 {
		t.Fatalf("推断成功时不应回落 env 兜底，实际 %d 次", stub.genCalls)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(models) != 1 || models[0] != "flux-1-schnell" {
		t.Fatalf("/images/generations 请求体 model 应为裸 modelID，得到 %v", models)
	}
}

// TestImageProviderResolverRejectedSlotDoesNotInfer 既有拒绝路径不受推断层影响：
// 槽位指向停用厂商时，即使表里存在唯一 vision 候选也**不得**改用它（无 env 兜底即报错）。
func TestImageProviderResolverRejectedSlotDoesNotInfer(t *testing.T) {
	ctx := context.Background()
	main := newTestMainStore(t)
	svc := NewProviderService(ProviderServiceOptions{Main: main})

	off, err := svc.Create(ctx, model.Provider{
		Name:      "off-vendor",
		BaseURL:   "https://off.example.com",
		Models:    []string{"m1"},
		ModelCaps: map[string][]string{"m1": {"vision"}},
		Enabled:   false,
	})
	if err != nil {
		t.Fatalf("创建停用厂商失败: %v", err)
	}
	// 另有一个启用的唯一 vision 候选，用于证明拒绝路径**不会**去推断它。
	if _, err := svc.Create(ctx, model.Provider{
		Name:      "on-vendor",
		BaseURL:   "https://on.example.com",
		Models:    []string{"vlm"},
		ModelCaps: map[string][]string{"vlm": {"vision"}},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("创建启用厂商失败: %v", err)
	}
	setSlot(t, ctx, main, settingsKeyVisionModel, off.ID+"/m1")

	r := NewImageProviderResolver(main, nil, nil, nil)
	_, rErr := r.Describe(ctx, toolapi.ImageUnderstandRequest{Image: []byte("\x89PNG")})
	if rErr == nil {
		t.Fatal("槽位指向停用厂商时应如实报错，不得偷偷改用推断候选")
	}
	if !strings.Contains(rErr.Error(), "已停用") {
		t.Fatalf("错误应保留既有的「已停用」语义，得到: %v", rErr)
	}
	if r.cacheSize() != 0 {
		t.Fatalf("拒绝路径不得构造 provider，缓存应空，实际 %d 项", r.cacheSize())
	}
}

