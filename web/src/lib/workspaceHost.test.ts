import { describe, expect, it } from 'vitest'
import type { Workspace, WorkspaceKind } from '../types'
import { PROJECT_DIR_UNBOUND_DEVICE_REASON, projectDirHost } from './workspaceHost'

/**
 * D3-C F3.1 门禁：项目目录宿主必须由工作空间**严格派生**。
 *
 * 关键不变量（docs/D1-D3-执行面归属与项目目录实施方案.md §4.2 F3.1）：
 *  - 设备空间的 host 只能是 `device:<真实设备 ID>`；
 *  - 设备空间**任何情况下都不得**返回 `'server'`（否则出现「在 A 机器选目录、
 *    文件写 B 机器」的执行面失真）；
 *  - `device_id` 缺失时 fail-closed（不给 host + 给出确定原因），绝不编造
 *    `device:<工作空间主键>` 占位。
 */

function mkWorkspace(patch: Partial<Workspace> & { kind?: WorkspaceKind }): Workspace {
  return {
    id: 'ws-1',
    name: '测试空间',
    kind: 'desktop',
    online: true,
    limbCount: 1,
    toolPolicy: 'full',
    ...patch,
  }
}

describe('projectDirHost：服务端空间', () => {
  it('kind=server → 服务端本地列举', () => {
    const plan = projectDirHost(mkWorkspace({ kind: 'server', id: 'ws-server' }))
    expect(plan.host).toBe('server')
    expect(plan.canBrowse).toBe(true)
    expect(plan.lockNote).toBeTruthy()
  })

  it('builtin 标记优先于 kind → 仍是服务端', () => {
    const plan = projectDirHost(mkWorkspace({ kind: 'desktop', builtin: true }))
    expect(plan.host).toBe('server')
    expect(plan.canBrowse).toBe(true)
  })

  it('工作空间缺失（首屏未加载）→ 按内置服务端空间处理，与后端 workspace_id=="" 语义一致', () => {
    expect(projectDirHost(undefined).host).toBe('server')
    expect(projectDirHost(null).host).toBe('server')
  })
})

describe('projectDirHost：设备空间', () => {
  it('优先采用服务端权威 host 字段', () => {
    const plan = projectDirHost(mkWorkspace({ host: 'device:dev-a', deviceId: 'dev-b' }))
    expect(plan.host).toBe('device:dev-a')
    expect(plan.canBrowse).toBe(true)
  })

  it('无 host 时用真实 device_id 拼 device:<id>', () => {
    const plan = projectDirHost(mkWorkspace({ deviceId: 'dev-a' }))
    expect(plan.host).toBe('device:dev-a')
    expect(plan.canBrowse).toBe(true)
  })

  it('lockNote 明确说明「锁定在设备上、不可切换为服务端目录」', () => {
    const plan = projectDirHost(mkWorkspace({ deviceId: 'dev-a' }))
    expect(plan.lockNote).toContain('device:dev-a')
    expect(plan.lockNote).toContain('不可切换为服务端目录')
  })

  it('移动端设备空间：host 仍指向设备，但如实置灰（不回落 server）', () => {
    const plan = projectDirHost(mkWorkspace({ kind: 'mobile', deviceId: 'dev-phone' }))
    expect(plan.host).toBe('device:dev-phone')
    expect(plan.canBrowse).toBe(false)
    expect(plan.reason).toContain('移动端')
  })

  it('设备已解绑 / 记录缺失：如实置灰且不回落 server', () => {
    for (const patch of [{ deviceRevoked: true }, { deviceMissing: true }] as const) {
      const plan = projectDirHost(mkWorkspace({ deviceId: 'dev-a', ...patch }))
      expect(plan.host).toBe('device:dev-a')
      expect(plan.canBrowse).toBe(false)
      expect(plan.reason).toBeTruthy()
    }
  })

  it('设备离线：置灰并给出离线原因', () => {
    const plan = projectDirHost(mkWorkspace({ deviceId: 'dev-a', online: false }))
    expect(plan.host).toBe('device:dev-a')
    expect(plan.canBrowse).toBe(false)
    expect(plan.reason).toContain('离线')
  })
})

describe('projectDirHost：device_id 缺失的边界（降级提示）', () => {
  it('既无 host 也无 device_id → 不返回 host，且给出绑定原因', () => {
    const plan = projectDirHost(mkWorkspace({ kind: 'desktop', id: 'ws-9f3a', deviceId: '' }))
    expect(plan.host).toBeUndefined()
    expect(plan.canBrowse).toBe(false)
    expect(plan.reason).toBe(PROJECT_DIR_UNBOUND_DEVICE_REASON)
  })

  it('绝不把工作空间主键顶替设备 ID（历史缺陷 device:ws-9f3a）', () => {
    const plan = projectDirHost(mkWorkspace({ id: 'ws-9f3a', deviceId: undefined }))
    expect(plan.host ?? '').not.toContain('ws-9f3a')
  })
})

/* ==================== 反向哨兵 ==================== */

describe('反向哨兵：设备空间永远不得派生出服务端宿主', () => {
  const deviceKinds: WorkspaceKind[] = ['desktop', 'mobile', 'browser']
  const patched: Array<Partial<Workspace>> = [
    { deviceId: 'dev-a' },
    { host: 'device:dev-a' },
    { deviceId: 'dev-a', online: false },
    { deviceId: 'dev-a', deviceRevoked: true },
    { deviceId: 'dev-a', deviceMissing: true },
    { deviceId: 'dev-a', kind: 'mobile' },
    { /* 无任何设备信息 */ },
  ]

  it('所有设备空间组合下 host 要么是 device:*，要么为 undefined（绝不为 server）', () => {
    for (const kind of deviceKinds) {
      for (const p of patched) {
        const plan = projectDirHost(mkWorkspace({ kind, builtin: false, ...p }))
        expect(plan.host === 'server').toBe(false)
        if (plan.host !== undefined) expect(plan.host.startsWith('device:')).toBe(true)
      }
    }
  })

  it('可浏览时必然带 host；不可浏览时必然带原因或 host（二者都不缺）', () => {
    for (const kind of deviceKinds) {
      for (const p of patched) {
        const plan = projectDirHost(mkWorkspace({ kind, builtin: false, ...p }))
        if (plan.canBrowse) {
          expect(plan.host).toBeTruthy()
          expect(plan.lockNote).toBeTruthy()
        } else {
          expect(plan.reason).toBeTruthy()
        }
      }
    }
  })
})
