import type { Project, Session } from '../types'
import { wsOfProject, wsOfSession } from '../stores/sessionStore'

/**
 * 顶部「新建对话」应归属的项目 id。
 *
 * 产品口径（对齐老版本 harness_mini 的「继承当前会话所属项目」）：
 * 当前选中的对话若属于某个项目，则新建对话也创建到该项目里；
 * 选中的是纯对话（或没有选中任何会话）时返回 undefined —— 新会话落「纯对话」组，
 * 与改造前行为完全一致。
 *
 * 🚨 两道防御，只挡时序/异常态，不改变常规路径：
 *   ① 会话必须属于**当前工作空间**：切空间的瞬间 currentId 可能还指向旧空间的会话。
 *      若不校验，新会话会被带进当前侧栏看不见的项目里，用户表现为「新建的对话不见了」。
 *   ② 项目必须仍在当前空间的列表内：项目刚被移除、或别端删除尚未同步时，
 *      session.projectId 可能短暂悬空，不能凭残值把新会话挂到幽灵项目上。
 */
export function resolveNewSessionProjectId(input: {
  currentId: string
  sessions: Session[]
  projects: Project[]
  activeWorkspaceId: string
}): string | undefined {
  const { currentId, sessions, projects, activeWorkspaceId } = input
  if (!currentId) return undefined
  const current = sessions.find((s) => s.id === currentId)
  if (!current?.projectId) return undefined
  // ① 跨工作空间的陈旧 currentId 不算数
  if (wsOfSession(current, projects) !== activeWorkspaceId) return undefined
  // ② 项目必须真实存在于当前空间（排除悬空 projectId）
  const proj = projects.find((p) => p.id === current.projectId)
  if (!proj || wsOfProject(proj) !== activeWorkspaceId) return undefined
  return proj.id
}
