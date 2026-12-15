package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"harness-go/internal/llm"
	"harness-go/internal/model"
	"harness-go/internal/netproxy"
	"harness-go/internal/secret"
	"harness-go/internal/store"
	"harness-go/pkg/toolapi"
)

// imageSlot 能力槽位种类（决定读哪个 settings 键、把模型名填进 OpenAIImages 的哪个字段）。
type imageSlot string

const (
	// imageSlotGenerate 图像生成槽位（设置 → 模型 → 图像生成，键 agent.image_model）。
	imageSlotGenerate imageSlot = "image"
	// imageSlotVision 图像理解槽位（键 agent.vision_model），recognize_image 走这里。
	imageSlotVision imageSlot = "vision"
)

// ImageProviderResolver 把 providers 表接到 toolapi.ImageProvider 端口（D 阶段收口的
// 运行时解析器，取代启动期一次性注入的环境变量快照）。
//
// 背景（2026-12 故障）：cmd/harness-go 此前只在启动期按 HARNESS_IMAGE_BASE_URL/_API_KEY
// 构造一个 OpenAIImages 注入 toolHost，完全不查 providers 表；于是用户在界面里选好
// 视觉模型既不写入任何运行时消费路径，也必须重启进程。recognize_image 就永远报
// 「图像能力未启用（未配置图像模型 provider）」。
//
// 核心设计：**每次调用动态解析**（绝不把配置在构造时缓存死），因此改完界面设置
// 下一次工具调用即生效，零重启。
//
// 解析链（诚实降级，绝不伪造结果）：
//  1. 读槽位键（Generate → agent.image_model，Describe → agent.vision_model），
//     取 `<providerID>/<modelID>`；
//  2. 按 providerID 从 providers 表精确取厂商，要求 enabled；
//  3. 解密 api_key 后构造 llm.OpenAIImages（模型名传**裸 modelID**，见 build 注释）；
//  4. 槽位为空 / 厂商不存在 / 未启用 / 解密失败 / 端点非法 ⇒ 回落 envFallback；
//  5. envFallback 也是 nil ⇒ 返回明确的「图像能力未启用」错误（不 panic、不假装成功）。
//
// 缓存：以 `providerID@updatedAt@槽位@modelID` 为键（同 ProviderResolver.build 的范式），
// 厂商被改（updatedAt 变化）即自动失效，无需显式失效通知。
type ImageProviderResolver struct {
	main        *store.MainStore
	cipher      *secret.Cipher
	logger      *slog.Logger
	envFallback toolapi.ImageProvider

	// settings 读取网络代理配置（nil = 未接线，等价于直连）。
	settings *SettingsService

	mu    sync.Mutex
	cache map[string]toolapi.ImageProvider
	// cachedProxy 上次构造缓存时使用的代理指纹（切换即整体作废旧缓存）。
	cachedProxy string
}

// SetSettings 后置注入设置服务（与 ProviderResolver.SetSettings 同一手法：
// SettingsService 晚于本解析器装配，用 setter 打破顺序依赖）。
func (r *ImageProviderResolver) SetSettings(s *SettingsService) {
	r.mu.Lock()
	r.settings = s
	r.cache = make(map[string]toolapi.ImageProvider)
	r.mu.Unlock()
}

// NewImageProviderResolver 构造图像能力解析器。
//
// envFallback 可为 nil：此时未配置槽位会返回诚实的「未启用」错误（而不是让工具崩溃）。
func NewImageProviderResolver(
	main *store.MainStore,
	cipher *secret.Cipher,
	logger *slog.Logger,
	envFallback toolapi.ImageProvider,
) *ImageProviderResolver {
	return &ImageProviderResolver{
		main:        main,
		cipher:      cipher,
		logger:      logger,
		envFallback: envFallback,
		cache:       make(map[string]toolapi.ImageProvider),
	}
}

// Generate 实现 toolapi.ImageProvider：按 agent.image_model 槽位动态解析后转发。
func (r *ImageProviderResolver) Generate(ctx context.Context, req toolapi.ImageGenRequest) (toolapi.ImageGenResult, error) {
	p, err := r.resolve(ctx, imageSlotGenerate)
	if err != nil {
		return toolapi.ImageGenResult{}, err
	}
	return p.Generate(ctx, req)
}

// Describe 实现 toolapi.ImageProvider：按 agent.vision_model 槽位动态解析后转发。
//
// recognize_image 走这条路径 —— 修复前它在无 env 配置时永远拿不到 provider。
func (r *ImageProviderResolver) Describe(ctx context.Context, req toolapi.ImageUnderstandRequest) (string, error) {
	p, err := r.resolve(ctx, imageSlotVision)
	if err != nil {
		return "", err
	}
	return p.Describe(ctx, req)
}

// resolve 解析出当前应当使用的图像能力实现（槽位命中 → 构造/复用；否则回落 env 兜底）。
func (r *ImageProviderResolver) resolve(ctx context.Context, slot imageSlot) (toolapi.ImageProvider, error) {
	settingKey, hint := slotSettingKey(slot)
	if r.main == nil {
		return r.useFallback(slot, hint, "main store 未初始化")
	}

	raw, err := r.main.Settings().Get(ctx, settingKey)
	if err != nil {
		// 未设置（ErrNotFound）与读库失败都走回落；回落前先尝试 model_caps 保守推断。
		reason := "未设置 " + settingKey
		if !errors.Is(err, store.ErrNotFound) {
			reason = "读取 " + settingKey + " 失败：" + err.Error()
		}
		return r.resolveByModelCaps(ctx, slot, reason)
	}
	var ref string
	if uErr := json.Unmarshal(raw, &ref); uErr != nil {
		return r.useFallback(slot, hint, settingKey+" 不是合法字符串")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		// 槽位为空同样先尝试 model_caps 保守推断（2026-12 故障：能力标记已勾选但槽位空）。
		return r.resolveByModelCaps(ctx, slot, settingKey+" 为空")
	}

	pid, modelID, ok := splitSlotRef(ref)
	if !ok {
		return r.useFallback(slot, hint, settingKey+" 形态非法（应为 providerID/modelID）："+ref)
	}

	p, gErr := r.main.Providers().Get(ctx, pid)
	if gErr != nil || p == nil {
		return r.useFallback(slot, hint, "槽位指向的厂商不存在："+pid)
	}
	if !p.Enabled {
		return r.useFallback(slot, hint, "槽位指向的厂商已停用："+pid)
	}
	return r.build(p, modelID, slot)
}

// capabilityCandidate 一个「按 model_caps 自动推断」的候选（厂商 + 该厂商下带目标能力的模型）。
type capabilityCandidate struct {
	provider model.Provider
	modelID  string
}

// ref 返回候选的 `<providerID>/<modelID>` 展示串（日志与错误文案用）。
func (c capabilityCandidate) ref() string { return c.provider.ID + "/" + c.modelID }

// resolveByModelCaps 在槽位**必然回落**的分支（未设置 / 为空 / 读库失败）上做保守推断：
//
//   - 恰好 1 个候选（某启用厂商下唯一一个带目标能力的模型）⇒ 复用 build 构造，并打 Info；
//   - 多个候选 ⇒ **绝不猜**，仍回落 env 兜底，但 Warn/错误文案列出候选并要求显式指定；
//   - 零候选 ⇒ 保持原回落行为，文案提示去勾选能力。
//
// 背景（2026-12 故障）：用户在「设置 → 模型」里给模型勾选了 vision 能力，但没填
// agent.vision_model 槽位，解析器只认槽位 ⇒ recognize_image 永远报「图像能力未启用」。
//
// ⚠️ 本层**只在原逻辑必然回落的位置**介入：槽位指向的厂商不存在 / 停用 / 解密失败等
// 拒绝路径一律不经过这里（绝不放宽既有拒绝语义）。
func (r *ImageProviderResolver) resolveByModelCaps(ctx context.Context, slot imageSlot, reason string) (toolapi.ImageProvider, error) {
	hint := slotHint(slot)
	// imageSlot 的取值本身就是 model_caps 的能力标记（image / vision）。
	capability := string(slot)

	list, err := r.main.Providers().List(ctx)
	if err != nil {
		// 读库失败不推断（无数据可推断），回落并如实说明。
		return r.useFallback(slot, hint, reason+"；且读取 providers 表失败，无法按 model_caps 推断："+err.Error())
	}

	cands := collectCapabilityCandidates(list, capability)
	switch len(cands) {
	case 1:
		c := cands[0]
		if r.logger != nil {
			r.logger.Info("图像能力槽位未配置，已按 model_caps 自动推断（来源=model_caps 自动推断，未经设置槽位）",
				"slot", string(slot), "capability", capability,
				"provider", c.provider.Name, "provider_id", c.provider.ID,
				"model", c.modelID, "slot_reason", reason)
		}
		p := c.provider
		return r.build(&p, c.modelID, slot)
	case 0:
		return r.useFallback(slot, hint,
			reason+"；providers 表内没有任何带 "+capability+" 能力的模型，请在「设置 → 模型」为厂商模型勾选 "+capability+" 能力，或直接指定"+hint)
	default:
		refs := make([]string, 0, len(cands))
		logRefs := make([]string, 0, len(cands))
		for _, c := range cands {
			refs = append(refs, c.provider.Name+"/"+c.modelID)
			logRefs = append(logRefs, c.ref())
		}
		if r.logger != nil {
			r.logger.Warn("检测到多个带 "+capability+" 能力的模型，无法自动推断"+hint+"槽位，请到「设置 → 模型」明确指定",
				"slot", string(slot), "capability", capability,
				"candidates", logRefs, "slot_reason", reason)
		}
		return r.useFallback(slot, hint,
			reason+"；检测到多个带 "+capability+" 能力的模型（"+strings.Join(refs, "、")+"），请在「设置 → 模型」明确指定"+hint)
	}
}

// collectCapabilityCandidates 扫描 **enabled** 厂商的 ModelCaps，收集带目标能力的
// （厂商, 模型）候选。模型 id 排序后返回，保证日志与错误文案可复现。
func collectCapabilityCandidates(list []model.Provider, capability string) []capabilityCandidate {
	var out []capabilityCandidate
	for _, p := range list {
		if !p.Enabled {
			continue // 停用厂商不参与推断（与槽位拒绝路径同语义）
		}
		ids := make([]string, 0, len(p.ModelCaps))
		for mid := range p.ModelCaps {
			ids = append(ids, mid)
		}
		sort.Strings(ids)
		for _, mid := range ids {
			if modelHasCapability(p.ModelCaps[mid], capability) {
				out = append(out, capabilityCandidate{provider: p, modelID: mid})
			}
		}
	}
	return out
}

// modelHasCapability 判断能力列表是否含目标能力（大小写与空白不敏感）。
func modelHasCapability(caps []string, capability string) bool {
	for _, c := range caps {
		if strings.EqualFold(strings.TrimSpace(c), capability) {
			return true
		}
	}
	return false
}

// build 构造（或复用缓存的）OpenAI 兼容图像能力实现。
//
// 🔴 模型名必须是**裸 modelID**：OpenAI 兼容协议里 model 字段就是模型名本身，
// 不是 `providerID/modelID` 展示串（同 ProviderResolver.Resolve 的注释所述），
// 发错形态会被上游按未知模型拒绝。
//
// 缓存键附槽位标记的原因：同一厂商同一模型可能同时被配进生成槽位与理解槽位，
// 但两者需要的字段不同（Model vs VisionModel），共用实例会把另一个槽位的模型名
// 悄悄覆盖成默认值 —— 因此键里必须区分槽位。
func (r *ImageProviderResolver) build(p *model.Provider, modelID string, slot imageSlot) (toolapi.ImageProvider, error) {
	// 代理指纹纳入缓存键：改完代理设置必须立即生效（详见 ProviderResolver.build 注释）。
	proxyRaw := ""
	if r.settings != nil {
		if enabled, url := r.settings.ProxyConfig(context.Background()); enabled {
			proxyRaw = url
		}
	}
	key := fmt.Sprintf("%s@%d@%s@%s@%s", p.ID, p.UpdatedAt, slot, modelID, proxyRaw)
	r.mu.Lock()
	if r.cachedProxy != proxyRaw {
		// 代理切换 ⇒ 旧 Transport 全部作废（图像调用同样要立刻改走新路由）。
		if len(r.cache) > 0 {
			r.cache = make(map[string]toolapi.ImageProvider)
		}
		r.cachedProxy = proxyRaw
	}
	cached, ok := r.cache[key]
	r.mu.Unlock()
	if ok && cached != nil {
		return cached, nil
	}

	apiKey := ""
	if len(p.APIKeyEnc) > 0 && r.cipher != nil {
		plain, dErr := r.cipher.Decrypt(p.APIKeyEnc)
		if dErr != nil {
			// secret.key 被替换等情形：明确告警并回落，不把坏配置塞进上游调用。
			// ⚠️ 绝不打日志明文密钥。
			if r.logger != nil {
				r.logger.Warn("图像能力厂商 api_key 解密失败，回退环境变量兜底配置",
					"provider", p.ID, "slot", string(slot), "err", dErr)
			}
			return r.useFallback(slot, slotHint(slot), "api_key 解密失败")
		}
		apiKey = string(plain)
	}

	client, cErr := netproxy.Client(proxyRaw, 0)
	if cErr != nil {
		// 代理配置无效 ⇒ 不静默直连（否则用户以为走了代理，实际裸连）。
		if r.logger != nil {
			r.logger.Warn("图像能力代理配置无效",
				"provider", p.ID, "slot", string(slot), "err", cErr)
		}
		return r.useFallback(slot, slotHint(slot), "网络代理配置无效")
	}

	cfg := llm.OpenAIImagesConfig{
		Name:       p.Name,
		BaseURL:    p.BaseURL,
		APIKey:     apiKey,
		HTTPClient: client,
	}
	switch slot {
	case imageSlotGenerate:
		cfg.Model = modelID
	case imageSlotVision:
		cfg.VisionModel = modelID
	}

	prov, bErr := llm.NewOpenAIImages(cfg)
	if bErr != nil {
		if r.logger != nil {
			r.logger.Warn("构造图像能力失败，回退环境变量兜底配置",
				"provider", p.ID, "slot", string(slot), "err", bErr)
		}
		return r.useFallback(slot, slotHint(slot), "厂商端点配置无效")
	}

	r.mu.Lock()
	r.cache[key] = prov
	r.mu.Unlock()
	if r.logger != nil {
		// 只打印厂商 / 模型 / 端点，绝不打印密钥。
		r.logger.Info("图像能力已按 providers 表解析",
			"slot", string(slot), "provider", p.Name, "model", modelID, "base_url", p.BaseURL)
	}
	return prov, nil
}

// useFallback 回落到环境变量兜底实现；兜底也为 nil 时给出诚实错误。
// 回落必须显眼（Warn）：静默降级会重现「界面配了模型但功能不生效」这类极难排查的故障。
func (r *ImageProviderResolver) useFallback(slot imageSlot, hint, reason string) (toolapi.ImageProvider, error) {
	if r.logger != nil {
		r.logger.Warn("图像能力未从 providers 表解析到可用配置，回退环境变量兜底",
			"slot", string(slot), "reason", reason)
	}
	if r.envFallback == nil {
		return nil, fmt.Errorf("图像能力未启用（未配置%s provider）：%s；请在「设置 → 模型」选择模型，或配置 HARNESS_IMAGE_BASE_URL", hint, reason)
	}
	return r.envFallback, nil
}

// cacheSize 返回缓存项数量（测试断言缓存复用行为用）。
func (r *ImageProviderResolver) cacheSize() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.cache)
}

// slotSettingKey 返回槽位对应的 settings 键与错误文案用的中文提示。
func slotSettingKey(slot imageSlot) (key, hint string) {
	if slot == imageSlotVision {
		return settingsKeyVisionModel, "视觉理解模型"
	}
	return settingsKeyImageModel, "图像生成模型"
}

// slotHint 仅取错误提示文案。
func slotHint(slot imageSlot) string {
	_, hint := slotSettingKey(slot)
	return hint
}

// splitSlotRef 拆分能力槽位的 `<providerID>/<modelID>`。
//
// 与 provider_resolver.go 的 splitModelRef 不同：槽位是**由界面写入的结构化值**，
// 形态已被 validateModelSlot 约束为必然带 `/`，因此这里只按**第一个** `/` 切分
// （模型名本身可能含 `/`，如 Qwen/Qwen-Image），两段非空即成立。
func splitSlotRef(ref string) (pid, mid string, ok bool) {
	i := strings.Index(ref, "/")
	if i <= 0 || i == len(ref)-1 {
		return "", "", false
	}
	pid = strings.TrimSpace(ref[:i])
	mid = strings.TrimSpace(ref[i+1:])
	if pid == "" || mid == "" {
		return "", "", false
	}
	return pid, mid, true
}

// 保证实现 toolapi.ImageProvider 接口（编译期断言，避免签名漂移）。
var _ toolapi.ImageProvider = (*ImageProviderResolver)(nil)
