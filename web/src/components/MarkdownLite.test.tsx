/**
 * `components/MarkdownLite.tsx` 渲染契约单测。
 *
 * # 为什么必须钉住这些用例
 *
 * 服务端与老版本（harness_mini 用 react-markdown + GFM）都天然支持表格，
 * 而新 Web 端是**手写的逐行解析器**——它不会报错、也不会 500，只会把结构化内容
 * 悄悄降级成一坨纯文本。用户实际反馈的现象就是：结果文案里的
 * `| 检查项 | 模式 | 结果 |` 与分隔行 `|---|---|---|` 被 `join(' ')` 压成
 * 一整段流水文字，表格彻底消失。
 *
 * 这类「不崩但显示不对」的缺陷只能靠断言真实 DOM 结构来防守：
 *   ① 表格必须产出真实 table/thead/th/td（CSS 的 .md table 才会生效）；
 *   ② 分隔行不得被当成表格正文；
 *   ③ 普通含 `|` 的句子不得被误判成表格；
 *   ④ 分隔线 `---` 不得退化成一个空段落或把相邻文本吞掉；
 *   ⑤ 表格单元格内仍要能解析行内标记（粗体/代码），且 `\|` 转义要保留字面竖线。
 */
import { describe, it, expect } from 'vitest'
import { renderToStaticMarkup } from 'react-dom/server'
import { MarkdownLite } from './MarkdownLite'

const html = (md: string) => renderToStaticMarkup(<MarkdownLite text={md} />)

describe('MarkdownLite · GFM 表格', () => {
  it('渲染表头与表体，产出真实 table 语义标签', () => {
    const out = html(
      ['| 检查项 | 模式 | 结果 |', '| --- | --- | --- |', '| 源码文件 | `*.go 通配` | 无匹配文件 |'].join('\n'),
    )
    expect(out).toContain('<table>')
    expect(out).toContain('<thead>')
    expect(out).toContain('<th>检查项</th>')
    expect(out).toContain('<th>模式</th>')
    expect(out).toContain('<tbody>')
    expect(out).toContain('<td>源码文件</td>')
    // 分隔行只能作为规则存在，绝不能出现在正文里
    expect(out).not.toContain('---')
    // 单元格内的行内代码仍要正常解析（注意：形如 **/*.go 的真实路径会被 PathChip 接管，
    // 那是本端既有特色，此处用非路径内容验证 code 通道本身）
    expect(out).toContain('<code>*.go 通配</code>')
  })

  it('支持对齐标记（:-- / --: / :-:）', () => {
    const out = html(['| a | b | c |', '|:--|--:|:-:|', '| 1 | 2 | 3 |'].join('\n'))
    // left 是表格默认对齐，不冗余输出内联样式；right / center 才需要显式声明
    expect(out).toContain('text-align:right')
    expect(out).toContain('text-align:center')
  })

  it('支持无首尾竖线的写法，以及 \\| 转义竖线', () => {
    const out = html(['a | b', '--- | ---', '1 | 2'].join('\n'))
    expect(out).toContain('<th>a</th>')
    const escaped = html(['| x | y |', '| --- | --- |', '| a \\| b | c |'].join('\n'))
    expect(escaped).toContain('<td>a | b</td>')
  })

  it('缺列补空、超列并入最后一列（不丢内容）', () => {
    const out = html(['| h1 | h2 |', '| --- | --- |', '| only |', '| a | b | c |'].join('\n'))
    expect(out).toContain('<td>only</td>')
    expect(out).toContain('<td>a</td>')
    expect(out).toContain('<td>b | c</td>')
  })

  it('含竖线的普通句子不得被误判为表格', () => {
    const out = html('管道符 a | b 只是普通文本')
    expect(out).not.toContain('<table>')
    expect(out).toContain('<p>')
  })

  it('表格可正常结束，紧随其后的段落不被吞并', () => {
    const out = html(['| a | b |', '| --- | --- |', '| 1 | 2 |', '', '结论文案'].join('\n'))
    expect(out).toContain('<td>1</td>')
    expect(out).toContain('结论文案')
  })
})

describe('MarkdownLite · 其他 GFM 缺口', () => {
  it('分隔线渲染为 hr，且不吞掉前后段落', () => {
    const out = html(['上文', '', '---', '', '下文'].join('\n'))
    expect(out).toContain('<hr/>')
    expect(out).toContain('上文')
    expect(out).toContain('下文')
  })

  it('标题支持到 h6', () => {
    expect(html('##### 五级')).toContain('<h5>五级</h5>')
    expect(html('###### 六级')).toContain('<h6>六级</h6>')
  })

  it('任务列表渲染只读复选框，且不再出现圆点项', () => {
    const out = html(['- [x] 已完成', '- [ ] 未完成'].join('\n'))
    expect(out).toContain('type="checkbox"')
    expect(out).toContain('disabled')
    expect(out).toContain('md-task')
  })

  it('粗体内部的行内代码正常嵌套（不因正则交叉而错乱）', () => {
    const out = html('**接口 `fs.roots` 复用**')
    expect(out).toContain('<strong>')
    expect(out).toContain('<code>fs.roots</code>')
  })

  it('链接仅放行 http(s)，危险协议原样保留为文本', () => {
    expect(html('[官网](https://example.com/a)')).toContain('href="https://example.com/a"')
    expect(html('[x](javascript:alert(1))')).not.toContain('<a href="javascript')
  })

  it('词内下划线不当斜体（snake_case 保留原样）', () => {
    const out = html('字段 workspace_id 与 user_name 保持原样')
    expect(out).not.toContain('<em>')
    expect(out).toContain('workspace_id')
  })

  it('行尾两空格触发硬换行 br，普通换行仍按空格合并', () => {
    expect(html('第一行  \n第二行')).toContain('<br/>')
    expect(html('第一行\n第二行')).not.toContain('<br/>')
  })

  it('流式半张表格（仅表头+分隔行）不抛错且能渲染', () => {
    const out = html(['| a | b |', '| --- | --- |'].join('\n'))
    expect(out).toContain('<th>a</th>')
  })

  it('setext 下划线标题被消费，不残留 === / --- 纯文本', () => {
    expect(html(['大标题', '====='].join('\n'))).toContain('<h1>大标题</h1>')
    expect(html(['小标题', '-----'].join('\n'))).toContain('<h2>小标题</h2>')
    // 多行段落后的下划线同样要收口（历史 bug：只在段首判一次会漏掉）
    const multi = html(['第一行', '第二行', '====='].join('\n'))
    expect(multi).toContain('<h1>')
    expect(multi).not.toContain('=====')
  })
})

describe('MarkdownLite · 列表嵌套', () => {
  it('缩进子项产出真实 li > ul 层级，不再压平成兄弟项', () => {
    const out = html(['- 父项 A', '  - 子项 A1', '  - 子项 A2', '- 父项 B'].join('\n'))
    // 顶层 ul 只有 2 个 li
    expect((out.match(/<ul>/g) ?? []).length).toBe(2)
    expect(out).toContain('<li>子项 A1</li>')
    expect(out).toContain('父项 A')
    expect(out).toContain('父项 B')
  })

  it('有序列表嵌套无序列表', () => {
    const out = html(['1. 第一步', '   - 细节一', '2. 第二步'].join('\n'))
    expect(out).toContain('<ol>')
    expect(out).toContain('<ul>')
    expect(out).toContain('细节一')
  })

  it('任务列表带子列表时复选框仍正确，且子列表挂在 li 内', () => {
    const out = html(['- [x] 已完成', '  - 附注'].join('\n'))
    expect(out).toContain('md-task-label')
    expect(out).toContain('<li>附注</li>')
  })

  it('列表结束后紧跟普通段落不被吞并', () => {
    const out = html(['- 项一', '', '结论文案'].join('\n'))
    expect(out).toContain('<li>项一</li>')
    expect(out).toContain('结论文案')
  })
})
