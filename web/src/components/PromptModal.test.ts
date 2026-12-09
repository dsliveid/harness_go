/**
 * PromptModal 表单校验单测（纯函数 `validatePromptFields`）。
 *
 * 为什么这段必须测：校验口径同时被三类表单复用 —— 重命名（历史表单）、
 * 新建项目（名称可选）、新建定时任务（全必填但走的是历史分支）。
 * 一旦新分支的判定把历史表单也拖进来，重命名就会从「静默无反应」变成弹红字；
 * 反过来若历史分支吞掉新表单，用户点「创建」会毫无反馈。这两类退化都不会报错。
 *
 * 🚨 特别守住：新建项目的「工作区目录」必须**保持必填**（本次曾误标为可选）。
 * 名称能留空的前提正是「目录一定存在」——它是项目名兜底的唯一来源。
 */
import { describe, expect, it } from 'vitest'
import { PROMPT_QUIET_FAIL, validatePromptFields, type PromptField } from './PromptModal'

/** 历史表单：单字段必填（重命名会话/项目）。 */
const renameFields: PromptField[] = [{ key: 'name', label: '项目名称', value: '' }]

/** 新建项目表单：名称可选，目录必填。 */
const newProjectFields: PromptField[] = [
  { key: 'name', label: '项目名称（可选）', value: '', optional: true },
  { key: 'path', label: '工作区目录', value: '' },
]

describe('validatePromptFields 历史表单（无 optional 字段）', () => {
  it('空值走静默失败，不弹提示', () => {
    expect(validatePromptFields(renameFields, { name: '   ' })).toBe(PROMPT_QUIET_FAIL)
  })

  it('有值则通过', () => {
    expect(validatePromptFields(renameFields, { name: '新名字' })).toBe('')
  })
})

describe('validatePromptFields 新建项目（名称可选 / 目录必填）', () => {
  it('目录为空必须拦截并点名「工作区目录」，即使名称已填', () => {
    expect(validatePromptFields(newProjectFields, { name: '我的项目', path: '' }))
      .toBe('工作区目录不能为空')
    expect(validatePromptFields(newProjectFields, { name: '我的项目', path: '   ' }))
      .toBe('工作区目录不能为空')
  })

  it('名称留空 + 目录有值 → 通过（本次需求的核心场景）', () => {
    expect(validatePromptFields(newProjectFields, { name: '', path: 'D:\\WorkSpace\\harness_go' }))
      .toBe('')
    expect(validatePromptFields(newProjectFields, { name: '  ', path: '/home/me/proj' }))
      .toBe('')
  })

  it('双空时优先报目录必填（目录是硬约束，不是「二选一」）', () => {
    // 目录必填后「至少填一项」分支已不可达，但保留为防御；
    // 这里断言的是用户实际看到的文案必须是目录，而不是含糊的「请至少填写…」。
    const msg = validatePromptFields(newProjectFields, { name: '', path: '' })
    expect(msg).toBe('工作区目录不能为空')
    expect(msg).not.toContain('请至少填写')
  })

  it('两者都填也通过', () => {
    expect(validatePromptFields(newProjectFields, { name: '自定义名', path: '/a/b' })).toBe('')
  })
})
