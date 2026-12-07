// 启动落点：模式记住的是「在哪一侧干活」，首屏则始终是该侧的主入口——
// 工作模式进工作区，生活模式进主对话。这里不静态导入 store/App：初始 view 只在
// 模块加载时算一次，必须在设好本地偏好之后再动态加载才能验证到。
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

vi.mock('../src/api.js', () => ({ api: vi.fn() }))
vi.mock('../src/anim.js', () => ({ auroraDrift: vi.fn(), shellIn: vi.fn() }))
vi.mock('../src/theme.js', () => ({ initTheme: vi.fn(), setTheme: vi.fn() }))
vi.mock('../src/notifications.js', () => ({ startNotifications: vi.fn(), stopNotifications: vi.fn() }))

let wrapper

async function openApp() {
  const { api } = await import('../src/api.js')
  api.mockReset().mockImplementation((_method, url) => Promise.resolve(url === '/api/setup/status'
    ? { accountRequired: false, providerRequired: false }
    : { authenticated: true, username: 'owner', sessions: [] }))
  const { store } = await import('../src/store.js')
  const { default: App } = await import('../src/App.vue')
  wrapper = mount(App, { global: { stubs: {
    SetupView: true, LoginView: true, ChatView: true, WorkspaceView: true,
    RunsView: true, AutoView: true, BlinkoView: true, NotificationsView: true,
    SettingsModal: true, ApprovalCards: true,
  } } })
  await flushPromises()
  return store
}

function navViews() {
  return wrapper.findAll('.nav-item').map(b => b.attributes('data-view'))
}

beforeEach(() => {
  localStorage.clear()
  vi.resetModules() // 每条用例都要重新执行 store 模块，初始 view 才会按当前偏好算
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  localStorage.clear()
})

describe('首次打开落在当前模式的主入口', () => {
  it('记着工作模式：直接展示工作区，主对话不露出', async () => {
    // 聊天页只属于生活模式，工作模式导航里没有它——首屏若停在聊天页，
    // 用户看到的是一个在侧栏找不到入口的对话，还得先切一次模式才能离开。
    localStorage.setItem('friday-mode', 'work')
    const store = await openApp()
    expect(store.mode).toBe('work')
    expect(store.view).toBe('agent')
    expect(navViews()).toContain('agent')
    expect(navViews()).not.toContain('chat')
    expect(wrapper.find('workspace-view-stub').exists()).toBe(true)
    expect(wrapper.find('chat-view-stub').isVisible()).toBe(false)
  }, 15000) // 冷启动要动态加载 App 整棵树（xterm 等），并行跑全量时 5s 不够

  it('没记过模式：落在主对话（生活模式默认）', async () => {
    const store = await openApp()
    expect(store.mode).toBe('life')
    expect(store.view).toBe('chat')
    expect(wrapper.find('chat-view-stub').isVisible()).toBe(true)
    expect(wrapper.find('workspace-view-stub').exists()).toBe(false)
  }, 15000)
})
