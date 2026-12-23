import { describe, it, expect } from 'vitest'
import { resolveNewSessionProjectId } from './newSessionProject'
import type { Project, Session } from '../types'

const WS_A = 'ws-a'
const WS_B = 'ws-b'

const session = (over: Partial<Session> & { id: string }): Session =>
  ({ title: 't', updatedAt: 0, ...over }) as Session
const project = (over: Partial<Project> & { id: string }): Project =>
  ({ name: 'p', path: 'D:\\p', ...over }) as Project

describe('resolveNewSessionProjectId（顶部「新建对话」的归属项目）', () => {
  it('当前会话属于项目 → 新建对话归入同一项目（本次需求的核心）', () => {
    const projects = [project({ id: 'p1', workspaceId: WS_A })]
    const sessions = [session({ id: 's1', projectId: 'p1', workspaceId: WS_A })]
    expect(
      resolveNewSessionProjectId({ currentId: 's1', sessions, projects, activeWorkspaceId: WS_A }),
    ).toBe('p1')
  })

  it('当前是纯对话 → 不归属任何项目（保持改造前行为）', () => {
    const projects = [project({ id: 'p1', workspaceId: WS_A })]
    const sessions = [session({ id: 's1', workspaceId: WS_A })]
    expect(
      resolveNewSessionProjectId({ currentId: 's1', sessions, projects, activeWorkspaceId: WS_A }),
    ).toBeUndefined()
  })

  it('没有选中会话 / currentId 为空 → 不归属任何项目', () => {
    const projects = [project({ id: 'p1', workspaceId: WS_A })]
    expect(
      resolveNewSessionProjectId({ currentId: '', sessions: [], projects, activeWorkspaceId: WS_A }),
    ).toBeUndefined()
    expect(
      resolveNewSessionProjectId({
        currentId: 'gone',
        sessions: [],
        projects,
        activeWorkspaceId: WS_A,
      }),
    ).toBeUndefined()
  })

  it('防御①：会话属于别的（已切走的）工作空间 → 不继承，避免新会话落进看不见的项目', () => {
    const projects = [project({ id: 'pB', workspaceId: WS_B })]
    const sessions = [session({ id: 'sB', projectId: 'pB', workspaceId: WS_B })]
    expect(
      resolveNewSessionProjectId({ currentId: 'sB', sessions, projects, activeWorkspaceId: WS_A }),
    ).toBeUndefined()
  })

  it('防御②：projectId 悬空（项目已被移除）→ 不挂幽灵项目', () => {
    const sessions = [session({ id: 's1', projectId: 'ghost', workspaceId: WS_A })]
    expect(
      resolveNewSessionProjectId({ currentId: 's1', sessions, projects: [], activeWorkspaceId: WS_A }),
    ).toBeUndefined()
  })

  it('会话自身缺 workspaceId 时按项目推导归属空间（正常路径仍生效）', () => {
    const projects = [project({ id: 'p1', workspaceId: WS_A })]
    const sessions = [session({ id: 's1', projectId: 'p1' })]
    expect(
      resolveNewSessionProjectId({ currentId: 's1', sessions, projects, activeWorkspaceId: WS_A }),
    ).toBe('p1')
  })
})
