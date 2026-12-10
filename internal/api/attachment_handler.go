package api

// 对话附件上传与下载（对话框粘贴截图 / 选择文件的服务端落点）。
//
// 端点：
//
//	POST /api/v1/attachments        上传一个附件（raw body，元信息走请求头）
//	GET  /api/v1/attachments/{hash} 取附件二进制流（图片缩略图 / 文件下载）
//
// 为什么用 raw body 而不是 multipart/form-data：
//   - 前端粘贴的是 ClipboardItem 里的 File，直接 fetch(body: file) 即可，无需 FormData；
//   - multipart 解析会把整个请求体读进内存（甚至落临时文件），而 raw body 可以
//     用 LimitReader 边读边算 sha256 边落盘，超大附件不会瞬间打爆内存。
//   记录名与类型走自定义头 X-Attachment-Name / Content-Type，两者都只用于展示。
//
// 鉴权：走全局 Auth 中间件（/api/** 必须携带令牌或会话 Cookie），handler 内不再自行鉴权。
// 图片缩略图直接由 <img src> 拉取时会带上 Cookie（同源），故 GET 无需额外凭证。

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"harness-go/internal/apperr"
)

// attachmentNameHeader 上传时携带原始文件名（可选；缺失时服务端给默认名）。
const attachmentNameHeader = "X-Attachment-Name"

// uploadAttachment 上传一个附件。
//
//	POST /api/v1/attachments
//
// 请求体 = 附件二进制本身；请求头：
//   - Content-Type: 附件 MIME（可选，缺失时按文件名扩展名推断）
//   - X-Attachment-Name: 原始文件名（可选，需 URL 编码以避免非 ASCII 头乱码）
//
// 响应 201：{"hash","name","size","mime"}
func (h *handlers) uploadAttachment(w http.ResponseWriter, r *http.Request) {
	if h.d.Attachments == nil || !h.d.Attachments.Ready() {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "附件子系统未接线"))
		return
	}
	// 传输层先限流：比服务层 limit 多 1 字节，用于判定「恰好等于上限」的合法情形。
	body := http.MaxBytesReader(w, r.Body, h.d.Attachments.MaxBytes()+1)
	defer func() { _ = body.Close() }()

	rawName := r.Header.Get(attachmentNameHeader)
	if rawName != "" {
		// 头里放非 ASCII 会乱码，故前端按 URL 编码传；解码失败就用原串（宽容降级）。
		if decoded, err := url.QueryUnescape(rawName); err == nil {
			rawName = decoded
		}
	}
	info, err := h.d.Attachments.Put(r.Context(), body, rawName, r.Header.Get("Content-Type"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, info)
}

// downloadAttachment 取附件二进制流。
//
//	GET /api/v1/attachments/{hash}
//
// 错误码：hash 非法 → 400；不存在 → 404；子系统未接线 → 503。
//
// inline 而非 attachment：图片要在消息气泡里以缩略图直接渲染，
// Content-Disposition: attachment 会让浏览器强制下载而不是显示。
func (h *handlers) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	if h.d.Attachments == nil || !h.d.Attachments.Ready() {
		writeError(w, r, apperr.New(apperr.CodeUnavailable, "附件子系统未接线"))
		return
	}
	rc, info, err := h.d.Attachments.Open(r.Context(), r.PathValue("hash"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	defer func() { _ = rc.Close() }()

	// Content-Type 必须嗅探真实字节而不是统一 octet-stream：
	// `<img src>` 拉取后若拿到 application/octet-stream，配合下面的 nosniff 头，
	// 浏览器会拒绝解码 —— 表现为「粘贴的截图在气泡里是碎图」。
	// MIME 未随文件落盘（附件是纯内容寻址，元信息由调用方每次传入），故此处嗅探。
	contentType := sniffAttachmentType(rc)

	// 内容寻址 = content-addressed：同一 hash 的字节永不改变，可长期缓存。
	// 但仍加 nosniff（防御把 .txt 当 HTML 执行）与 CSP 沙箱头（防 SVG 内嵌脚本）。
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", info.Hash))
	if info.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	if _, cErr := io.Copy(w, rc); cErr != nil {
		// 响应头已发出，无法再改写状态码；仅记录日志交由 AccessLog 的字节数观察。
		h.d.Log.Warn("附件流写出中断", "hash", info.Hash, "error", cErr)
	}
}

// sniffAttachmentType 嗅探附件真实内容类型（探测后把流位置复位到开头）。
//
// 用 http.DetectContentType 而非扩展名：extension 由上传方声称，不可信；
// 嗅探的是真实字节前 512 字节，且返回的类型集合有限（html/js 会被降级为 text/plain），
// 因此与下方的 nosniff 头组合起来对「把 HTML 改名成 png 上传」也是安全的。
//
// 入参是 io.ReadCloser（服务层契约不承诺可随机访问）：探测必须能复位，
// 故先做 io.ReadSeeker 断言，不具备随机访问能力就退回通用类型（绝不截断响应体）。
func sniffAttachmentType(rc io.ReadCloser) string {
	seeker, ok := rc.(io.ReadSeeker)
	if !ok {
		return "application/octet-stream"
	}
	const probeBytes = 512
	buf := make([]byte, probeBytes)
	n, _ := io.ReadFull(seeker, buf)
	if n <= 0 {
		return "application/octet-stream"
	}
	// 探测只读不改：必须复位，否则响应体从第 512 字节开始，文件被截断。
	if _, err := seeker.Seek(0, io.SeekStart); err != nil {
		return "application/octet-stream"
	}
	return http.DetectContentType(buf[:n])
}
