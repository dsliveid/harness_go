// 本文件实现「hd-cli 端侧」联调模式（`-mode runner -runner-backend cli` / `-cli-bin <path>`）。
//
// ## 为什么不复用 runner.go 的 [R1]~[R5]
//
// 两种端侧的**通信契约根本不同**，共用一套流程只会让两边互相污染：
//
//	| 维度 | hd-host --runner | hd-cli（长驻） |
//	|---|---|---|
//	| 令牌通道 | stdin 第一行 `{"op":"auth","token":...}` | **只从 `--token-file` 读**，读完立即 unlink |
//	| 是否读 stdin | 是（且 stdin EOF 即自杀，防孤儿） | **否** |
//	| 工作区策略 | 可经 stdin 下发 `reload_policy` | 无控制通道，用 `hd_core::default_roots()` |
//	| 收尾方式 | stdin 下发 shutdown + 关 stdin（优雅退出码 0） | 只能定向 Kill 自己 exec 的 PID |
//
// 因此 runner.go 的 host 路径**一字未改**，本文件是纯增量。
//
// ## 三条红线（逐条在代码里落地）
//
//  1. **令牌只经文件**：写进 `os.CreateTemp`（系统临时目录，**不落用户目录**），权限 0600；
//     进程退出后立刻删除（hd-cli 自己也会 unlink，双保险）。令牌绝不出现在 argv / env 里。
//  2. **只杀自己拉起的 PID**：统一走 `cmd.Process.Kill()`，绝不按镜像名全局杀。
//  3. **二进制缺失 = SKIP（退出码 0）**：与 [R1] 口径一致，并打印可照抄的构建命令。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"harness-go/internal/device"
	"harness-go/internal/model"
)

// ============ C1 二进制探测 ============

// detectCLIBinary 按「显式 -cli-bin → HD_CLI_BIN → cargo 约定路径」顺序探测 hd-cli。
//
// 与 detectRunnerBinary 同构但**刻意独立**：两者的环境变量名与含义不同
// （HD_RUNNER_BIN 指向 hd-host，HD_CLI_BIN 指向 hd-cli），合并会让「设了一个变量却拉起另一个程序」。
func detectCLIBinary(explicit string) (string, []runnerCandidate, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		c := runnerCandidate{Path: p, Reason: "命令行 -cli-bin 显式指定"}
		if resolved, err := prepareRunnerPath(c); err == nil {
			return resolved, []runnerCandidate{c}, nil
		}
		return "", []runnerCandidate{c}, fmt.Errorf("显式指定的 -cli-bin 不可用：%s", p)
	}

	var cands []runnerCandidate
	if env := strings.TrimSpace(os.Getenv("HD_CLI_BIN")); env != "" {
		cands = append(cands, runnerCandidate{Path: env, Reason: "环境变量 HD_CLI_BIN"})
	}
	cands = append(cands, cliSiblingTargets()...)
	for _, c := range cands {
		if resolved, err := prepareRunnerPath(c); err == nil {
			return resolved, cands, nil
		}
	}
	return "", cands, errors.New("未找到 hd-cli 可执行文件（需 cargo build -p hd-host --bin hd-cli，不带 --features gui）")
}

// cliSiblingTargets 生成「cwd 及其至多 2 层祖先」的同级 harness_desktop cargo 产物候选。
//
// 为什么需要上溯：约定路径 `..\harness_desktop\...` 只在**工作区根目录**运行时成立。
// 而 `go run .`（进到 cmd/device-e2e 里跑）或 IDE 用包目录当 cwd 都是常见姿势 ——
// 那时单层 `..` 会指向 `cmd\harness_desktop`，明明构建好了却报 SKIP，属于纯粹的自伤。
// 上溯只读 stat、不递归遍历，成本可忽略。
func cliSiblingTargets() []runnerCandidate {
	var out []runnerCandidate
	cwd, err := os.Getwd()
	if err != nil {
		// 拿不到 cwd 就退回单层相对路径（与 host 路径口径一致）。
		return []runnerCandidate{{Path: filepath.Join("..", "harness_desktop", "target", "debug", "hd-cli.exe"),
			Reason: "cargo debug 约定产物（相对 cwd 单层）"}}
	}
	dir := cwd
	for depth := 0; depth <= 2; depth++ {
		for _, profile := range []string{"debug", "release"} {
			for _, name := range cliExeNames() {
				out = append(out, runnerCandidate{
					Path: filepath.Join(dir, "..", "harness_desktop", "target", profile, name),
					Reason: fmt.Sprintf("从 %s 相对定位的同级 harness_desktop cargo %s 产物",
						filepath.Clean(dir), profile),
				})
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return out
}

// cliExeNames 当前平台下可能的 hd-cli 文件名。
func cliExeNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"hd-cli.exe", "hd-cli"}
	}
	return []string{"hd-cli"}
}

// cliBuildHint 缺失时的可执行建议（照抄即可）。
// ⚠️ 必须**不带** --features gui：hd-cli 的价值就是完全不链接 Tauri/WebView2。
func cliBuildHint() string {
	sep := "/"
	if runtime.GOOS == "windows" {
		sep = "\\"
	}
	return "请先构建：cd .." + sep + "harness_desktop && cargo build -p hd-host --bin hd-cli" +
		"（🔴 不要加 gui feature；产物 target" + sep + "debug" + sep + "hd-cli[.exe]，" +
		"或 -cli-bin 指向已有二进制 / 设 HD_CLI_BIN）"
}

// ============ C2 子进程封装 ============

// cliProcess hd-cli 长驻子进程句柄。
//
// 与 runnerProcess 的关键差异：**没有 stdin**。hd-cli 长驻模式不读 stdin，
// 因此这里不给它 stdin 管道（`cmd.Stdin` 留 nil → 子进程从空设备读，立即 EOF），
// 也就没有「写 auth 行 / 关 stdin 促自杀」这些手段。
//
// 复用同包的 tailBuffer：日志尾部截断策略与 host 路径完全一致。
type cliProcess struct {
	cmd    *exec.Cmd
	stdout *tailBuffer
	stderr *tailBuffer
	args   []string

	done chan struct{}

	mu      sync.Mutex
	waitErr error
}

// startCLIProcess 拉起 hd-cli 长驻进程（令牌通过 --token-file 传入，绝不进 argv）。
func startCLIProcess(bin, workDir string, args []string) (*cliProcess, error) {
	cmd := exec.Command(bin, args...)
	cmd.Dir = workDir
	// 🔴 安全红线：不给 cmd.Env 追加任何东西 —— 令牌只经文件，argv 里只有文件**路径**。

	p := &cliProcess{
		cmd:    cmd,
		stdout: newTailBuffer(16 << 10),
		stderr: newTailBuffer(16 << 10),
		args:   args,
		done:   make(chan struct{}),
	}
	// stdin 留 nil 是**刻意**的：hd-cli 不读 stdin（契约见 hd_cli.rs 模块文档）。
	// 若接一个管道却从不写入，反而会让将来「有人给它加一个读 stdin 的兼容路径」时误判可用。
	cmd.Stdout = p.stdout
	cmd.Stderr = p.stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 %s 失败: %w", bin, err)
	}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.waitErr = err
		p.mu.Unlock()
		close(p.done)
	}()
	return p, nil
}

func (p *cliProcess) pid() int { return p.cmd.Process.Pid }

// exited 非阻塞报告是否已退出（返回退出错误，nil 表示 0）。
func (p *cliProcess) exited() (bool, error) {
	select {
	case <-p.done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return true, p.waitErr
	default:
		return false, nil
	}
}

func (p *cliProcess) exitErrText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waitErr == nil {
		return ""
	}
	return p.waitErr.Error()
}

// kill 定向终止**本次 exec 的 PID**（绝不按镜像名全局杀）。
func (p *cliProcess) kill() {
	if alreadyExited, _ := p.exited(); alreadyExited {
		return
	}
	_ = p.cmd.Process.Kill()
	<-p.done // 回收，避免僵尸 / 句柄泄漏
}

// waitExit 等待退出；超时则定向强杀自己的 PID 并返回错误。
func (p *cliProcess) waitExit(timeout time.Duration) (int, error) {
	select {
	case <-p.done:
		p.mu.Lock()
		err := p.waitErr
		p.mu.Unlock()
		return p.exitCode(), err
	case <-time.After(timeout):
		p.kill()
		return p.exitCode(), fmt.Errorf("等待子进程退出超时（%s），已定向终止本次 PID", timeout)
	}
}

func (p *cliProcess) exitCode() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waitErr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(p.waitErr, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// cleanup 幂等收尾（defer 用）：定向 Kill 自己的 PID（CLI 无优雅退出通道）。
func (p *cliProcess) cleanup() { p.kill() }

// showOutput 打印子进程尾部输出（失败排查的唯一现场）。
func (p *cliProcess) showOutput() {
	if s := p.stdout.String(); s != "" {
		fmt.Printf("     ↳ stdout 尾部：\n%s\n", indent(s, "       "))
	}
	if s := p.stderr.String(); s != "" {
		fmt.Printf("     ↳ stderr 尾部：\n%s\n", indent(s, "       "))
	}
}

// leakedToken 在子进程输出里查找令牌明文（判据 3 的自检手段）。
//
// 诚实口径：缓冲只保留尾部 16KB，因此「扫不到」只能证明**尾部**无泄漏，
// 不能证明全程无泄漏；但 hd-cli 侧令牌本来就从文件读、日志一律打码，这里是防回归的额外一道。
func (p *cliProcess) leakedToken(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	if strings.Contains(p.stdout.String(), token) {
		return "stdout", true
	}
	if strings.Contains(p.stderr.String(), token) {
		return "stderr", true
	}
	return "", false
}

// ============ C3 主流程 ============

// cliRunnerArgs 组装 hd-cli 长驻模式参数。
//
// 抽成纯函数是为了让「明文 ws:// 必带 --dev」「令牌只以文件路径出现」这两条
// 不变量能被单测钉住 —— 它们丢了不会编译失败，只会表现为「连不上 / 令牌泄漏」。
func cliRunnerArgs(wsURL, tokenFile, configDir string, wantDev bool) []string {
	args := []string{
		"--server", wsURL,
		"--token-file", tokenFile,
		"--config-dir", configDir,
	}
	if wantDev {
		args = append(args, "--dev")
	}
	return args
}

// needsDevFlag 判断明文 ws:// 是否需要 --dev 放行（hd-cli 对 ws:// 无 --dev 会以退出码 2 拒绝）。
func needsDevFlag(wsURL string) bool {
	return strings.HasPrefix(strings.ToLower(wsURL), "ws://")
}

// runCLIMode 走「hd-cli 端侧」联调链（C1~C5）。
//
// 前置条件与 host 路径相同：[0] 登录、[1] 签发配对码、[2] 配对换 device_token 已由 runAll 完成。
// userToken / httpCli / forceInproc 三个参数是为「复用 [6] 的派发通道选择」而传入的：
// hd-cli 模式的派发必须与默认模式走**同一条通道选择逻辑**，否则两套逻辑迟早漂移。
func (r *runner) runCLIMode(ctx context.Context, h *harnessServer, baseURL, userToken string,
	httpCli *http.Client, paired *pairResult, flags runnerFlags, forceInproc bool) {

	// ---------- C1 探测二进制 ----------
	fmt.Println("\n[C1] 探测 hd-cli 真实二进制（无窗口长驻 CLI，令牌走 --token-file）")
	bin, tried, err := detectCLIBinary(flags.CliBinPath)
	if err != nil {
		// 与 [R1] 同口径：环境未就绪 → SKIP，而非 FAIL（退出码仍为 0）。
		r.skip("hd-cli 二进制", fmt.Sprintf("%v（已尝试 %d 个位置）", err, len(tried)))
		for _, c := range tried {
			fmt.Printf("      · %s  ← %s\n", c.Path, c.Reason)
		}
		fmt.Println("  ℹ " + cliBuildHint())
		fmt.Println("  ℹ 其余 [C2]~[C5] 一并跳过；自包含模式（不带 -mode runner）不受影响")
		return
	}
	st, _ := os.Stat(bin)
	sizeMB := float64(st.Size()) / (1 << 20)
	r.pass("hd-cli 二进制", fmt.Sprintf("%s（%.1f MB，探测自 %s）",
		bin, sizeMB, firstLine(reasonOf(tried, bin))))

	// ---------- C2 写临时令牌文件 + 拉起长驻进程 ----------
	fmt.Println("\n[C2] 写临时令牌文件（0600，系统临时目录）→ 拉起 hd-cli 长驻进程（令牌不进 argv/env）")
	wsEndpoint, err := wsEndpointURL(baseURL)
	if err != nil {
		r.fail("拉起 hd-cli", err.Error())
		return
	}
	workDir, err := os.Getwd()
	if err != nil {
		workDir = "."
	}

	// 临时令牌文件：os.CreateTemp 默认 0600，且在系统临时目录（**不落用户目录**）。
	// 用 os.CreateTemp 而非拼固定路径，避免并发跑两个 e2e 时互相覆盖。
	tokenFile, err := os.CreateTemp("", "harness-e2e-hd-cli-token-*")
	if err != nil {
		r.fail("写临时令牌文件", err.Error())
		return
	}
	tokenPath := tokenFile.Name()
	// 双保险：hd-cli 读完会自己 unlink，这里再删一次（Remove 失败说明已被删，属正常）。
	defer func() { _ = os.Remove(tokenPath) }()
	if _, err := tokenFile.WriteString(paired.DeviceToken); err != nil {
		_ = tokenFile.Close()
		r.fail("写临时令牌文件", err.Error())
		return
	}
	if err := tokenFile.Close(); err != nil {
		r.fail("写临时令牌文件", err.Error())
		return
	}
	// 显式收紧权限（Windows 上 Mode 语义有限，但 POSIX 上是真实生效的）。
	if err := os.Chmod(tokenPath, 0o600); err != nil {
		fmt.Printf("  ℹ chmod 0600 失败（%v）—— 令牌仍留在系统临时目录且下一行即被删除\n", err)
	}

	// 隔离配置目录：让本进程与「用户正在用的 GUI 桌面端」拿不同的实例锁 / 档案。
	configDir, err := os.MkdirTemp("", "harness-e2e-hd-cli-cfg-*")
	if err != nil {
		r.fail("创建隔离配置目录", err.Error())
		return
	}
	defer func() { _ = os.RemoveAll(configDir) }()

	args := cliRunnerArgs(wsEndpoint, tokenPath, configDir, flags.Dev && needsDevFlag(wsEndpoint))
	p, err := startCLIProcess(bin, workDir, args)
	if err != nil {
		r.fail("拉起 hd-cli", err.Error())
		return
	}
	// 🔴 从这里开始，任何路径返回都必须回收子进程（含 Ctrl+C 场景）。
	defer p.cleanup()
	cancelWatch := make(chan struct{})
	defer close(cancelWatch)
	go func() {
		select {
		case <-ctx.Done():
			p.kill()
		case <-cancelWatch:
		}
	}()

	// 观察窗：健康进程会稳定连着服务端，绝不自己退出；若立刻退出通常意味着
	// 「缺 --dev / 实例锁被占 / 参数不认」，此时要立刻停手并亮出 stderr。
	select {
	case <-p.done:
		r.fail("拉起 hd-cli", fmt.Sprintf("进程启动即退出（%s）：%s",
			p.exitErrText(), truncate(p.stderr.String()+p.stdout.String(), 400)))
		return
	case <-time.After(1200 * time.Millisecond):
	}
	// argv 展示前把令牌文件路径打码成「已创建」，其余原样 —— 便于排查参数排列问题。
	safeArgs := make([]string, len(p.args))
	for i, a := range p.args {
		if a == tokenPath {
			safeArgs[i] = "<临时令牌文件>"
			continue
		}
		safeArgs[i] = a
	}
	r.pass("拉起 hd-cli", fmt.Sprintf("pid=%d token=%s（写入 %s，0600）ws_url=%s config_dir=%s args=%v",
		p.pid(), maskToken(paired.DeviceToken), filepath.Base(tokenPath), wsEndpoint,
		filepath.Base(configDir), safeArgs))

	// ---------- C3 服务端侧断言「设备上线」 ----------
	fmt.Println("\n[C3] 服务端侧断言设备上线（Hub 在线表 + 真实 WS 连接）")
	if ok, why := waitCLIOnline(ctx, h, paired.DeviceID, p, 20*time.Second); !ok {
		r.fail("设备上线断言", why)
		p.showOutput()
		return
	}
	r.pass("设备上线断言", fmt.Sprintf("device_id=%s 已在 Hub 在线表（在线数 %d）",
		paired.DeviceID, h.Hub.Count()))

	// ---------- C4 派发 fs.list → 断言真实回执 ----------
	//
	// 与 [6] 复用同一套通道选择（HTTP 优先 + 旧服务端降级进程内），
	// 不另写一套派发 —— 否则「联调脚本说通过、真实端到端却失败」的漂移无从发现。
	fmt.Println("\n[C4] 派发 fs.list → 断言收到真实 hd-cli task.result（source_trust 恒 untrusted）")
	ch, chErr := chooseDispatchChannel(ctx, httpCli, baseURL, userToken, h, forceInproc)
	if chErr != nil {
		r.fail("派发通道选择", explainDispatchErr(chErr, "fs.list"))
		return
	}
	if ch == nil {
		r.skip("任务派发", "外部服务端无调试派发端点且无进程内派发器可降级")
		return
	}

	taskID := fmt.Sprintf("te-cli-%d", time.Now().UnixNano())
	runID := fmt.Sprintf("run-cli-%d", time.Now().UnixNano())
	started := time.Now()
	res, derr := ch.Dispatch(ctx, device.TaskRequest{
		TaskID:      taskID,
		RunID:       runID,
		ToolEventID: taskID, // 跨仓约定：task_id 恒等于 tool_event_id（端侧据此做幂等）
		ToolName:    "fs.list",
		// 绝对工作区根：hd-cli 的守卫用 hd_core::default_roots()（整机盘符白名单），
		// 绝对路径最不容易有歧义，也便于在结论里直接看出派发的是哪个目录。
		Args:     json.RawMessage(fmt.Sprintf(`{"path":%q}`, filepath.ToSlash(workDir))),
		DeviceID: paired.DeviceID, // 必须证明「派发给了我刚配的这台」
		Timeout:  15 * time.Second,
	})
	if derr != nil {
		r.fail("任务派发", fmt.Sprintf("派发失败：%v（%s）", derr, explainDispatchErr(derr, "fs.list")))
		p.showOutput()
		return
	}
	if res.Degraded {
		r.fail("任务派发", fmt.Sprintf("端侧不可用已降级（error=%q）：本地服务端并未真正与 hd-cli 通上", res.Error))
		p.showOutput()
		return
	}
	if res.DeviceID != "" && res.DeviceID != paired.DeviceID {
		r.fail("任务回执", fmt.Sprintf("收敛设备(%s) 与配对设备(%s) 不一致", res.DeviceID, paired.DeviceID))
		return
	}
	if res.SourceTrust != model.TrustUntrusted {
		r.fail("任务回执", fmt.Sprintf("source_trust 期望 %s，实际 %s", model.TrustUntrusted, res.SourceTrust))
		return
	}
	switch {
	case res.Status == model.ToolOK:
		stepName := ch.StepName
		if ch.Degraded {
			r.degraded(stepName, fmt.Sprintf("task_id=%s status=ok 耗时=%s；%s",
				res.TaskID, time.Since(started).Truncate(time.Millisecond), ch.Note))
		} else {
			r.pass(stepName, fmt.Sprintf("task_id=%s status=ok source_trust=%s 耗时=%s 结果=%s",
				res.TaskID, res.SourceTrust,
				time.Since(started).Truncate(time.Millisecond), truncate(string(res.Result), 200)))
		}
	case res.Timeout:
		r.fail("任务回执", fmt.Sprintf("hd-cli 未在 TTL 内回执（status=%s）——端侧未处理 task.dispatch", res.Status))
		p.showOutput()
		return
	default:
		// 端侧真实回了「失败」：链路成立（帧形状对、能回执），只是被守卫拦掉。
		r.pass("任务回执", fmt.Sprintf("status=%s source_trust=%s error=%q —— 端侧真实回执已到达（链路成立）",
			res.Status, res.SourceTrust, truncate(res.Error, 160)))
	}

	// ---------- C5 定向 Kill + 回收 + 令牌明文自检 ----------
	fmt.Println("\n[C5] 收尾：只对本次 exec 的 PID 定向 Kill → Wait 回收 → 断言无孤儿 + 无令牌明文")
	pid := p.pid()
	p.kill() // 内部 Process.Kill() + <-done（Wait 已返回）
	if stillRunning, _ := p.exited(); !stillRunning {
		r.fail("无孤儿残留", "Wait 已返回但进程仍被判为运行中（状态不一致）")
		return
	}
	r.pass("定向回收", fmt.Sprintf("pid=%d 已被 Kill 并由 Wait 回收（未按镜像名杀任何进程）", pid))

	if where, leaked := p.leakedToken(paired.DeviceToken); leaked {
		r.fail("令牌明文自检", fmt.Sprintf("🔴 子进程 %s 尾部出现令牌明文（令牌红线被破坏）", where))
	} else {
		r.pass("令牌明文自检", fmt.Sprintf("stdout/stderr 尾部（各 16KB）均不含令牌明文 %s",
			maskToken(paired.DeviceToken)))
	}

	// 附带观察：服务端在线表应在连接断开后清理（非失败条件，离线判定走心跳巡检）。
	if offline, _ := waitDeviceOffline(ctx, h, paired.DeviceID, 5*time.Second); offline {
		fmt.Println("  ℹ 服务端在线表已同步移除该设备")
	} else {
		fmt.Println("  ℹ 服务端在线表暂仍显示在线（将随心跳巡检判定离线，属正常时序）")
	}
}

// waitCLIOnline 轮询 Hub 在线表，同时监视 hd-cli 是否提前死掉。
//
// 与 waitDeviceOnline 逻辑同形但**参数类型独立**（*cliProcess）：刻意不改动 host 路径的函数签名，
// 保证「[R1]~[R5] 一字不改」这条红线可被 git diff 直接核对。
func waitCLIOnline(ctx context.Context, h *harnessServer, deviceID string,
	p *cliProcess, timeout time.Duration) (bool, string) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if h.Hub.Online(deviceID) {
			return true, ""
		}
		if exited, err := p.exited(); exited {
			msg := fmt.Sprintf("hd-cli 在设备上线前就退出了（err=%v）", err)
			if s := p.stderr.String(); s != "" {
				msg += "；stderr 尾部：" + truncate(s, 400)
			}
			return false, msg
		}
		select {
		case <-ctx.Done():
			return false, "等待设备上线期间 ctx 被取消"
		case <-time.After(100 * time.Millisecond):
		}
	}
	return false, fmt.Sprintf("等待设备上线超时（%s）：hd-cli 未完成 WS 握手或鉴权被拒"+
		"（检查 --server / --token-file / ws:// 是否漏了 --dev）", timeout)
}
