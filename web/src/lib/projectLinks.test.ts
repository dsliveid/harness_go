import { describe, expect, it } from 'vitest'
import { linkChangeSummary, parseLinks, planLinkSync, serializeLinks } from './projectLinks'
import type { ProjectLink } from '../types'

/**
 * 关联项目「可视化 ↔ 文本」转换的契约测试。
 *
 * 守的是三条最容易静默出错的点：
 * 1. 往返无损（可视化改一下、切文本、再切回来，数据不能多也不能少）；
 * 2. 说明里出现与语法冲突的行（path: / ---）不能被误判成新块；
 * 3. 文本解析必须补齐可视化已有的三道校验，否则错误数据会被当合法内容落库。
 */

const P = (path: string, description = '', id = path): ProjectLink => ({
  id,
  projectId: 'p1',
  path,
  description,
  createdAt: '',
})

describe('serializeLinks / parseLinks 往返', () => {
  it('空列表往返仍是空', () => {
    expect(serializeLinks([])).toBe('')
    const r = parseLinks('')
    expect(r.ok).toBe(true)
    expect(r.links).toEqual([])
  })

  it('有说明与无说明混排往返一致', () => {
    const links = [P('F:\\a\\one', '第一行\n第二行'), P('D:\\b\\two')]
    const r = parseLinks(serializeLinks(links))
    expect(r.ok).toBe(true)
    expect(r.links).toEqual([
      { path: 'F:\\a\\one', description: '第一行\n第二行' },
      { path: 'D:\\b\\two', description: '' },
    ])
  })

  it('说明里出现 path: / --- 整行时不会多出条目', () => {
    // 若不转义，这两行会被当成新块起始与分隔符，往返后就多出一个假条目
    const links = [P('F:\\a\\one', '正文\npath: 这行是说明\n---\n结尾')]
    const r = parseLinks(serializeLinks(links))
    expect(r.ok).toBe(true)
    expect(r.links).toHaveLength(1)
    expect(r.links[0].description).toBe('正文\npath: 这行是说明\n---\n结尾')
  })

  it('Windows 反斜杠路径原样保留（不被转义吃掉）', () => {
    const r = parseLinks(serializeLinks([P('F:\\WorkSpace\\Other\\harness_mini', 'x')]))
    expect(r.ok).toBe(true)
    expect(r.links[0].path).toBe('F:\\WorkSpace\\Other\\harness_mini')
  })

  it('CRLF 换行与中文冒号同样可解析', () => {
    const r = parseLinks('path：F:\\a\\one\r\n说明\r\n\r\n---\r\n\r\npath: D:\\b')
    expect(r.ok).toBe(true)
    expect(r.links.map((l) => l.path)).toEqual(['F:\\a\\one', 'D:\\b'])
    expect(r.links[0].description).toBe('说明')
  })
})

describe('parseLinks 校验（必须与可视化模式同口径）', () => {
  it('无 path 块的正文行报错', () => {
    const r = parseLinks('随便写点说明\npath: F:\\a')
    expect(r.ok).toBe(false)
    expect(r.issues[0].line).toBe(1)
  })

  it('缺少路径报错', () => {
    const r = parseLinks('path:\n说明')
    expect(r.ok).toBe(false)
    expect(r.issues.some((i) => i.message.includes('缺少路径'))).toBe(true)
  })

  it('不能关联项目自身目录（分隔符/大小写归一后比较）', () => {
    const r = parseLinks('path: f:/ws/main/\n说明', { selfPath: 'F:\\ws\\main' })
    expect(r.ok).toBe(false)
    expect(r.issues[0].message).toContain('本项目自身目录')
  })

  it('同目录重复报错', () => {
    const r = parseLinks('path: F:\\a\nx\n\n---\n\npath: f:/A/\ny')
    expect(r.ok).toBe(false)
    expect(r.issues.length).toBe(1)
  })
})

describe('linkChangeSummary 差异统计', () => {
  const saved = [P('F:\\a', '旧说明'), P('F:\\b', '保持')]

  it('一致时 changed=false', () => {
    const s = linkChangeSummary(
      [{ path: 'F:\\a', description: '旧说明' }, { path: 'F:\\b', description: '保持' }],
      saved,
    )
    expect(s).toMatchObject({ added: 0, updated: 0, removed: 0, total: 2, changed: false })
  })

  it('新增/修改/删除各计一次（路径归一后配对）', () => {
    const s = linkChangeSummary([{ path: 'f:/a/', description: '新说明' }, { path: 'F:\\c', description: '' }], saved)
    expect(s).toMatchObject({ added: 1, updated: 1, removed: 1, total: 2, changed: true })
  })

  it('说明首尾空白差异不算修改', () => {
    const s = linkChangeSummary([{ path: 'F:\\a', description: '  旧说明 \n' }, { path: 'F:\\b', description: '保持' }], saved)
    expect(s.changed).toBe(false)
  })
})

describe('planLinkSync 增量计划', () => {
  it('命中即改（复用原 id）、未命中即增、缺失即删', () => {
    const saved = [P('F:\\a', '旧说明', 'id-a'), P('F:\\gone', '将被删', 'id-gone')]
    const plan = planLinkSync([{ path: 'F:\\a', description: '新说明' }, { path: 'F:\\new', description: 'x' }], saved)
    expect(plan.toUpdate).toEqual([{ id: 'id-a', path: 'F:\\a', description: '新说明' }])
    expect(plan.toAdd).toEqual([{ path: 'F:\\new', description: 'x' }])
    expect(plan.toDelete).toEqual(['id-gone'])
  })

  it('路径仅大小写/分隔符不同视为同一条，不产生增删', () => {
    const saved = [P('F:\\a', '说明', 'id-a')]
    const plan = planLinkSync([{ path: 'f:/A/', description: '说明' }], saved)
    expect(plan.toAdd).toHaveLength(0)
    expect(plan.toDelete).toHaveLength(0)
  })
})
