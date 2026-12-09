/**
 * 「建项目不填名称 → 自动取目录名」的前端侧单测。
 *
 * 被测对象：`baseNameFromPath`（名称兜底推导）与 `createProject` 的乐观插入名。
 *
 * 为什么必须单测这一段：乐观插入的名字是用户**第一眼**看到的东西。若前端推导规则
 * 与服务端（Go `projectNameFromPath`）不一致，用户会先看到「未命名项目」闪一下
 * 再被服务端返回值替换，或者更糟 —— 两边都不报错，只是名字悄悄变了。
 * 这类缺陷不抛异常、不打日志，只能靠断言兜住。
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { baseNameFromPath, useSessions } from './sessionStore'

describe('baseNameFromPath', () => {
  it('两种分隔符都认，且裁掉末尾分隔符', () => {
    expect(baseNameFromPath('D:\\WorkSpace\\Other\\harness_go')).toBe('harness_go')
    expect(baseNameFromPath('D:\\WorkSpace\\Other\\harness_go\\')).toBe('harness_go')
    expect(baseNameFromPath('/home/me/harness_go')).toBe('harness_go')
    expect(baseNameFromPath('/home/me/harness_go/')).toBe('harness_go')
    expect(baseNameFromPath('  /home/me/proj  ')).toBe('proj')
    expect(baseNameFromPath('relative-dir')).toBe('relative-dir')
  })

  it('纯根路径退回原路径本身（与 Go 侧 / 历史 filepath.Base("/") 同口径）', () => {
    // 关键：不能返回空串，否则「在根目录建项目」会被误判成「名称与路径都为空」。
    expect(baseNameFromPath('/')).toBe('/')
    expect(baseNameFromPath('\\')).toBe('\\')
    expect(baseNameFromPath('')).toBe('')
  })
})

describe('sessionStore.createProject 名称留空', () => {
  const apiCreate = vi.fn()

  beforeEach(() => {
    apiCreate.mockReset()
    useSessions.setState({ projects: [], sessions: [], currentId: '' })
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('留空名称时乐观插入就使用目录名（不显示「未命名项目」）', async () => {
    // 打桩 api.createProject：断言的是**乐观插入那一行**的名字，不依赖服务端。
    const mod = await import('../lib/api')
    vi.spyOn(mod, 'api' as never, 'get').mockReturnValue({
      createProject: apiCreate.mockResolvedValue({
        id: 'proj-1',
        name: 'harness_go',
        path: 'D:\\WorkSpace\\Other\\harness_go',
        workspaceId: 'ws-server',
        defaultAccessMode: 'confirm',
      }),
    } as never)
    // 乐观插入发生后立刻检查：名字已按目录名推导。
    void useSessions.getState().createProject('', 'D:\\WorkSpace\\Other\\harness_go')
    const optimistic = useSessions.getState().projects[0]
    expect(optimistic?.name).toBe('harness_go')
  })
})
