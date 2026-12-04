package store

import (
	"context"
	"errors"
	"testing"

	"harness-go/internal/model"
)

// ============ 迁移 0016：artifacts 表的字段 / 索引 / 唯一约束 ============

// 表存在、全部列齐备、(kind,name,version) 唯一索引生效、且**不建安装侧表**。
func TestMainArtifactsMigration(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()

	var cnt int
	if err := m.conn().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='artifacts'`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatal("主库缺少 artifacts 表")
	}

	// 与 0016_artifacts.sql 的列逐项对齐。
	for _, col := range []string{"id", "kind", "name", "version", "risk", "install_mode",
		"deps_json", "entrypoint", "content_hash", "signature", "origin",
		"min_host_version", "created_at", "updated_at"} {
		var c int
		if err := m.conn().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM pragma_table_info('artifacts') WHERE name=?`, col).Scan(&c); err != nil {
			t.Fatal(err)
		}
		if c != 1 {
			t.Fatalf("artifacts 缺少列 %s", col)
		}
	}

	// 索引三件套必须存在（唯一索引是「多版本并存」语义的守门人）。
	for _, idx := range []string{"idx_artifacts_kind_name_version", "idx_artifacts_name", "idx_artifacts_kind"} {
		var c int
		if err := m.conn().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&c); err != nil {
			t.Fatal(err)
		}
		if c != 1 {
			t.Fatalf("artifacts 缺少索引 %s", idx)
		}
	}
	// 唯一索引必须真的是 UNIQUE（防被改成普通索引后「同版本可重复登记」静默放行）。
	var uniq int
	if err := m.conn().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_index_list('artifacts') WHERE name='idx_artifacts_kind_name_version' AND "unique"=1`).
		Scan(&uniq); err != nil {
		t.Fatal(err)
	}
	if uniq != 1 {
		t.Fatal("idx_artifacts_kind_name_version 必须是 UNIQUE 索引")
	}

	// 安装侧表**本轮不得存在**（属 P2/P4，提前建会让状态机与端侧回执分裂）。
	for _, tbl := range []string{"device_artifacts", "artifact_installs"} {
		var c int
		if err := m.conn().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&c); err != nil {
			t.Fatal(err)
		}
		if c != 0 {
			t.Fatalf("安装侧表 %s 不应在本轮创建", tbl)
		}
	}
}

// Create + GetByKey 往返：含 Deps 的 JSON 编解码（Deps 必须是 []string，不是字符串）。
func TestArtifactRepoCreateGetByKeyRoundTrip(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()
	repo := m.Artifacts()

	in := model.Artifact{
		Kind: "package", Name: "readfile", Version: "1.2.3",
		Risk: model.RiskReadonly, InstallMode: "按需下发",
		Deps:           []string{"fs", " shell ", "fs"}, // 空白与重复项应被规范化
		Entrypoint:     "bin/harness-tool-readfile",
		ContentHash:    "sha256:abc",
		Signature:      "ed25519:def",
		Origin:         model.ArtifactOriginMarket,
		MinHostVersion: "0.9.0",
	}
	if err := repo.Create(ctx, &in); err != nil {
		t.Fatalf("Create 失败: %v", err)
	}
	if in.ID != "package:readfile@1.2.3" {
		t.Fatalf("ID 应稳定派生，实际 %q", in.ID)
	}
	if in.CreatedAt == 0 || in.UpdatedAt == 0 {
		t.Fatalf("时间戳未回填: %+v", in)
	}

	got, err := repo.GetByKey(ctx, "package", "readfile", "1.2.3")
	if err != nil {
		t.Fatalf("GetByKey 失败: %v", err)
	}
	if got.ID != in.ID || got.Risk != model.RiskReadonly ||
		got.Origin != model.ArtifactOriginMarket || got.InstallMode != "按需下发" {
		t.Fatalf("字段往返失真: %+v", got)
	}
	if got.ContentHash != "sha256:abc" || got.Signature != "ed25519:def" ||
		got.Entrypoint != "bin/harness-tool-readfile" || got.MinHostVersion != "0.9.0" {
		t.Fatalf("制品元数据往返失真: %+v", got)
	}
	// Deps 必须解析回 []string 且去重去空白。
	if len(got.Deps) != 2 || got.Deps[0] != "fs" || got.Deps[1] != "shell" {
		t.Fatalf("Deps 解析错误（应为 [fs shell]），实际 %#v", got.Deps)
	}

	// GetByID 同一行。
	byID, err := repo.Get(ctx, in.ID)
	if err != nil || byID.Name != "readfile" {
		t.Fatalf("Get 失败: %v / %+v", err, byID)
	}

	// 不存在 → 包装 ErrNotFound（上层用 errors.Is 判定）。
	if _, err := repo.GetByKey(ctx, "package", "readfile", "9.9.9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在版本应返回 ErrNotFound，实际 %v", err)
	}
	if _, err := repo.Get(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在 ID 应返回 ErrNotFound，实际 %v", err)
	}
}

// 重复 Create 同一 (kind,name,version) → ErrArtifactExists（不静默覆盖）。
func TestArtifactRepoCreateDuplicateReturnsErrArtifactExists(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()
	repo := m.Artifacts()

	a := model.Artifact{Kind: "package", Name: "dup", Version: "1.0.0"}
	if err := repo.Create(ctx, &a); err != nil {
		t.Fatalf("首次 Create 失败: %v", err)
	}

	b := model.Artifact{Kind: "package", Name: "dup", Version: "1.0.0", ContentHash: "sha256:new"}
	err = repo.Create(ctx, &b)
	if err == nil {
		t.Fatal("重复登记同一版本必须失败")
	}
	if !errors.Is(err, ErrArtifactExists) {
		t.Fatalf("应返回 ErrArtifactExists，实际 %v", err)
	}

	// 原行内容不得被覆盖（证明没有 upsert 语义）。
	got, gErr := repo.GetByKey(ctx, "package", "dup", "1.0.0")
	if gErr != nil {
		t.Fatalf("读取失败: %v", gErr)
	}
	if got.ContentHash == "sha256:new" {
		t.Fatal("重复 Create 不得覆盖既有行的 content_hash")
	}
}

// 🔴 与 tool_packages 的本质区别：同 name 不同 version 必须能共存（多版本并存）。
func TestArtifactRepoMultipleVersionsCoexist(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()
	repo := m.Artifacts()

	for _, v := range []string{"1.0.0", "1.1.0", "1.2.0"} {
		a := model.Artifact{Kind: "package", Name: "coexist", Version: v,
			ContentHash: "sha256:" + v}
		if err := repo.Create(ctx, &a); err != nil {
			t.Fatalf("Create %s 失败: %v", v, err)
		}
	}

	all, err := repo.List(ctx, "package")
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("同 name 三个版本应共存为 3 行（tool_packages 只会是 1 行），实际 %d", len(all))
	}
	// 同时验证「不同 kind 同名」也不冲突（唯一键含 kind）。
	other := model.Artifact{Kind: "skill", Name: "coexist", Version: "1.0.0"}
	if err := repo.Create(ctx, &other); err != nil {
		t.Fatalf("不同 kind 同名应允许: %v", err)
	}
}

// List 按 kind 过滤 + 稳定排序（kind → name → 语义化 version）。
func TestArtifactRepoListByKind(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()
	repo := m.Artifacts()

	seed := []model.Artifact{
		{Kind: "package", Name: "b-tool", Version: "1.0.0"},
		{Kind: "package", Name: "a-tool", Version: "1.9.0"},
		{Kind: "package", Name: "a-tool", Version: "1.10.0"},
		{Kind: "skill", Name: "deploy", Version: "0.1.0"},
	}
	for i := range seed {
		if err := repo.Create(ctx, &seed[i]); err != nil {
			t.Fatalf("Create 失败: %v", err)
		}
	}

	all, err := repo.List(ctx, "")
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("kind 空应返回全部 4 行，实际 %d", len(all))
	}

	pkgs, err := repo.List(ctx, "package")
	if err != nil {
		t.Fatalf("List(package) 失败: %v", err)
	}
	if len(pkgs) != 3 {
		t.Fatalf("List(package) 应为 3 行，实际 %d", len(pkgs))
	}
	// 语义化排序：a-tool 的 1.9.0 必须排在 1.10.0 之前（字典序会反），
	// 且同 kind 内按 name 排序（a-tool 两个版本 → b-tool）。
	if pkgs[0].Name != "a-tool" || pkgs[0].Version != "1.9.0" ||
		pkgs[1].Name != "a-tool" || pkgs[1].Version != "1.10.0" {
		t.Fatalf("同名版本应按语义化升序，实际 %s@%s, %s@%s",
			pkgs[0].Name, pkgs[0].Version, pkgs[1].Name, pkgs[1].Version)
	}
	if pkgs[2].Name != "b-tool" {
		t.Fatalf("按 name 排序错误，第 3 行应为 b-tool，实际 %s", pkgs[2].Name)
	}

	skills, err := repo.List(ctx, "skill")
	if err != nil || len(skills) != 1 || skills[0].Name != "deploy" {
		t.Fatalf("List(skill) 结果错误: %v / %+v", err, skills)
	}

	// 没有任何 kind 命中时返回空切片（非 nil），便于上层直接 range。
	none, err := repo.List(ctx, "wasm")
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("无命中应返回空非 nil 切片: %v / %#v", err, none)
	}
}

// ListVersions 返回某制品全部版本且按版本升序（差量计算的输入）。
func TestArtifactRepoListVersions(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()
	repo := m.Artifacts()

	for _, v := range []string{"1.10.0", "1.9.0", "2.0.0"} {
		a := model.Artifact{Kind: "package", Name: "multi", Version: v}
		if err := repo.Create(ctx, &a); err != nil {
			t.Fatalf("Create %s 失败: %v", v, err)
		}
	}
	// 同名不同 kind 不得混入。
	other := model.Artifact{Kind: "skill", Name: "multi", Version: "9.9.9"}
	if err := repo.Create(ctx, &other); err != nil {
		t.Fatalf("Create skill 失败: %v", err)
	}

	got, err := repo.ListVersions(ctx, "package", "multi")
	if err != nil {
		t.Fatalf("ListVersions 失败: %v", err)
	}
	want := []string{"1.9.0", "1.10.0", "2.0.0"}
	if len(got) != len(want) {
		t.Fatalf("应返回 %d 个版本，实际 %d: %+v", len(want), len(got), got)
	}
	for i, w := range want {
		if got[i].Version != w {
			t.Fatalf("版本序错误，第 %d 个应为 %s，实际 %s", i, w, got[i].Version)
		}
	}

	// 不存在 → 空非 nil。
	none, err := repo.ListVersions(ctx, "package", "absent")
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("不存在应返回空非 nil: %v / %#v", err, none)
	}
}

// Delete 幂等 + 只删指定行。
func TestArtifactRepoDelete(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()
	repo := m.Artifacts()

	a := model.Artifact{Kind: "package", Name: "gone", Version: "1.0.0"}
	b := model.Artifact{Kind: "package", Name: "gone", Version: "2.0.0"}
	for _, x := range []*model.Artifact{&a, &b} {
		if err := repo.Create(ctx, x); err != nil {
			t.Fatalf("Create 失败: %v", err)
		}
	}

	if err := repo.Delete(ctx, a.ID); err != nil {
		t.Fatalf("Delete 失败: %v", err)
	}
	remain, err := repo.ListVersions(ctx, "package", "gone")
	if err != nil || len(remain) != 1 || remain[0].Version != "2.0.0" {
		t.Fatalf("应只删 1.0.0，剩 2.0.0: %v / %+v", err, remain)
	}
	// 重复删除同一 ID 不报错（幂等）。
	if err := repo.Delete(ctx, a.ID); err != nil {
		t.Fatalf("重复 Delete 应幂等: %v", err)
	}
	// 空 ID 是编程错误，必须显式失败（防「DELETE WHERE id=''」静默清表）。
	if err := repo.Delete(ctx, "  "); err == nil {
		t.Fatal("空 ID 必须报错")
	}
}

// CompareVersion 语义化比较（被 artifact_plan 的差量计算共用）。
func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.10.0", "1.9.0", 1},
		{"1.9.0", "1.10.0", -1},
		{"1.0.0", "1.0.0", 0},
		{"1.2", "1.2.0", 0},
		{"1.0.0-rc1", "1.0.0", -1},
		{"2.0.0", "1.99.99", 1},
		{"", "0.0.1", -1},
	}
	for _, c := range cases {
		if got := CompareVersion(c.a, c.b); got != c.want {
			t.Fatalf("CompareVersion(%q,%q)=%d，期望 %d", c.a, c.b, got, c.want)
		}
	}
}
