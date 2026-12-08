import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import UpdateDialog from '../src/components/UpdateDialog.vue'
import { api } from '../src/api.js'
import { store } from '../src/store.js'

vi.mock('../src/api.js', () => ({ api: vi.fn() }))

// 应用菜单 → 壳 emit('check-update') → 弹窗调 /api/update：这条链路两头都是字符串
// 契约，任何一头改名都不该静默失效。
function nativeEnv(withCore = true) {
  const invoke = vi.fn(async () => {})
  window.__TAURI__ = {
    event: {
      listen: vi.fn(async (name, cb) => {
        window.__listen = name === 'check-update' ? cb : null
        return () => {}
      }),
    },
  }
  if (withCore) window.__TAURI__.core = { invoke }
  return invoke
}

async function openDialog() {
  const w = mount(UpdateDialog)
  await flushPromises()
  await window.__listen()
  await flushPromises()
  return w
}

function buttonByText(w, text) {
  return w.findAll('button').find(b => b.text() === text)
}

const updateState = over => ({
  current: '0.7.8',
  latest: '0.7.9',
  available: true,
  notes: '修复了一些问题',
  notesUrl: 'https://github.com/capyflow/friday/releases/tag/v0.7.9',
  asset: {
    name: 'Friday_0.7.9_aarch64.dmg',
    size: 2 * 1024 * 1024,
    sha256: 'a'.repeat(64),
  },
  download: { state: 'idle', received: 0, total: 2 * 1024 * 1024 },
  ...over,
})

describe('检查更新弹窗', () => {
  beforeEach(() => {
    api.mockReset()
    store.loggedIn = true
    delete window.__listen
  })

  afterEach(() => {
    delete window.__TAURI__
    delete window.__listen
    store.loggedIn = false
  })

  it('菜单事件触发检查并展示新版本', async () => {
    nativeEnv()
    api.mockResolvedValue(updateState())
    const w = await openDialog()

    expect(api).toHaveBeenCalledWith('GET', '/api/update?refresh=1')
    expect(w.text()).toContain('发现新版本')
    expect(w.text()).toContain('v0.7.9')
    expect(w.text()).toContain('2.0 MB')
    expect(w.text()).toContain('修复了一些问题')
    expect(buttonByText(w, '下载更新')).toBeTruthy()
  })

  it('下载完成后点「重启并更新」交给壳安装', async () => {
    const invoke = nativeEnv()
    api.mockResolvedValue(updateState({
      download: {
        state: 'ready', received: 2 * 1024 * 1024, total: 2 * 1024 * 1024,
        path: '/data/updates/0.7.9/Friday_0.7.9_aarch64.dmg',
      },
    }))
    const w = await openDialog()
    expect(w.text()).toContain('更新包已下载并校验')

    await buttonByText(w, '重启并更新').trigger('click')
    await flushPromises()

    expect(invoke).toHaveBeenCalledWith('install_update', {
      version: '0.7.9',
      dmgPath: '/data/updates/0.7.9/Friday_0.7.9_aarch64.dmg',
      sha256: 'a'.repeat(64),
    })
  })

  it('下载更新显示进度，完成后变成重启入口', async () => {
    nativeEnv()
    vi.useFakeTimers()
    api.mockResolvedValue(updateState())
    const w = await openDialog()

    api.mockResolvedValueOnce({ state: 'downloading', received: 512 * 1024, total: 2 * 1024 * 1024 })
    await buttonByText(w, '下载更新').trigger('click')
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/update/download')
    expect(w.text()).toContain('下载中 25%')
    expect(w.text()).toContain('正在下载 512 KB / 2.0 MB')

    api.mockResolvedValueOnce(updateState({
      download: {
        state: 'ready', received: 2 * 1024 * 1024, total: 2 * 1024 * 1024,
        path: '/data/updates/0.7.9/Friday_0.7.9_aarch64.dmg',
      },
    }))
    await vi.advanceTimersByTimeAsync(600)
    await flushPromises()
    expect(w.text()).toContain('更新包已下载并校验')
    expect(buttonByText(w, '重启并更新')).toBeTruthy()

    w.unmount()
    vi.useRealTimers()
  })

  it('浏览器直访时退化为 Release 下载', async () => {
    nativeEnv(false)
    api.mockResolvedValue(updateState())
    const w = await openDialog()
    expect(buttonByText(w, '前往 Release 下载')).toBeTruthy()
    expect(buttonByText(w, '下载更新')).toBeUndefined()
  })

  it('未登录时只提示先登录，不发请求', async () => {
    nativeEnv()
    store.loggedIn = false
    const w = await openDialog()

    expect(api).not.toHaveBeenCalled()
    expect(w.text()).toContain('请先登录')
  })

  it('网络检查未返回前先显示本机版本', async () => {
    nativeEnv()
    let release
    api.mockImplementation(async (method, url) => {
      if (url === '/api/status') return { version: '0.7.8' }
      if (url === '/api/update?cached=1') return { current: '0.7.8', download: { state: 'idle' } }
      if (url === '/api/update?refresh=1') {
        return new Promise(resolve => { release = () => resolve(updateState()) })
      }
      return {}
    })
    const w = mount(UpdateDialog)
    await flushPromises()
    window.__listen() // 检查还挂在网络上，先不 await
    await flushPromises()

    expect(w.text()).toContain('当前版本 0.7.8')
    expect(w.text()).toContain('正在检查更新')

    release()
    await flushPromises()
    expect(w.text()).toContain('发现新版本')
  })

  it('先展示内核缓存的上次结果，再等联网刷新', async () => {
    nativeEnv()
    let release
    api.mockImplementation(async (method, url) => {
      if (url === '/api/status') return { version: '0.7.8' }
      if (url === '/api/update?cached=1') return updateState()
      if (url === '/api/update?refresh=1') {
        return new Promise(resolve => {
          release = () => resolve(updateState({ latest: '0.8.0' }))
        })
      }
      return {}
    })
    const w = mount(UpdateDialog)
    await flushPromises()
    window.__listen()
    await flushPromises()

    expect(w.text()).toContain('v0.7.9') // 缓存结果已经渲染，不用等网络

    release()
    await flushPromises()
    expect(w.text()).toContain('v0.8.0')
  })

  it('更新公告按 Markdown 渲染', async () => {
    nativeEnv()
    api.mockResolvedValue(updateState({ notes: '## 更新内容\n\n- 修复 **登录** 问题' }))
    const w = await openDialog()

    const notes = w.find('.up-notes')
    expect(notes.find('h2').text()).toBe('更新内容')
    expect(notes.find('li strong').text()).toBe('登录')
    expect(notes.text()).not.toContain('##')
  })
})
