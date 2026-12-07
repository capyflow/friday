import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import UpdateDialog from '../src/components/UpdateDialog.vue'
import { api } from '../src/api.js'
import { store } from '../src/store.js'

vi.mock('../src/api.js', () => ({ api: vi.fn() }))

// 应用菜单 → 壳 emit('check-update') → 弹窗调 /api/update：这条链路两头都是字符串
// 契约，任何一头改名都不该静默失效。
describe('检查更新弹窗', () => {
  let listener = null

  beforeEach(() => {
    api.mockReset()
    listener = null
    window.__TAURI__ = {
      event: {
        listen: vi.fn(async (name, cb) => {
          listener = name === 'check-update' ? cb : null
          return () => {}
        }),
      },
    }
    store.loggedIn = true
  })

  afterEach(() => {
    delete window.__TAURI__
    store.loggedIn = false
  })

  it('菜单事件触发检查并展示新版本', async () => {
    api.mockResolvedValue({
      current: '0.7.8',
      latest: '0.7.9',
      available: true,
      notes: '修复了一些问题',
      notesUrl: 'https://github.com/capyflow/friday/releases/tag/v0.7.9',
      asset: { name: 'Friday_0.7.9_aarch64.dmg', size: 2 * 1024 * 1024, sha256: 'x' },
    })
    const w = mount(UpdateDialog)
    await flushPromises()
    expect(listener).toBeTruthy()

    await listener()
    await flushPromises()

    expect(api).toHaveBeenCalledWith('GET', '/api/update?refresh=1')
    expect(w.text()).toContain('发现新版本')
    expect(w.text()).toContain('v0.7.9')
    expect(w.text()).toContain('2.0 MB')
    expect(w.text()).toContain('修复了一些问题')
    expect(w.text()).toContain('前往 Release 下载')
  })

  it('未登录时只提示先登录，不发请求', async () => {
    store.loggedIn = false
    const w = mount(UpdateDialog)
    await flushPromises()
    await listener()
    await flushPromises()

    expect(api).not.toHaveBeenCalled()
    expect(w.text()).toContain('请先登录')
  })
})
