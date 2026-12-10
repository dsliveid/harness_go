/**
 * `isImageAttachment` 判定单测（纯函数）。
 *
 * 为什么这段必须测：它是「附件能不能显示缩略图 / 能不能就地放大」的唯一开关，
 * 且同时被输入框（Composer）与气泡（MessageList）复用。判错的两种后果都不轻：
 *   - 漏判（明明 png 却当文件芯片）→ 用户看不到自己发的图，以为发丢了；
 *   - 误判（非图片内容当 image 渲染）→ 气泡里一片破图，还要靠 onError 兜底。
 */
import { describe, expect, it } from 'vitest'
import { isImageAttachment } from './attachmentChip'

describe('isImageAttachment', () => {
  it('mime 明确为 image/* 时判为图片', () => {
    expect(isImageAttachment({ mime: 'image/png', name: 'a.bin' })).toBe(true)
    expect(isImageAttachment({ mime: 'IMAGE/WEBP' })).toBe(true)
  })

  it('mime 缺失时回退扩展名推断（浏览器常给空 type）', () => {
    expect(isImageAttachment({ name: 'shot.PNG' })).toBe(true)
    expect(isImageAttachment({ mime: '', name: 'photo.jpeg' })).toBe(true)
    expect(isImageAttachment({ mime: '', name: 'x.webp' })).toBe(true)
    expect(isImageAttachment({ name: 'notes.md' })).toBe(false)
    expect(isImageAttachment({ name: '' })).toBe(false)
  })

  it('mime 存在且非 image/* 时以 mime 为准，不靠扩展名放行（避免破图）', () => {
    expect(isImageAttachment({ mime: 'application/octet-stream', name: 'fake.png' })).toBe(false)
    expect(isImageAttachment({ mime: 'text/plain', name: 'readme.png' })).toBe(false)
  })
})
