/**
 * 附件 chip 的尺寸口径（输入端 Composer 与气泡端 MessageList 共用这一份）。
 *
 * 为什么必须抽成共享常量：粘贴时输入框里的预览芯片与发送后气泡里的回显芯片
 * 是「同一个附件」的两个视图，用户视线会在两者之间来回比对。之前两处各写
 * 一套 class（气泡是 24×24 纯图、输入框是 36×36 图文），发送瞬间缩略图会突然
 * 缩水并丢掉文件名，观感上像是「附件换了一张」。
 *
 * 口径来源（对齐老版本 harness_mini MessageItem.tsx:726-760 的 chip）：
 *   - 外壳：rounded-lg + 细边 + 紧凑内边距 + max-w-[220px]（长文件名截断而不是撑破气泡）；
 *   - 缩略：36×36（h-9 w-9）object-cover —— 图片与文件同高，横向芯片条高度不抖。
 */
export const ATT_CHIP_CLS =
  'inline-flex shrink-0 max-w-[220px] items-center gap-2 rounded-lg border border-edge bg-panel px-2 py-1'

/** 上传失败态外壳（只换边框/底色，尺寸口径保持不变，避免错误项把整条挤变形） */
export const ATT_CHIP_ERR_CLS =
  'inline-flex shrink-0 max-w-[220px] items-center gap-2 rounded-lg border border-err/40 bg-err/5 px-2 py-1'

/** 缩略槽位（图片用 img，文件用图标容器，二者共用这一尺寸盒） */
export const ATT_THUMB_BOX_CLS = 'h-9 w-9 rounded shrink-0'

/** 图片缩略（在尺寸盒上补 object-cover） */
export const ATT_THUMB_CLS = `${ATT_THUMB_BOX_CLS} object-cover`

/**
 * 图片判定：mime 优先，mime 缺失时退回扩展名推断。
 *
 * 为什么不能只信 mime：服务端 mime 来自上传时的嗅探，旧数据/部分客户端上传
 * 可能不带（或给出 application/octet-stream），此时若只判 mime，一张 png 就会
 * 被渲染成「文件芯片」，用户明明拖进的是图却看不到缩略图 —— 对齐老版本
 * harness_mini 的 mime/扩展名双重推断口径。
 *
 * 注意：mime 一旦存在就以它为准（哪怕不是 image/*），不叠加扩展名放行，
 * 避免把服务端明确判定为「非图片」的内容硬当图片渲染成破图。
 */
const IMAGE_EXT_RE = /\.(png|jpe?g|gif|webp|bmp|svg|avif|heic|tiff?)$/i

export function isImageAttachment(att: { mime?: string; name?: string }): boolean {
  const mime = (att.mime ?? '').toLowerCase()
  if (mime) return mime.startsWith('image/')
  return IMAGE_EXT_RE.test(att.name ?? '')
}
