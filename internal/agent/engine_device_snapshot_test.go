package agent

// 端侧快照元数据提取与记录（2026-12 阶段 A）。
//
// ## 背景
//
// 端侧每次 write_file / edit_file / delete_file 都在用户机器本地落快照，但
// 服务端原先完全不知情：实测会话 d9763577 有 14 次成功端侧写操作，主库
// snapshots 表该会话记录数 = 0，导致 UI 看不到、也无法回滚。
//
// 本文件锁定 `extractDeviceSnapshot` 与 `recordDeviceSnapshot` 的行为：
// 从端侧结果里正确取出元数据，并保证「取不到就不记录」的 fail-safe 语义。

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"harness-go/internal/model"
)

// 端侧结果被包成 {"content": "<端侧原始JSON>", "meta": {...}}，
// snapshot 藏在 content 的**字符串**里 —— 需要二次解析才拿得到。
//
// 这是最容易写错的地方：直接解析外层拿不到 snapshot，会静默漏记所有端侧快照。
func TestExtractDeviceSnapshotFromEnvelope(t *testing.T) {
	// 端侧 WriteFileResult 序列化后的形态（content 是转义字符串）
	inner := `{"content":"已写入 a.txt","path":"F:/ws/a.txt","overwritten":true,` +
		`"bytes_written":6,"snapshot":{"id":"01796801234567890123-0001",` +
		`"path":"a.txt","kind":"before","size":4}}`
	// 外层信封：content 是上面的字符串字面量
	outer := `{"content":` + quoteJSON(inner) + `,"meta":{"executor":"device","device_id":"dev-1"}}`

	meta, ok := extractDeviceSnapshot(outer)
	if !ok {
		t.Fatal("必须能从信封中提取快照元数据（否则所有端侧快照都会静默漏记）")
	}
	if meta.ID != "01796801234567890123-0001" {
		t.Fatalf("快照 ID 解析错误: %q", meta.ID)
	}
	if meta.Path != "a.txt" {
		t.Fatalf("路径必须是相对路径 a.txt，实际 %q", meta.Path)
	}
	if meta.Kind != "before" {
		t.Fatalf("kind 应为 before，实际 %q", meta.Kind)
	}
	if meta.Size != 4 {
		t.Fatalf("size 应为 4，实际 %d", meta.Size)
	}
}

// 端侧未落快照（新建文件 / 旧版本 / 仓库未装配）→ 不记录，也不报错。
func TestExtractDeviceSnapshotAbsentReturnsFalse(t *testing.T) {
	cases := map[string]string{
		"空结果":     ``,
		"无 snapshot": `{"content":"` + quoteJSON(`{"content":"已写入","snapshot":null}`) + `"}`,
		"snapshot 为 null": `{"content":` + quoteJSON(`{"content":"ok","snapshot":null}`) + `}`,
		"content 不是 JSON": `{"content":"纯文本结果"}`,
		"外层不是 JSON":       `not json at all`,
	}
	for name, raw := range cases {
		if _, ok := extractDeviceSnapshot(raw); ok {
			t.Fatalf("%s：不应提取出快照元数据", name)
		}
	}
}

// snapshot 存在但 id 为空 → 视为无快照（没有 id 的记录无法恢复，落库只会污染列表）。
func TestExtractDeviceSnapshotEmptyIDIsIgnored(t *testing.T) {
	inner := `{"content":"ok","snapshot":{"id":"","path":"a.txt","kind":"before","size":0}}`
	outer := `{"content":` + quoteJSON(inner) + `}`
	if _, ok := extractDeviceSnapshot(outer); ok {
		t.Fatal("空 id 不应被视为有效快照")
	}
}

// ============ recordDeviceSnapshot 的过滤语义 ============

// fakeSnapshotRecorder 记录调用，用于断言「是否、以及用什么参数」记录。
type fakeSnapshotRecorder struct {
	calls  int
	info   CallInfo
	device string
	meta   DeviceSnapshotMeta
	err    error
}

func (f *fakeSnapshotRecorder) RecordDeviceSnapshot(
	_ context.Context, info CallInfo, deviceID string, meta DeviceSnapshotMeta,
) error {
	f.calls++
	f.info = info
	f.device = deviceID
	f.meta = meta
	return f.err
}

// 未注入 DeviceSnapshots（未装配）→ 不发生任何记录，行为与改造前一致。
func TestRecordDeviceSnapshotSkippedWhenNotWired(t *testing.T) {
	eng := &Engine{deps: Deps{}} // DeviceSnapshots == nil
	// 不应 panic，也不应有任何副作用。
	eng.recordDeviceSnapshot(context.Background(), RunRequest{SessionID: "s", RunID: "r"},
		"evt-1", "write_file",
		ToolRunResult{Status: model.ToolOK, Executor: model.ExecutorDevice, DeviceID: "dev-1"},
		model.ToolEventExec{Executor: model.ExecutorDevice, DeviceID: "dev-1"})
}

// 服务端本地执行的结果不记录：本地快照由 fs 插件自己登记，重复记录会产生两行。
func TestRecordDeviceSnapshotSkipsServerLocal(t *testing.T) {
	rec := &fakeSnapshotRecorder{}
	eng := &Engine{deps: Deps{DeviceSnapshots: rec}}
	eng.recordDeviceSnapshot(context.Background(), RunRequest{SessionID: "s", RunID: "r"},
		"evt-1", "write_file",
		ToolRunResult{Status: model.ToolOK, Executor: model.ExecutorServer},
		model.ToolEventExec{Executor: model.ExecutorServer})
	if rec.calls != 0 {
		t.Fatalf("服务端本地执行不应记录端侧快照，实际调用 %d 次", rec.calls)
	}
}

// 工具失败不记录：没有产生快照，记录只会污染列表。
func TestRecordDeviceSnapshotSkipsFailedTool(t *testing.T) {
	rec := &fakeSnapshotRecorder{}
	eng := &Engine{deps: Deps{DeviceSnapshots: rec}}
	eng.recordDeviceSnapshot(context.Background(), RunRequest{SessionID: "s", RunID: "r"},
		"evt-1", "write_file",
		ToolRunResult{Status: model.ToolError, Executor: model.ExecutorDevice, DeviceID: "dev-1"},
		model.ToolEventExec{Executor: model.ExecutorDevice, DeviceID: "dev-1"})
	if rec.calls != 0 {
		t.Fatalf("失败的工具不应记录快照，实际调用 %d 次", rec.calls)
	}
}

// 正常路径：端侧成功 + 结果含快照 → 记录一次，锚点与设备正确。
func TestRecordDeviceSnapshotRecordsWithAnchors(t *testing.T) {
	rec := &fakeSnapshotRecorder{}
	eng := &Engine{deps: Deps{DeviceSnapshots: rec}}

	inner := `{"content":"ok","snapshot":{"id":"snap-1","path":"src/a.rs","kind":"before","size":42}}`
	outer := `{"content":` + quoteJSON(inner) + `,"meta":{}}`

	eng.recordDeviceSnapshot(context.Background(),
		RunRequest{SessionID: "sess-9", RunID: "run-9"},
		"evt-9", "write_file",
		ToolRunResult{Status: model.ToolOK, ResultJSON: outer,
			Executor: model.ExecutorDevice, DeviceID: "dev-9"},
		model.ToolEventExec{Executor: model.ExecutorDevice, DeviceID: "dev-9"})

	if rec.calls != 1 {
		t.Fatalf("应记录 1 次，实际 %d 次", rec.calls)
	}
	if rec.info.SessionID != "sess-9" || rec.info.RunID != "run-9" || rec.info.ToolEventID != "evt-9" {
		t.Fatalf("调用锚点错误: %+v", rec.info)
	}
	if rec.device != "dev-9" {
		t.Fatalf("设备 ID 错误: %q", rec.device)
	}
	if rec.meta.ID != "snap-1" || rec.meta.Path != "src/a.rs" {
		t.Fatalf("快照元数据错误: %+v", rec.meta)
	}
}

// 记录失败绝不阻断：tool 已成功，快照只是增强，不能让工具结果变失败。
func TestRecordDeviceSnapshotSwallowsRecorderError(t *testing.T) {
	rec := &fakeSnapshotRecorder{err: errors.New("db is down")}
	eng := &Engine{deps: Deps{DeviceSnapshots: rec}}

	inner := `{"content":"ok","snapshot":{"id":"snap-2","path":"a.txt","kind":"before","size":1}}`
	outer := `{"content":` + quoteJSON(inner) + `}`

	// 不应 panic、不应返回错误（函数无返回值）
	eng.recordDeviceSnapshot(context.Background(), RunRequest{SessionID: "s", RunID: "r"},
		"evt-1", "write_file",
		ToolRunResult{Status: model.ToolOK, ResultJSON: outer,
			Executor: model.ExecutorDevice, DeviceID: "dev-1"},
		model.ToolEventExec{Executor: model.ExecutorDevice, DeviceID: "dev-1"})

	if rec.calls != 1 {
		t.Fatalf("应尝试记录 1 次（只是失败被吞掉），实际 %d 次", rec.calls)
	}
}

// quoteJSON 把字符串转成 JSON 字面量（用于构造信封里的 content 字段）。
//
// 直接调标准库而非手写转义：手写容易漏掉引号/换行，导致测试用的信封本身
// 就不是合法 JSON，那测的就不是被测逻辑了。
func quoteJSON(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}
