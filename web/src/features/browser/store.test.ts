/**
 * 浏览器面板 store 的契约测试。
 *
 * 重点钉死两条容易出错、且错了会让人得出错误结论的行为：
 *  ① **帧去乱序**：只接受 seq 更大的帧（旧帧到达不能回退画面）；
 *     但同时 `seq` **跳号必须被容忍** —— 服务端对帧采用最新值语义，丢帧是正常现象。
 *  ② **事件有界**：console/network/journal 只保留最近 N 条，长会话不得把内存吃满。
 */
import { describe, expect, it, beforeEach } from 'vitest'

import type { BrowserEvent } from './api'
import { useBrowserPanel } from './store'

/** 造一帧事件。 */
function frame(seq: number, payload = 'AAAA'): BrowserEvent {
  return {
    type: 'browser.frame',
    seq,
    at: Date.now(),
    data: { data: payload, w: 1280, h: 800 },
  }
}

/** 造一条 console 事件。 */
function consoleEvent(seq: number, text: string): BrowserEvent {
  return { type: 'browser.console', seq, at: Date.now(), data: { level: 'error', text } }
}

describe('browser panel store', () => {
  beforeEach(() => {
    // 每个用例重置：store 是模块级单例，不重置会互相污染。
    useBrowserPanel.setState({
      sessions: [],
      activeId: null,
      tab: 'view',
      readonly: false,
      loading: false,
      error: undefined,
      views: {},
    })
  })

  it('帧只接受更新的 seq（旧帧到达不回退画面）', () => {
    const { _ingest } = useBrowserPanel.getState()
    _ingest('b_1', frame(5, 'NEW'))
    _ingest('b_1', frame(3, 'OLD')) // 乱序旧帧

    const view = useBrowserPanel.getState().views['b_1']
    expect(view.frame).toContain('NEW')
    expect(view.lastFrameSeq).toBe(5)
  })

  it('seq 跳号必须被容忍（最新值语义下丢帧是正常现象）', () => {
    const { _ingest } = useBrowserPanel.getState()
    _ingest('b_1', frame(1))
    // 跳过 2..9 直接来 10：服务端丢了中间帧，绝不能在客户端报错。
    _ingest('b_1', frame(10, 'LATEST'))
    const view = useBrowserPanel.getState().views['b_1']
    expect(view.lastFrameSeq).toBe(10)
    expect(view.frame).toContain('LATEST')
  })

  it('帧转成 data URL（JPEG base64）', () => {
    const { _ingest } = useBrowserPanel.getState()
    _ingest('b_1', frame(2, 'XYZ'))
    expect(useBrowserPanel.getState().views['b_1'].frame).toBe('data:image/jpeg;base64,XYZ')
  })

  it('console 事件按序累积', () => {
    const { _ingest } = useBrowserPanel.getState()
    _ingest('b_1', consoleEvent(1, 'a'))
    _ingest('b_1', consoleEvent(2, 'b'))
    const list = useBrowserPanel.getState().views['b_1'].console
    expect(list.map((e) => e.data?.text)).toEqual(['a', 'b'])
  })

  it('事件缓冲有界（只保留最近 200 条）', () => {
    const { _ingest } = useBrowserPanel.getState()
    for (let i = 0; i < 250; i++) {
      _ingest('b_1', consoleEvent(i + 1, `line-${i}`))
    }
    const list = useBrowserPanel.getState().views['b_1'].console
    expect(list.length).toBe(200)
    // 保留的是最近的：最后一条应是 line-249。
    expect(list[list.length - 1].data?.text).toBe('line-249')
  })

  it('状态事件同步刷新会话列表里的 state（面板标题要显示崩溃）', () => {
    useBrowserPanel.setState({
      sessions: [
        {
          id: 'b_1',
          host_device_id: '',
          state: 'ready',
          current_url: 'https://a',
          title: 't',
          created_at: '',
          last_active_at: '',
        },
      ],
    })
    const { _ingest } = useBrowserPanel.getState()
    _ingest('b_1', { type: 'browser.state', seq: 1, at: Date.now(), data: { state: 'crashed' } })
    expect(useBrowserPanel.getState().sessions[0].state).toBe('crashed')
  })

  it('未知事件类型不污染状态', () => {
    const { _ingest } = useBrowserPanel.getState()
    const before = useBrowserPanel.getState().views['b_1']
    _ingest('b_1', { type: 'browser.unknown', seq: 1, at: Date.now() })
    const after = useBrowserPanel.getState().views['b_1']
    expect(after).toEqual(before)
  })
})
