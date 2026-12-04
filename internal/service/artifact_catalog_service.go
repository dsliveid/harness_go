package service

import (
	"context"
	"errors"
	"strings"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
	"harness-go/internal/store"
)

// ============ 制品目录（发布侧只读用例） ============
//
// 职责边界（改动前必读）：
//   本服务只做「读目录 → 可选按设备标注差量动作」，**不落安装状态**。
//   「本机装了什么」是 tool_packages 与设备 capabilities 投影的职责；
//   差量判定口径**完全委托** artifact_plan.go 的 PlanInstall —— 绝不在这里
//   长出第二套版本/依赖比较规则（第二套规则 = 漂移之源，P0 的教训）。
//
// 与 ArtifactService（R4 快照 CAS 二进制寻址）的分界：
//   - ArtifactService：按 sha256 从快照 CAS 取**已产出**的二进制流；
//   - ArtifactCatalogService：回答「服务端能发布什么、这台设备该装/升什么」。

// ArtifactCatalogService 制品目录用例。
type ArtifactCatalogService struct{ main *store.MainStore }

// NewArtifactCatalogService 创建制品目录用例。
func NewArtifactCatalogService(main *store.MainStore) *ArtifactCatalogService {
	return &ArtifactCatalogService{main: main}
}

// ArtifactDelivery 一条制品的下发视图（目录行 + 该设备的差量结论）。
//
// 未指定设备时 Action 为空串、ActionKnown=false：**绝不**硬编码成 install/blocked ——
// 「没问过设备」不是任何一种安装结论。
type ArtifactDelivery struct {
	model.Artifact
	// Action 该设备应对此制品执行的动作（install / upgrade / skip / blocked）；
	// 未按设备判定时为空串。
	Action string `json:"action,omitempty"`
	// ActionKnown 是否做过设备差量判定。
	ActionKnown bool `json:"action_known"`
	// Reason 可读原因（blocked 必有；skip 给出「已是最新」）。
	Reason string `json:"reason,omitempty"`
}

// List 列出制品目录；kind 为空表示不过滤。
func (s *ArtifactCatalogService) List(ctx context.Context, kind string) ([]model.Artifact, error) {
	if s.main == nil {
		return nil, apperr.New(apperr.CodeUnavailable, "制品目录子系统未接线")
	}
	list, err := s.main.Artifacts().List(ctx, strings.TrimSpace(kind))
	if err != nil {
		return nil, apperr.Wrap(err, apperr.CodeInternal, "查询制品目录失败")
	}
	return list, nil
}

// ListVersions 返回某制品的全部已发布版本（差量计算用）。
func (s *ArtifactCatalogService) ListVersions(ctx context.Context, kind, name string) ([]model.Artifact, error) {
	if s.main == nil {
		return nil, apperr.New(apperr.CodeUnavailable, "制品目录子系统未接线")
	}
	list, err := s.main.Artifacts().ListVersions(ctx, kind, strings.TrimSpace(name))
	if err != nil {
		return nil, apperr.Wrap(err, apperr.CodeInternal, "查询制品版本失败")
	}
	return list, nil
}

// Get 按 ID 取单个制品（不存在 → not_found）。
func (s *ArtifactCatalogService) Get(ctx context.Context, id string) (*model.Artifact, error) {
	if s.main == nil {
		return nil, apperr.New(apperr.CodeUnavailable, "制品目录子系统未接线")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, apperr.New(apperr.CodeInvalidArgument, "制品 ID 不能为空")
	}
	a, err := s.main.Artifacts().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, apperr.New(apperr.CodeNotFound, "制品不存在")
		}
		return nil, apperr.Wrap(err, apperr.CodeInternal, "查询制品失败")
	}
	return a, nil
}

// Register 单向登记一条制品（包产物 → 目录）。
//
// 只做落库与错误翻译，不做任何「已装状态」推导（那是安装侧的职责）。
// 重复登记同一 (kind, name, version) → conflict，让发布方显式感知而不会静默复制。
//
// 🔴 入口守卫（不可删除）：Risk 与 Signature 必须非空，否则拒绝登记。
// 理由（P0 事故的直接教训）：
//   - 端侧 parse_risk("") 返回 BadManifest，一条空 risk 就会让整批安装 0 成功；
//   - 端侧验签要求包内 SIGNATURE 存在，空签名必然 MissingSignature；
//   - 响应体里 Signature 带 `json:"signature,omitempty"`，空值会让字段**整个消失**，
//     排查时看不到「字段在但为空」，更难定位。
//
// 守卫必须落在 Register 这个**唯一入口**上，而不是只落在某一条调用路径（如
// ArtifactRegistry.registerOne）：后续新增人工导入、扩展市场等登记来源只要走
// Register 就天然被拦住，不会把已修好的 P0 重新打开。
// 口径：**宁可不在列表里，也不下发一条必然装不上的制品。**
func (s *ArtifactCatalogService) Register(ctx context.Context, a *model.Artifact) error {
	if s.main == nil {
		return apperr.New(apperr.CodeUnavailable, "制品目录子系统未接线")
	}
	if a == nil {
		return apperr.New(apperr.CodeInvalidArgument, "制品不能为空")
	}
	if strings.TrimSpace(string(a.Risk)) == "" {
		return apperr.New(apperr.CodeInvalidArgument,
			"制品缺少 risk（风险等级），拒绝登记：端侧无法为未知风险定档，会整批拒绝")
	}
	if strings.TrimSpace(a.Signature) == "" {
		return apperr.New(apperr.CodeInvalidArgument,
			"制品缺少 signature（发布方签名），拒绝登记：端侧验签必然失败")
	}
	if err := s.main.Artifacts().Create(ctx, a); err != nil {
		if errors.Is(err, store.ErrArtifactExists) {
			return apperr.Wrap(err, apperr.CodeConflict, "该制品版本已登记")
		}
		return apperr.Wrap(err, apperr.CodeInternal, "登记制品失败")
	}
	return nil
}

// Annotate 用 PlanInstall 为目录项标注该设备的差量动作。
//
// 入参：
//   - items：目录行（通常来自 List）
//   - installed：设备已装投影（InstalledRefsFromCapabilities(caps)）
//   - hostVersion：设备宿主版本（用于 min_host_version 阻塞判定；空串表示未知 → 不阻塞）
//
// 说明：同名多版本时 PlanInstall 内部会 canonical 收敛到最高版本，
// 因此这里先按 (kind,name) 取最高版本再标注，避免同一工具在列表中
// 出现「1.0 显示 install、1.1 显示 skip」的自相矛盾。
func Annotate(items []model.Artifact, installed []InstalledRef, hostVersion string) []ArtifactDelivery {
	out := make([]ArtifactDelivery, 0, len(items))
	if len(items) == 0 {
		return out
	}
	latest := make([]model.Artifact, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	// 输入已按 (kind,name,version) 升序 → 倒序扫描即可每组取最高版本。
	for i := len(items) - 1; i >= 0; i-- {
		key := items[i].Kind + "/" + items[i].Name
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		latest = append(latest, items[i])
	}
	plans := PlanInstall(ArtifactRefsFromModels(latest), installed, hostVersion)
	byName := make(map[string]PlanItem, len(plans))
	for _, p := range plans {
		byName[strings.TrimSpace(p.Artifact.Name)] = p
	}
	for _, a := range latest {
		d := ArtifactDelivery{Artifact: a, ActionKnown: true}
		if p, ok := byName[strings.TrimSpace(a.Name)]; ok {
			d.Action = string(p.Action)
			d.Reason = p.Reason
		}
		out = append(out, d)
	}
	return out
}
