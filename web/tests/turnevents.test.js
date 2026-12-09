import { describe, expect, it, vi } from 'vitest'
import { applyEvent } from '../src/turnevents.js'

// turnevents.js 把事件帧翻译成时间线动作：桌面端与移动端共用这一份，
// 两端渲染出的时间线因此必然一致。这里验翻译规则本身。

// ctx 造一个最小的翻译上下文：消息数组 + 造气泡的工厂 + 本端 clientId。
function ctx(over = {}) {
  const messages = []
  return {
    messages,
    mine: 'me',
    makeBot: () => ({ role: 'bot', text: '', blocks: [], round: 0, streaming: true }),
    makeUser: (text, images) => ({ role: 'user', text, images: images || [], turnId: '' }),
    ...over,
  }
}

describe('事件翻译', () => {
  it('自己发的 user.message 不重复显示（乐观气泡已经加过了）', () => {
    const c = ctx()
    applyEvent({ type: 'user.message', clientId: 'me', text: '你好' }, c)
    expect(c.messages).toHaveLength(0)
  })

  it('别人的 user.message 追加进来，并标出来源设备', () => {
    const onRemoteUser = vi.fn()
    const c = ctx({ onRemoteUser })
    applyEvent({ type: 'user.message', clientId: 'other', text: '手机端问的', device: '手机端' }, c)
    expect(c.messages).toHaveLength(1)
    expect(c.messages[0]).toMatchObject({
      role: 'user', text: '手机端问的', remote: true, device: '手机端',
    })
    expect(onRemoteUser).toHaveBeenCalledTimes(1)
  })

  it('delta 按 turnId 归到同一条 bot 气泡', () => {
    const c = ctx()
    applyEvent({ type: 'turn.start', turnId: 't1' }, c)
    applyEvent({ type: 'delta', turnId: 't1', delta: '你好' }, c)
    applyEvent({ type: 'delta', turnId: 't1', delta: '，世界' }, c)
    expect(c.messages).toHaveLength(1)
    expect(c.messages[0].text).toBe('你好，世界')
    expect(c.messages[0].turnId).toBe('t1')
    expect(c.messages[0].streaming).toBe(true)
  })

  it('不同 turnId 是不同轮，不混进同一条气泡', () => {
    const c = ctx()
    applyEvent({ type: 'delta', turnId: 't1', delta: 'A' }, c)
    applyEvent({ type: 'delta', turnId: 't2', delta: 'B' }, c)
    expect(c.messages).toHaveLength(2)
    expect(c.messages.map(m => m.text)).toEqual(['A', 'B'])
  })

  it('turn.end 收尾：停流并挂上本轮汇总', () => {
    const onEnd = vi.fn()
    const c = ctx({ onEnd })
    applyEvent({ type: 'delta', turnId: 't1', delta: '答' }, c)
    applyEvent({ type: 'turn.end', turnId: 't1', turn: { in: 10, out: 2 } }, c)
    expect(c.messages[0].streaming).toBe(false)
    expect(c.messages[0].turn).toEqual({ in: 10, out: 2 })
    expect(onEnd).toHaveBeenCalledTimes(1)
  })

  it('turn.error 报错：这一轮停流，错误走回调', () => {
    const onError = vi.fn()
    const c = ctx({ onError })
    applyEvent({ type: 'delta', turnId: 't1', delta: '答到一半' }, c)
    applyEvent({ type: 'turn.error', turnId: 't1', error: '模型不可用' }, c)
    expect(c.messages[0].streaming).toBe(false)
    expect(onError).toHaveBeenCalledWith('模型不可用', c.messages[0])
  })

  it('paused 标暂停：保住已生成的半截', () => {
    const onPaused = vi.fn()
    const c = ctx({ onPaused })
    applyEvent({ type: 'delta', turnId: 't1', delta: '写了一半' }, c)
    applyEvent({ type: 'paused', turnId: 't1', partial: '写了一半' }, c)
    expect(c.messages[0].paused).toBe(true)
    expect(c.messages[0].streaming).toBe(false)
    expect(c.messages[0].partial).toBe('写了一半')
    expect(onPaused).toHaveBeenCalledTimes(1)
  })

  it('thinking 与正文分块：思考在前、正文在后', () => {
    const c = ctx()
    applyEvent({ type: 'thinking', turnId: 't1', thinking: '先想想' }, c)
    applyEvent({ type: 'delta', turnId: 't1', delta: '答' }, c)
    expect(c.messages[0].blocks.map(b => b.kind)).toEqual(['think', 'text'])
    expect(c.messages[0].blocks[0].text).toBe('先想想')
  })

  it('step 事件推进工具块', () => {
    const c = ctx()
    applyEvent({ type: 'step', turnId: 't1', step: { kind: 'tool', name: 'read', detail: 'a.go', status: 'run' } }, c)
    applyEvent({ type: 'step', turnId: 't1', step: { kind: 'tool', name: 'read', detail: '好了', status: 'ok' } }, c)
    const tools = c.messages[0].blocks.filter(b => b.kind === 'tool')
    expect(tools).toHaveLength(1)
    expect(tools[0].status).toBe('ok')
    expect(tools[0].out).toBe('好了')
  })

  it('plan 挂到这一轮的气泡上', () => {
    const onPlan = vi.fn()
    const c = ctx({ onPlan })
    applyEvent({ type: 'plan', turnId: 't1', plan: { id: 'p1', title: '周末采购' } }, c)
    expect(c.messages[0].plan).toEqual({ id: 'p1', title: '周末采购' })
    expect(onPlan).toHaveBeenCalledWith({ id: 'p1', title: '周末采购' })
  })

  it('turn.queued 给排队中的问题标位次', () => {
    const c = ctx()
    c.messages.push({ role: 'user', text: '排队的问题', turnId: 't1' })
    applyEvent({ type: 'turn.queued', turnId: 't1', text: '排队的问题', position: 2 }, c)
    expect(c.messages[0].queued).toBe(true)
    expect(c.messages[0].position).toBe(2)
  })

  // 会话页（WorkspaceView）有独立队列面板：排队的提问不进对话，开跑才补上。
  it('队列面板模式：turn.queued 不往对话里放气泡，开跑时的 user.message 照常补上', () => {
    const c = ctx({ queuePanel: true })
    applyEvent({ type: 'turn.queued', turnId: 't1', text: '排队的问题', position: 1 }, c)
    expect(c.messages).toHaveLength(0)
    // 开跑：本端提交的那条也要出现（没有乐观气泡可转正）
    applyEvent({ type: 'user.message', turnId: 't1', clientId: 'me', text: '排队的问题' }, c)
    expect(c.messages).toHaveLength(1)
    expect(c.messages[0]).toMatchObject({ role: 'user', text: '排队的问题', turnId: 't1', remote: false })
  })

  // 排队过的提问开跑时才补进对话：气泡必须带原图（此前只广播数量，只剩
  // 「📷 ×1」占位）。imageIds 拼成内核的图片地址。
  it('补进对话的提问带原图：imageIds 拼成 /api/upload 地址', () => {
    const c = ctx({ queuePanel: true })
    applyEvent({ type: 'user.message', turnId: 't1', clientId: 'me', text: '看图', images: 1, imageIds: ['u1'] }, c)
    expect(c.messages).toHaveLength(1)
    expect(c.messages[0].images).toEqual(['/api/upload/u1'])
  })

  it('turn.canceled 把排队中的问题标成已取消', () => {
    const onCanceled = vi.fn()
    const c = ctx({ onCanceled })
    c.messages.push({ role: 'user', text: '排队的问题', turnId: 't1', queued: true })
    applyEvent({ type: 'turn.canceled', turnId: 't1' }, c)
    expect(c.messages[0].queued).toBe(false)
    expect(c.messages[0].canceled).toBe(true)
    expect(onCanceled).toHaveBeenCalledWith('t1')
  })

  it('status 事件走状态回调', () => {
    const onStatus = vi.fn()
    const c = ctx({ onStatus })
    applyEvent({ type: 'status', status: '正在等另一端的问题跑完' }, c)
    expect(onStatus).toHaveBeenCalledWith('正在等另一端的问题跑完')
    expect(c.messages).toHaveLength(0)
  })

  // 按投影序号续订时，上一轮的收尾事件会被重放一次，而那一轮的内容已经在投影里
  // （投影来的气泡不带 turnId）：不能凭空造一条空回答。
  it('收尾事件找不到这一轮的气泡时不凭空造空气泡，但回调照常走', () => {
    const onEnd = vi.fn()
    const c = ctx({ onEnd })
    c.messages.push({ role: 'bot', text: '投影里的回答', blocks: [], round: 0 })
    applyEvent({ type: 'turn.end', turnId: 't-old', turn: { in: 1, out: 2 } }, c)
    expect(c.messages).toHaveLength(1)
    expect(onEnd).toHaveBeenCalledTimes(1)
    expect(onEnd.mock.calls[0][0]).toBeNull()
  })

  it('投影里已带着这一轮提问时，重放的 user.message 只标来源、不添新气泡', () => {
    const c = ctx()
    c.messages.push({ role: 'user', text: '手机端问的' }) // 投影来的：不带 turnId
    applyEvent({ type: 'user.message', clientId: 'other', text: '手机端问的', device: '手机端', turnId: 't1' }, c)
    expect(c.messages).toHaveLength(1)
    expect(c.messages[0]).toMatchObject({ remote: true, device: '手机端' })
  })

  it('同一句话连着问两次：第二条 user.message 不会被前一条吞掉', () => {
    const c = ctx()
    applyEvent({ type: 'user.message', clientId: 'other', text: '继续', turnId: 't1' }, c)
    applyEvent({ type: 'user.message', clientId: 'other', text: '继续', turnId: 't2' }, c)
    expect(c.messages).toHaveLength(2)
  })
})
