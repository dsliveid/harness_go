package hostimpl

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"harness-go/pkg/toolapi"
)

// ============ 网络代理 env 注入回归门禁（2026-12） ============
//
// 注意与本包 proxy_test.go 区分：那个文件测的是**能力代理**（workspace.invoke
// 远端读写），本文件测的是**网络代理**（HTTP_PROXY 等环境变量）。两者同名不同义。

// envMap 把 []string 的 KEY=VALUE 形式转为 map，便于断言。
func envMap(list []string) map[string]string {
	out := make(map[string]string, len(list))
	for _, kv := range list {
		if i := strings.IndexByte(kv, '='); i > 0 {
			out[kv[:i]] = kv[i+1:]
		}
	}
	return out
}

// TestChildCommandEnvInjectsProxy 注入代理来源后，六组大小写变量与 NO_PROXY 必须齐全。
//
// 为什么六组都要断言：只下发一组是经典漏网点 —— curl 认小写、Java 认大写，
// 用户会得到「curl 通但 npm 超时」这种极难归因的现象。
func TestChildCommandEnvInjectsProxy(t *testing.T) {
	env := envMap(childCommandEnv(nil, nil, func() string { return "127.0.0.1:7890" })) // 故意缺协议头
	const want = "http://127.0.0.1:7890"
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if env[k] != want {
			t.Fatalf("%s = %q，期望 %q（缺协议头应被自动补全）", k, env[k], want)
		}
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if env[k] == "" {
			t.Fatalf("%s 必须下发（防本地服务被绕进代理）", k)
		}
		for _, must := range []string{"localhost", "127.0.0.1"} {
			if !strings.Contains(env[k], must) {
				t.Fatalf("%s 必须包含 %q，实际 %q", k, must, env[k])
			}
		}
	}
}

// TestChildCommandEnvNoProxySourceUnchanged 未注入代理来源时，行为与改造前逐字一致。
//
// 这是「不破坏既有行为」的硬要求：run_command 是最高频工具，
// 任何无意引入的环境变量都可能改变用户脚本的行为。
func TestChildCommandEnvNoProxySourceUnchanged(t *testing.T) {
	base := childCommandEnv(map[string]string{"FOO": "bar"}, nil, nil)
	m := envMap(base)
	if m["FOO"] != "bar" {
		t.Fatalf("请求 Env 应原样透传，得到 %v", m)
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "NO_PROXY"} {
		if _, ok := m[k]; ok {
			t.Fatalf("未注入代理来源时不得出现 %s", k)
		}
	}
}

// TestChildCommandEnvEmptyProxyNoVars 代理来源返回空串（= 未启用）时不得注入任何变量。
func TestChildCommandEnvEmptyProxyNoVars(t *testing.T) {
	m := envMap(childCommandEnv(nil, nil, func() string { return "" }))
	if len(m) != 0 {
		t.Fatalf("未启用代理时不应注入变量，得到 %v", m)
	}
}

// TestChildCommandEnvIllegalProxyDegrades 代理地址非法时降级为「不注入」，但不得 panic。
//
// 取舍说明：命令本身仍应能跑（用户可能正要用 curl 排查代理问题），
// 因此这里选择降级而不是让整个 run_command 失败。
func TestChildCommandEnvIllegalProxyDegrades(t *testing.T) {
	m := envMap(childCommandEnv(nil, nil, func() string { return "ftp://127.0.0.1:21" }))
	if len(m) != 0 {
		t.Fatalf("非法代理地址不应注入变量，得到 %v", m)
	}
}

// TestCommandProxyEnvUsesRealEnv 端到端：真正起一个子进程，验证它能读到代理变量。
//
// 只断言 Go 侧拼装结果是不够的 —— 必须确认这些变量真的传到了子进程环境
// （否则一旦 Env 赋值链路上有覆盖，测试仍会通过）。
func TestCommandProxyEnvUsesRealEnv(t *testing.T) {
	runner := NewCommandRunner(CommandOptions{
		Root:        t.TempDir(),
		ProxySource: func() string { return "http://127.0.0.1:7890" },
	})

	// 复用本包既有的 shellCmd：输出全部环境变量，再在 stdout 里查找代理变量。
	cmd, args := shellCmd("env")
	if runtime.GOOS == "windows" {
		cmd, args = "cmd", []string{"/c", "set"}
	}

	res, err := runner.Run(context.Background(), toolapi.CommandRequest{
		Cmd: cmd, Args: args, Timeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatalf("执行环境变量打印命令失败: %v", err)
	}
	// 断言口径按平台区分：
	//   - Windows 环境变量**大小写不敏感**，`cmd /c set` 会把六组折叠成一组显示，
	//     因此只能断言「存在该键且值为代理地址」（大小写两种写法都接受）；
	//   - 类 Unix 大小写敏感，大写与小写是两条独立变量，必须各自存在。
	want := "http://127.0.0.1:7890"
	found := false
	for _, line := range strings.Split(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		lower := strings.ToLower(line)
		if lower == "http_proxy="+want || lower == "https_proxy="+want {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("子进程环境未读到代理变量（期望值 %s），实际 stdout:\n%s", want, res.Stdout)
	}
	if runtime.GOOS != "windows" {
		// 类 Unix 下大写必须真实存在：Java / 旧版 Go 工具链只认大写。
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
			if !strings.Contains(res.Stdout, k+"="+want) {
				t.Fatalf("类 Unix 下 %s 必须存在，实际 stdout:\n%s", k, res.Stdout)
			}
		}
	}
}
