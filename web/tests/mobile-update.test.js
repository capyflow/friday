// 「关于与更新」弹层：检查走内核 GET /api/update（platform=android&version=壳版本），
// 下载与安装走壳（native.js → downloadAndInstall，进度经 __fridayUpdateEvent 回传）。
// 浏览器直访（无壳）降级为「下载 APK」链接——页面拉不起系统安装器，不能假装能装。
import { mount, flushPromises } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const state = vi.hoisted(() => ({
  api: vi.fn(),
  native: {
    hasNative: false,
    appVersionValue: null,
    canInstallValue: false,
    installCalls: [],
    settingsCalls: 0,
    eventCb: null,
  },
}))

vi.mock('../src/api.js', () => ({ api: state.api }))
vi.mock('../src/auth.js', () => ({ getToken: () => 'test-token' }))
vi.mock('../src/store.js', () => ({
  store: { loggedIn: true, username: 'me' },
  toast: vi.fn(),
}))
vi.mock('../src/mobile/native.js', () => ({
  hasNative: () => state.native.hasNative,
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
  openInstallPermissionSettings: () => {},
}))

import MobileAbout from '../src/mobile/MobileAbout.vue'

const UPDATE_OK = {
  current: '0.7.12', latest: '0.7.13', available: true,
  asset: {
    name: 'Friday-mobile-v0.7.13.apk', size: 3535075,
    sha256: 'a'.repeat(64),
    url: 'https://github.com/capyflow/friday/releases/download/v0.7.13/Friday-mobile-v0.7.13.apk',
  },
  notes: '', mode: 'apk',
}

function mountSheet() {
  return mount(MobileAbout)
}

beforeEach(() => {
  state.api.mockReset()
  state.api.mockImplementation(async (_m, url) => {
    if (String(url).startsWith('/api/status')) return { version: '0.7.13' }
    if (String(url).startsWith('/api/update')) return JSON.parse(JSON.stringify(UPDATE_OK))
    throw new Error('unexpected ' + url)
  })
  state.native.hasNative = false
  state.native.appVersionValue = null
  state.native.canInstallValue = false
  state.native.installCalls = []
  state.native.settingsCalls = 0
  state.native.eventCb = null
})

describe('关于与更新（移动端）', () => {
  it('检查更新带 platform=android 与壳版本；无壳时降级为浏览器下载链接', async () => {
    const w = mountSheet()
    await flushPromises()
    expect(w.text()).toContain('浏览器页面（无壳）')
    expect(w.text()).toContain('内核版本')
    expect(w.text()).toContain('v0.7.13')
    // 打开弹层自动检查一次，且带上平台与壳版本
    const checkCall = state.api.mock.calls.find(c => String(c[1]).startsWith('/api/update'))
    expect(checkCall[1]).toContain('platform=android')
    expect(checkCall[1]).not.toContain('version=') // 无壳：不报版本，内核按 unknownClient 处理
    const link = w.find('a.m-about-link')
    expect(link.exists()).toBe(true)
    // 浏览器下载走内核同域代理，不直接跳 GitHub（内嵌 WebView 会吞 target=_blank）
    expect(link.attributes('href')).toBe('/api/update/apk?platform=android&token=test-token')
    expect(link.attributes('target')).toBeUndefined()
    expect(w.text()).not.toContain('下载并安装')
  })

  it('有壳且已授权：点「下载并安装」把资产交给壳（url/sha256/版本）', async () => {
    state.native.hasNative = true
    state.native.appVersionValue = { name: '0.7.12', code: 712 }
    state.native.canInstallValue = true
    const w = mountSheet()
    await flushPromises()
    const btn = w.findAll('button').find(b => b.text().includes('下载并安装'))
    expect(btn).toBeTruthy()
    await btn.trigger('click')
    await flushPromises()
    expect(state.native.installCalls).toHaveLength(1)
    expect(state.native.installCalls[0]).toEqual({
      url: UPDATE_OK.asset.url, sha: 'a'.repeat(64), ver: '0.7.13',
    })
  })

  it('下载进度经 __fridayUpdateEvent 回传：渲染百分比与字节', async () => {
    state.native.hasNative = true
    state.native.appVersionValue = { name: '0.7.12', code: 712 }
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

  it('缺「安装未知应用」授权时先引导去授权，不直接下载', async () => {
    state.native.hasNative = true
    state.native.appVersionValue = { name: '0.7.12', code: 712 }
    state.native.canInstallValue = true
    const w = mountSheet()
    await flushPromises()
    await w.findAll('button').find(b => b.text().includes('下载并安装')).trigger('click')
    state.native.eventCb({ state: 'permission', received: 0, total: 0, message: '需要「安装未知应用」授权' })
    await flushPromises()
    expect(state.native.installCalls).toHaveLength(1) // 第一次尝试已交给壳，壳在下载前拦下
    const grant = w.findAll('button').find(b => b.text() === '去授权')
    expect(grant).toBeTruthy()
    await grant.trigger('click')
    expect(state.native.settingsCalls).toBe(1)
  })

  it('已是最新版本时不给安装按钮', async () => {
    state.native.hasNative = true
    state.native.appVersionValue = { name: '0.7.13', code: 713 }
    state.api.mockImplementation(async (_m, url) => {
      if (String(url).startsWith('/api/status')) return { version: '0.7.13' }
      return { ...UPDATE_OK, available: false, current: '0.7.13' }
    })
    const w = mountSheet()
    await flushPromises()
    expect(w.text()).toContain('已是最新版本')
    expect(w.findAll('button').find(b => b.text().includes('下载并安装'))).toBeUndefined()
  })
})
