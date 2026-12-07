// 底部导航切标签：面板必须保活，不能整块销毁重建。
//
// 原来的问题：工作区与通知用 v-if，切走就卸载——对话回来自动重拉历史（中间那一段
// 看着像内容丢了），旧的事件订阅又没人退，来回几次把浏览器同源连接池占满，连历史
// 请求都发不出去。这里盯着「切回来不重新挂载」这一条不变式。
import { mount, flushPromises } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const { apiMock, mounts, loads } = vi.hoisted(() => ({
  apiMock: vi.fn(),
  mounts: { threads: 0, notices: 0 },
  loads: { threads: 0 },
}))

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
  toast: vi.fn(),
  toastState: { show: false, err: false, text: '' },
  hideModal: vi.fn(),
  modalState: { show: false, title: '', text: '' },
}))

import MobileApp from '../src/mobile/MobileApp.vue'

// 计数挂载次数与 load 次数：保活的话每个面板只会挂载一次。
// （vi.mock 的工厂被提升到文件顶部，这里只能引用 vi.hoisted 里的东西，所以每个
//  stub 写在各自工厂内部，不抽公共函数。）
vi.mock('../src/mobile/MobileChat.vue', () => ({ default: { template: '<div class="stub-chat" />' } }))
vi.mock('../src/mobile/MobileThreads.vue', () => ({
  default: {
    template: '<div class="stub-threads" />',
    mounted() { mounts.threads++ },
    methods: { load() { loads.threads++ } },
  },
}))
vi.mock('../src/mobile/MobileFiles.vue', () => ({ default: { template: '<div class="stub-files" />' } }))
vi.mock('../src/mobile/MobileNotifications.vue', () => ({
  default: {
    template: '<div class="stub-notices" />',
    mounted() { mounts.notices++ },
  },
}))

// 登录态探测：已登录，直接进主界面。
async function onlineApi(method, url) {
  if (url === '/api/setup/status') return { installed: true }
  if (url === '/api/session') return { authenticated: true, username: 'me' }
  return {}
}

async function mountApp() {
  const w = mount(MobileApp, { attachTo: document.body })
  await flushPromises()
  return w
}

const nav = (w, label) => w.findAll('.m-nav-item').find(b => b.text().includes(label))

describe('底部导航切标签', () => {
  beforeEach(() => {
    apiMock.mockReset()
    apiMock.mockImplementation(onlineApi)
    mounts.threads = 0
    mounts.notices = 0
    loads.threads = 0
  })

  it('切走再切回来，工作区面板不重新挂载（会话现场还在）', async () => {
    const w = await mountApp()
    await nav(w, '工作区').trigger('click')
    await flushPromises()
    expect(mounts.threads).toBe(1)

    await nav(w, '对话').trigger('click')
    await flushPromises()
    // 保活：面板留在 DOM 里，只是 display:none
    expect(w.find('.stub-threads').exists()).toBe(true)

    await nav(w, '工作区').trigger('click')
    await flushPromises()
    expect(mounts.threads).toBe(1)
    w.unmount()
  })

  it('通知面板同样保活，来回切换只挂载一次', async () => {
    const w = await mountApp()
    await nav(w, '通知').trigger('click')
    await flushPromises()
    expect(mounts.notices).toBe(1)
    await nav(w, '对话').trigger('click')
    await flushPromises()
    await nav(w, '通知').trigger('click')
    await flushPromises()
    expect(mounts.notices).toBe(1)
    expect(w.find('.stub-notices').exists()).toBe(true)
    w.unmount()
  })

  it('回到工作区时让它刷一次列表（另一端新建的会话要看得到）', async () => {
    const w = await mountApp()
    await nav(w, '工作区').trigger('click')
    await flushPromises()
    expect(loads.threads).toBe(1)
    await nav(w, '通知').trigger('click')
    await flushPromises()
    await nav(w, '工作区').trigger('click')
    await flushPromises()
    expect(loads.threads).toBe(2)
    w.unmount()
  })
})
