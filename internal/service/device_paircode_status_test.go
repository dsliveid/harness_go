package service

import (
	"context"
	"testing"
	"time"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
)

// 配对码状态查询（PairCodeStatus）的三条铁律：
//  1. 状态判定权**只在服务端**：pending → consumed → expired 三态互斥且穷尽；
//  2. 配对成功那一刻状态必须立刻变 consumed（这正是「端侧已配对、控制台仍显示可用」的根因）；
//  3. 防枚举：不存在 / 形状非法 / **不属于调用者** 一律 device.pair_code_invalid。
func TestPairCodeStatusLifecycle(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	ctx := context.Background()

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "笔记本", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("生成配对码失败: %v", err)
	}

	// ① 刚签发：pending，且无 consumed_at
	st, err := svc.PairCodeStatus(ctx, testOwnerUserID, view.Code)
	if err != nil {
		t.Fatalf("查询 pending 状态失败: %v", err)
	}
	if st.Status != PairCodeStatusPending {
		t.Fatalf("刚签发的码应为 pending，得到 %q", st.Status)
	}
	if st.ConsumedAt != nil {
		t.Fatalf("pending 状态不得携带 consumed_at，得到 %v", *st.ConsumedAt)
	}
	if st.ExpiresAt != view.ExpiresAt || st.TTLSec != 120 {
		t.Fatalf("状态视图应回显 expires_at/ttl_s，得到 %+v（期望 expires_at=%d）", st, view.ExpiresAt)
	}

	// ② 端侧配对成功 → 码即刻作废，状态必须立刻变 consumed
	if _, err := svc.Pair(ctx, "10.0.0.9", PairRequest{
		Code: view.Code,
		Name: "已接入的笔记本",
	}); err != nil {
		t.Fatalf("配对失败: %v", err)
	}
	st, err = svc.PairCodeStatus(ctx, testOwnerUserID, view.Code)
	if err != nil {
		t.Fatalf("查询 consumed 状态失败: %v", err)
	}
	if st.Status != PairCodeStatusConsumed {
		t.Fatalf("配对成功后状态必须立刻为 consumed，得到 %q", st.Status)
	}
	if st.ConsumedAt == nil || *st.ConsumedAt <= 0 {
		t.Fatalf("consumed 状态必须携带非零 consumed_at，得到 %+v", st)
	}

	// ③ consumed 优先于 expired：同一把码即便时间继续走，也不该「退回」成 expired
	future := time.Now().Add(10 * time.Minute)
	svc.SetPairClock(func() time.Time { return future })
	st, err = svc.PairCodeStatus(ctx, testOwnerUserID, view.Code)
	if err != nil {
		t.Fatalf("查询已消费码的过期后状态失败: %v", err)
	}
	if st.Status != PairCodeStatusConsumed {
		t.Fatalf("已消费的码在 TTL 之后仍应报 consumed（不可回退为 expired），得到 %q", st.Status)
	}
}

// 未兑换但已过 TTL → expired。
func TestPairCodeStatusExpired(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	ctx := context.Background()

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "办公机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("生成配对码失败: %v", err)
	}
	// 时钟推进到 TTL 之后（ExpiresAt 是毫秒，多走 1s 确保严格越界）
	svc.SetPairClock(func() time.Time {
		return time.UnixMilli(view.ExpiresAt).Add(time.Second)
	})
	st, err := svc.PairCodeStatus(ctx, testOwnerUserID, view.Code)
	if err != nil {
		t.Fatalf("查询 expired 状态失败: %v", err)
	}
	if st.Status != PairCodeStatusExpired {
		t.Fatalf("未兑换且过 TTL 的码应为 expired，得到 %q", st.Status)
	}
	if st.ConsumedAt != nil {
		t.Fatalf("expired 状态不得携带 consumed_at，得到 %v", *st.ConsumedAt)
	}
}

// 防枚举：不存在 / 形状非法 / 他人码 / 历史无主码 一律同一错误码。
func TestPairCodeStatusRejectsUnknownAndForeign(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	ctx := context.Background()

	// 他人码：用另一个用户签发，再以 testOwnerUserID 查询
	foreign, err := svc.IssuePairCode(ctx, "usr_somebody_else", "别人的机器", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("生成他人配对码失败: %v", err)
	}
	// 历史无主码（user_id 为空，0011 迁移前的存量形态）
	ownless, err := svc.IssuePairCode(ctx, "", "老设备", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("生成无主配对码失败: %v", err)
	}
	mine, err := svc.IssuePairCode(ctx, testOwnerUserID, "我的机器", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("生成配对码失败: %v", err)
	}

	cases := []struct {
		name   string
		userID string
		code   string
	}{
		{"不存在", testOwnerUserID, "000000"},
		{"形状非法-长度", testOwnerUserID, "12345"},
		{"形状非法-非数字", testOwnerUserID, "abcdef"},
		{"他人码", testOwnerUserID, foreign.Code},
		{"历史无主码", testOwnerUserID, ownless.Code},
		{"调用者身份缺失", "", mine.Code},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, err := svc.PairCodeStatus(ctx, c.userID, c.code)
			if err == nil {
				t.Fatalf("应拒绝，实际返回 %+v", st)
			}
			if code := apperr.From(err); code.Code != apperr.CodeDevicePairCodeInvalid {
				t.Fatalf("应返回 device.pair_code_invalid（与兑换端点同码，防枚举），实际 %q（%v）", code.Code, err)
			}
		})
	}

	// 反证：本人码在同一时刻照常可查（避免上面的拒绝逻辑把正常路径也吃掉）
	if _, err := svc.PairCodeStatus(ctx, testOwnerUserID, mine.Code); err != nil {
		t.Fatalf("本人配对码应可查询，实际报错: %v", err)
	}
}

// 设备域关闭时状态查询同样按 device.disabled 降级（与其它设备端点一致）。
func TestPairCodeStatusDisabledDomain(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	svc.enabled = false
	if _, err := svc.PairCodeStatus(context.Background(), testOwnerUserID, "123456"); err == nil {
		t.Fatal("设备域关闭时应返回错误")
	} else if code := apperr.From(err); code.Code != apperr.CodeDeviceDisabled {
		t.Fatalf("应返回 device.disabled，实际 %q（%v）", code.Code, err)
	}
}
