// 键盘弹起探测：可视高度明显变矮 → <html> 挂 .kb-open 并通知订阅者。
// 两种来源都要认：壳里（adjustResize）innerHeight 自己变矮；浏览器里 innerHeight 不变、
// 只有 visualViewport 变矮。
import { beforeEach, describe, expect, it, vi } from 'vitest'

function setHeight(h) {
  Object.defineProperty(window, 'innerHeight', { value: h, configurable: true, writable: true })
  window.dispatchEvent(new Event('resize'))
}

// 每个用例拿一份干净的模块实例（模块内记着「已装监听」与基线高度）。
async function load() {
  vi.resetModules()
  return import('../src/mobile/keyboard.js')
}

describe('移动端键盘探测', () => {
  beforeEach(() => {
    document.documentElement.classList.remove('kb-open')
    delete window.visualViewport
    setHeight(800)
  })

  it('可视高度变矮超过阈值 → 挂 .kb-open 并通知订阅者，收起后摘掉', async () => {
    const kb = await load()
    const stop = kb.watchKeyboard()
    const seen = []
    kb.onKeyboard(open => seen.push(open)) // 订阅即回放当前状态

    setHeight(500)
    expect(kb.isKeyboardOpen()).toBe(true)
    expect(document.documentElement.classList.contains('kb-open')).toBe(true)
    expect(seen).toEqual([false, true])

    setHeight(800)
    expect(kb.isKeyboardOpen()).toBe(false)
    expect(document.documentElement.classList.contains('kb-open')).toBe(false)
    expect(seen).toEqual([false, true, false])
    stop()
  })

  it('地址栏伸缩那点高度差不算键盘', async () => {
    const kb = await load()
    kb.watchKeyboard()
    setHeight(760) // 40px：浏览器地址栏收起 / 展开的量级
    expect(kb.isKeyboardOpen()).toBe(false)
    expect(document.documentElement.classList.contains('kb-open')).toBe(false)
  })

  it('visualViewport 更矮时以它为准（浏览器里 innerHeight 不变）', async () => {
    const kb = await load()
    const vv = {
      height: 800,
      onResize: null,
      addEventListener(type, fn) { if (type === 'resize') this.onResize = fn },
      removeEventListener() {},
    }
    window.visualViewport = vv
    kb.watchKeyboard()
    vv.height = 450
    vv.onResize()
    expect(kb.isKeyboardOpen()).toBe(true)
    expect(document.documentElement.classList.contains('kb-open')).toBe(true)
  })

  it('停止后摘掉 .kb-open，且能重新开始探测', async () => {
    const kb = await load()
    const stop = kb.watchKeyboard()
    setHeight(500)
    expect(document.documentElement.classList.contains('kb-open')).toBe(true)
    stop()
    expect(document.documentElement.classList.contains('kb-open')).toBe(false)
    expect(kb.isKeyboardOpen()).toBe(false)
    setHeight(800) // 键盘收起后再重新探测（基线按当时的高度重新取）
    kb.watchKeyboard()
    setHeight(500)
    expect(kb.isKeyboardOpen()).toBe(true)
  })

  it('取消订阅后不再收到通知', async () => {
    const kb = await load()
    kb.watchKeyboard()
    const seen = []
    const off = kb.onKeyboard(open => seen.push(open))
    off()
    setHeight(500)
    expect(seen).toEqual([false])
  })
})
