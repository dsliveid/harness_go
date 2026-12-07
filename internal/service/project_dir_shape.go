package service

// 设备空间 project_dir 的**形态校验**（D3-C / F3.2）。
//
// 责任边界（必须记牢，历史上被误读过多次）：
//   - 本文件**只做形态校验**：不 stat、不查白名单、不碰文件系统。
//   - 谁是「设备空间」由调用方判定（session_service.go::Create 的 wsID 判定），
//     本文件不读库、不猜归属。
//   - 服务端空间的 project_dir 校验**完全不在这里**：它参与服务端执行根解析，
//     由 internal/service/execution_root.go::ResolveExecutionRoot 做
//     绝对路径 / 存在性 / 白名单 / 软链逃逸四道校验（阶段一已定案，禁止在此重复）。
//
// 为什么设备空间仍要形态校验：
// 服务端碰不到设备磁盘，无法验证路径真假（也没有必要——真正的沙箱校验由端侧
// Policy::check_path 在执行时完成）。但明显畸形的输入（相对路径、`..` 穿越段、
// NUL 字节）在任何一侧都不可能成立，尽早 400 可以省掉一次无效的设备往返，
// 也避免把畸形字符串原样落库后让端侧/前端各自面对脏数据。
//
// 为什么空串放行（与实施文档 F3.2 里「非空」一条的差异，设计如此）：
// 设备空间下 project_dir **不生效**（执行根恒为空根，端侧沙箱根由 reload_policy
// 本地下发），前端完全可以不传；把它当成必填只会拒掉合法请求，正好违背本阶段
// 「不误拒」的核心目标（见 docs/D1-D3-执行面归属与项目目录实施方案.md §4.1）。
// 形态校验只在「用户确实给了一个值」时生效。

import (
	"path/filepath"
	"strings"
)

// validateDeviceProjectDirShape 校验设备空间 project_dir 的形态。
//
// 仅当 projectDir 非空（去空白后）时校验；空串表示「不提供默认目录提示」，合法。
func validateDeviceProjectDirShape(projectDir string) error {
	dir := strings.TrimSpace(projectDir)
	if dir == "" {
		return nil
	}
	// ① NUL 字节：任何路径 API 都不可能接受，且会截断底层 syscall 参数。
	if strings.IndexByte(dir, 0) >= 0 {
		return invalidArg("项目目录不能包含 NUL 字节")
	}
	// ② `..` 段：设备侧路径的穿越段一律拒绝（段级判断，不误伤 `..foo` 这类合法文件名）。
	if hasParentDirSegment(dir) {
		return invalidArg("项目目录不能包含 .. 段")
	}
	// ③ 绝对路径形态：设备可能是异构平台（服务端 Linux、设备 Windows 或反之），
	// 故不能只用 filepath.IsAbs —— 它按**当前宿主**语义判定，会把 `D:\work` 判成相对路径。
	if !looksAbsolutePath(dir) {
		return invalidArg("项目目录必须是设备侧绝对路径（如 /Users/me/proj 或 D:\\work）")
	}
	return nil
}

// hasParentDirSegment 判断路径是否含 `..` 段（同时按 `/` 与 `\` 切分，覆盖异构平台）。
func hasParentDirSegment(p string) bool {
	segments := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
	for _, seg := range segments {
		if seg == ".." {
			return true
		}
	}
	return false
}

// looksAbsolutePath 跨平台判断「像不像绝对路径」。
//
// 只做形态判定，不解析、不清洗、不改写 —— 服务端不拥有这些路径，任何「修正」
// 都会让存进库的字符串与用户在设备上选的路径不一致。
func looksAbsolutePath(p string) bool {
	// ① 当前宿主语义（POSIX 的 /x；Windows 的 C:\x 与 UNC \\host\share）。
	if isAbsOnThisHost(p) {
		return true
	}
	// ② POSIX 形态：Windows 宿主的 filepath.IsAbs 不认前导 `/`，
	// 但设备可能是 macOS/Linux，形如 /Users/me/proj 必须被接受。
	if strings.HasPrefix(p, "/") {
		return true
	}
	// ③ Windows 盘符形态：C:\ 或 C:/（大小写不限）。
	if len(p) >= 3 && isASCIILetter(p[0]) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	// ④ UNC 形态：\\host\share（POSIX 宿主上 filepath.IsAbs 不认，需显式判）。
	if strings.HasPrefix(p, `\\`) {
		return true
	}
	return false
}

func isASCIILetter(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// isAbsOnThisHost 把「当前宿主语义」隔离在一个函数里：
// 跨平台分支（POSIX / 盘符 / UNC）在 looksAbsolutePath 中显式补齐，
// 这里只回答「按本机 filepath 语义算不算绝对路径」。
func isAbsOnThisHost(p string) bool {
	return filepath.IsAbs(p)
}
