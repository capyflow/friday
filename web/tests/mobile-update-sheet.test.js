// 「检查更新」弹层（移动端）：对齐桌面端的应用菜单项——同一份内核接口
// （GET /api/update，platform=android&version=壳版本）、同样的结论口径、更新公告
// 按 Markdown 渲染；下载与安装交给壳，装完壳自动重启并重新连接。
import { mount, flushPromises } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const state = vi.hoisted(() => ({
  api: vi.fn(),
  native: {
    appVersionValue: null,
    canInstallValue: false,
    installCalls: [],
    settingsCalls: 0,
    eventCb: null,
  },
}))

vi.mock('../src/api.js', () => ({ api: state.api }))
// md.js 也从 auth.js 取 mediaURL（图片链接），mock 必须一并给出。
vi.mock('../src/auth.js', () => ({
  getToken: () => 'test-token',
  mediaURL: (u) => String(u || ''),
}))
vi.mock('../src/mobile/native.js', () => ({
  hasNative: () => !!state.native.appVersionValue,
  appVersion: () => state.native.appVersionValue,
  canInstall: () => state.native.canInstallValue,
  currentOrigin: () => 'https://192.168.8.148:45679',
  installUpdate: (url, sha, ver) => {
    state.native.installCalls.push({ url, sha, ver })
    return true
  },
  openInstallSettings: () => { state.native.settingsCalls++ },
  onUpdateEvent: cb => {
    state.native.eventCb = cb
    return () => { state.native.eventCb = null }
  },
}))

import MobileUpdate from '../src/mobile/MobileUpdate.vue'

const UPDATE_OK = {
  current: '0.7.17', latest: '0.7.18', available: true,
  asset: {
    name: 'Friday-mobile-v0.7.18.apk', size: 3535075,
    sha256: 'a'.repeat(64),
    url: 'https://github.com/capyflow/friday/releases/download/v0.7.18/Friday-mobile-v0.7.18.apk',
  },
  notes: '## 这版改了什么\n\n- 装完自动重启\n- 重启后自动重连',
  mode: 'apk',
}

function mountSheet() {
  return mount(MobileUpdate)
}

beforeEach(() => {
  state.api.mockReset()
  state.api.mockImplementation(async (_m, url) => {
    if (String(url).startsWith('/api/update')) return JSON.parse(JSON.stringify(UPDATE_OK))
    throw new Error('unexpected ' + url)
  })
  state.native.appVersionValue = null
  state.native.canInstallValue = false
  state.native.installCalls = []
  state.native.settingsCalls = 0
  state.native.eventCb = null
})

describe('检查更新（移动端）', () => {
  it('打开弹层自动检查，带 platform=android 与壳版本', async () => {
    state.native.appVersionValue = { name: '0.7.17', code: 717 }
    const w = mountSheet()
    await flushPromises()
    const checkCall = state.api.mock.calls.find(c => String(c[1]).startsWith('/api/update'))
    expect(checkCall[1]).toContain('platform=android')
    expect(checkCall[1]).toContain('version=0.7.17')
    expect(w.text()).toContain('当前版本 v0.7.17')
    expect(w.text()).toContain('发现新版本')
    expect(w.text()).toContain('v0.7.18')
  })

  it('更新公告按 Markdown 渲染（不是纯文本）', async () => {
    state.native.appVersionValue = { name: '0.7.17', code: 717 }
    const w = mountSheet()
    await flushPromises()
    const notes = w.find('.up-notes')
    expect(notes.exists()).toBe(true)
    expect(notes.find('h2').text()).toBe('这版改了什么')
    expect(notes.findAll('li')).toHaveLength(2)
  })

  it('有壳且已授权：点「下载并安装」把资产交给壳', async () => {
    state.native.appVersionValue = { name: '0.7.17', code: 717 }
    state.native.canInstallValue = true
    const w = mountSheet()
    await flushPromises()
    const btn = w.findAll('button').find(b => b.text().includes('下载并安装'))
    expect(btn).toBeTruthy()
    await btn.trigger('click')
    await flushPromises()
    expect(state.native.installCalls).toHaveLength(1)
    expect(state.native.installCalls[0]).toEqual({
      url: UPDATE_OK.asset.url, sha: 'a'.repeat(64), ver: '0.7.18',
    })
  })

  it('下载进度回传：渲染百分比与字节', async () => {
    state.native.appVersionValue = { name: '0.7.17', code: 717 }
    state.native.canInstallValue = true
    const w = mountSheet()
    await flushPromises()
    await w.findAll('button').find(b => b.text().includes('下载并安装')).trigger('click')
    expect(typeof state.native.eventCb).toBe('function')
    state.native.eventCb({ state: 'downloading', received: 1767538, total: UPDATE_OK.asset.size, message: '' })
    await flushPromises()
    expect(w.text()).toContain('50%')
    expect(w.text()).toContain('正在下载')
  })

  it('拉起安装器后说明「装完自动重启并重新连接」', async () => {
    state.native.appVersionValue = { name: '0.7.17', code: 717 }
    state.native.canInstallValue = true
    const w = mountSheet()
    await flushPromises()
    await w.findAll('button').find(b => b.text().includes('下载并安装')).trigger('click')
    state.native.eventCb({ state: 'installing', received: 0, total: 0, message: '安装完成后小五会自动重启' })
    await flushPromises()
    expect(w.text()).toContain('自动重启')
    expect(w.text()).toContain('重新连接')
  })

  it('无壳时降级为浏览器下载链接（内核同域代理），不假装能装', async () => {
    const w = mountSheet()
    await flushPromises()
    const link = w.find('a.m-about-link')
    expect(link.exists()).toBe(true)
    expect(link.attributes('href')).toBe('/api/update/apk?platform=android&token=test-token')
    expect(w.findAll('button').find(b => b.text().includes('下载并安装'))).toBeUndefined()
  })

  it('已是最新版本时不给安装按钮', async () => {
    state.native.appVersionValue = { name: '0.7.18', code: 718 }
    state.api.mockImplementation(async (_m, url) => {
      if (String(url).startsWith('/api/update')) {
        return { ...UPDATE_OK, available: false, current: '0.7.18' }
      }
      throw new Error('unexpected ' + url)
    })
    const w = mountSheet()
    await flushPromises()
    expect(w.text()).toContain('已是最新版本')
    expect(w.findAll('button').find(b => b.text().includes('下载并安装'))).toBeUndefined()
  })
})
