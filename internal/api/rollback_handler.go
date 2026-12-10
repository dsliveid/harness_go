package api

// 回滚与快照（阶段 G / S10）：消息级 / 轮次级 / 工具级 revert & reapply。

import (
	"net/http"
	"strings"

	"harness-go/internal/apperr"
	"harness-go/internal/service"
)

// revertReq 回滚请求体。
type revertReq = service.RevertRequest

// createRollback 物理回滚（文件写回 + 消息级置灰）并登记回滚事件。
//
//	POST /api/v1/sessions/{sid}/rollback
func (h *handlers) createRollback(w http.ResponseWriter, r *http.Request) {
	if h.d.Rollback == nil {
		writeError(w, r, apperrUnavailableRollback())
		return
	}
	var req revertReq
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	rb, err := h.d.Rollback.Revert(r.Context(), r.PathValue("sid"), req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rb)
}

// listRollbacks 会话回滚事件（时间倒序）。
//
//	GET /api/v1/sessions/{sid}/rollbacks
func (h *handlers) listRollbacks(w http.ResponseWriter, r *http.Request) {
	if h.d.Rollback == nil {
		writeError(w, r, apperrUnavailableRollback())
		return
	}
	items, err := h.d.Rollback.List(r.Context(), r.PathValue("sid"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// reapplyRollback 撤销一次回滚（恢复 after 快照 + 恢复置灰消息）。
//
//	POST /api/v1/sessions/{sid}/rollbacks/{rid}/reapply
func (h *handlers) reapplyRollback(w http.ResponseWriter, r *http.Request) {
	if h.d.Rollback == nil {
		writeError(w, r, apperrUnavailableRollback())
		return
	}
	rb, err := h.d.Rollback.Reapply(r.Context(), r.PathValue("sid"), r.PathValue("rid"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rb)
}

// listSessionSnapshots 会话快照锚点（时间倒序；UI 展示）。
//
//	GET /api/v1/sessions/{sid}/snapshots
func (h *handlers) listSessionSnapshots(w http.ResponseWriter, r *http.Request) {
	if h.d.Rollback == nil {
		writeError(w, r, apperrUnavailableRollback())
		return
	}
	items, err := h.d.Rollback.SnapshotList(r.Context(), r.PathValue("sid"), 200)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func apperrUnavailableRollback() error {
	return apperr.New(apperr.CodeUnavailable, "快照回滚子系统未接线（快照存储缺失）")
}

// snapshotLimit 端侧快照留存策略的**展示值**（D3 决策：100 条 / 500MB）。
//
// 🔴 这三个数字是端侧 `hd-core::snapshot` 的编译期常量
// （SNAPSHOT_KEEP / SNAPSHOT_MAX_TOTAL_BYTES / SNAPSHOT_TTL_SECS），
// 服务端**无法在运行期读取**（它们在用户机器上编译进二进制）。
// 故这里只能硬编码一份"展示用"的副本，仅用于在 UI 上画出"已用 / 上限"的进度条。
//
// 两边漂移的后果有限（UI 进度条不准），但必须在注释里说清这是**展示值而非真源**，
// 避免后来者把它当成校验依据。真源见 harness_desktop/crates/hd-core/src/snapshot/mod.rs。
const (
	snapshotDeviceLimitCount = 100
	snapshotDeviceLimitBytes = 500 * 1024 * 1024
)

// getSnapshotUsage 查询端侧快照仓库占用（D-UI）。
//
//	GET /api/v1/sessions/{sid}/snapshots/usage
//
// ## 数据来源的硬约束
//
// 端侧快照目录在**用户机器**上，服务端无法 stat。因此本端点必须经设备通道
// 实时查询，返回的数字是"此刻那台机器上的真实占用"。
//
// ## 为什么必须 fail-closed
//
// 设备离线 / 未绑定设备 / 查询通道未装配 → 一律返回 error。
// 🚨 **绝不返回 0**：UI 会显示"占用 0 字节"，用户以为一切正常，
// 而磁盘可能正在被静默占满 —— 这正是 D-UI 要解决的问题本身。
//
// ## scope 字段
//
// 返回体显式带 `scope: "device"`：这条数字是**整台设备**的（端侧快照目录不按
// 会话隔离），不是本会话的。前端据此措辞，绝不把两者混为一谈。
func (h *handlers) getSnapshotUsage(w http.ResponseWriter, r *http.Request) {
	if h.d.Rollback == nil {
		writeError(w, r, apperrUnavailableRollback())
		return
	}
	if h.d.SessionDevice == nil {
		writeError(w, r, apperr.New(apperr.CodeUnavailable,
			"会话设备解析未接线，无法查询设备快照占用"))
		return
	}
	sid := r.PathValue("sid")

	deviceID, err := h.d.SessionDevice(r.Context(), sid)
	if err != nil {
		// 解析失败 = 无法确定执行端，必须显式失败，绝不猜测某台设备。
		writeError(w, r, err)
		return
	}
	if strings.TrimSpace(deviceID) == "" {
		// 会话跑在服务端本地（未绑工作空间 / 服务端空间 / 未绑设备）：
		// 端侧快照仓库与它无关，明确告诉前端"本会话没有设备快照"而不是报错，
		// 也不是返回 0（0 会被误读成"设备上有 0 字节"）。
		writeJSON(w, http.StatusOK, map[string]any{
			"scope":  "none",
			"bytes":  0,
			"count":  0,
			"reason": "该会话未绑定设备，端侧无快照",
		})
		return
	}

	usage, err := h.d.Rollback.SnapshotUsage(r.Context(), sid, deviceID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"scope":       "device",
		"device_id":   deviceID,
		"bytes":       usage.Bytes,
		"count":       usage.Count,
		"limit_bytes": snapshotDeviceLimitBytes,
		"limit_count": snapshotDeviceLimitCount,
	})
}
