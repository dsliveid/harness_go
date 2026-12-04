package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"harness-go/internal/model"
)

// ============ 可发布制品目录（主库 artifacts，迁移 0016） ============
//
// 定位：服务端「可发布制品」的目录仓储，天然**多版本并存**。
// 它**不承载安装状态** —— 「本机装了什么、当前启用哪个版本、回滚指针」
// 是 tool_packages 的职责（repo_market.go），两者不可合并（见 0016 头注释）。
//
// 数据流向单向：包产物 → 登记到本表。本仓储不做任何反向推导。

// ErrArtifactExists 同一 (kind, name, version) 已登记（唯一索引冲突）。
//
// 为什么单独成哨兵而不是复用 ErrConflict：上层要能把「重复发布同一版本」
// 与「其它写库失败」区分开 —— 前者通常是发布脚本可幂等跳过的正常情况，
// 后者必须报警。混用会让发布流水线在真故障时静默跳过。
var ErrArtifactExists = errors.New("store: 制品已登记")

// ArtifactRepo 制品目录仓储（主库）。
type ArtifactRepo struct{ s *MainStore }

// Artifacts 返回主库制品目录仓储。
func (s *MainStore) Artifacts() *ArtifactRepo { return &ArtifactRepo{s: s} }

// artifactColumns 制品列清单（与 scanArtifact 顺序严格一致，唯一真源）。
const artifactColumns = `id, kind, name, version, risk, install_mode, deps_json,
	entrypoint, content_hash, signature, origin, min_host_version, created_at, updated_at`

// Create 登记一条可发布制品。
//
// 约束：
//   - ID 为空时自生成（kind:name@version，稳定可读，便于发布脚本重放得到同一主键）；
//   - 时间戳在此集中裁决（与 repo_workspace.go 同风格）；
//   - 唯一索引 (kind, name, version) 冲突 → 返回 ErrArtifactExists，**不做静默覆盖**。
//     覆盖语义不该出现在发布侧：同版本重发必须显式删除再登记，否则无法回溯
//     「这一行到底是哪次发布写的」。
func (r *ArtifactRepo) Create(ctx context.Context, a *model.Artifact) error {
	if strings.TrimSpace(a.Kind) == "" || strings.TrimSpace(a.Name) == "" ||
		strings.TrimSpace(a.Version) == "" {
		return errors.New("store: 制品缺少必要字段（kind / name / version）")
	}
	if a.ID == "" {
		a.ID = artifactID(a.Kind, a.Name, a.Version)
	}
	deps := encodeArtifactDeps(a.Deps)
	now := NowMillis()
	if a.CreatedAt == 0 {
		a.CreatedAt = now
	}
	a.UpdatedAt = now

	_, err := r.s.conn().ExecContext(ctx,
		`INSERT INTO artifacts(`+artifactColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.Kind, a.Name, a.Version, string(a.Risk), a.InstallMode, deps,
		a.Entrypoint, a.ContentHash, a.Signature, string(a.Origin), a.MinHostVersion,
		a.CreatedAt, a.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: %s/%s@%s", ErrArtifactExists, a.Kind, a.Name, a.Version)
		}
		return fmt.Errorf("store: 登记制品失败: %w", err)
	}
	return nil
}

// Get 按 ID 取制品（不存在返回包装 ErrNotFound）。
func (r *ArtifactRepo) Get(ctx context.Context, id string) (*model.Artifact, error) {
	row := r.s.conn().QueryRowContext(ctx,
		`SELECT `+artifactColumns+` FROM artifacts WHERE id=?`, id)
	a, err := scanArtifact(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: 制品 %s", ErrNotFound, id)
		}
		return nil, fmt.Errorf("store: 查询制品失败: %w", err)
	}
	return &a, nil
}

// GetByKey 按 (kind, name, version) 唯一三元组取制品（不存在返回包装 ErrNotFound）。
func (r *ArtifactRepo) GetByKey(ctx context.Context, kind, name, version string) (*model.Artifact, error) {
	row := r.s.conn().QueryRowContext(ctx,
		`SELECT `+artifactColumns+` FROM artifacts WHERE kind=? AND name=? AND version=?`,
		kind, name, version)
	a, err := scanArtifact(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: 制品 %s/%s@%s", ErrNotFound, kind, name, version)
		}
		return nil, fmt.Errorf("store: 查询制品失败: %w", err)
	}
	return &a, nil
}

// List 列出制品目录；kind 为空串表示不过滤。
//
// 稳定排序（kind → name → version）：目录列表要直接喂给差量计算与界面 diff，
// 顺序抖动会制造无意义的变更噪声。版本用**语义化**比较（1.10.0 排在 1.9.0 之后），
// 故排序在内存中完成而非交给 SQL 的字典序。
func (r *ArtifactRepo) List(ctx context.Context, kind string) ([]model.Artifact, error) {
	kind = strings.TrimSpace(kind)
	var (
		rows *sql.Rows
		err  error
	)
	if kind == "" {
		rows, err = r.s.conn().QueryContext(ctx,
			`SELECT `+artifactColumns+` FROM artifacts ORDER BY kind, name`)
	} else {
		rows, err = r.s.conn().QueryContext(ctx,
			`SELECT `+artifactColumns+` FROM artifacts WHERE kind=? ORDER BY name`, kind)
	}
	if err != nil {
		return nil, fmt.Errorf("store: 列出制品失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]model.Artifact, 0, 16)
	for rows.Next() {
		a, sErr := scanArtifact(rows)
		if sErr != nil {
			return nil, fmt.Errorf("store: 解析制品行失败: %w", sErr)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 遍历制品失败: %w", err)
	}
	// 版本段按语义化补正（SQL 只按 name 粗排，同名的多个版本在此定序）。
	sortArtifactsByVersion(out)
	return out, nil
}

// ListVersions 返回某制品的**全部已发布版本**（按版本升序）。
//
// 用途：差量计算要知道「服务端能提供哪些版本」，而不只是最新版 ——
// 客户端可能停在旧版且暂不升级，服务端仍需能下发它当前这个版本。
func (r *ArtifactRepo) ListVersions(ctx context.Context, kind, name string) ([]model.Artifact, error) {
	rows, err := r.s.conn().QueryContext(ctx,
		`SELECT `+artifactColumns+` FROM artifacts WHERE kind=? AND name=?`, kind, name)
	if err != nil {
		return nil, fmt.Errorf("store: 列出制品版本失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]model.Artifact, 0, 4)
	for rows.Next() {
		a, sErr := scanArtifact(rows)
		if sErr != nil {
			return nil, fmt.Errorf("store: 解析制品行失败: %w", sErr)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 遍历制品版本失败: %w", err)
	}
	sortArtifactsByVersion(out)
	return out, nil
}

// Delete 物理删除一条制品目录记录（不存在不报错，幂等）。
//
// 为什么物理删除而非软删：artifacts 行是**可重建的派生数据**（包产物重新登记即回来），
// 保存软删标记只会让差量计算多一条「已下架但仍在目录里」的歧义分支。
func (r *ArtifactRepo) Delete(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("store: 制品 ID 不能为空")
	}
	if _, err := r.s.conn().ExecContext(ctx, `DELETE FROM artifacts WHERE id=?`, id); err != nil {
		return fmt.Errorf("store: 删除制品失败: %w", err)
	}
	return nil
}

// scanArtifact 扫描一行（顺序与 artifactColumns 严格一致）。
func scanArtifact(sc interface{ Scan(...any) error }) (model.Artifact, error) {
	var (
		a      model.Artifact
		risk   string
		origin string
		deps   sql.NullString
	)
	if err := sc.Scan(&a.ID, &a.Kind, &a.Name, &a.Version, &risk, &a.InstallMode, &deps,
		&a.Entrypoint, &a.ContentHash, &a.Signature, &origin, &a.MinHostVersion,
		&a.CreatedAt, &a.UpdatedAt); err != nil {
		return model.Artifact{}, err
	}
	a.Risk = model.Risk(risk)
	a.Origin = model.ArtifactOrigin(origin)
	a.Deps = decodeArtifactDeps(deps)
	return a, nil
}

// encodeArtifactDeps 把依赖切片编码成 deps_json（空写 '[]'，绝不写 NULL：列是 NOT NULL）。
func encodeArtifactDeps(deps []string) string {
	clean := make([]string, 0, len(deps))
	seen := make(map[string]struct{}, len(deps))
	for _, d := range deps {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		clean = append(clean, d)
	}
	if len(clean) == 0 {
		return "[]"
	}
	b, err := json.Marshal(clean)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// decodeArtifactDeps 解析 deps_json。
//
// 脏数据一律降级为 nil 而不是报错：单行历史脏数据不应让整个目录列表 500 ——
// 上层看到的「该制品无依赖」会走 blocked/install 的常规判定，不会静默放行到端侧。
func decodeArtifactDeps(raw sql.NullString) []string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw.String), &out); err != nil {
		return nil
	}
	return out
}

// artifactID 由 (kind, name, version) 派生稳定 ID。
//
// 用确定性 ID 而非随机 UUID：发布脚本重放时能得到同一主键，
// 从而让「重复登记」稳定地撞上唯一约束（返回 ErrArtifactExists），
// 而不是每次都成功插入一行副本。
func artifactID(kind, name, version string) string {
	return strings.ToLower(strings.TrimSpace(kind) + ":" +
		strings.TrimSpace(name) + "@" + strings.TrimSpace(version))
}

// isUniqueViolation 判断是否 SQLite 唯一约束冲突（modernc/sqlite 的错误文案包含该串）。
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	return strings.Contains(msg, "UNIQUE CONSTRAINT") || strings.Contains(msg, "CONSTRAINT_FAILED")
}

// sortArtifactsByVersion 按 (kind, name, 语义化 version) 稳定排序。
func sortArtifactsByVersion(list []model.Artifact) {
	// 插入排序足够（单次查询的行数是个位到百级），且无额外依赖。
	for i := 1; i < len(list); i++ {
		cur := list[i]
		j := i - 1
		for j >= 0 && artifactLess(cur, list[j]) {
			list[j+1] = list[j]
			j--
		}
		list[j+1] = cur
	}
}

// artifactLess 目录排序判据：kind → name → 语义化 version。
func artifactLess(a, b model.Artifact) bool {
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return CompareVersion(a.Version, b.Version) < 0
}

// ListLatest 列出每个 (kind, name) 的最高版本（「服务端当前可提供的最新制品」视图）。
//
// 与 ListVersions 的分工：ListVersions 给差量计算看全部历史版本（客户端可能停在旧版），
// ListLatest 给列表页看「当前推荐版本」。两者都不改库。
func (r *ArtifactRepo) ListLatest(ctx context.Context, kind string) ([]model.Artifact, error) {
	all, err := r.List(ctx, kind)
	if err != nil {
		return nil, err
	}
	latest := make(map[string]model.Artifact, len(all))
	for _, a := range all {
		key := a.Kind + "/" + a.Name
		if cur, ok := latest[key]; !ok || CompareVersion(a.Version, cur.Version) > 0 {
			latest[key] = a
		}
	}
	out := make([]model.Artifact, 0, len(latest))
	for _, a := range latest {
		out = append(out, a)
	}
	sortArtifactsByVersion(out)
	return out, nil
}

// CompareVersion 语义化版本比较（返回 -1 / 0 / 1）。
//
// 规则：按 `-` 切出预发布段（1.0.0-rc1 < 1.0.0）；主段按 `.` 逐段数值比较，
// 非数字段退化为字符串比较（兼容 2026.12 这类日期版本）；段数不同按缺省 0 补齐。
//
// 🚨 绝不用字符串比较：`"1.10.0" < "1.9.0"` 为真，会让升级永远不触发。
//
// 该函数同时被 service.artifact_plan 的差量计算复用（唯一实现，禁止第二套）。
func CompareVersion(a, b string) int {
	am, apre := splitPrerelease(a)
	bm, bpre := splitPrerelease(b)
	if c := compareDotted(am, bm); c != 0 {
		return c
	}
	switch {
	case apre == "" && bpre == "":
		return 0
	case apre == "":
		return 1 // 正式版 > 同号预发布版
	case bpre == "":
		return -1
	default:
		return strings.Compare(apre, bpre)
	}
}

// splitPrerelease 拆分主版本段与预发布段。
func splitPrerelease(v string) (main, pre string) {
	v = strings.TrimSpace(v)
	if i := strings.IndexByte(v, '-'); i >= 0 {
		return v[:i], v[i+1:]
	}
	return v, ""
}

// compareDotted 逐段比较点分版本（缺省段按 "0" 补齐）。
func compareDotted(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		x, y := "0", "0"
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		if x == y {
			continue
		}
		xn, xErr := parseUint(x)
		yn, yErr := parseUint(y)
		if xErr == nil && yErr == nil {
			if xn < yn {
				return -1
			}
			return 1
		}
		return strings.Compare(x, y)
	}
	return 0
}

// parseUint 解析非负整数段（失败返回错误，交由调用方退化处理）。
func parseUint(s string) (uint64, error) {
	if s == "" {
		return 0, errors.New("空段")
	}
	var n uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, errors.New("非数字段")
		}
		n = n*10 + uint64(c-'0')
	}
	return n, nil
}
