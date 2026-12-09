// 手机端交接入口：会话页头部「⋯」→「交给其他智能体…」→ 选目标 agent → 总结并新开。
// 为什么放头部而不是上下文弹层：minimax 这类 agent 不上报上下文，上下文 chip 压根不
// 渲染；交接与上下文数据无关，两端统一走「交给其他智能体」这一条路。
import { mount, flushPromises } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const { apiMock, toastMock } = vi.hoisted(() => ({ apiMock: vi.fn(), toastMock: vi.fn() }))

vi.mock('../src/api.js', () => ({ api: apiMock }))
vi.mock('../src/auth.js', () => ({
  setToken: vi.fn(),
  hydrateToken: vi.fn(async () => {}),
  getToken: () => 'tok',
  authHeaders: extra => ({ ...extra }),
  mediaURL: u => u,
}))
vi.mock('../src/mobile/push.js', () => ({
  push: { status: 'on', unread: 0 },
  notices: [],
  startPush: vi.fn(),
  stopPush: vi.fn(),
}))
vi.mock('../src/mobile/native.js', () => ({
  connectTo: vi.fn(),
  currentOrigin: () => location.origin,
}))
vi.mock('../src/store.js', () => ({
  store: { loggedIn: true, username: 'me', setupStatus: null },
  toast: toastMock,
  toastState: { show: false, err: false, text: '' },
  hideModal: vi.fn(),
  modalState: { show: false, title: '', text: '' },
}))

import MobileApp from '../src/mobile/MobileApp.vue'

vi.mock('../src/mobile/MobileChat.vue', () => ({ default: { template: '<div class="stub-chat" />' } }))
vi.mock('../src/mobile/MobileFiles.vue', () => ({ default: { template: '<div class="stub-files" />' } }))
vi.mock('../src/mobile/MobileNotifications.vue', () => ({ default: { template: '<div class="stub-notices" />' } }))
// 工作区面板：挂载即上报一条会话，把 openThread 顶起来（本用例只关心会话页头部）
vi.mock('../src/mobile/MobileThreads.vue', () => ({
  default: {
    emits: ['open'],
    template: '<div class="stub-threads" />',
    mounted() {
      this.$emit('open', { id: 'th1', agent: 'minimax-code', title: '旧会话' })
    },
  },
}))

const THREAD = { id: 'th1', agent: 'minimax-code', title: '旧会话' }

async function server(method, url, body) {
  if (url === '/api/setup/status') return { installed: true }
  if (url === '/api/session') return { authenticated: true, username: 'me' }
  if (method === 'GET' && url === '/api/acp/threads') {
    return { acp: { agents: [{ name: 'minimax-code', enabled: true }, { name: 'opencode', enabled: true }] } }
  }
  if (method === 'POST' && url === '/api/acp/threads/th1/handoff') {
    return { thread: { id: 'th2', agent: body.agent, title: THREAD.title + ' · 续' } }
  }
  return {}
}

describe('手机端会话交接', () => {
  beforeEach(() => {
    apiMock.mockReset()
    apiMock.mockImplementation(server)
    toastMock.mockReset()
  })

  it('头部「⋯」打开交接弹层，选目标 agent 后按会话 id 建续会话并切过去', async () => {
    const w = mount(MobileApp, { attachTo: document.body })
    await flushPromises()
    const nav = w.findAll('.m-nav-item').find(b => b.text().includes('工作区'))
    await nav.trigger('click')
    await flushPromises()
    expect(w.get('.m-thread-title').text()).toBe('旧会话')

    await w.get('[aria-label="会话更多操作"]').trigger('click')
    await w.findAll('.m-menu-item').find(b => b.text().includes('交给其他智能体')).trigger('click')
    await flushPromises()

    const sheet = w.get('[aria-label="交给其他智能体"]')
    expect(sheet.text()).toContain('原会话保留不动')
    // 当前 agent 默认选中
    expect(sheet.get('[aria-label="交给 minimax-code"]').classes()).toContain('on')

    await sheet.get('[aria-label="交给 opencode"]').trigger('click')
    await sheet.get('.m-btn.primary').trigger('click')
    await flushPromises()

    expect(apiMock).toHaveBeenCalledWith('POST', '/api/acp/threads/th1/handoff', { agent: 'opencode' })
    expect(w.get('.m-thread-title').text()).toContain('续')
    expect(toastMock).toHaveBeenCalled()
    w.unmount()
  })
})
