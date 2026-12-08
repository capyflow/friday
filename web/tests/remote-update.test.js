// 桌面端的「远程更新」监听：手机端在别的设备上让这台电脑更新桌面端，内核把安装包
// 下到本机并把下载状态标成 remote=true；桌面端常驻盯着这个标记，就绪就自己
// 替换重启——不用人在电脑前点。
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const state = vi.hoisted(() => ({
  api: vi.fn(),
  invoke: vi.fn(),
  hasNative: true,
}))

vi.mock('../src/api.js', () => ({ api: state.api }))
vi.mock('../src/tauri.js', () => ({
  hasNative: () => state.hasNative,
  nativeInvoke: (cmd, args) => {
    state.invoke(cmd, args)
    return Promise.resolve()
  },
}))

// 模块级状态（轮询定时器与「已触发过」的集合）每次重新加载，避免用例之间串味。
async function loadWatcher() {
  vi.resetModules()
  return await import('../src/remote-update.js')
}

function readyState(remote, version = '0.7.18') {
  return {
    latest: version,
    asset: { sha256: 'a'.repeat(64) },
    download: {
      state: 'ready', remote,
      path: '/data/updates/' + version + '/Friday.dmg',
    },
  }
}

beforeEach(() => {
  vi.useFakeTimers()
  state.api.mockReset()
  state.invoke.mockReset()
  state.hasNative = true
})

afterEach(() => {
  vi.useRealTimers()
})

describe('桌面端远程更新监听', () => {
  it('远程下载就绪：自己调 install_update（版本/包路径/摘要都带上）', async () => {
    const w = await loadWatcher()
    state.api.mockResolvedValue(readyState(true))
    w.startRemoteUpdateWatch()
    await vi.advanceTimersByTimeAsync(10)
    expect(state.invoke).toHaveBeenCalledWith('install_update', {
      version: '0.7.18',
      dmgPath: '/data/updates/0.7.18/Friday.dmg',
      sha256: 'a'.repeat(64),
    })
    w.stopRemoteUpdateWatch()
  })

  it('本机下载（不带 remote）：不自动装，仍由人在界面上点', async () => {
    const w = await loadWatcher()
    state.api.mockResolvedValue(readyState(false, '0.7.19'))
    w.startRemoteUpdateWatch()
    await vi.advanceTimersByTimeAsync(10)
    expect(state.invoke).not.toHaveBeenCalled()
    w.stopRemoteUpdateWatch()
  })

  it('还没下完：不动作', async () => {
    const w = await loadWatcher()
    state.api.mockResolvedValue({
      latest: '0.7.20',
      asset: { sha256: 'a'.repeat(64) },
      download: { state: 'downloading', remote: true, received: 100, total: 200, path: '' },
    })
    w.startRemoteUpdateWatch()
    await vi.advanceTimersByTimeAsync(10)
    expect(state.invoke).not.toHaveBeenCalled()
    w.stopRemoteUpdateWatch()
  })

  it('浏览器直访（无壳）：不启动——浏览器装不了 .app', async () => {
    const w = await loadWatcher()
    state.hasNative = false
    state.api.mockResolvedValue(readyState(true, '0.7.21'))
    w.startRemoteUpdateWatch()
    await vi.advanceTimersByTimeAsync(10)
    expect(state.api).not.toHaveBeenCalled()
    expect(state.invoke).not.toHaveBeenCalled()
    w.stopRemoteUpdateWatch()
  })

  it('接口失败（没登录/网络抖）：不动作，下一轮再看', async () => {
    const w = await loadWatcher()
    state.api.mockRejectedValue(new Error('401'))
    w.startRemoteUpdateWatch()
    await vi.advanceTimersByTimeAsync(10)
    expect(state.invoke).not.toHaveBeenCalled()
    w.stopRemoteUpdateWatch()
  })
})
