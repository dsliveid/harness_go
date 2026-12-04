package api

// 可发布制品目录与下载（工具分发 P1 发布侧）。
// 依据：docs/系统内置工具可安装性与多端协同.md §4.2（下发与安装流程）、§4.3（数据表）。
//
// 端点：
//
//	GET /api/v1/artifacts                列出可发布制品（可选 ?kind= & ?device_id=）
//	GET /api/v1/artifacts/{id}/download  下载制品包二进制流（application/zip）
//
// 🚨 与既有 `GET /api/v1/artifacts/{id}`（快照 CAS 二进制流）的**语义分界**：
// 后者按 sha256 从快照 CAS 取已产出的二进制（会话导出附件等）；本文件的两个端点
// 服务于「工具制品分发」。二者路径不冲突，但绝不能混用：把「下载工具包」打到
// CAS 上只会得到 404 not_found，客户端会误判「制品不存在」。
//
// 鉴权：走全局 Auth 中间件（/api/** 必须携带令牌），handler 内不再自行鉴权。

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"harness-go/internal/apperr"
	"harness-go/internal/model"
	"harness-go/internal/service"
)

// ============ 快照 CAS 制品流下载（R4，docs/基础功能边界与插件化可行性评估.md） ============
//
//	GET /api/v1/artifacts/{id}
//
// 错误码：非法 id（含路径穿越）→ 400 invalid_argument；CAS 无此内容 → 404 not_found；
// 子系统未接线 → 503 unavailable；读盘失败 → 500 internal。

// downloadArtifact 按快照 CAS 引用下载制品二进制流。
//
//	GET /api/v1/artifacts/{id}
func (h *handlers) downloadArtifact(w http.ResponseWriter, r *http.Request) {
	if h.d.Artifacts == nil {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "制品下载子系统未接线（快照 CAS 缺失）"))
		return
	}
	rc, meta, err := h.d.Artifacts.Open(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", meta.FileName))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if meta.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	if _, cErr := io.Copy(w, rc); cErr != nil {
		// 响应头已发出，无法再改写状态码；仅记录日志交由 AccessLog 的字节数观察。
		h.d.Log.Warn("制品流写出中断",
			"artifact", meta.ID, "error", cErr)
	}
}

// ============ 可发布制品目录（迁移 0016） ============

// artifactItemResp 单条可发布制品。
//
// 不复用 model.Artifact 直接序列化：传输契约还要携带「本次差量结论」（action/reason）
// 这类不进库的派生字段。命名风格与 fsRootsResp / fsDirsResp 一致。
type artifactItemResp struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Name    string   `json:"name"`
	Version string   `json:"version"`
	Risk    string   `json:"risk"`
	Deps    []string `json:"deps,omitempty"`
	Origin  string   `json:"origin"`
	// InstallMode 安装方式（随包内置 / 按需下发）。
	InstallMode    string `json:"install_mode"`
	Entrypoint     string `json:"entrypoint,omitempty"`
	ContentHash    string `json:"content_hash,omitempty"`
	Signature      string `json:"signature,omitempty"`
	MinHostVersion string `json:"min_host_version,omitempty"`

	// Action 该设备应对此制品执行的动作：install / upgrade / skip / blocked。
	// 未指定 device_id 时为空串且 ActionKnown=false ——
	// 「没问过设备」不是任何一种安装结论，客户端必须看 ActionKnown 再解释。
	Action      string `json:"action,omitempty"`
	ActionKnown bool   `json:"action_known"`
	Reason      string `json:"reason,omitempty"`
	// DownloadPath 下载描述端点路径（相对本服务，客户端带令牌直连）。
	DownloadPath string `json:"download_path"`
}

// artifactsResp GET /artifacts 响应。
type artifactsResp struct {
	// DeviceID 本次差量判定所用设备（空 = 未按设备判定）。
	DeviceID string `json:"device_id"`
	// Checked 是否做过设备差量判定（false 时 action 恒为空）。
	Checked bool               `json:"checked"`
	Kind    string             `json:"kind"`
	Items   []artifactItemResp `json:"items"`
}

// artifactDownloadResp 制品下载描述（历史 JSON 契约，**已停用**）。
//
// 为什么保留结构定义而不删：web 端（web/src/features/artifacts/ArtifactsPage.tsx）
// 的 `getArtifactDownload` 仍按 ArtifactDownloadDTO 解析该形状，跨端契约的收口
// 由前端并行任务完成。服务端 `/download` 已改为**二进制流**（见 downloadArtifactURL）：
// 桌面端 hd-runner 的 ArtifactSource 正是按「/api/v1/artifacts/{id}/download 返回 zip 字节」
// 实现的，返回 JSON 描述会让它一个包都拉不下来。
//
// 🚫 不要再往这里加字段：它不是当前生效的契约，新增只会让人误以为端点仍返回 JSON。
type artifactDownloadResp struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	ContentHash string `json:"content_hash"`
	Signature   string `json:"signature"`
	// URL 制品二进制下载地址（历史字段）。
	URL string `json:"url"`
	// ExpiresIn 预签名有效期（秒）。
	ExpiresIn int `json:"expires_in"`
	// Placeholder 是否为占位地址（历史字段，服务端恒为 false）。
	Placeholder bool `json:"placeholder"`
}

// listArtifacts 列出可发布制品。
//
//	GET /api/v1/artifacts?kind=package&device_id=<id>
//
// device_id 为空 → 返回全部目录项，checked=false（不判断差量）。
// device_id 非空 → 取该设备已装投影，用 service.Annotate（内部委托 PlanInstall）
// 逐项标注 install/upgrade/skip/blocked。设备不存在 → 404 device.not_found，
// **绝不**降级成「返回全部且无动作」，那会让用户以为设备无需更新。
func (h *handlers) listArtifacts(w http.ResponseWriter, r *http.Request) {
	if h.d.ArtifactCatalog == nil {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "制品目录子系统未接线"))
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	deviceID := strings.TrimSpace(r.URL.Query().Get("device_id"))

	items, err := h.d.ArtifactCatalog.List(r.Context(), kind)
	if err != nil {
		writeError(w, r, err)
		return
	}

	resp := artifactsResp{DeviceID: deviceID, Kind: kind, Items: make([]artifactItemResp, 0, len(items))}

	// 未指定设备：只回目录（action 留空），不做任何差量猜测。
	if deviceID == "" {
		for _, a := range items {
			resp.Items = append(resp.Items, newArtifactItemResp(a, service.ArtifactDelivery{Artifact: a}))
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if h.d.Devices == nil {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "设备子系统未接线，无法按设备筛选制品"))
		return
	}
	// 只读调用 DeviceService（设备能力真源），不修改其任何语义。
	dev, dErr := h.d.Devices.Get(r.Context(), deviceID)
	if dErr != nil {
		writeError(w, r, dErr)
		return
	}
	deliveries := service.Annotate(items,
		service.InstalledRefsFromCapabilities(dev.Capabilities), dev.AppVersion)
	for _, d := range deliveries {
		resp.Items = append(resp.Items, newArtifactItemResp(d.Artifact, d))
	}
	resp.Checked = true
	writeJSON(w, http.StatusOK, resp)
}

// newArtifactItemResp 组装单条响应（目录行 + 可选差量结论）。
func newArtifactItemResp(a model.Artifact, d service.ArtifactDelivery) artifactItemResp {
	return artifactItemResp{
		ID:             a.ID,
		Kind:           a.Kind,
		Name:           a.Name,
		Version:        a.Version,
		Risk:           string(a.Risk),
		Deps:           a.Deps,
		Origin:         string(a.Origin),
		InstallMode:    a.InstallMode,
		Entrypoint:     a.Entrypoint,
		ContentHash:    a.ContentHash,
		Signature:      a.Signature,
		MinHostVersion: a.MinHostVersion,
		Action:         d.Action,
		ActionKnown:    d.ActionKnown,
		Reason:         d.Reason,
		DownloadPath:   artifactDownloadPath(a.ID),
	}
}

// downloadArtifactURL 下载制品二进制包（pkg.zip 真实字节流）。
//
//	GET /api/v1/artifacts/{id}/download
//
// 与相邻的快照 CAS 下载（downloadArtifact）的区别：本端点按**制品目录行**寻址
// （kind/name/version），从 <dataDir>/artifacts/<kind>/<name>/<version>/pkg.zip
// 取该制品发布的包；后者按 sha256 从快照 CAS 取会话导出类二进制。
//
// 错误码分档：
//   - 目录子系统未接线 / 存储未接线 → 503 unavailable；
//   - 制品记录不存在 → 404 not_found；
//   - kind/name/version 任一片段非法（含路径穿越）→ 400 invalid_argument；
//   - 记录存在但磁盘包缺失 → 404 not_found（**绝不返回空 200**：空包会让客户端
//     把「没发布产物」误判成「安装成功但内容为空」）；
//   - 读盘失败 → 500 internal。
//
// 输出方式：http.ServeContent 复用 Range / If-Modified-Since / Content-Length，
// 断点续传与条件请求由标准库保证（自己手写 Range 只会写错）。
//
// 鉴权：走全局 Auth 中间件（/api/** 强制令牌），本 handler 不额外放宽任何校验。
func (h *handlers) downloadArtifactURL(w http.ResponseWriter, r *http.Request) {
	if h.d.ArtifactCatalog == nil {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "制品目录子系统未接线"))
		return
	}
	if h.d.ArtifactStorage == nil {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "制品存储子系统未接线"))
		return
	}
	a, err := h.d.ArtifactCatalog.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	f, fi, oErr := h.d.ArtifactStorage.OpenPackage(a.Kind, a.Name, a.Version)
	if oErr != nil {
		writeError(w, r, oErr)
		return
	}
	defer func() { _ = f.Close() }()

	// 包内容是 zip，但文件名固定 pkg.zip；用 Content-Disposition 让客户端落到确定的名字。
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", ArtifactPackageDownloadName(a)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// no-store：制品包会被重新发布覆盖，缓存住旧包会让端侧反复装到旧版本。
	w.Header().Set("Cache-Control", "no-store")
	// ServeContent 依据 fi.ModTime 处理 If-Modified-Since / Range，并自动写 Content-Length。
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

// ArtifactPackageDownloadName 制品包下载时的文件名（<name>-<version>.zip）。
//
// 为什么不直接用 pkg.zip：用户/客户端日志里出现十个 pkg.zip 无法区分是哪个制品，
// 排障成本极高。此处仅影响 Content-Disposition，不影响磁盘布局。
func ArtifactPackageDownloadName(a *model.Artifact) string {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = "artifact"
	}
	version := strings.TrimSpace(a.Version)
	if version == "" {
		return name + ".zip"
	}
	return name + "-" + version + ".zip"
}

// artifactDownloadPath 制品下载端点的规范相对路径（列表里的 download_path）。
//
// 该路径现在返回 **pkg.zip 字节流**（Content-Type: application/zip），
// 客户端带令牌直连即可下载，不需要二次 JSON 描述端点。
func artifactDownloadPath(id string) string {
	return "/api/v1/artifacts/" + url.PathEscape(id) + "/download"
}
