import { useEffect, useRef, useState } from 'react'
import { FolderSearch } from 'lucide-react'
import { Button, Field, Modal, inputCls } from './ui'
import { DirectoryPicker } from './DirectoryPicker'
import type { HostID } from '../lib/workspaceHost'

export interface PromptField {
  key: string
  label: string
  value: string
  placeholder?: string
  hint?: string
  /**
   * 标记为可选字段（默认必填）。
   *
   * 校验口径（`commit`）：
   *  - 表单里**没有任何** optional 字段时，沿用历史行为「第一个字段必填」——
   *    重命名会话/项目、新建定时任务等既有调用方逐字不变；
   *  - 一旦出现 optional 字段，改为「所有非 optional 字段必填 + 至少一个字段非空」。
   *    典型用例：新建项目时「项目名称」可留空（服务端回落目录名），
   *    但名称与目录不能同时为空（否则落出一个无意义的空项目）。
   */
  optional?: boolean
}

/**
 * 表单校验（纯函数，便于单测与被调用方显式引用）。
 *
 * 返回空串 = 校验通过；否则返回应展示给用户的中文提示。
 *
 * 口径分两支，务必保持：
 *  - 表单里**没有** optional 字段 → 沿用历史行为「第一个字段必填」，且**不给提示**
 *    （重命名会话/项目、新建定时任务等既有调用方的交互逐字不变，空提交就是静默无反应）；
 *  - 表单里**有** optional 字段 → 「所有非 optional 字段必填 + 至少一个字段非空」，
 *    并给出内联红字提示（新表单用，用户需要知道为什么点不动）。
 */
export function validatePromptFields(fields: PromptField[], values: Record<string, string>): string {
  if (!fields.some((f) => f.optional)) {
    const firstKey = fields[0]?.key
    if (firstKey && !(values[firstKey] ?? '').trim()) return PROMPT_QUIET_FAIL
    return ''
  }
  const missing = fields.find((f) => !f.optional && !(values[f.key] ?? '').trim())
  if (missing) return `${stripLabelSuffix(missing.label)}不能为空`
  if (!fields.some((f) => (values[f.key] ?? '').trim())) {
    return `请至少填写${fields.map((f) => stripLabelSuffix(f.label)).join('或')}`
  }
  return ''
}

/**
 * 「静默失败」哨兵：历史表单（无 optional 字段）空提交时**不展示任何提示**，
 * 只是不提交。用它区分「校验失败但不该报错」与「校验通过」。
 */
export const PROMPT_QUIET_FAIL = '\u0000quiet'

/** 去掉 label 尾部的括注（`项目名称（可选）` → `项目名称`），让拼出来的提示语自然。 */
function stripLabelSuffix(label: string): string {
  return label.replace(/（[^）]*）/g, '').trim() || label
}

/**
 * 通用文本输入弹窗：重命名会话/项目、新建项目等多字段轻量表单（替代 window.prompt）。
 *
 * 目录浏览（可选）：传 `browseFieldKey` + `browseHost` 后，该字段右侧出现「浏览」按钮，
 * 打开 DirectoryPicker 回填路径。不传则退化为纯手填（保持向后兼容）。
 */
export function PromptModal({
  open, title, fields, confirmText = '确定', onCancel, onSubmit,
  browseFieldKey, browseHost, browseHostLabel, browseDisabledReason,
}: {
  open: boolean
  title: string
  fields: PromptField[]
  confirmText?: string
  onCancel: () => void
  onSubmit: (values: Record<string, string>) => void
  /** 需要「浏览」按钮的字段 key（通常为目录路径字段） */
  browseFieldKey?: string
  /** 目录列举的宿主（server / device:<id>） */
  browseHost?: HostID
  /** 宿主显示名，用于选择器标题 */
  browseHostLabel?: string
  /** 非空表示该宿主不可列举：按钮置灰并用它做 tooltip 说明原因 */
  browseDisabledReason?: string
}) {
  const [draft, setDraft] = useState<Record<string, string>>({})
  const [browseOpen, setBrowseOpen] = useState(false)
  // 校验失败的内联提示。**不弹 toast**：这里是纯表单层校验，用弹窗内的红字
  // 能直接指向问题字段，且不会在弹窗之上再叠一层浮层。
  const [formErr, setFormErr] = useState('')
  const refs = useRef<Record<string, HTMLInputElement | null>>({})

  // 打开（或切换目标）时装载初始值
  useEffect(() => {
    if (!open) return
    const init: Record<string, string> = {}
    for (const f of fields) init[f.key] = f.value
    setDraft(init)
    setBrowseOpen(false)
    setFormErr('')
  }, [open, title, fields])

  // 以 DOM 值为准做兜底，避免受控 state 未同步时丢输入
  const collect = (): Record<string, string> => {
    const out: Record<string, string> = {}
    for (const f of fields) out[f.key] = refs.current[f.key]?.value ?? draft[f.key] ?? ''
    return out
  }
  const commit = () => {
    const v = collect()
    const err = validatePromptFields(fields, v)
    // 静默失败：历史表单（如重命名）空提交时不提示、不提交，交互与改动前一致。
    if (err === PROMPT_QUIET_FAIL) return
    if (err) {
      setFormErr(err)
      return
    }
    setFormErr('')
    onSubmit(v)
  }

  return (
    <>
      <Modal
        open={open}
        onClose={onCancel}
        title={title}
        width="max-w-md"
        footer={
          <>
            <Button variant="ghost" onClick={onCancel}>取消</Button>
            <Button variant="primary" onClick={commit}>{confirmText}</Button>
          </>
        }
      >
        <div className="p-4 space-y-3">
          {fields.map((f) => {
            const withBrowse = !!browseFieldKey && f.key === browseFieldKey
            return (
              <Field key={f.key} label={f.label} hint={f.hint}>
                <div className="flex items-center gap-1.5">
                  <input
                    ref={(el) => { refs.current[f.key] = el }}
                    className={inputCls}
                    value={draft[f.key] ?? ''}
                    placeholder={f.placeholder}
                    onChange={(e) => setDraft((d) => ({ ...d, [f.key]: e.target.value }))}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') commit()
                    }}
                  />
                  {withBrowse && (
                    <Button
                      size="sm"
                      variant="soft"
                      className="shrink-0"
                      disabled={!!browseDisabledReason || !browseHost}
                      title={browseDisabledReason || `在「${browseHostLabel ?? '当前工作空间'}」中选择目录`}
                      onClick={() => setBrowseOpen(true)}
                    >
                      <FolderSearch size={13} />
                      浏览
                    </Button>
                  )}
                </div>
              </Field>
            )
          })}
          {formErr && (
            <div className="text-[11.5px] text-err leading-relaxed">{formErr}</div>
          )}
        </div>
      </Modal>

      {/* 目录选择器：与 PromptModal 分层渲染，避免嵌套 Modal 的层级/关闭冲突 */}
      {browseFieldKey && browseHost && (
        <DirectoryPicker
          open={browseOpen}
          host={browseHost}
          hostLabel={browseHostLabel}
          initialPath={draft[browseFieldKey] ?? ''}
          onClose={() => setBrowseOpen(false)}
          onPick={(p) => {
            setDraft((d) => ({ ...d, [browseFieldKey]: p }))
            setBrowseOpen(false)
          }}
        />
      )}
    </>
  )
}
