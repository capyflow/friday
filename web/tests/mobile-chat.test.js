// 移动端会话配置：模型 / 思考强度在输入框上方排成 chips，点开底部弹层切换。
import { mount, flushPromises } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
const apiMock = vi.hoisted(() => vi.fn())
const toastMock = vi.hoisted(() => vi.fn())
vi.mock('../src/api.js', () => ({ api: apiMock }))
vi.mock('../src/store.js', () => ({ toast: toastMock }))

import MobileChat from '../src/mobile/MobileChat.vue'

const CAPS = () => [
  { id: 'model', kind: 'model', name: 'model', currentValue: 'a',
    values: [{ value: 'a', name: '模型 A' }, { value: 'b', name: '模型 B' }] },
  { id: 'thought_level', kind: 'thought_level', name: 'thought_level', currentValue: 'low',
    values: [{ value: 'low', name: '低' }, { value: 'high', name: '高' }] },
]

function mockServer() {
  let caps = CAPS()
  apiMock.mockImplementation(async (method, path, body) => {
    if (method === 'GET' && path === '/api/acp/threads/t1') return { thread: { id: 't1', messages: [] } }
    if (method === 'GET' && path === '/api/acp/threads/t1/options') return { capabilities: caps }
    if (method === 'POST' && path === '/api/acp/threads/t1/options') {
      caps = caps.map(c => (c.id === body.id ? { ...c, currentValue: body.value } : c))
      return { capabilities: caps }
    }
    return {}
  })
}

async function mountChat(kind, thread) {
  const w = mount(MobileChat, { props: { kind, thread } })
  await flushPromises()
  return w
}

describe('移动端会话配置', () => {
  beforeEach(() => { apiMock.mockReset(); toastMock.mockClear() })

  it('会话打开后拉能力清单，模型与思考强度各一颗 chip', async () => {
    mockServer()
    const w = await mountChat('thread', { id: 't1', agent: 'codex' })
    const chips = w.findAll('.m-cap-chip')
    expect(chips).toHaveLength(2)
    expect(chips[0].text()).toContain('模型')
    expect(chips[0].text()).toContain('模型 A')
    expect(chips[1].text()).toContain('思考强度')
    expect(apiMock).toHaveBeenCalledWith('GET', '/api/acp/threads/t1/options')
    w.unmount()
  })

  it('点 chip 弹底部弹层，选中后 POST 并更新 chip', async () => {
    mockServer()
    const w = await mountChat('thread', { id: 't1', agent: 'codex' })
    await w.findAll('.m-cap-chip')[0].trigger('click')
    const sheet = w.get('.m-cap-sheet')
    expect(sheet.attributes('aria-label')).toBe('模型')
    const opts = sheet.findAll('.m-opt')
    expect(opts).toHaveLength(2)
    expect(opts[0].classes()).toContain('on')

    await opts[1].trigger('click')
    await flushPromises()
    expect(apiMock).toHaveBeenCalledWith('POST', '/api/acp/threads/t1/options', { id: 'model', value: 'b' })
    expect(w.find('.m-cap-sheet').exists()).toBe(false)
    expect(w.findAll('.m-cap-chip')[0].text()).toContain('模型 B')
    w.unmount()
  })

  it('主会话没有会话级配置：不渲染 chips，也不发 options 请求', async () => {
    mockServer()
    const w = await mountChat('main', null)
    expect(w.find('.m-cap-row').exists()).toBe(false)
    expect(apiMock).not.toHaveBeenCalledWith('GET', '/api/acp/threads/t1/options')
    w.unmount()
  })
})

// 事件订阅是 SSE 长连接：组件销毁时不停，连接就会一直占着（浏览器同源连接池只有
// 几条）。移动端切标签会卸载对话组件，漏一次就是一条僵尸连接——切几次之后历史都
// 拉不回来，界面表现为「会话内容丢失」。
describe('事件订阅的生命周期', () => {
  class FakeEventSource {
    constructor(url) {
      this.url = url
      this.closed = false
      FakeEventSource.instances.push(this)
    }
    close() { this.closed = true }
  }
  FakeEventSource.instances = []

  beforeEach(() => {
    apiMock.mockReset()
    toastMock.mockClear()
    FakeEventSource.instances = []
    vi.stubGlobal('EventSource', FakeEventSource)
  })

  it('组件销毁时退掉事件流', async () => {
    mockServer()
    const w = await mountChat('main', null)
    const es = FakeEventSource.instances.find(x => !x.closed)
    expect(es).toBeTruthy()
    expect(es.url).toContain('/api/events/stream?session=web')
    w.unmount()
    expect(es.closed).toBe(true)
  })
})

// 目标模式：状态条随 load 与 /goal 接口更新（thread.goal.updated 事件走同一
// applyEvent 的 onGoal，桌面用例已覆盖解析，这里验 UI 与控制）。
describe('移动端目标模式', () => {
  beforeEach(() => { apiMock.mockReset(); toastMock.mockClear() })

  it('goal 状态条随 load 与接口更新，暂停/恢复/详情按钮走 /goal', async () => {
    let goal = { objective: '跑绿测试', status: 'active', tokenBudget: 120000,
      tokensUsed: 15000, maxRounds: 8, rounds: 3, progress: [] }
    apiMock.mockImplementation(async (method, path, body) => {
      if (method === 'GET' && path === '/api/acp/threads/t1') return { thread: { id: 't1', messages: [], goal } }
      if (method === 'GET' && path === '/api/acp/threads/t1/options') return { capabilities: [] }
      if (method === 'POST' && path === '/api/acp/threads/t1/goal') {
        if (body.action === 'set') goal = { ...goal, objective: body.objective, status: 'active' }
        else if (body.action === 'pause') goal = { ...goal, status: 'paused' }
        else if (body.action === 'resume') goal = { ...goal, status: 'active' }
        else if (body.action === 'clear') goal = null
        return { goal }
      }
      return {}
    })
    const w = await mountChat('thread', { id: 't1', agent: 'codex' })
    const bar = w.get('.m-goal-bar')
    expect(bar.text()).toContain('运行中')
    expect(bar.text()).toContain('3/8')
    // 状态条上的快捷暂停
    await bar.get('button').trigger('click')
    await flushPromises()
    expect(apiMock).toHaveBeenCalledWith('POST', '/api/acp/threads/t1/goal', { action: 'pause' })
    expect(w.get('.m-goal-bar').text()).toContain('已暂停')
    // 详情弹层：恢复 + 清除
    await w.get('.m-goal-txt').trigger('click')
    const sheet = w.get('[aria-label="目标"]')
    expect(sheet.text()).toContain('跑绿测试')
    await sheet.findAll('button').find(b => b.text() === '恢复').trigger('click')
    await flushPromises()
    expect(w.get('.m-goal-bar').text()).toContain('运行中')
    await sheet.findAll('button').find(b => b.text() === '清除').trigger('click')
    await flushPromises()
    expect(w.find('.m-goal-bar').exists()).toBe(false)
  })

  it('设定目标：详情弹层里填 objective 提交 set', async () => {
    apiMock.mockImplementation(async (method, path, body) => {
      if (method === 'GET' && path === '/api/acp/threads/t1') return { thread: { id: 't1', messages: [], goal: null } }
      if (method === 'GET' && path === '/api/acp/threads/t1/options') return { capabilities: [] }
      if (method === 'POST' && path === '/api/acp/threads/t1/goal') {
        return { goal: { objective: body.objective, status: 'active', tokenBudget: body.tokenBudget, maxRounds: body.maxRounds, rounds: 0, tokensUsed: 0, progress: [] } }
      }
      return {}
    })
    const w = await mountChat('thread', { id: 't1', agent: 'codex' })
    // 没有目标条，但输入框上方有「目标」chip 作为设定入口
    await w.get('[aria-label="目标模式"]').trigger('click')
    await w.get('[aria-label="目标内容"]').setValue('把部署脚本理顺')
    await w.findAll('button').find(b => b.text() === '开始推进').trigger('click')
    await flushPromises()
    expect(apiMock).toHaveBeenCalledWith('POST', '/api/acp/threads/t1/goal',
      { action: 'set', objective: '把部署脚本理顺', tokenBudget: 120000, maxRounds: 8 })
    expect(w.get('.m-goal-bar').text()).toContain('运行中')
  })
})
