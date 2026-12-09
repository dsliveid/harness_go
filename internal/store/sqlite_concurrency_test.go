package store

// SQLite 并发写冲突回归（2026-12 实测事故）。
//
// ## 事故形态（会话 d9763577「发送继续」）
//
//	agent.lease_renew_failed: store: 更新会话租约失败: database is locked (5) (SQLITE_BUSY)
//
// ## 根因
//
// 驱动默认 `_txlock=deferred`：`BEGIN` 不拿锁，首条语句才拿 SHARED。
// `LeaseRepo.Acquire` 是「先 SELECT 再 UPDATE」的读-改-写事务，走 SHARED→RESERVED
// **锁升级**路径；SQLite 在这条路径上**故意不应用 busy_timeout**（防死锁），
// 直接返回 SQLITE_BUSY —— 于是 `busy_timeout(5000)` 对读-改-写事务等于没配。
//
// 本文件锁定：DSN 必须带 `_txlock=immediate`，使 `BEGIN` 直接拿 RESERVED，
// 让排队发生在「开始」而不是「半路升级」，busy_timeout 才真正生效。

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// 🔴 DSN 必须显式声明 `_txlock=immediate`。
//
// 这条看起来像「配置字符串断言」的低级测试，实则是**根因的唯一守卫**：
// 少了它，busy_timeout 会在读-改-写事务上静默失效，而所有功能测试仍全绿
// （单线程下根本撞不到并发写冲突）。
func TestDSNUsesImmediateTxLock(t *testing.T) {
	got := dsn(filepath.Join("tmp", "main.db"))
	if !strings.Contains(got, "_txlock=immediate") {
		t.Fatalf("DSN 必须带 _txlock=immediate，否则读-改-写事务的 busy_timeout 失效，"+
			"并发写会直接报 SQLITE_BUSY。实际 DSN: %s", got)
	}
	// 既有 PRAGMA 不得因本次改动丢失。
	for _, want := range []string{"busy_timeout(5000)", "journal_mode(WAL)", "foreign_keys(ON)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("DSN 丢失了既有 PRAGMA %q，实际: %s", want, got)
		}
	}
}

// 并发续期租约**不得**出现 SQLITE_BUSY。
//
// 与生产同构：`LeaseRepo.Acquire` 内部是 SELECT→UPDATE 的读-改-写事务，
// 主库连接池 4 条（`OpenMain` 的 maxOpenConns=4），故 4 路并发即真实最坏情形。
func TestConcurrentLeaseAcquireNoBusy(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()
	repo := m.Leases()

	const (
		workers = 4  // = 主库连接池上限
		rounds  = 20 // 多轮提高撞锁概率
		ttl     = int64(60000)
	)

	// 先建立租约，确保并发时走的都是 UPDATE（锁升级路径），而非 INSERT。
	now := NowMillis()
	if _, _, err := repo.Acquire(ctx, "sess-busy", "dev-0", now, ttl); err != nil {
		t.Fatalf("预置租约失败: %v", err)
	}

	var (
		mu   sync.Mutex
		errs []string
		wg   sync.WaitGroup
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			dev := fmt.Sprintf("dev-%d", id)
			for i := 0; i < rounds; i++ {
				// 每个 worker 用自己的设备名 → 会触发 epoch 递增的写路径，
				// 与生产「多端争抢同一会话」一致。
				if _, _, err := repo.Acquire(ctx, "sess-busy", dev, NowMillis(), ttl); err != nil {
					mu.Lock()
					errs = append(errs, fmt.Sprintf("%s 第 %d 次: %v", dev, i, err))
					mu.Unlock()
					return
				}
			}
		}(w)
	}
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("并发续期租约不得出现写冲突，共 %d 次失败（首条：%s）。\n"+
			"若报 SQLITE_BUSY，说明 DSN 的 _txlock=immediate 被去掉了。",
			len(errs), errs[0])
	}
}

// 并发写**不同行**同样不得出错（宽表高频写，如设置/设备心跳）。
//
// 与上面分开的理由：租约是「同一行热写」，这里是「多行并发写」，
// 两者都会撞 SQLITE_BUSY，但触发的代码路径不同。
func TestConcurrentSessionTouchNoBusy(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMain(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenMain 失败: %v", err)
	}
	defer m.Close()

	const workers = 4
	var (
		mu   sync.Mutex
		errs []string
		wg   sync.WaitGroup
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			dev := fmt.Sprintf("dev-x-%d", id)
			for i := 0; i < 20; i++ {
				// 借租约仓储做「多 session 并发写」：不同 sessionID = 不同行。
				sid := fmt.Sprintf("sess-%d-%d", id, i)
				if _, _, err := m.Leases().Acquire(ctx, sid, dev, NowMillis(), 60000); err != nil {
					mu.Lock()
					errs = append(errs, fmt.Sprintf("%s: %v", sid, err))
					mu.Unlock()
					return
				}
			}
		}(w)
	}
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("多行并发写不得出现写冲突，共 %d 次失败（首条：%s）", len(errs), errs[0])
	}
}
