package service

// 回归自检：删除会话的两条既有语义。
//
// 用户报告（Web 端）：删除一条对话时同时弹出「会话已删除」与「删除会话失败」
// 两条互斥提示。除了前端的无条件乐观 toast 之外，服务端还有一处「假失败」：
// SessionService.Delete 在会话行已软删成功后，把目录清理失败包装成 error 上抛
// → HTTP 500，于是「数据已经删掉了」与「删除失败」同时成立。
//
// 本测试守住两条不变式：
//  1. 目录清理失败时 Delete 仍返回 nil（删除结论不因孤儿目录而翻转）；
//  2. 无论清理成功还是失败，会话在主库里都必须已不可见（列表不再返回）。

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"harness-go/internal/store"
)

func newSessionDeleteEnv(t *testing.T) (*SessionService, *store.MainStore, *store.SessionStore) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	main, err := store.OpenMain(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = main.Close() })
	sessions, err := store.OpenSessionStore(store.SessionStoreOptions{DataDir: dir, MaxOpen: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessions.Close() })
	return NewSessionService(main, sessions), main, sessions
}

// 正常路径：删除后行不可见，目录也不残留。
func TestSessionDeleteRemovesRowAndDir(t *testing.T) {
	ctx := context.Background()
	svc, main, sessions := newSessionDeleteEnv(t)
	sess, err := svc.Create(ctx, CreateSessionInput{Title: "待删除会话"})
	if err != nil {
		t.Fatal(err)
	}
	// 触发建库，模拟「会话真的用过」的情况（目录必然存在）。
	if _, err := sessions.Acquire(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(ctx, sess.ID); err != nil {
		t.Fatalf("删除会话不应失败: %v", err)
	}
	if _, err := main.Sessions().Get(ctx, sess.ID); err == nil {
		t.Fatal("会话行仍可查到，软删未生效")
	}
	if _, err := os.Stat(sessions.SessionDir(sess.ID)); !os.IsNotExist(err) {
		t.Fatalf("会话目录未清理: %v", err)
	}
}

// 关键回归：目录清理失败绝不能把「已删除」变成「删除失败」。
//
// 制造真实的清理失败：在会话目录里放一个只读文件。Windows 上 os.RemoveAll
// 删不掉只读文件（ERROR_ACCESS_DENIED），Unix 上若是因权限导致的失败同属此列；
// 万一当前平台真被删干净了（说明该平台无此失败模式），则跳过而非误报。
func TestSessionDeleteIgnoresDirCleanupFailure(t *testing.T) {
	ctx := context.Background()
	svc, main, sessions := newSessionDeleteEnv(t)
	sess, err := svc.Create(ctx, CreateSessionInput{Title: "目录清理失败会话"})
	if err != nil {
		t.Fatal(err)
	}
	// 先让会话目录真实存在（首建库），再塞一个只读文件进去。
	if _, err := sessions.Acquire(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	dir := sessions.SessionDir(sess.ID)
	blocker := filepath.Join(dir, "readonly.lock")
	if err := os.WriteFile(blocker, []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// 恢复可写，避免 t.TempDir 清理阶段被只读文件卡住。
		_ = os.Chmod(blocker, 0o644)
		_ = os.RemoveAll(dir)
	})

	// 确认这个环境真的会失败（否则本用例退化，直接跳过）。
	if err := os.RemoveAll(dir); err == nil {
		t.Skip("当前平台允许删除只读文件，无法复现目录清理失败场景")
	}

	if err := svc.Delete(ctx, sess.ID); err != nil {
		t.Fatalf("目录清理失败不应上抛为删除失败: %v", err)
	}
	// 即使目录还在，会话对上层必须已不可见（否则刷新后又冒出来）。
	if _, err := main.Sessions().Get(ctx, sess.ID); err == nil {
		t.Fatal("会话行仍可查到，软删未生效")
	}
	list, err := main.Sessions().List(ctx, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list {
		if s.ID == sess.ID {
			t.Fatal("已删除会话仍出现在列表里")
		}
	}
}
