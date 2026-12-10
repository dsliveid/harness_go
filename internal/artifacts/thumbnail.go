package artifacts

import (
	"bytes"
	"image"
	"image/png"
	"os"

	// 注册解码器：截图实际是 PNG，但保留 JPEG/GIF 分支以便未来支持
	// `browser_screenshot{format:"jpeg"}` 时无需再改本文件。
	_ "image/gif"
	_ "image/jpeg"
)

// ensureThumbnail 尽力生成缩略图，返回 (路径, 是否成功)。
//
// # 为什么失败只返回 false 而不返回 error
//
// 缩略图是「前端长列表省显存」的优化，不是截图的必要产物。
// 老版本（harness_mini artifacts/mod.rs:50）也是 `if let Ok(()) = ...` 忽略失败。
// 让缩略图失败连带截图失败，等于用一个小优化把主功能搞挂。
//
// # 为什么用标准库手写缩放而不是引第三方库
//
// 只需要「长边缩到 240px」这一件事，标准库的 `image` + `image/png` 已足够。
// 引入 golang.org/x/image/draw 只为一次最近邻采样，不值得多一条依赖
// （go.mod 当前零第三方图像依赖，保持这一点有价值）。
//
// 采样方式选**最近邻**而非双线性：缩略图只用于列表预览，速度优先；
// 双线性需要自己实现权重计算，收益与复杂度不成正比。
func ensureThumbnail(blobPath, thumbPath string, data []byte) (string, bool) {
	// 已存在则直接复用（CAS 去重的一部分：同内容同缩略图）。
	if fi, err := statFile(blobPath); err == nil && fi {
		if exists, _ := statFile(thumbPath); exists {
			return thumbPath, true
		}
	}

	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		// 解不出来（非位图 / 损坏）：不生成缩略图，但**不报错**。
		return "", false
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return "", false
	}
	// 已经比阈值小：无需放大（放大既无意义又增体积）。
	if w <= ThumbnailMaxEdge && h <= ThumbnailMaxEdge {
		if err := osWriteFile(thumbPath, data); err != nil {
			return "", false
		}
		return thumbPath, true
	}

	// 等比缩放到长边 = ThumbnailMaxEdge（至少 1px）。
	tw, th := ThumbnailMaxEdge, ThumbnailMaxEdge
	if w >= h {
		th = h * ThumbnailMaxEdge / w
	} else {
		tw = w * ThumbnailMaxEdge / h
	}
	if tw < 1 {
		tw = 1
	}
	if th < 1 {
		th = 1
	}

	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	// 最近邻采样：对每个目标像素反查源坐标。
	for y := 0; y < th; y++ {
		sy := b.Min.Y + y*h/th
		for x := 0; x < tw; x++ {
			sx := b.Min.X + x*w/tw
			dst.Set(x, y, src.At(sx, sy))
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return "", false
	}
	if err := osWriteFile(thumbPath, buf.Bytes()); err != nil {
		return "", false
	}
	return thumbPath, true
}

// statFile 判断文件是否存在（内部小工具，便于单测替换语义时集中修改）。
func statFile(path string) (bool, error) {
	fi, err := osStat(path)
	if err != nil {
		return false, err
	}
	return !fi.IsDir(), nil
}

// osStat / osWriteFile 是对 os 包的薄封装。
//
// 存在的唯一理由是让「文件系统何时被触碰」在这两个函数里可见：
// 缩略图模块刻意不在写盘前做多余探测，全部经这两处，评审时一眼能看全。
func osStat(path string) (interface{ IsDir() bool }, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return info, nil
}

func osWriteFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o644)
}
