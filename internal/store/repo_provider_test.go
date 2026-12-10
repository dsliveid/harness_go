package store

import (
	"context"
	"testing"

	"harness-go/internal/model"
)

// newProviderRepoStore 打开临时主库并返回厂商仓储。
func newProviderRepoStore(t *testing.T) (*MainStore, *ProviderRepo) {
	t.Helper()
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m, m.Providers()
}

// 0019 迁移：providers 表必须有 model_caps_json 列，且默认值 '{}'。
func TestProviderModelCapsColumnExists(t *testing.T) {
	ctx := context.Background()
	m, _ := newProviderRepoStore(t)

	var cnt int
	if err := m.conn().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('providers') WHERE name='model_caps_json'`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatal("providers 表缺少 model_caps_json 列（迁移 0019 未生效）")
	}
}

// 能力映射落库往返：Create → Get 读回同一份；Update 覆盖后能读到新值。
func TestProviderRepoModelCapsRoundTrip(t *testing.T) {
	ctx := context.Background()
	_, repo := newProviderRepoStore(t)

	p := &model.Provider{
		ID:      "p-caps",
		Name:    "多模态",
		BaseURL: "http://127.0.0.1:8000/v1",
		Models:  []string{"vl-7b", "chat-7b"},
		ModelCaps: map[string][]string{
			"vl-7b":   {"chat", "vision"},
			"chat-7b": {"chat"},
		},
		Enabled: true,
	}
	if err := repo.Create(ctx, p); err != nil {
		t.Fatalf("Create 失败: %v", err)
	}

	got, err := repo.Get(ctx, "p-caps")
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if len(got.ModelCaps) != 2 || len(got.ModelCaps["vl-7b"]) != 2 || got.ModelCaps["vl-7b"][1] != "vision" {
		t.Fatalf("能力映射读回异常: %v", got.ModelCaps)
	}
	// models 仍是纯字符串数组（未被结构改造破坏）
	if len(got.Models) != 2 || got.Models[0] != "vl-7b" {
		t.Fatalf("models 读回异常: %v", got.Models)
	}

	// Update（保留密钥分支）覆盖能力映射
	got.ModelCaps = map[string][]string{"chat-7b": {"chat", "decision"}}
	if err := repo.Update(ctx, got); err != nil {
		t.Fatalf("Update 失败: %v", err)
	}
	again, err := repo.Get(ctx, "p-caps")
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if len(again.ModelCaps) != 1 || len(again.ModelCaps["chat-7b"]) != 2 {
		t.Fatalf("Update 后能力映射异常: %v", again.ModelCaps)
	}
}

// 不带能力的厂商（nil map）落库为 '{}'，读回为空 —— 与 0019 之前的存量厂商语义一致。
func TestProviderRepoNilModelCapsIsEmpty(t *testing.T) {
	ctx := context.Background()
	m, repo := newProviderRepoStore(t)

	p := &model.Provider{ID: "p-legacy", Name: "旧式", BaseURL: "http://x/v1",
		Models: []string{"gpt-4o-mini"}, Enabled: true}
	if err := repo.Create(ctx, p); err != nil {
		t.Fatalf("Create 失败: %v", err)
	}

	var raw string
	if err := m.conn().QueryRowContext(ctx,
		`SELECT model_caps_json FROM providers WHERE id='p-legacy'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if raw != "{}" {
		t.Fatalf("nil 能力应落库为 {}，得到 %q", raw)
	}
	got, err := repo.Get(ctx, "p-legacy")
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if len(got.ModelCaps) != 0 {
		t.Fatalf("读回能力应为空，得到 %v", got.ModelCaps)
	}
}

// 🚨 兼容红线：脏 JSON / 空串绝不报错，只回落为 nil，厂商列表照常返回。
//
// 直接改库制造脏数据（模拟历史库或手工改库），因为正常写入路径不会产生这种值。
func TestProviderRepoDirtyModelCapsToleratedByList(t *testing.T) {
	ctx := context.Background()
	m, repo := newProviderRepoStore(t)

	for _, id := range []string{"p-dirty", "p-empty"} {
		p := &model.Provider{ID: id, Name: id, BaseURL: "http://x/v1",
			Models: []string{"m1"}, Enabled: true}
		if err := repo.Create(ctx, p); err != nil {
			t.Fatalf("Create 失败: %v", err)
		}
	}
	if _, err := m.conn().ExecContext(ctx,
		`UPDATE providers SET model_caps_json='{not-json' WHERE id='p-dirty'`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.conn().ExecContext(ctx,
		`UPDATE providers SET model_caps_json='' WHERE id='p-empty'`); err != nil {
		t.Fatal(err)
	}

	list, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("脏数据导致厂商列表整体失败（违反兼容红线）: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("期望 2 个厂商，得到 %d", len(list))
	}
	for _, p := range list {
		if len(p.ModelCaps) != 0 {
			t.Fatalf("厂商 %s 脏数据应回落为空，得到 %v", p.ID, p.ModelCaps)
		}
		if len(p.Models) != 1 {
			t.Fatalf("厂商 %s 的 models 应正常解析，得到 %v", p.ID, p.Models)
		}
	}
}
