package service

import (
	"context"
	"testing"

	"harness-go/internal/model"
	"harness-go/internal/store"
)

// TestMessagesAttachToolStatus 钉死「工具成败状态必须来自 tool_events.status」。
//
// 事故背景（2026-12）：会话跑完后 5 次失败的工具调用在界面上全部显示成绿色「成功」。
// 根因是前端历史回放只能靠 tool 消息正文猜成败（判中文前缀 `工具执行失败`），
// 而端侧失败回灌的是裸错误码（`timeout: 执行超时`、`fs.path_denied: ...`），前缀不命中。
// 事实源 tool_events.status 一直是正确的（error/timeout），却从未下发到消息接口。
//
// 本用例锁死三件事：
//  1. tool_events.message_id 落库后，Messages() 能把 status 挂到对应 tool 消息上；
//  2. timeout 原样透传（不被折叠成 error，也不被当成 ok）；
//  3. 非 tool 消息不得被写上 tool_status（否则前端会拿正文去判工具状态）。
func TestMessagesAttachToolStatus(t *testing.T) {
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

	svc := NewSessionService(main, sessions)
	sess, err := svc.Create(ctx, CreateSessionInput{Title: "工具状态关联"})
	if err != nil {
		t.Fatal(err)
	}
	sdb, err := sessions.Acquire(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}

	const runID = "run-status-1"
	if err := sdb.Runs().Create(ctx, &model.Run{ID: runID, Status: model.RunRunning}); err != nil {
		t.Fatal(err)
	}

	// 三条工具消息 + 一条普通 assistant 消息
	okMsgID := "msg-tool-ok"
	timeoutMsgID := "msg-tool-timeout"
	deniedMsgID := "msg-tool-denied"
	plainMsgID := "msg-assistant-plain"

	if err := sdb.Messages().Append(ctx, &model.Message{
		ID: "m-user", RunID: runID, Role: model.RoleUser, Content: "探查项目",
	}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		id, content string
	}{
		{okMsgID, "go.mod 内容如下…"},
		{timeoutMsgID, "timeout: 执行超时"},
		{deniedMsgID, "fs.path_denied: 该目录不在允许的范围内：go.mod"},
		{plainMsgID, "我已读取依赖清单"},
	} {
		role := model.RoleTool
		if p.id == plainMsgID {
			role = model.RoleAssistant
		}
		if err := sdb.Messages().Append(ctx, &model.Message{
			ID: p.id, RunID: runID, Role: role, Content: p.content,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// 普通 assistant 消息不应该参与工具关联。

	// 工具事件：message_id 精确回填（execTool 现已预分配消息 ID 并直接落库）
	base := int64(1_700_000_000_000)
	for i, ev := range []struct {
		msgID  string
		status model.ToolEventStatus
	}{
		{okMsgID, model.ToolOK},
		{timeoutMsgID, model.ToolTimeout},
		{deniedMsgID, model.ToolError},
	} {
		started := base + int64(i)
		if err := sdb.ToolEvents().Insert(ctx, &model.ToolEvent{
			ID:        "ev-" + ev.msgID,
			RunID:     runID,
			MessageID: ev.msgID,
			ToolName:  "some_tool",
			Status:    model.ToolPending,
			Risk:      model.RiskReadonly,
			StartedAt: &started,
		}); err != nil {
			t.Fatal(err)
		}
		if err := sdb.ToolEvents().Finish(ctx, "ev-"+ev.msgID, ev.status, nil, "", "", model.ToolEventExec{}); err != nil {
			t.Fatal(err)
		}
	}

	msgs, err := svc.Messages(ctx, sess.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}

	got := make(map[string]model.ToolEventStatus, len(msgs))
	for _, m := range msgs {
		got[m.ID] = m.ToolStatus
	}

	if st := got[okMsgID]; st != model.ToolOK {
		t.Fatalf("成功工具消息状态应为 ok，得到 %q", st)
	}
	// 🔴 事故核心：timeout 绝不能被吞成 ok，也不能被折叠成 error
	if st := got[timeoutMsgID]; st != model.ToolTimeout {
		t.Fatalf("超时工具消息状态应为 timeout，得到 %q（若为 ok 即复现「失败显示成功」缺陷）", st)
	}
	if st := got[deniedMsgID]; st != model.ToolError {
		t.Fatalf("路径越界工具消息状态应为 error，得到 %q", st)
	}
	// 非工具消息不得被写上 tool_status
	if st := got[plainMsgID]; st != "" {
		t.Fatalf("assistant 消息不得带 tool_status，得到 %q", st)
	}
}

// TestMessagesToolStatusMissingWhenNoMessageID 历史数据（message_id 为空）不得臆造状态。
//
// 为什么重要：tool_events.message_id 是 2026-12 才开始填充的，之前的会话没有关联键。
// 此时宁可不下发 tool_status（前端回落文案兜底 / 保持 pending），
// 也绝不能靠「顺序猜测」把 A 工具的失败挂到 B 工具上 —— 那比不填更坏。
func TestMessagesToolStatusMissingWhenNoMessageID(t *testing.T) {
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

	svc := NewSessionService(main, sessions)
	sess, err := svc.Create(ctx, CreateSessionInput{Title: "历史数据"})
	if err != nil {
		t.Fatal(err)
	}
	sdb, err := sessions.Acquire(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	const runID = "run-legacy-1"
	if err := sdb.Runs().Create(ctx, &model.Run{ID: runID, Status: model.RunRunning}); err != nil {
		t.Fatal(err)
	}
	if err := sdb.Messages().Append(ctx, &model.Message{
		ID: "m-tool-legacy", RunID: runID, Role: model.RoleTool, Content: "timeout: 执行超时",
	}); err != nil {
		t.Fatal(err)
	}
	started := int64(1_700_000_000_000)
	// 模拟旧数据：message_id 为空
	if err := sdb.ToolEvents().Insert(ctx, &model.ToolEvent{
		ID: "ev-legacy", RunID: runID, ToolName: "glob",
		Status: model.ToolPending, Risk: model.RiskReadonly, StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sdb.ToolEvents().Finish(ctx, "ev-legacy", model.ToolTimeout, nil, "", "", model.ToolEventExec{}); err != nil {
		t.Fatal(err)
	}

	msgs, err := svc.Messages(ctx, sess.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role != model.RoleTool {
			continue
		}
		if m.ToolStatus != "" {
			t.Fatalf("无 message_id 关联的历史事件不得下发 tool_status，得到 %q", m.ToolStatus)
		}
	}
}
