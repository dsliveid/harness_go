package session

import (
	"errors"
	"testing"
	"time"
)

// TestTransition_Legal 合法转移必须全部通过。
func TestTransition_Legal(t *testing.T) {
	cases := [][2]State{
		{StateIdle, StateLaunching},
		{StateIdle, StateClosed},
		{StateLaunching, StateReady},
		{StateLaunching, StateCrashed},
		{StateLaunching, StateClosed},
		{StateReady, StateCrashed},
		{StateReady, StateClosed},
		{StateCrashed, StateClosed},
	}
	for _, c := range cases {
		s := &Session{State: c[0]}
		if err := s.Transition(c[1], ""); err != nil {
			t.Fatalf("%s → %s 应合法，实际报错: %v", c[0], c[1], err)
		}
		if s.State != c[1] {
			t.Fatalf("转移后状态应为 %s，实际 %s", c[1], s.State)
		}
	}
}

// TestTransition_IllegalFailsClosed 非法转移必须报 ErrIllegalTransition。
//
// 重点覆盖两条最容易写错的情况：
//  1. Closed 是**不可逆终态** —— 任何从 Closed 出发的转移都必须失败，
//     否则"已关闭的会话被悄悄复活"会让面板状态与服务端真实状态脱节。
//  2. Crashed **不能**直接回到 Ready —— 故障后必须显式重建会话，
//     不允许"悄悄重连后假装一切正常"。
func TestTransition_IllegalFailsClosed(t *testing.T) {
	cases := [][2]State{
		{StateClosed, StateReady},    // 终态不可复活
		{StateClosed, StateLaunching},
		{StateClosed, StateCrashed},
		{StateCrashed, StateReady},   // 故障后不得静默恢复
		{StateCrashed, StateLaunching},
		{StateReady, StateIdle},      // 不能倒退
		{StateIdle, StateReady},      // 不能跳过 Launching
	}
	for _, c := range cases {
		s := &Session{State: c[0]}
		err := s.Transition(c[1], "x")
		if !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("%s → %s 应报 ErrIllegalTransition，实际: %v", c[0], c[1], err)
		}
		if s.State != c[0] {
			t.Fatalf("非法转移后状态不得变化：期望仍为 %s，实际 %s", c[0], s.State)
		}
	}
}

// TestTransition_CrashedKeepsReason 崩溃原因必须留存（UI 要能说明为什么坏了）。
func TestTransition_CrashedKeepsReason(t *testing.T) {
	s := &Session{State: StateReady}
	if err := s.Transition(StateCrashed, "设备已解绑"); err != nil {
		t.Fatal(err)
	}
	if s.Reason != "设备已解绑" {
		t.Fatalf("崩溃原因应保留，实际 %q", s.Reason)
	}
	// 关闭后原因清空：界面只显示"已关闭"，残留原因会误导。
	if err := s.Transition(StateClosed, ""); err != nil {
		t.Fatal(err)
	}
	if s.Reason != "" {
		t.Fatalf("关闭后原因应清空，实际 %q", s.Reason)
	}
}

// TestSnapshot_IsCopy 快照必须是值拷贝（改快照不得影响原对象）。
func TestSnapshot_IsCopy(t *testing.T) {
	s := &Session{ID: "b_1", State: StateReady, CurrentURL: "https://a"}
	cp := s.Snapshot()
	cp.State = StateClosed
	cp.CurrentURL = "https://b"
	if s.State != StateReady || s.CurrentURL != "https://a" {
		t.Fatal("快照必须是值拷贝，不得反向影响原会话")
	}
}

// TestClosed_CrashedStillAlive Crashed 仍需被 Close 回收，故不算 Closed。
func TestClosed_CrashedStillAlive(t *testing.T) {
	s := &Session{State: StateCrashed}
	if s.Closed() {
		t.Fatal("Crashed 仍算活着（需 Close 回收宿主资源）")
	}
	if s.Ready() {
		t.Fatal("Crashed 不可用")
	}
}

// TestRegistry_NewIDFormat 会话 ID 形如 b_ + 16 位十六进制（随机不可枚举）。
func TestRegistry_NewIDFormat(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 50; i++ {
		id, err := newID()
		if err != nil {
			t.Fatal(err)
		}
		if len(id) != 18 || id[:2] != "b_" {
			t.Fatalf("ID 形状不符: %q", id)
		}
		if seen[id] {
			t.Fatalf("ID 重复: %q", id)
		}
		seen[id] = true
	}
}

// TestRegistry_ListSortsByCreatedDesc 列表按创建时间倒序（面板最新会话在最上）。
func TestRegistry_ListSortsByCreatedDesc(t *testing.T) {
	r := NewRegistry(nil, nil)
	base := time.Now()
	// 直接构造内部记录，避开需要真实宿主。
	for i, id := range []string{"b_1", "b_2", "b_3"} {
		r.sessions[id] = &Session{ID: id, State: StateReady, CreatedAt: base.Add(time.Duration(i) * time.Second)}
		r.owners[id] = "u1"
	}
	got := r.List("u1")
	if len(got) != 3 {
		t.Fatalf("期望 3 条，实际 %d", len(got))
	}
	if got[0].ID != "b_3" || got[2].ID != "b_1" {
		t.Fatalf("应按创建时间倒序，实际顺序 %v", []string{got[0].ID, got[1].ID, got[2].ID})
	}
}

// TestRegistry_ListOwnerFilter 归属过滤：不得列出别人的会话。
func TestRegistry_ListOwnerFilter(t *testing.T) {
	r := NewRegistry(nil, nil)
	r.sessions["b_a"] = &Session{ID: "b_a", State: StateReady, CreatedAt: time.Now()}
	r.owners["b_a"] = "alice"
	r.sessions["b_b"] = &Session{ID: "b_b", State: StateReady, CreatedAt: time.Now()}
	r.owners["b_b"] = "bob"

	if got := r.List("alice"); len(got) != 1 || got[0].ID != "b_a" {
		t.Fatalf("alice 只应看到自己的会话，实际 %v", got)
	}
	if got := r.List(""); len(got) != 2 {
		t.Fatalf("空 owner 表示不过滤，应看到 2 条，实际 %d", len(got))
	}
}

// TestRegistry_HostRejectsOtherOwner 越权附着必须按「不存在」处理（不做存在性泄漏）。
func TestRegistry_HostRejectsOtherOwner(t *testing.T) {
	r := NewRegistry(nil, nil)
	r.sessions["b_a"] = &Session{ID: "b_a", State: StateReady}
	r.owners["b_a"] = "alice"
	// server 宿主为 nil → hostFor 会返回 ErrHostUnavailable；
	// 但越权校验发生在它之前，必须**先**返回 ErrNotFound，否则就成了会话 ID 探测器。
	_, err := r.Host("b_a", "bob")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("越权访问应按不存在处理，实际: %v", err)
	}
}

// TestRegistry_HostRejectsNotReady 未就绪的会话不可被操作。
func TestRegistry_HostRejectsNotReady(t *testing.T) {
	r := NewRegistry(nil, nil)
	r.sessions["b_a"] = &Session{ID: "b_a", State: StateCrashed}
	r.owners["b_a"] = "alice"
	_, err := r.Host("b_a", "alice")
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("Crashed 会话应报 ErrNotReady，实际: %v", err)
	}
}
