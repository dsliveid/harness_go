package llm

// SSE 单行上限（O1）的边界实测（2026-12）。
//
// ## 背景
//
// `newOpenAIStream` 用 `bufio.Scanner` 读 SSE，上限由 `maxSSELineBytes` 决定
// （O1 议题定案时从 1MB 提到 8MB，理由见该常量的注释）。
//
// 原注释说"工具参数分片"——但**分片本身天然是小的**：
// `delta.tool_calls[].function.arguments` 是增量片段，上游按 token 一个个发。
// 所以上限对分片场景其实非常宽松。
//
// 真正可能击穿它的是「上游一次性把整个参数值放在一行里发」的实现差异，
// 而端侧 `write_file` 允许的单次内容上限是 **4MB**
// （`harness_desktop/crates/hd-core/src/executor/fs_util.rs:324`
// 的 `WRITE_MAX_BYTES = 4 * 1024 * 1024`）。上限必须高于这个业务上限，
// 否则合规的 4MB 写入会**永远读不进来**（重试无用）。
//
// ## 本文件的作用
//
// 用真实 httptest 服务端实测三个边界，把结论钉死成可执行的证据，
// 而不是靠"注释说上限够用"这类无法验证的判断：
//
//  1. 恰好在限内的单行 → 必须能读（不能误伤）；
//  2. 明显超过限的单行 → 必须报错**且带 `token too long` 这个可归因的 cause**
//     （这正是 `Detail()` 存在的意义：让排障时能区分"要改上限"与"重试就行"）；
//  3. 分片累积远超上限（每片都小）→ 必须正常读完（分片场景不受上限影响）。

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// sseLimit 直接引用实现里的常量。
//
// 不用独立字面量：本文件的三个用例是**上限语义**的守卫（"内可读 / 外必报错 /
// 分片不受影响"），而不是"具体数字"的守卫。数字变了用例应自动跟上，
// 否则每次调上限都要改两处，且容易改漏让用例失去意义。
//
// ⚠️ 代价：正因为自适应，把上限**调小**时这些用例不会失败
// （已实测确认）。故"上限不得低于业务上限"由下方 `TestSSELimitCoversWriteMaxBytes`
// 用**硬编码数字**单独守住 —— 两者职责不同，不可合并。
const sseLimit = maxSSELineBytes

// 端侧 `write_file` 的单次内容上限（硬编码引用）。
//
// 真源：`harness_desktop/crates/hd-core/src/executor/fs_util.rs` 的
// `WRITE_MAX_BYTES = 4 * 1024 * 1024`。
const clientWriteMaxBytes = 4 * 1024 * 1024

// 🔴 SSE 单行上限必须**严格大于**端侧写入上限。
//
// ## 为什么必须有一条硬编码数字的断言
//
// 上面三个用例都用 `sseLimit` 自适应，上限调小它们照样通过。但对本项目而言
// 「上限 < 4MB」是一个**真实缺陷**：上游若把 4MB 的 `write_file` 参数塞进一行，
// 该行永远读不进来，且重试无用（每行都这么大）。
//
// 这条用例把「必须 > 4MB」钉死成不随实现变化的契约：谁把上限调小，这里就红。
// 调大（或端侧写入上限提高）时，需同步更新两边的常量 —— 这正是我们希望
// 被强制发生的动作。
func TestSSELimitCoversWriteMaxBytes(t *testing.T) {
	if maxSSELineBytes <= clientWriteMaxBytes {
		t.Fatalf(
			"SSE 单行上限（%d 字节）必须大于端侧写入上限（%d 字节）：\n"+
				"  否则上游把一次 write_file 的完整参数放在单行里发时，该行永远读不进来，\n"+
				"  且重试无用（每行都这么大）。\n"+
				"  参考：harness_desktop/crates/hd-core/src/executor/fs_util.rs 的 WRITE_MAX_BYTES",
			maxSSELineBytes, clientWriteMaxBytes)
	}
}

// 构造一行恰好 size 字节的 SSE data 行内的 JSON（填充在 content 字段里）。
func sseLineOfSize(size int) string {
	// 固定开销：`{"choices":[{"index":0,"delta":{"content":""}}]}` 约 46 字节，
	// 留足余量后把剩余都塞进 content。
	const overhead = 64
	pad := size - overhead
	if pad < 0 {
		pad = 0
	}
	return fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":"%s"}}]}`, strings.Repeat("x", pad))
}

// ① 恰好在上限内的长单行必须能读（防止把上限收得太紧而误伤正常流量）。
func TestSSELineWithinLimitIsReadable(t *testing.T) {
	line := sseLineOfSize(sseLimit - 4096) // 留 4KB 余量，确保整行 < 1MB
	srv, _ := sseServer(t, []string{line})
	p := newTestProvider(t, srv.URL, 5*time.Second)

	stream, err := p.ChatStream(context.Background(), ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	var got int
	for {
		ch, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("上限内的单行不得失败，实际：%v", err)
		}
		got += len(ch.Delta)
	}
	if got == 0 {
		t.Fatal("应读到内容")
	}
}

// ② 超过上限的单行必须失败，且 cause 必须是"要改上限"这一类（可归因）。
//
// 🔴 这条同时守住 `Detail()` 的价值：若 cause 丢失，用户只看到"读取流失败"，
// 无法区分"重试就行"与"这一行永远读不进来"。
func TestSSELineOverLimitFailsWithAttributableCause(t *testing.T) {
	line := sseLineOfSize(sseLimit + 64*1024) // 超上限 64KB
	srv, _ := sseServer(t, []string{line})
	p := newTestProvider(t, srv.URL, 5*time.Second)

	stream, err := p.ChatStream(context.Background(), ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	var recvErr error
	for {
		_, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			recvErr = err
			break
		}
	}
	if recvErr == nil {
		t.Fatal("超过 1MB 的单行必须报错（否则说明上限失效）")
	}

	detail := AsError(recvErr).Detail()
	// bufio.Scanner 的原始文案是 "bufio.Scanner: token too long"。
	if !strings.Contains(detail, "token too long") {
		t.Fatalf("Detail 必须含可归因的 cause（token too long），"+
			"否则运维无法判断该改上限还是该重试。实际：%q", detail)
	}
	if !strings.Contains(detail, "读取流失败") {
		t.Fatalf("Detail 必须保留人话前缀。实际：%q", detail)
	}
}

// ③ 分片累积远超上限、但**每片都小**时必须正常读完（真实场景）。
//
// 这是最贴近现实的形态：模型输出的工具参数是逐 token 分片的。
// 本用例累积到上限的 1.5 倍（每片仅 4KB），验证"单行上限"不会误伤"总量很大"。
func TestSSEChunkedArgsExceedingLimitAccumulateFine(t *testing.T) {
	// 目标累积量 = 上限的 1.5 倍；每片 4KB（远小于上限，模拟真实分片）。
	const chunkSize = 4096
	chunkCount := (sseLimit / chunkSize) * 3 / 2
	chunks := make([]string, 0, chunkCount+3)
	chunks = append(chunks, `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_big","function":{"name":"write_file","arguments":""}}]}}]}`)
	// 第一片给 JSON 开头
	chunks = append(chunks, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"big.txt\",\"content\":\""}}]}}]}`)
	pad := strings.Repeat("A", chunkSize)
	for i := 0; i < chunkCount; i++ {
		chunks = append(chunks, fmt.Sprintf(
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"%s"}}]}}]}`, pad))
	}
	// 收尾
	chunks = append(chunks, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"}"}}]}}]}`)
	chunks = append(chunks, `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)

	srv, _ := sseServer(t, chunks)
	p := newTestProvider(t, srv.URL, 5*time.Second)

	stream, err := p.ChatStream(context.Background(), ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	var args strings.Builder
	for {
		ch, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("分片累积不应受单行上限影响，实际：%v", err)
		}
		if ch.ToolCall != nil {
			args.WriteString(ch.ToolCall.ArgumentsDelta)
		}
	}
	total := args.Len()
	want := chunkCount * chunkSize
	if total < want {
		t.Fatalf("应累积到 %d 字节以上的参数，实际 %d 字节（分片读取可能被提前截断）",
			want, total)
	}
	// 关键：总量远超上限，但真正的单行始终只有 ~4KB —— 证明限的是"行"不是"总量"。
	if total <= sseLimit {
		t.Fatalf("本用例意在验证「总量超过上限」，但实际总量 %d 未超过上限 %d",
			total, sseLimit)
	}
}
