// 会话状态判定：一个会话只出一个状态，优先级与「确认后清除」都得钉住。
import { describe, expect, it } from 'vitest'
import { pickStatus, statusOf, summarize, turnState } from '../src/sessionStatus.js'

const thread = (patch = {}) => ({ id: 't1', state: 'idle', ...patch })
const lt = (status, at = '2026-12-07T10:00:00Z', error = '') => ({ status, at, error })

describe('statusOf 优先级', () => {
  it('审批卡压过一切', () => {
    const s = statusOf({ thread: thread({ state: 'running' }), approvals: 1 })
    expect(s.id).toBe('needsYou')
    expect(s.tone).toBe('wait')
  })

  it('agent 被删 = 不可用，压过末轮失败', () => {
    const s = statusOf({ thread: thread({ state: 'orphaned', lastTurn: lt('error') }) })
    expect(s.id).toBe('orphaned')
  })

  it('本端事件流说在跑，服务端 state 还没刷新也算执行中', () => {
    expect(statusOf({ thread: thread(), live: { streaming: true } }).id).toBe('running')
    expect(statusOf({ thread: thread({ state: 'running' }) }).id).toBe('running')
  })

  it('末轮失败显示原因，确认过就不再亮', () => {
    const t = thread({ lastTurn: lt('error', '2026-12-07T10:00:00Z', '连接超时') })
    const s = statusOf({ thread: t })
    expect(s.id).toBe('failed')
    expect(s.detail).toBe('连接超时')
    expect(statusOf({ thread: t, seenTurnAt: '2026-12-07T10:00:00Z' }).id).toBe('idle')
    // 更晚的新末轮重新亮
    expect(statusOf({ thread: t, seenTurnAt: '2026-12-07T09:00:00Z' }).id).toBe('failed')
  })

  it('停止原因各自成词：你停的 / 达到上限 / 异常中断', () => {
    expect(statusOf({ thread: thread({ lastTurn: lt('cancelled') }) }).label).toBe('已停止')
    expect(statusOf({ thread: thread({ lastTurn: lt('max_tokens') }) }).label).toBe('达到上限')
    const s = statusOf({ thread: thread({ lastTurn: lt('interrupted') }) })
    expect(s.label).toBe('异常中断')
    expect(s.detail).toContain('重接上下文')
  })

  it('正常跑完不是状态；有未读才亮「新结果」', () => {
    expect(statusOf({ thread: thread({ lastTurn: lt('end_turn') }) }).id).toBe('idle')
    expect(statusOf({ thread: thread({ lastTurn: lt('end_turn') }), unread: true }).id).toBe('fresh')
  })

  it('排队态：本地队列等前一轮跑完', () => {
    expect(statusOf({ thread: thread(), live: { queued: true } }).id).toBe('queued')
  })
})

describe('turnState', () => {
  it('空/未知状态不亮', () => {
    expect(turnState(null, '')).toBe('')
    expect(turnState({ status: '' }, '')).toBe('')
    expect(turnState({ status: 'whatever' }, '')).toBe('')
  })

  it('时间戳解析不了按很旧处理：不会把坏数据误判成已确认', () => {
    expect(turnState({ status: 'error', at: 'not-a-date' }, '2026-12-07T10:00:00Z')).toBe('error')
  })
})

describe('pickStatus / summarize', () => {
  it('多个候选取优先级最高的一条', () => {
    const s = pickStatus([statusOf({ thread: thread({ lastTurn: lt('cancelled') }) }),
      statusOf({ thread: thread(), live: { streaming: true } })])
    expect(s.id).toBe('running')
  })

  it('汇总各类会话数', () => {
    const sum = summarize([
      statusOf({ thread: thread({ state: 'running' }) }),
      statusOf({ thread: thread({ state: 'running' }) }),
      statusOf({ thread: thread({ lastTurn: lt('error') }) }),
      statusOf({ thread: thread(), approvals: 1 }),
      statusOf({ thread: thread() }),
    ])
    expect(sum).toEqual({ running: 2, failed: 1, needsYou: 1, stopped: 0, fresh: 0 })
  })
})
