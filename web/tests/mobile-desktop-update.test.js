// 「更新桌面端」弹层（移动端）：手机远程更新电脑上那台 Friday。
// 检查与下载走内核（GET /api/update、POST /api/update/download?remote=1），
// 「替换 .app 并重启」由桌面壳做——内核在下载状态上标 remote，桌面端看到就动手。
import { mount, flushPromises } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const state = vi.hoisted(() => ({ api: vi.fn() }))

vi.mock('../src/api.js', () => ({ api: state.api }))
// md.js 也从 auth.js 取 mediaURL（图片链接），mock 必须一并给出。
vi.mock('../src/auth.js', () => ({
  getToken: () => 'test-token',
  mediaURL: (u) => String(u || ''),
}))

import MobileDesktopUpdate from '../src/mobile/MobileDesktopUpdate.vue'

const DESKTOP = {
  current: '0.7.17', latest: '0.7.18', available: true,
  asset: {
    name: 'Friday.dmg', size: 10471217, sha256: 'a'.repeat(64),
    url: 'https://github.com/capyflow/friday/releases/download/v0.7.18/Friday.dmg',
  },
  notes: '## 这版改了什么\n\n- 修了 A\n- 修了 B',
  download: { state: 'idle', received: 0, total: 0 },
}

beforeEach(() => {
  state.api.mockReset()
  state.api.mockImplementation(async (method, url) => {
    if (String(url).startsWith('/api/update/download')) {
      return { state: 'downloading', received: 5235608, total: 10471217 }
    }
    if (String(url).startsWith('/api/update')) return JSON.parse(JSON.stringify(DESKTOP))
    throw new Error('unexpected ' + method + ' ' + url)
  })
})

describe('更新桌面端（移动端）', () => {
  it('打开弹层自动检查：显示电脑上的当前版本与新版本', async () => {
    const w = mount(MobileDesktopUpdate)
    await flushPromises()
    const call = state.api.mock.calls.find(c => String(c[1]).startsWith('/api/update'))
    expect(call[1]).toContain('refresh=1')
    expect(w.text()).toContain('电脑上的 Friday v0.7.17')
    expect(w.text()).toContain('发现新版本')
    expect(w.text()).toContain('v0.7.18')
  })

  it('更新说明按 Markdown 渲染', async () => {
    const w = mount(MobileDesktopUpdate)
    await flushPromises()
    const notes = w.find('.up-notes')
    expect(notes.exists()).toBe(true)
    expect(notes.find('h2').text()).toBe('这版改了什么')
    expect(notes.findAll('li')).toHaveLength(2)
  })

  it('点「远程更新电脑」：走内核的 remote=1 下载接口', async () => {
    const w = mount(MobileDesktopUpdate)
    await flushPromises()
    const btn = w.findAll('button').find(b => b.text().includes('远程更新电脑'))
    expect(btn).toBeTruthy()
    await btn.trigger('click')
    await flushPromises()
    const dl = state.api.mock.calls.find(c => String(c[1]).startsWith('/api/update/download'))
    expect(dl[0]).toBe('POST')
    expect(dl[1]).toContain('remote=1')
  })

  it('下载中：显示电脑那边的下载进度', async () => {
    const w = mount(MobileDesktopUpdate)
    await flushPromises()
    await w.findAll('button').find(b => b.text().includes('远程更新电脑')).trigger('click')
    await flushPromises()
    expect(w.text()).toContain('电脑正在下载')
    expect(w.text()).toContain('50%')
  })

  it('电脑已是最新版本：不给远程更新按钮', async () => {
    state.api.mockImplementation(async (_m, url) => {
      if (String(url).startsWith('/api/update')) {
        return { ...DESKTOP, available: false, current: '0.7.18' }
      }
      throw new Error('unexpected ' + url)
    })
    const w = mount(MobileDesktopUpdate)
    await flushPromises()
    expect(w.text()).toContain('电脑已是最新版本')
    expect(w.findAll('button').find(b => b.text().includes('远程更新电脑'))).toBeUndefined()
  })
})
