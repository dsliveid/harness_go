package service

import (
	"context"
	"testing"
	"time"

	"harness-go/internal/model"
)

// 本文件守护「配对码倒计时跨时钟漂移」的修法：服务端必须下发 server_now。
//
// 背景（历史缺陷，勿回退）：
//   - 控制台倒计时原本用浏览器 `Date.now()` 硬减服务端的 `expires_at`，
//     两个时间基准不同 ⇒ 客户端时钟快几十秒就会把仍在有效期的码显示成「已过期」；
//   - 修复后前端用 `server_now - 本机时间` 估算偏移，在服务端时间轴上倒计时，
//     因此 server_now 的**存在性**与**同源同刻**都是契约的一部分。
//
// 🚨 断言口径：server_now 必须来自 `pairCodes.Now()`，与 status 判定同一时间源。
// 若有人把它改成 time.Now()/nowMillis()，下面的注入时钟断言会立刻失败。

// TestIssuePairCodeCarriesServerNow 签发响应必须带 server_now，且与 expires_at 同一时间轴。
func TestIssuePairCodeCarriesServerNow(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	ctx := context.Background()

	fixed := time.Unix(1_700_000_000, 0)
	svc.pairCodes.SetClock(func() time.Time { return fixed })

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "办公机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}

	if view.ServerNow != fixed.UnixMilli() {
		t.Fatalf("server_now 应等于注入时钟 %d，得到 %d（时间源未与 pairCodes.Now() 统一）",
			fixed.UnixMilli(), view.ServerNow)
	}
	// 过关的判定依据：ttl 必须能从「expires_at - server_now」精确反推出来。
	// 前端正是靠这个差值算出剩余秒数，差一天就会显示成「还有 86400s」。
	gotTTL := time.Duration(view.ExpiresAt-view.ServerNow) * time.Millisecond
	if gotTTL != svc.PairTTL() {
		t.Fatalf("expires_at - server_now 应等于 TTL %v，得到 %v", svc.PairTTL(), gotTTL)
	}
}

// TestPairCodeStatusServerNowMatchesStatus 状态查询的 server_now 与 status 判定同源同刻。
//
// 这是「不误报已过期」的逻辑基石：只要服务端回 status=pending，
// 就必须有 server_now < expires_at（前端据此可无条件信任该结论）。
func TestPairCodeStatusServerNowMatchesStatus(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	ctx := context.Background()

	base := time.Unix(1_700_000_000, 0)
	now := base
	svc.pairCodes.SetClock(func() time.Time { return now })

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "办公机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}

	// ① 有效期内：status=pending，且 server_now 严格早于 expires_at。
	now = base.Add(30 * time.Second)
	st, err := svc.PairCodeStatus(ctx, testOwnerUserID, view.Code)
	if err != nil {
		t.Fatalf("查询配对码状态失败: %v", err)
	}
	if st.Status != PairCodeStatusPending {
		t.Fatalf("30s 时应为 pending，得到 %q", st.Status)
	}
	if st.ServerNow != now.UnixMilli() {
		t.Fatalf("server_now 应为注入时刻 %d，得到 %d", now.UnixMilli(), st.ServerNow)
	}
	if st.ServerNow >= st.ExpiresAt {
		t.Fatalf("status=pending 时 server_now(%d) 必须早于 expires_at(%d)，否则前端无法信任结论",
			st.ServerNow, st.ExpiresAt)
	}

	// ② 越过 TTL：status=expired，server_now 反超 expires_at —— 两者一致，没有自相矛盾。
	now = base.Add(svc.PairTTL() + time.Second)
	st, err = svc.PairCodeStatus(ctx, testOwnerUserID, view.Code)
	if err != nil {
		t.Fatalf("过期后查询配对码状态失败: %v", err)
	}
	if st.Status != PairCodeStatusExpired {
		t.Fatalf("应已过期，得到 %q", st.Status)
	}
	if st.ServerNow <= st.ExpiresAt {
		t.Fatalf("status=expired 时 server_now(%d) 应晚于 expires_at(%d)", st.ServerNow, st.ExpiresAt)
	}
}

// TestPairCodeServerNowIgnoresClientClock 客户端时钟偏移不得影响服务端结论。
//
// 语义上服务端根本不感知客户端时间（报文里也没有这个字段），本用例把它固化成断言：
// 服务端下发的是**自己的**时刻，前端才能算出稳定偏移。若哪天有人「体贴地」把
// 客户端上报时间接进来覆盖 server_now，这条会失败。
func TestPairCodeServerNowIgnoresClientClock(t *testing.T) {
	svc, _ := newDeviceTestService(t)
	ctx := context.Background()

	base := time.Unix(1_700_000_000, 0)
	svc.pairCodes.SetClock(func() time.Time { return base })

	view, err := svc.IssuePairCode(ctx, testOwnerUserID, "办公机", model.DeviceKindDesktop, "")
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	// 同一码连续查两次，server_now 必须始终锚定服务端注入时钟（不随调用次数漂移）。
	for i := 0; i < 2; i++ {
		st, err := svc.PairCodeStatus(ctx, testOwnerUserID, view.Code)
		if err != nil {
			t.Fatalf("第 %d 次查询失败: %v", i+1, err)
		}
		if st.ServerNow != base.UnixMilli() {
			t.Fatalf("第 %d 次查询 server_now 应为 %d，得到 %d", i+1, base.UnixMilli(), st.ServerNow)
		}
		if st.Status != PairCodeStatusPending {
			t.Fatalf("时钟未被推进，状态应恒为 pending，得到 %q", st.Status)
		}
	}
}
